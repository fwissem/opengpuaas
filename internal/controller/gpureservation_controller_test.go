package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The envtest control plane has no scheduler, kubelet or kube-controller-manager.
// The tests play their part: they allocate the claim when the allocation pod
// appears, and drop the reservedFor entry of a pod that is gone.

const (
	waitTimeout = 15 * time.Second
	pollEvery   = 100 * time.Millisecond
	// testHoldFinalizer stands in for resource.kubernetes.io/delete-protection,
	// so a deleted claim stays visible until the test lets it go.
	testHoldFinalizer = "test.opengpuaas.io/hold"
)

// eventually polls cond until it returns true or timeout passes. cond returns
// a description of what it saw, reported on timeout.
func eventually(t *testing.T, timeout time.Duration, what string, cond func(ctx context.Context) (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		ok, seen := cond(ctx)
		cancel()
		if ok {
			return
		}
		last = seen
		if time.Now().After(deadline) {
			t.Fatalf("%s: not reached within %s; last seen: %s", what, timeout, last)
		}
		time.Sleep(pollEvery)
	}
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func randomSuffix(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("random suffix: %v", err)
	}
	return hex.EncodeToString(b)
}

// newNamespace creates a namespace, with a team when teamed (its own name as
// the team), and a service level either way (testLevel unless one is given:
// a team given later then admits it), with a quota
// of 100 devices for each pool (access is the quota). envtest has no namespace
// controller, so namespaces are not deleted afterwards.
func newNamespace(t *testing.T, teamed bool, level ...string) string {
	t.Helper()
	ns := newNamespaceWithoutPools(t, teamed, level...)
	grantPool(t, ns, testDeviceClass, 100)
	grantPool(t, ns, testPoolB, 100)
	return ns
}

// newNamespaceWithoutPools creates a namespace that has no quota, so no access
// to any pool.
func newNamespaceWithoutPools(t *testing.T, teamed bool, level ...string) string {
	t.Helper()
	// Every namespace has a level (the first unless one is given), so that a
	// team label is all that admits it.
	lvl := testLevel
	if len(level) > 0 {
		lvl = level[0]
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ga-" + randomSuffix(t), Labels: map[string]string{testLevelLabel: lvl}}}
	if teamed {
		ns.Labels[testTeamLabel] = ns.Name
	}
	if err := k8sClient.Create(testCtx(t), ns); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	// envtest deletes no namespace. The assignments a test leaves waiting for
	// the scheduler, which envtest has not got, would hold their pool's turn
	// (--serialize-per-pool) for the tests that follow: delete them.
	t.Cleanup(func() { deleteAssignments(ns.Name) })
	return ns.Name
}

// deleteAssignments deletes the assignments of the namespace without
// waiting: an assignment being deleted holds no pool's turn.
func deleteAssignments(ns string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = k8sClient.DeleteAllOf(ctx, &v1alpha1.GPUReservation{}, client.InNamespace(ns))
}

// grantPool gives the namespace access to the pool: a quota of hard devices,
// with the status the quota controller would write, which envtest lacks.
func grantPool(t *testing.T, ns, pool string, hard int64) *corev1.ResourceQuota {
	t.Helper()
	name := quotaResource(pool)
	spec := corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{name: devices(hard)}}
	status := corev1.ResourceQuotaStatus{
		Hard: corev1.ResourceList{name: devices(hard)},
		Used: corev1.ResourceList{name: devices(0)},
	}
	return createQuota(t, ns, "access-"+randomSuffix(t), spec, &status)
}

func createAssignment(t *testing.T, ns, name string, d time.Duration, mutate ...func(*v1alpha1.GPUReservation)) *v1alpha1.GPUReservation {
	t.Helper()
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: v1alpha1.GPUReservationSpec{
			Pool:      testDeviceClass,
			Memory:    sliceOf("20Gi"),
			Duration:  &metav1.Duration{Duration: d},
			Requester: "tester",
		},
	}
	for _, m := range mutate {
		m(ga)
	}
	if err := k8sClient.Create(testCtx(t), ga); err != nil {
		t.Fatalf("create assignment: %v", err)
	}
	return ga
}

func getAssignment(ctx context.Context, ga *v1alpha1.GPUReservation) (*v1alpha1.GPUReservation, error) {
	var got v1alpha1.GPUReservation
	err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &got)
	return &got, err
}

func describe(ga *v1alpha1.GPUReservation) string {
	var conds []string
	for _, c := range ga.Status.Conditions {
		conds = append(conds, fmt.Sprintf("%s=%s/%s(%s)", c.Type, c.Status, c.Reason, c.Message))
	}
	return fmt.Sprintf("phase=%q claim=%q device=%q consumers=%v finalizers=%v conditions=%v",
		ga.Status.Phase, ga.Status.ClaimName, ga.Status.Device, ga.Status.Consumers, ga.Finalizers, conds)
}

// waitForAssignment waits until check accepts the assignment.
func waitForAssignment(t *testing.T, ga *v1alpha1.GPUReservation, what string, check func(*v1alpha1.GPUReservation) bool) *v1alpha1.GPUReservation {
	t.Helper()
	var got *v1alpha1.GPUReservation
	eventually(t, waitTimeout, what, func(ctx context.Context) (bool, string) {
		cur, err := getAssignment(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		got = cur
		return check(cur), describe(cur)
	})
	return got
}

func hasCondition(ga *v1alpha1.GPUReservation, condType string, status metav1.ConditionStatus, reason string) bool {
	c := meta.FindStatusCondition(ga.Status.Conditions, condType)
	return c != nil && c.Status == status && c.Reason == reason
}

func claimKey(ga *v1alpha1.GPUReservation) client.ObjectKey {
	return client.ObjectKey{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}
}

func podKey(ga *v1alpha1.GPUReservation) client.ObjectKey {
	return client.ObjectKey{Namespace: ga.Namespace, Name: AllocationPodName(ga.Name)}
}

func getClaim(ctx context.Context, ga *v1alpha1.GPUReservation) (*resourcev1.ResourceClaim, error) {
	var claim resourcev1.ResourceClaim
	err := k8sClient.Get(ctx, claimKey(ga), &claim)
	return &claim, err
}

func waitForPod(t *testing.T, ga *v1alpha1.GPUReservation) *corev1.Pod {
	t.Helper()
	var pod corev1.Pod
	eventually(t, waitTimeout, "allocation pod created", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, podKey(ga), &pod)
		return err == nil, fmt.Sprint(err)
	})
	return &pod
}

func waitForPodGone(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	eventually(t, waitTimeout, "allocation pod deleted", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, podKey(ga), &corev1.Pod{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
}

// updateClaimStatus applies mutate to the latest claim and writes its status.
func updateClaimStatus(t *testing.T, ga *v1alpha1.GPUReservation, mutate func(*resourcev1.ResourceClaim)) {
	t.Helper()
	ctx := testCtx(t)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		claim, err := getClaim(ctx, ga)
		if err != nil {
			return err
		}
		mutate(claim)
		return k8sClient.Status().Update(ctx, claim)
	})
	if err != nil {
		t.Fatalf("update claim status: %v", err)
	}
}

func updateClaim(t *testing.T, ga *v1alpha1.GPUReservation, mutate func(*resourcev1.ResourceClaim)) {
	t.Helper()
	ctx := testCtx(t)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		claim, err := getClaim(ctx, ga)
		if err != nil {
			return err
		}
		mutate(claim)
		return k8sClient.Update(ctx, claim)
	})
	if err != nil {
		t.Fatalf("update claim: %v", err)
	}
}

func podEntry(name string, uid types.UID) resourcev1.ResourceClaimConsumerReference {
	return resourcev1.ResourceClaimConsumerReference{Resource: "pods", Name: name, UID: uid}
}

func removeEntry(t *testing.T, ga *v1alpha1.GPUReservation, uid types.UID) {
	t.Helper()
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = slices.DeleteFunc(c.Status.ReservedFor, func(r resourcev1.ResourceClaimConsumerReference) bool {
			return r.UID == uid
		})
	})
}

// allocate plays the scheduler: it allocates the claim for the allocation pod.
func allocate(t *testing.T, ga *v1alpha1.GPUReservation, pod *corev1.Pod) {
	t.Helper()
	allocateDevice(t, ga, pod, testDriver, testSlicePool, "gpu-0-partition-0")
}

// allocateDevice allocates the given device of a driver's pool. For a claim
// with alternatives it names the alternative the scheduler would use:
// preferred when the device is on the claim's preferred card, else any.
func allocateDevice(t *testing.T, ga *v1alpha1.GPUReservation, pod *corev1.Pod, driver, pool, device string) {
	t.Helper()
	allocateThrough(t, ga, pod, driver, pool, device, "")
}

// allocateThrough allocates the device through the named alternative ("" to
// let allocateDevice's rule decide).
func allocateThrough(t *testing.T, ga *v1alpha1.GPUReservation, pod *corev1.Pod, driver, pool, device, alternative string) {
	t.Helper()
	card := deviceCard(t, driver, pool, device)
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		request := RequestName
		if len(c.Spec.Devices.Requests) == 1 && len(c.Spec.Devices.Requests[0].FirstAvailable) > 0 {
			sub := alternative
			if sub == "" {
				sub = SubRequestAny
				if card != "" && card == c.Annotations[AnnotationPreferredCard] {
					sub = SubRequestPreferred
				}
			}
			request += "/" + sub
		}
		// The suite's slices are published for all nodes; the scheduler
		// still names the node it chose, here the resource pool's name.
		c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
			Results: []resourcev1.DeviceRequestAllocationResult{{
				Request: request, Driver: driver, Pool: pool, Device: device,
			}},
		}, NodeSelector: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
			{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{pool}}}}}}}
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(pod.Name, pod.UID))
	})
}

// wantPackedClaim checks that the claim has the packed shape: one request
// gpu with the alternatives preferred (the card attribute is card, and the
// size) then any (the size), of the class, and the card in the annotation.
func wantPackedClaim(t *testing.T, claim *resourcev1.ResourceClaim, class, driver, size, card string) {
	t.Helper()
	sizeCEL := `"memory" in device.capacity["` + driver + `"] && device.capacity["` + driver + `"].memory == quantity("` + size + `")`
	cardCEL := `"` + testCardAttribute + `" in device.attributes["` + driver + `"] && device.attributes["` + driver + `"].` + testCardAttribute + ` == "` + card + `"`
	reqs := claim.Spec.Devices.Requests
	if len(reqs) != 1 || reqs[0].Name != RequestName || reqs[0].Exactly != nil || len(reqs[0].FirstAvailable) != 2 {
		t.Fatalf("claim requests = %+v, want one request %q with two alternatives", reqs, RequestName)
	}
	for i, want := range []struct{ name, cel string }{
		{SubRequestPreferred, cardCEL + " && " + sizeCEL},
		{SubRequestAny, sizeCEL},
	} {
		s := reqs[0].FirstAvailable[i]
		if s.Name != want.name || s.DeviceClassName != class || s.AllocationMode != resourcev1.DeviceAllocationModeExactCount || s.Count != 1 {
			t.Errorf("alternative %d = %+v, want %s of class %s for one device", i, s, want.name, class)
		}
		if len(s.Selectors) != 1 || s.Selectors[0].CEL == nil || s.Selectors[0].CEL.Expression != want.cel {
			t.Errorf("alternative %s selectors = %+v, want %s", s.Name, s.Selectors, want.cel)
		}
	}
	if got := claim.Annotations[AnnotationPreferredCard]; got != card {
		t.Errorf("annotation %s = %q, want %q", AnnotationPreferredCard, got, card)
	}
}

// deviceCard returns the card attribute of a device as the slices list it,
// or "" when no slice lists it.
func deviceCard(t *testing.T, driver, pool, device string) string {
	t.Helper()
	var list resourcev1.ResourceSliceList
	if err := k8sClient.List(testCtx(t), &list); err != nil {
		t.Fatalf("list slices: %v", err)
	}
	dev := findDevice(list.Items, driver, pool, device)
	if dev == nil {
		return ""
	}
	card, _ := attributeString(dev.Attributes, driver, testCardAttribute)
	return card
}

// reserve takes an assignment from creation to Reserved, playing the
// scheduler and the resourceclaim controller.
func reserve(t *testing.T, ga *v1alpha1.GPUReservation) *v1alpha1.GPUReservation {
	t.Helper()
	pod := waitForPod(t, ga)
	allocate(t, ga, pod)
	waitForPodGone(t, ga)
	// The resourceclaim controller drops the entry of a pod that is gone.
	removeEntry(t, ga, pod.UID)
	return waitForAssignment(t, ga, "phase Reserved without consumers", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && len(g.Status.Consumers) == 0
	})
}

func ourEntry(claim *resourcev1.ResourceClaim, ga *v1alpha1.GPUReservation) *resourcev1.ResourceClaimConsumerReference {
	for i := range claim.Status.ReservedFor {
		if claim.Status.ReservedFor[i].UID == ga.UID {
			return &claim.Status.ReservedFor[i]
		}
	}
	return nil
}

func assertNoClaim(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	ctx := testCtx(t)
	if _, err := getClaim(ctx, ga); !apierrors.IsNotFound(err) {
		t.Errorf("claim of a rejected assignment: got %v, want not found", err)
	}
	if err := k8sClient.Get(ctx, podKey(ga), &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Errorf("allocation pod of a rejected assignment: got %v, want not found", err)
	}
}

// TestAssignmentRejectedDurationAboveMax: the controller's second line
// behind admission reads the maximum of the namespace's level
// (timedMaximum.default as installed).
func TestAssignmentRejectedDurationAboveMax(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "too-long", testMaximum+time.Hour)

	got := waitForAssignment(t, ga, "phase Failed, reason Rejected", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonRejected)
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).Message; !strings.Contains(msg, "exceeds the maximum") {
		t.Errorf("rejection message %q does not mention the maximum", msg)
	}
	assertNoClaim(t, ga)

	// Fixing the spec recovers.
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: time.Hour}
	}); err != nil {
		t.Fatalf("shorten duration: %v", err)
	}
	waitForAssignment(t, ga, "phase Pending after the fix", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && g.Status.ObservedGeneration == g.Generation
	})
}

// TestAdmitRefusesOverMaximum: the controller refuses, as admission does, a
// request over the maximum of its namespace's level, which the suite's
// namespaces (not bound to the policy) let through: a gold namespace with
// its own maximum. A level whose maximum is not configured is a setting
// missing, not a refusal: the request waits (Pending SettingsUnreadable).
func TestAdmitRefusesOverMaximum(t *testing.T) {
	rejected := func(ga *v1alpha1.GPUReservation, want string) {
		t.Helper()
		got := waitForAssignment(t, ga, "phase Failed, reason Rejected", func(g *v1alpha1.GPUReservation) bool {
			return g.Status.Phase == v1alpha1.PhaseFailed &&
				hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonRejected)
		})
		if msg := reservedMessage(got); msg != want {
			t.Errorf("rejection message %q, want %q", msg, want)
		}
		assertNoClaim(t, ga)
	}
	// The default first: a default above the maximum is refused as a whole.
	setParamKey(t, "timedDefault.gold", "1h")
	setParamKey(t, "timedMaximum.gold", "2h")
	setParamKey(t, "timedMaximum.premium", nil)
	eventually(t, waitTimeout, "the controller reads the gold and premium maxima", func(context.Context) (bool, string) {
		timed := testReconciler.teamPublisher.Settings().Reservation.Timed
		return timed["gold"].Maximum == 2*time.Hour && timed["premium"].Maximum == 0, fmt.Sprint(timed)
	})

	gold := newNamespace(t, true, "gold")
	rejected(createAssignment(t, gold, "gold-too-long", 3*time.Hour),
		"spec.duration 3h exceeds the maximum of level gold (2h; the default is 1h): request at most 2h in total")
	premium := newNamespace(t, true, "premium")
	waiting := waitForAssignment(t, createAssignment(t, premium, "premium-unset", time.Hour), "phase Pending, reason SettingsUnreadable",
		func(g *v1alpha1.GPUReservation) bool {
			return g.Status.Phase == v1alpha1.PhasePending &&
				hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonSettingsUnreadable)
		})
	if want := "the Timed durations of level premium are not configured: new placements wait until an administrator sets timedMaximum.premium"; reservedMessage(waiting) != want {
		t.Errorf("message %q, want %q", reservedMessage(waiting), want)
	}
}

// TestAdmitLevel: what admit makes of the namespace's level. No level, or a
// value that is not a configured level, refuses (Failed NoLevel, the reason
// 7k1 owns); settings that cannot say (no level key, no levels read, a level
// without a maximum) make the request wait (SettingsUnreadable); within the
// maximum it is admitted, above it refused (Rejected).
func TestAdmitLevel(t *testing.T) {
	ready := Settings{
		Keys: teams.Keys{Team: testTeamKey, Level: testLevelLabel}, NewPoolsDefault: true, Levels: teams.Levels{"default", "gold"},
		Reservation: reservation.Settings{Timed: map[string]reservation.Timed{"default": {Default: 72 * time.Hour, Maximum: testMaximum}, "gold": {Default: time.Hour}}},
	}
	noKey, noLevels := ready, ready
	noKey.Keys.Level = ""
	noLevels.Levels, noLevels.Reservation = nil, reservation.Settings{}
	for _, tt := range []struct {
		name     string
		settings Settings
		level    string // "" for no level label
		d        time.Duration
		reason   string // "" for admitted
		msg      string
	}{
		{"within the maximum", ready, "default", time.Hour, "", ""},
		{"above the maximum", ready, "default", testMaximum + time.Hour, v1alpha1.ReasonRejected,
			"spec.duration 721h exceeds the maximum of level default (720h; the default is 72h): request at most 720h in total"},
		{"no level", ready, "", time.Hour, v1alpha1.ReasonNoLevel, noLevelMessage("ns", "", testLevelLabel, teams.Levels{"default", "gold"})},
		{"a level not configured", ready, "silver", time.Hour, v1alpha1.ReasonNoLevel, noLevelMessage("ns", "silver", testLevelLabel, teams.Levels{"default", "gold"})},
		{"a level without a maximum", ready, "gold", time.Hour, v1alpha1.ReasonSettingsUnreadable,
			"the Timed durations of level gold are not configured: new placements wait until an administrator sets timedMaximum.gold"},
		{"no level key", noKey, "default", time.Hour, v1alpha1.ReasonSettingsUnreadable, levelsUnreadableMessage},
		{"no levels read", noLevels, "default", time.Hour, v1alpha1.ReasonSettingsUnreadable, levelsUnreadableMessage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			labels := map[string]string{testTeamKey: "ns"}
			if tt.level != "" {
				labels[testLevelLabel] = tt.level
			}
			tp := NewTeamPublisher(nil, nil, types.NamespacedName{})
			s := tt.settings
			tp.settings.Store(&s)
			r := &GPUReservationReconciler{
				client:        namespaceGetter{ns: corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: labels}}},
				teamPublisher: tp,
				recorder:      record.NewFakeRecorder(4),
				cfg:           Config{Pools: []string{testDeviceClass}},
			}
			ga := &v1alpha1.GPUReservation{
				ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
				Spec:       v1alpha1.GPUReservationSpec{Pool: testDeviceClass, Duration: &metav1.Duration{Duration: tt.d}},
			}
			reason, msg, err := r.admit(context.Background(), ga)
			if err != nil || reason != tt.reason || msg != tt.msg {
				t.Errorf("admit = %q, %q, %v; want %q, %q", reason, msg, err, tt.reason, tt.msg)
			}
		})
	}
}

func TestAssignmentPendingToReserved(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "reserve-me", 72*time.Hour)

	pending := waitForAssignment(t, ga, "phase Pending", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
	})
	if pending.Status.ClaimName != "gpur-reserve-me" {
		t.Errorf("claimName = %q, want gpur-reserve-me", pending.Status.ClaimName)
	}
	wantExpiry := pending.CreationTimestamp.Add(72 * time.Hour)
	if pending.Status.ExpiresAt == nil || !pending.Status.ExpiresAt.Time.Equal(wantExpiry) {
		t.Errorf("expiresAt = %v, want %s", pending.Status.ExpiresAt, wantExpiry)
	}
	if !controllerutil.ContainsFinalizer(pending, Finalizer) {
		t.Errorf("finalizers = %v, want %s", pending.Finalizers, Finalizer)
	}

	ctx := testCtx(t)
	claim, err := getClaim(ctx, ga)
	if err != nil {
		t.Fatalf("get claim: %v", err)
	}
	if !metav1.IsControlledBy(claim, pending) {
		t.Errorf("claim owner references = %v, want controlled by the assignment", claim.OwnerReferences)
	}
	if claim.Labels[LabelPartOf] != PartOfValue || claim.Labels[LabelAssignment] != ga.Name {
		t.Errorf("claim labels = %v", claim.Labels)
	}
	// Packing is on (the default): pool a's only card is preferred.
	wantPackedClaim(t, claim, testDeviceClass, testDriver, "20Gi", testCardA)

	pod := waitForPod(t, ga)
	if !metav1.IsControlledBy(pod, pending) {
		t.Errorf("pod owner references = %v, want controlled by the assignment", pod.OwnerReferences)
	}
	if pod.Labels[LabelRole] != RoleAllocation {
		t.Errorf("pod labels = %v", pod.Labels)
	}
	if pod.Spec.RestartPolicy != corev1.RestartPolicyNever || len(pod.Spec.ResourceClaims) != 1 ||
		pod.Spec.ResourceClaims[0].ResourceClaimName == nil || *pod.Spec.ResourceClaims[0].ResourceClaimName != claim.Name {
		t.Errorf("pod spec = %+v", pod.Spec)
	}
	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("pod has %d containers, want 1", len(pod.Spec.Containers))
	}
	c := pod.Spec.Containers[0]
	if len(c.Resources.Claims) != 0 {
		t.Errorf("container lists claims %v, want none (no device attached)", c.Resources.Claims)
	}
	if c.Image != testImage || c.SecurityContext == nil || c.SecurityContext.AllowPrivilegeEscalation == nil ||
		*c.SecurityContext.AllowPrivilegeEscalation || c.Resources.Requests.Cpu().String() != "5m" {
		t.Errorf("container = %+v", c)
	}

	allocate(t, ga, pod)
	waitForPodGone(t, ga)
	// Until the resourceclaim controller drops the deleted pod's entry, the
	// controller cannot tell it from a user pod of the same name, so it may
	// list it as a consumer. Play the resourceclaim controller.
	removeEntry(t, ga, pod.UID)
	reserved := waitForAssignment(t, ga, "phase Reserved without consumers", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && len(g.Status.Consumers) == 0 &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved)
	})
	if reserved.Status.Device != "gpu-0-partition-0" {
		t.Errorf("device = %q, want gpu-0-partition-0", reserved.Status.Device)
	}
	if reserved.Status.ResourcePool != testSlicePool {
		t.Errorf("resourcePool = %q, want %q", reserved.Status.ResourcePool, testSlicePool)
	}
	// The node the allocation names (decision 38).
	if reserved.Status.Node != testSlicePool {
		t.Errorf("node = %q, want %q", reserved.Status.Node, testSlicePool)
	}
	// Read from the device's attributes in the ResourceSlice of pool a.
	if reserved.Status.Model != testModelA || reserved.Status.Card != testCardA {
		t.Errorf("model, card = %q, %q, want %q, %q", reserved.Status.Model, reserved.Status.Card, testModelA, testCardA)
	}
	if want := testModelA + " #1, 20 GB slice"; reserved.Status.ReadableDevice != want {
		t.Errorf("readableDevice = %q, want %q", reserved.Status.ReadableDevice, want)
	}
	// A display name edit renames the device on the next reconcile.
	t.Cleanup(func() { patchPoolSpec(t, testDeviceClass, map[string]any{"displayName": nil}) })
	patchPoolSpec(t, testDeviceClass, map[string]any{"displayName": "Sim A"})
	waitForAssignment(t, ga, "readableDevice follows the display name", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ReadableDevice == "Sim A #1, 20 GB slice"
	})
	if reserved.Status.ObservedGeneration != reserved.Generation {
		t.Errorf("observedGeneration = %d, want %d", reserved.Status.ObservedGeneration, reserved.Generation)
	}

	claim, err = getClaim(ctx, ga)
	if err != nil {
		t.Fatal(err)
	}
	want := resourcev1.ResourceClaimConsumerReference{APIGroup: ReservationAPIGroup, Resource: ReservationResource, Name: ga.Name, UID: ga.UID}
	if e := ourEntry(claim, ga); e == nil || *e != want {
		t.Errorf("reservedFor = %+v, want an entry %+v", claim.Status.ReservedFor, want)
	}
}

func TestAssignmentConsumers(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "consumers", time.Hour)
	reserve(t, ga)

	entry := livePodEntry(t, ga, "user-pod")
	uid := entry.UID
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, entry)
	})
	waitForAssignment(t, ga, "consumers list the user pod", func(g *v1alpha1.GPUReservation) bool {
		return slices.Equal(g.Status.Consumers, []string{"user-pod"})
	})

	removeEntry(t, ga, uid)
	got := waitForAssignment(t, ga, "consumers empty again", func(g *v1alpha1.GPUReservation) bool {
		return len(g.Status.Consumers) == 0
	})
	if got.Status.Phase != v1alpha1.PhaseReserved {
		t.Errorf("phase = %q, want Reserved", got.Status.Phase)
	}
}

func TestAssignmentExpires(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "short", 2*time.Second)
	pod := waitForPod(t, ga)
	allocate(t, ga, pod)

	// Nothing changes once the reservation is in place, so reaching Expired
	// relies on the controller's own requeue at expiresAt.
	got := waitForAssignment(t, ga, "phase Expired", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired &&
			hasCondition(g, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed) &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved)
	})
	if want := heldDurationAnchor(t, got).Add(2 * time.Second); !got.Status.ExpiresAt.Time.Equal(want) {
		t.Errorf("expiresAt = %s, want %s", got.Status.ExpiresAt, want)
	}

	// The claim and its reservation stay.
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatalf("get claim: %v", err)
	}
	if !claim.DeletionTimestamp.IsZero() || claim.Status.Allocation == nil || ourEntry(claim, ga) == nil {
		t.Errorf("claim after expiry: deletion=%v allocation=%v reservedFor=%v",
			claim.DeletionTimestamp, claim.Status.Allocation != nil, claim.Status.ReservedFor)
	}
}

func TestAssignmentDeletionWithoutConsumers(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "release-me", time.Hour)
	reserve(t, ga)

	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) {
		controllerutil.AddFinalizer(c, testHoldFinalizer)
	})
	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatalf("delete assignment: %v", err)
	}

	eventually(t, waitTimeout, "reservation removed, allocation cleared, claim deleted", func(ctx context.Context) (bool, string) {
		claim, err := getClaim(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return !claim.DeletionTimestamp.IsZero() && len(claim.Status.ReservedFor) == 0 && claim.Status.Allocation == nil,
			fmt.Sprintf("deletion=%v reservedFor=%v allocated=%v", claim.DeletionTimestamp, claim.Status.ReservedFor, claim.Status.Allocation != nil)
	})
	waitForAssignment(t, ga, "phase Releasing with the finalizer", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReleasing && controllerutil.ContainsFinalizer(g, Finalizer)
	})

	// Let the claim go, as Kubernetes does once no entry remains.
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) {
		controllerutil.RemoveFinalizer(c, testHoldFinalizer)
	})
	eventually(t, waitTimeout, "claim and assignment gone", func(ctx context.Context) (bool, string) {
		_, cerr := getClaim(ctx, ga)
		_, gerr := getAssignment(ctx, ga)
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, assignment: %v", cerr, gerr)
	})
}

// TestFinalizeForgetsWarnedKeys: the once-only warnings are keyed by the
// reservation's UID, so a released reservation's keys must not pile up.
func TestFinalizeForgetsWarnedKeys(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "forget-me", time.Hour)
	reserve(t, ga)
	mine := []string{"queue-timeout/" + string(ga.UID), "queue-stuck/" + string(ga.UID) + "/Pending", "lifetime-limit-counted/" + string(ga.UID)}
	other := "queue-timeout/some-other-uid"
	for _, k := range append(mine, other) {
		testReconciler.warned.Store(k, struct{}{})
	}
	t.Cleanup(func() { testReconciler.warned.Delete(other) })
	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatalf("delete assignment: %v", err)
	}
	eventually(t, waitTimeout, "assignment gone", func(ctx context.Context) (bool, string) {
		_, err := getAssignment(ctx, ga)
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	for _, k := range mine {
		if _, left := testReconciler.warned.Load(k); left {
			t.Errorf("warned key %q is still kept after the release", k)
		}
	}
	if _, kept := testReconciler.warned.Load(other); !kept {
		t.Errorf("the key of another reservation was dropped")
	}
}

func TestAssignmentDeletionWithConsumer(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "in-use", time.Hour)
	reserve(t, ga)

	entry := livePodEntry(t, ga, "user-pod")
	uid := entry.UID
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, entry)
	})
	waitForAssignment(t, ga, "consumers list the user pod", func(g *v1alpha1.GPUReservation) bool {
		return slices.Equal(g.Status.Consumers, []string{"user-pod"})
	})
	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatalf("delete assignment: %v", err)
	}

	got := waitForAssignment(t, ga, "phase Releasing, reason ClaimInUse", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReleasing &&
			hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse)
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReleased).Message; !strings.Contains(msg, "user-pod") {
		t.Errorf("ClaimInUse message %q does not list the pod", msg)
	}
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatalf("get claim: %v", err)
	}
	if !claim.DeletionTimestamp.IsZero() || claim.Status.Allocation == nil || ourEntry(claim, ga) == nil {
		t.Errorf("claim in use was touched: deletion=%v allocation=%v reservedFor=%v",
			claim.DeletionTimestamp, claim.Status.Allocation != nil, claim.Status.ReservedFor)
	}

	// The user pod goes: the release completes.
	removeEntry(t, ga, uid)
	eventually(t, waitTimeout, "claim and assignment gone", func(ctx context.Context) (bool, string) {
		_, cerr := getClaim(ctx, ga)
		_, gerr := getAssignment(ctx, ga)
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, assignment: %v", cerr, gerr)
	})
}

func TestAssignmentClaimNameTruncation(t *testing.T) {
	ns := newNamespace(t, true)
	name := "a-rather-long-assignment-name-" + strings.Repeat("x", 40)
	ga := createAssignment(t, ns, name, time.Hour)

	got := waitForAssignment(t, ga, "claim name set", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ClaimName != ""
	})
	if got.Status.ClaimName != ClaimName(name) || len(got.Status.ClaimName) > maxNameLength {
		t.Errorf("claimName = %q (%d chars), want %q", got.Status.ClaimName, len(got.Status.ClaimName), ClaimName(name))
	}
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatalf("get claim: %v", err)
	}
	if claim.Labels[LabelAssignment] != assignmentLabelValue(name) {
		t.Errorf("claim label = %q, want %q", claim.Labels[LabelAssignment], assignmentLabelValue(name))
	}
	pod := waitForPod(t, ga)
	if len(pod.Name) > maxNameLength {
		t.Errorf("pod name %q is %d characters", pod.Name, len(pod.Name))
	}
}

// TestAssignmentRejectsUnknownPool: a pool outside --pools is refused with
// reason UnknownPool and a message listing the pools, and nothing is created.
func TestAssignmentRejectsUnknownPool(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "other-pool", time.Hour, func(g *v1alpha1.GPUReservation) {
		g.Spec.Pool = "other.example.com"
	})
	got := waitForAssignment(t, ga, "phase Failed, reason UnknownPool", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonUnknownPool)
	})
	want := "pool other.example.com is not offered; pools: " + testPoolList
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).Message; msg != want {
		t.Errorf("rejection message = %q, want %q", msg, want)
	}
	if controllerutil.ContainsFinalizer(got, Finalizer) {
		t.Error("rejected assignment carries the finalizer")
	}
	assertNoClaim(t, ga)
	waitForEvent(t, ga, corev1.EventTypeWarning, eventRejected)
}

// TestAssignmentSecondPool: an assignment on pool b gets a claim of pool b's
// class with a selector on pool b's driver, and is reserved with the model and
// card of pool b's device.
func TestAssignmentSecondPool(t *testing.T) {
	requirePoolBFree(t)
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "pool-b", time.Hour, func(g *v1alpha1.GPUReservation) {
		g.Spec.Pool = testPoolB
		g.Spec.Memory = sliceOf("40Gi")
	})
	waitForAssignment(t, ga, "phase Pending", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && g.Status.ClaimName != ""
	})
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatalf("get claim: %v", err)
	}
	// Both cards of pool b are unused: the tie goes to card 0 by its ID.
	wantPackedClaim(t, claim, testPoolB, testDriverB, "40Gi", testCardB)

	pod := waitForPod(t, ga)
	allocateDevice(t, ga, pod, testDriverB, testSlicePool, "gpu-0-partition-1")
	waitForPodGone(t, ga)
	removeEntry(t, ga, pod.UID)
	got := waitForAssignment(t, ga, "phase Reserved with model and card", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Model != ""
	})
	if got.Status.Device != "gpu-0-partition-1" || got.Status.Model != testModelB || got.Status.Card != testCardB {
		t.Errorf("device, model, card = %q, %q, %q, want gpu-0-partition-1, %q, %q",
			got.Status.Device, got.Status.Model, got.Status.Card, testModelB, testCardB)
	}
	// Free pool b's device again: the capacity tests count on it.
	releaseAssignment(t, ga)
}

// TestAssignmentModelFromLateSlice: a device no ResourceSlice lists leaves
// the model and card empty; the slice appearing fills them in through the
// ResourceSlice watch. The card attribute is an integer here, which is
// formatted.
func TestAssignmentModelFromLateSlice(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "late-slice", time.Hour)
	pool := "node-late-" + randomSuffix(t)
	pod := waitForPod(t, ga)
	allocateDevice(t, ga, pod, testDriver, pool, "gpu-7-partition-0")
	waitForPodGone(t, ga)
	removeEntry(t, ga, pod.UID)
	got := waitForAssignment(t, ga, "phase Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
	if got.Status.Model != "" || got.Status.Card != "" {
		t.Errorf("model, card = %q, %q before any slice lists the device, want empty", got.Status.Model, got.Status.Card)
	}

	dev := testDevice("gpu-7-partition-0", testModelA, "", "20Gi")
	dev.Attributes[testCardAttribute] = resourcev1.DeviceAttribute{IntValue: ptr.To[int64](7)}
	slice := testSlice(testDriver, pool, dev)
	if err := k8sClient.Create(testCtx(t), slice); err != nil {
		t.Fatalf("create slice: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), slice) })
	got = waitForAssignment(t, ga, "model and card from the new slice", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Model != ""
	})
	if got.Status.Model != testModelA || got.Status.Card != "7" {
		t.Errorf("model, card = %q, %q, want %q, 7", got.Status.Model, got.Status.Card, testModelA)
	}
}

// countEvents returns how many times the controller recorded an event of the
// given type and reason for the assignment, counting aggregated repeats.
func countEvents(t *testing.T, ga *v1alpha1.GPUReservation, eventType, reason string) int {
	t.Helper()
	n, err := eventCount(testCtx(t), ga, eventType, reason)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	return n
}

func eventCount(ctx context.Context, ga *v1alpha1.GPUReservation, eventType, reason string) (int, error) {
	var list corev1.EventList
	if err := k8sClient.List(ctx, &list, client.InNamespace(ga.Namespace)); err != nil {
		return 0, err
	}
	n := 0
	for _, e := range list.Items {
		if e.InvolvedObject.UID == ga.UID && e.Type == eventType && e.Reason == reason {
			n += max(int(e.Count), 1)
		}
	}
	return n, nil
}

// waitForEvent waits until the controller has recorded such an event.
func waitForEvent(t *testing.T, ga *v1alpha1.GPUReservation, eventType, reason string) {
	t.Helper()
	eventually(t, waitTimeout, fmt.Sprintf("%s event %s", eventType, reason), func(ctx context.Context) (bool, string) {
		n, err := eventCount(ctx, ga, eventType, reason)
		return err == nil && n > 0, fmt.Sprintf("count=%d err=%v", n, err)
	})
}

// TestAssignmentRenewAndShorten checks that a change of spec.duration
// before expiry moves expiresAt to first hold + the new duration, later
// (Renewed) or earlier (Shortened), and leaves the reservation alone.
func TestAssignmentRenewAndShorten(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "renew", time.Hour)
	before := reserve(t, ga)
	anchor := heldDurationAnchor(t, before)

	for _, step := range []struct {
		d      time.Duration
		reason string
	}{{3 * time.Hour, v1alpha1.ReasonRenewed}, {30 * time.Minute, v1alpha1.ReasonShortened}} {
		if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
			g.Spec.Duration = &metav1.Duration{Duration: step.d}
		}); err != nil {
			t.Fatalf("set duration %s: %v", step.d, err)
		}
		want := anchor.Add(step.d)
		got := waitForAssignment(t, ga, fmt.Sprintf("expiresAt at first hold + %s", step.d), func(g *v1alpha1.GPUReservation) bool {
			return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(want)
		})
		waitForEvent(t, ga, corev1.EventTypeNormal, step.reason)
		if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != before.Status.Device {
			t.Errorf("after %s: %s, want Reserved on device %s", step.reason, describe(got), before.Status.Device)
		}
	}
	// An unchanged spec moves nothing: one event per change.
	if n := countEvents(t, ga, corev1.EventTypeNormal, v1alpha1.ReasonRenewed); n != 1 {
		t.Errorf("Renewed events = %d, want 1", n)
	}
}

// TestExtensionCappedAtMaximum (replaces TestAssignmentRenewBound): a
// duration edited above the level's maximum after admission (a path
// admission did not see) neither rejects the reservation nor extends it
// beyond first hold + the maximum; a further edit, with the expiry already at
// that bound, moves nothing and is told with a RenewalCapped event.
func TestExtensionCappedAtMaximum(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "edit-duration", time.Hour)
	before := reserve(t, ga)

	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 2 * testMaximum}
	}); err != nil {
		t.Fatalf("edit duration: %v", err)
	}
	want := heldDurationAnchor(t, before).Add(testMaximum)
	got := waitForAssignment(t, ga, "expiresAt at the bound", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation && g.Generation > before.Generation &&
			g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(want)
	})
	if got.Status.Phase != v1alpha1.PhaseReserved {
		t.Errorf("after the edit: %s, want Reserved", describe(got))
	}
	waitForEvent(t, ga, corev1.EventTypeNormal, v1alpha1.ReasonRenewed)

	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 3 * testMaximum}
	}); err != nil {
		t.Fatalf("edit duration again: %v", err)
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, v1alpha1.ReasonRenewalCapped)
	consistently(t, time.Second, "expiresAt stays at the bound", func(ctx context.Context) string {
		if g, err := getAssignment(ctx, ga); err != nil || g.Status.ExpiresAt == nil || !g.Status.ExpiresAt.Time.Equal(want) {
			return fmt.Sprintf("expiresAt moved: %v %v", g.Status.ExpiresAt, err)
		}
		return ""
	})

	// A raised maximum re-extends nothing by itself: the capped extension
	// was settled; only a new edit asks again.
	setParamKey(t, "timedMaximum."+testLevel, "1440h")
	eventually(t, waitTimeout, "the controller reads the raised maximum", func(context.Context) (bool, string) {
		got := testReconciler.teamPublisher.Settings().Reservation.Timed[testLevel]
		return got.Maximum == 1440*time.Hour, fmt.Sprint(got)
	})
	consistently(t, 2*time.Second, "expiresAt stays after the maximum was raised", func(ctx context.Context) string {
		if g, err := getAssignment(ctx, ga); err != nil || g.Status.ExpiresAt == nil || !g.Status.ExpiresAt.Time.Equal(want) {
			return fmt.Sprintf("expiresAt moved: %v %v", g.Status.ExpiresAt, err)
		}
		return ""
	})
}

// TestExpiredAssignmentRenewed checks that renewing an expired assignment
// clears the flag: the Expired condition turns False (Renewed), the phase is
// Reserved again and the claim is untouched.
func TestExpiredAssignmentRenewed(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "revive", 2*time.Second)
	pod := waitForPod(t, ga)
	allocate(t, ga, pod)
	expired := waitForAssignment(t, ga, "phase Expired", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired &&
			hasCondition(g, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed)
	})
	claimBefore, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatalf("get claim: %v", err)
	}

	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: time.Hour}
	}); err != nil {
		t.Fatalf("renew: %v", err)
	}
	want := heldDurationAnchor(t, expired).Add(time.Hour)
	got := waitForAssignment(t, ga, "renewed to Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved &&
			hasCondition(g, v1alpha1.ConditionExpired, metav1.ConditionFalse, v1alpha1.ReasonRenewed) &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved) &&
			g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(want)
	})
	waitForEvent(t, ga, corev1.EventTypeNormal, v1alpha1.ReasonRenewed)
	if got.Status.Device != expired.Status.Device {
		t.Errorf("device %q, want %q", got.Status.Device, expired.Status.Device)
	}
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatalf("get claim: %v", err)
	}
	if claim.UID != claimBefore.UID || !claim.DeletionTimestamp.IsZero() || claim.Status.Allocation == nil || ourEntry(claim, ga) == nil {
		t.Errorf("claim after renewal: uid %s (was %s) deletion=%v allocation=%v reservedFor=%v",
			claim.UID, claimBefore.UID, claim.DeletionTimestamp, claim.Status.Allocation != nil, claim.Status.ReservedFor)
	}

	// Shortened to an expiry already past: expired again at once.
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: time.Second}
	}); err != nil {
		t.Fatalf("shorten: %v", err)
	}
	waitForAssignment(t, ga, "expired again", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired &&
			hasCondition(g, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed)
	})
	waitForEvent(t, ga, corev1.EventTypeNormal, v1alpha1.ReasonShortened)
}

// admitLater creates an assignment in a namespace that has no team yet,
// so the test can prepare objects before the controller acts on it.
func admitLater(t *testing.T, name string) (*v1alpha1.GPUReservation, func()) {
	t.Helper()
	ns := newNamespace(t, false)
	ga := createAssignment(t, ns, name, time.Hour)
	waitForAssignment(t, ga, "rejected without a team", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed
	})
	cur, err := getAssignment(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	return cur, func() {
		ctx := testCtx(t)
		var obj corev1.Namespace
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
			t.Fatal(err)
		}
		obj.Labels = map[string]string{testTeamLabel: ns, testLevelLabel: testLevel}
		if err := k8sClient.Update(ctx, &obj); err != nil {
			t.Fatalf("give the namespace a team: %v", err)
		}
	}
}

func waitForConflict(t *testing.T, ga *v1alpha1.GPUReservation, contains string) {
	t.Helper()
	got := waitForAssignment(t, ga, "phase Failed, reason NameConflict", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNameConflict)
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).Message; !strings.Contains(msg, contains) {
		t.Errorf("conflict message %q does not contain %q", msg, contains)
	}
}

// TestAssignmentClaimSpecMismatch: a claim with our owner reference but a
// different selector is neither allocated nor reserved.
func TestAssignmentClaimSpecMismatch(t *testing.T) {
	ga, joinTeam := admitLater(t, "mismatch")
	claim := buildClaim(ga, testDeviceClass, testDriver, nil)
	claim.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression = "true"
	if err := controllerutil.SetControllerReference(ga, claim, k8sClient.Scheme()); err != nil {
		t.Fatal(err)
	}
	if err := claimWriter.Create(testCtx(t), claim); err != nil {
		t.Fatalf("create claim: %v", err)
	}
	// Already allocated for some pod: the controller must still not reserve it.
	allocate(t, ga, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "someone", UID: "12345678-0000-0000-0000-000000000001"}})

	joinTeam()
	waitForConflict(t, ga, "selectors differ")
	ctx := testCtx(t)
	got, err := getClaim(ctx, ga)
	if err != nil {
		t.Fatal(err)
	}
	if ourEntry(got, ga) != nil {
		t.Errorf("mismatching claim was reserved: %+v", got.Status.ReservedFor)
	}
	if err := k8sClient.Get(ctx, podKey(ga), &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Errorf("allocation pod for a mismatching claim: got %v, want not found", err)
	}
}

// TestAssignmentForeignClaim: a claim with the derived name, not labelled and
// not owned, is outside the cache; the controller must report the conflict
// instead of retrying the create.
func TestAssignmentForeignClaim(t *testing.T) {
	ga, joinTeam := admitLater(t, "foreign")
	claim := buildClaim(ga, testDeviceClass, testDriver, nil)
	claim.Labels = nil
	if err := claimWriter.Create(testCtx(t), claim); err != nil {
		t.Fatalf("create claim: %v", err)
	}
	joinTeam()
	waitForConflict(t, ga, "not controlled by this reservation")
}

// TestAssignmentForeignAllocationPod: a pod with the allocation pod's name
// that the assignment does not control is reported and never deleted.
func TestAssignmentForeignAllocationPod(t *testing.T) {
	ga, joinTeam := admitLater(t, "foreign-pod")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: AllocationPodName(ga.Name), Namespace: ga.Namespace},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: testImage}}},
	}
	if err := k8sClient.Create(testCtx(t), pod); err != nil {
		t.Fatalf("create pod: %v", err)
	}
	joinTeam()
	waitForConflict(t, ga, "not controlled by this reservation")
	if err := k8sClient.Get(testCtx(t), client.ObjectKeyFromObject(pod), &corev1.Pod{}); err != nil {
		t.Errorf("foreign pod: %v, want it untouched", err)
	}
}

// TestAssignmentDeletesUnlabelledAllocationPod: the allocation pod is deleted
// even after its label was removed, which takes it out of the cache.
func TestAssignmentDeletesUnlabelledAllocationPod(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "unlabelled-pod", time.Hour)
	pod := waitForPod(t, ga)
	delete(pod.Labels, LabelRole)
	if err := k8sClient.Update(testCtx(t), pod); err != nil {
		t.Fatalf("remove pod label: %v", err)
	}
	allocate(t, ga, pod)
	waitForPodGone(t, ga)
	waitForAssignment(t, ga, "phase Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
}

// TestAssignmentPodRejectedByQuota: a pod refused by the namespace's quota is
// reported as PodRejected, not retried as an error.
func TestAssignmentPodRejectedByQuota(t *testing.T) {
	ns := newNamespace(t, true)
	ctx := testCtx(t)
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "no-pods", Namespace: ns},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("0")}},
	}
	if err := k8sClient.Create(ctx, quota); err != nil {
		t.Fatalf("create quota: %v", err)
	}
	// There is no quota controller in envtest: fill in the status it would.
	quota.Status = corev1.ResourceQuotaStatus{
		Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("0")},
		Used: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("0")},
	}
	if err := k8sClient.Status().Update(ctx, quota); err != nil {
		t.Fatalf("set quota status: %v", err)
	}

	ga := createAssignment(t, ns, "over-quota", time.Hour)
	got := waitForAssignment(t, ga, "phase Pending, reason PodRejected", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonPodRejected)
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).Message; !strings.Contains(msg, "quota") {
		t.Errorf("PodRejected message %q does not carry the quota error", msg)
	}
	if err := k8sClient.Get(ctx, podKey(ga), &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Errorf("allocation pod despite the quota: got %v, want not found", err)
	}
}

// setDeviceQuota creates a quota of hard devices of the class and plays the
// quota controller, which envtest lacks, by filling in its status.
func setDeviceQuota(t *testing.T, ns, class string, hard, used int) *corev1.ResourceQuota {
	t.Helper()
	ctx := testCtx(t)
	name := corev1.ResourceName(class + ".deviceclass.resource.k8s.io/devices")
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "gpus-" + randomSuffix(t), Namespace: ns},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{name: *resource.NewQuantity(int64(hard), resource.DecimalSI)}},
	}
	if err := k8sClient.Create(ctx, quota); err != nil {
		t.Fatalf("create quota: %v", err)
	}
	quota.Status = corev1.ResourceQuotaStatus{
		Hard: corev1.ResourceList{name: *resource.NewQuantity(int64(hard), resource.DecimalSI)},
		Used: corev1.ResourceList{name: *resource.NewQuantity(int64(used), resource.DecimalSI)},
	}
	if err := k8sClient.Status().Update(ctx, quota); err != nil {
		t.Fatalf("set quota status: %v", err)
	}
	return quota
}

// TestAssignmentQuotaOfOtherClassDoesNotBlock: a used-up quota for another
// device class is none of this assignment's business.
func TestAssignmentQuotaOfOtherClassDoesNotBlock(t *testing.T) {
	ns := newNamespace(t, true)
	setDeviceQuota(t, ns, "other.example.com", 1, 1)
	ga := createAssignment(t, ns, "other-quota", time.Hour)
	reserve(t, ga)
}

func TestAssignmentUnschedulable(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "no-room", time.Hour)
	pod := waitForPod(t, ga)

	// Play the scheduler failing to place the pod.
	pod.Status.Phase = corev1.PodPending
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
		Message: "0/1 nodes are available: cannot allocate all claims", LastTransitionTime: metav1.Now(),
	}}
	if err := k8sClient.Status().Update(testCtx(t), pod); err != nil {
		t.Fatalf("update pod status: %v", err)
	}

	got := waitForAssignment(t, ga, "reason Unschedulable", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonUnschedulable)
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).Message; !strings.Contains(msg, "cannot allocate all claims") {
		t.Errorf("message %q does not carry the scheduler's message", msg)
	}
}

// TestReservePatchRejectsStaleClaim checks against the API server that the
// reservation patch fails when the claim changed after it was read.
func TestReservePatchRejectsStaleClaim(t *testing.T) {
	ctx := testCtx(t)
	ns := newNamespace(t, false)
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "patch", Namespace: ns, UID: "11111111-2222-3333-4444-555555555555"}}
	claim := buildClaim(ga, testDeviceClass, testDriver, nil)
	if err := claimWriter.Create(ctx, claim); err != nil {
		t.Fatalf("create claim: %v", err)
	}
	allocate(t, ga, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", UID: "66666666-7777-8888-9999-000000000000"}})

	stale, err := getClaim(ctx, ga)
	if err != nil {
		t.Fatal(err)
	}
	// Someone else changes the claim status after it was read.
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry("q", "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"))
	})

	data, err := reservePatch(stale, reservationEntry(ga))
	if err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Status().Patch(ctx, stale, client.RawPatch(types.JSONPatchType, data)); err == nil {
		t.Fatal("reservation patch on a stale claim succeeded, want an error")
	}

	fresh, err := getClaim(ctx, ga)
	if err != nil {
		t.Fatal(err)
	}
	data, err = reservePatch(fresh, reservationEntry(ga))
	if err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Status().Patch(ctx, fresh, client.RawPatch(types.JSONPatchType, data)); err != nil {
		t.Fatalf("reservation patch on a fresh claim: %v", err)
	}
	if ourEntry(fresh, ga) == nil || len(fresh.Status.ReservedFor) != 3 {
		t.Errorf("reservedFor = %+v, want the two pods and the assignment", fresh.Status.ReservedFor)
	}

	// Releasing while other entries remain keeps the allocation. Clearing it with
	// the last entry is covered by TestAssignmentDeletionWithoutConsumers.
	data, err = releasePatch(fresh, reservationIndex(fresh.Status.ReservedFor, ga.UID))
	if err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Status().Patch(ctx, fresh, client.RawPatch(types.JSONPatchType, data)); err != nil {
		t.Fatalf("release patch: %v", err)
	}
	if ourEntry(fresh, ga) != nil || fresh.Status.Allocation == nil {
		t.Errorf("after release with others left: reservedFor=%+v allocated=%v", fresh.Status.ReservedFor, fresh.Status.Allocation != nil)
	}
}

// paramsReader serves the policy parameters with the given data (nil: not
// found).
type paramsReader struct{ data map[string]string }

func (p paramsReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok || p.data == nil {
		return apierrors.NewNotFound(corev1.Resource("configmaps"), key.Name)
	}
	cm.Data = p.data
	return nil
}

func (paramsReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return fmt.Errorf("unexpected list")
}

// TestApplyDurationBounds: applyDuration stores what reservation.NextExpiry
// gives (decision 20) and tells it with an event: the level's maximum bounds
// the first expiry and an extension, a lower maximum never moves a stored
// expiry earlier, and an extension that moves nothing gives one
// RenewalCapped event, for the spec edit only (the namespace annotation of
// 0.1 is gone). An extension applies only for an edit of the spec not yet
// settled, so a stored expiry capped below spec.duration never grows by
// itself when the maximum rises; one held (not renewable, or the maximum
// unknown) is returned as pending, applied once it may be.
func TestApplyDurationBounds(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *metav1.Time { x := metav1.NewTime(created.Add(d)); return &x }
	for _, tt := range []struct {
		name          string
		prev          *metav1.Time
		spec, maximum time.Duration
		edited        bool  // the spec changed since the last status
		settled       int64 // the generation DurationAllowed records as settled; 0: no condition
		held          bool  // not renewable
		want          time.Duration
		pending       bool   // the extension is returned as pending
		event         string // "" for none
	}{
		{"first", nil, 4 * time.Hour, 8 * time.Hour, true, 0, false, 4 * time.Hour, false, ""},
		{"first above the maximum", nil, 10 * time.Hour, 8 * time.Hour, true, 0, false, 8 * time.Hour, false, ""},
		{"renewal", at(4 * time.Hour), 6 * time.Hour, 8 * time.Hour, true, 0, false, 6 * time.Hour, false, v1alpha1.ReasonRenewed},
		{"renewal capped", at(4 * time.Hour), 10 * time.Hour, 8 * time.Hour, true, 0, false, 8 * time.Hour, false, v1alpha1.ReasonRenewed},
		{"renewal at the cap already", at(8 * time.Hour), 10 * time.Hour, 8 * time.Hour, true, 0, false, 8 * time.Hour, false, v1alpha1.ReasonRenewalCapped},
		{"capped, no new edit", at(8 * time.Hour), 10 * time.Hour, 8 * time.Hour, false, 0, false, 8 * time.Hour, false, ""},
		{"a lower maximum keeps the expiry", at(4 * time.Hour), 4 * time.Hour, 2 * time.Hour, false, 0, false, 4 * time.Hour, false, ""},
		{"shortening", at(4 * time.Hour), 3 * time.Hour, 2 * time.Hour, true, 0, false, 3 * time.Hour, false, v1alpha1.ReasonShortened},
		{"a raised maximum re-extends nothing", at(8 * time.Hour), 10 * time.Hour, 12 * time.Hour, false, 0, false, 8 * time.Hour, false, ""},
		{"a raised maximum, settled at this generation", at(8 * time.Hour), 10 * time.Hour, 12 * time.Hour, true, 2, false, 8 * time.Hour, false, ""},
		{"held while not renewable", at(4 * time.Hour), 6 * time.Hour, 8 * time.Hour, true, 0, true, 4 * time.Hour, true, ""},
		{"held while the maximum is unknown", at(4 * time.Hour), 6 * time.Hour, 0, true, 0, true, 4 * time.Hour, true, ""},
		{"a held extension applies once renewable", at(4 * time.Hour), 6 * time.Hour, 8 * time.Hour, false, 1, false, 6 * time.Hour, false, v1alpha1.ReasonRenewed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := record.NewFakeRecorder(4)
			r := &GPUReservationReconciler{recorder: rec}
			ga := &v1alpha1.GPUReservation{
				ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", CreationTimestamp: metav1.NewTime(created), Generation: 2},
				Spec:       v1alpha1.GPUReservationSpec{Duration: &metav1.Duration{Duration: tt.spec}},
				Status:     v1alpha1.GPUReservationStatus{ExpiresAt: tt.prev, ObservedGeneration: 2},
			}
			if tt.edited {
				ga.Status.ObservedGeneration = 1
			}
			if tt.settled > 0 {
				ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionDurationAllowed, Status: metav1.ConditionTrue,
					Reason: v1alpha1.ReasonWithinMaximum, ObservedGeneration: tt.settled}}
			}
			pending := r.applyDuration(ga, tt.maximum, !tt.held, nil)
			switch {
			case tt.pending && (pending == nil || !pending.Equal(created.Add(tt.spec))):
				t.Errorf("pending %v, want %s", pending, created.Add(tt.spec))
			case !tt.pending && pending != nil:
				t.Errorf("pending renewal %s, want none", pending)
			}
			if got := ga.Status.ExpiresAt.Time.Sub(created); got != tt.want {
				t.Errorf("expiry after %s, want %s", got, tt.want)
			}
			var got string
			select {
			case e := <-rec.Events:
				got = e
			default:
			}
			switch {
			case tt.event == "" && got != "":
				t.Errorf("event %q, want none", got)
			case tt.event != "" && !strings.Contains(got, " "+tt.event+" "):
				t.Errorf("event %q, want reason %q", got, tt.event)
			}
		})
	}
}

// TestApplyDurationHoldsFirstExpiryWithoutMaximum (decision 79, review L1):
// a reservation with no expiry yet (its first status write lost) whose
// level maximum is not known (the parameter ConfigMap missing at a restart)
// gets no expiry: one written then would be creation + spec.duration,
// which the user may have raised while gpureservation-policy let updates
// through, and a later maximum never moves a stored expiry earlier. Once
// the maximum is known the first expiry is written, capped by it.
func TestApplyDurationHoldsFirstExpiryWithoutMaximum(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := &GPUReservationReconciler{recorder: record.NewFakeRecorder(4)}
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", CreationTimestamp: metav1.NewTime(created), Generation: 2},
		Spec:       v1alpha1.GPUReservationSpec{Duration: &metav1.Duration{Duration: 10000 * time.Hour}},
	}
	if pending := r.applyDuration(ga, 0, true, nil); pending != nil || ga.Status.ExpiresAt != nil {
		t.Fatalf("maximum unknown: pending %v, expiry %v; want no expiry yet", pending, ga.Status.ExpiresAt)
	}
	if pending := r.applyDuration(ga, 8*time.Hour, true, nil); pending != nil || ga.Status.ExpiresAt == nil || !ga.Status.ExpiresAt.Time.Equal(created.Add(8*time.Hour)) {
		t.Errorf("maximum known: pending %v, expiry %v; want %s", pending, ga.Status.ExpiresAt, created.Add(8*time.Hour))
	}
}

// TestApplyDurationAllowed: the condition DurationAllowed is True while the
// end date is within creation + the level's maximum, False (MaximumLowered,
// one Warning event) once the maximum was lowered below it, and Unknown
// while the maximum is not known, which names the renewal it holds. The
// condition's observedGeneration is the generation whose duration was
// settled: a held extension leaves it where it was. A namespace that could
// not be read leaves the condition as it was.
func TestApplyDurationAllowed(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := metav1.NewTime(created.Add(4 * time.Hour))
	rec := record.NewFakeRecorder(4)
	r := &GPUReservationReconciler{recorder: rec}
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", CreationTimestamp: metav1.NewTime(created), Generation: 1},
		Status:     v1alpha1.GPUReservationStatus{ExpiresAt: &end, ObservedGeneration: 1},
	}
	goldNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{testLevelLabel: "gold"}}}
	noLevelNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}}
	gold := func(maximum time.Duration) Settings {
		return Settings{Keys: teams.Keys{Level: testLevelLabel}, Levels: teams.Levels{"gold"},
			Reservation: reservation.Settings{Timed: map[string]reservation.Timed{"gold": {Maximum: maximum}}}}
	}
	check := func(what string, status metav1.ConditionStatus, reason, msg string, settled int64) {
		t.Helper()
		c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionDurationAllowed)
		if c == nil || c.Status != status || c.Reason != reason || c.Message != msg || c.ObservedGeneration != settled {
			t.Errorf("%s: DurationAllowed %+v, want %s/%s %q settled at %d", what, c, status, reason, msg, settled)
		}
	}
	r.applyDurationAllowed(ga, goldNS, gold(4*time.Hour), nil)
	check("at the maximum", metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum, "the end date is within the maximum of level gold (4h)", 1)

	r.applyDurationAllowed(ga, goldNS, gold(2*time.Hour), nil)
	check("maximum lowered", metav1.ConditionFalse, v1alpha1.ReasonMaximumLowered,
		"keeps its end date 2026-01-01T04:00:00Z; the maximum of level gold is now 2h, so it cannot be extended", 1)
	if e := <-rec.Events; !strings.HasPrefix(e, corev1.EventTypeWarning+" "+v1alpha1.ReasonMaximumLowered+" ") {
		t.Errorf("event %q, want a Warning MaximumLowered", e)
	}

	// An edit (generation 2) held while the maximum is unknown: not settled.
	ga.Generation = 2
	pending := created.Add(6 * time.Hour)
	r.applyDurationAllowed(ga, goldNS, gold(0), &pending)
	check("maximum unknown", metav1.ConditionUnknown, v1alpha1.ReasonSettingsUnreadable,
		"the maximum duration of level gold is not known: renewals are held (spec.duration asks for an expiry at 2026-01-01T06:00:00Z)", 1)
	// The namespace not read: the condition stays as it was.
	r.applyDurationAllowed(ga, nil, gold(4*time.Hour), nil)
	check("namespace not read", metav1.ConditionUnknown, v1alpha1.ReasonSettingsUnreadable,
		"the maximum duration of level gold is not known: renewals are held (spec.duration asks for an expiry at 2026-01-01T06:00:00Z)", 1)
	r.applyDurationAllowed(ga, noLevelNS, gold(4*time.Hour), nil)
	check("no level", metav1.ConditionUnknown, v1alpha1.ReasonSettingsUnreadable,
		"the namespace has no GPU service level with a known maximum duration: renewals are held", 2)
}

// namespaceGetter serves one namespace and lists nothing; any other call
// panics (nil client).
type namespaceGetter struct {
	client.Client
	ns corev1.Namespace
}

func (g namespaceGetter) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	*obj.(*corev1.Namespace) = *g.ns.DeepCopy()
	return nil
}

// List finds no other reservation in the namespace (the stock, F3).
func (g namespaceGetter) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return nil
}

// TestDurationAbsent: spec.duration is a pointer the CRD requires; a
// reservation without one (never stored by the API server) is refused as not
// positive by admit and leaves the expiry alone in applyDuration, never a
// nil dereference.
func TestDurationAbsent(t *testing.T) {
	ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{testTeamKey: "ns", testLevelLabel: testLevel}}}
	tp := NewTeamPublisher(nil, nil, types.NamespacedName{})
	tp.settings.Store(&Settings{
		Keys: teams.Keys{Team: testTeamKey, Level: testLevelLabel}, NewPoolsDefault: true, Levels: teams.Levels{testLevel},
		Reservation: reservation.Settings{Timed: map[string]reservation.Timed{testLevel: {Default: 72 * time.Hour, Maximum: testMaximum}}},
	})
	r := &GPUReservationReconciler{
		client:        namespaceGetter{ns: ns},
		teamPublisher: tp,
		recorder:      record.NewFakeRecorder(4),
		cfg:           Config{Pools: []string{testDeviceClass}},
	}
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", CreationTimestamp: metav1.NewTime(created)},
		Spec:       v1alpha1.GPUReservationSpec{Pool: testDeviceClass},
	}
	const want = "a reservation needs a positive spec.duration: level default proposes 72h, at most 720h"
	reason, msg, err := r.admit(context.Background(), ga)
	if err != nil || reason != v1alpha1.ReasonRejected || msg != want {
		t.Errorf("admit = %q, %q, %v; want Rejected, %s", reason, msg, err, want)
	}
	if pending := r.applyDuration(ga, testMaximum, true, nil); pending != nil || ga.Status.ExpiresAt != nil {
		t.Errorf("applyDuration without a duration: pending %v, expiry %v", pending, ga.Status.ExpiresAt)
	}
	at := metav1.NewTime(created.Add(time.Hour))
	ga.Status.ExpiresAt = &at
	if pending := r.applyDuration(ga, testMaximum, true, nil); pending != nil || !ga.Status.ExpiresAt.Equal(&at) {
		t.Errorf("applyDuration without a duration moved the expiry to %v", ga.Status.ExpiresAt)
	}
}

// TestPoolSwitchedOff: an administrator switches a pool off. An assignment
// already reserved keeps its device, with PoolEnabled=False, and is not
// renewed; a new one (admission would refuse it; the suite binds the policy
// to other namespaces) waits with PoolDisabled and no claim. Switching the
// pool on again clears the condition, applies the renewal and lets the
// waiting one go on. Nothing running is stopped.
func TestPoolSwitchedOff(t *testing.T) {
	ns := newNamespace(t, true)
	held := createAssignment(t, ns, "pool-off-held", time.Hour)
	reserved := reserve(t, held)
	enabledMsg := fmt.Sprintf("pool %s is enabled", testDeviceClass)
	got := waitForAssignment(t, held, "PoolEnabled=True", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionPoolEnabled, metav1.ConditionTrue, v1alpha1.ReasonPoolEnabled)
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionPoolEnabled).Message; msg != enabledMsg {
		t.Errorf("PoolEnabled message = %q, want %q", msg, enabledMsg)
	}

	setPoolEnabled(t, testDeviceClass, false)
	disabledMsg := fmt.Sprintf("pool %s is switched off by an administrator: this reservation keeps running until it expires at %s; "+
		"it cannot be renewed and new reservations wait", testDeviceClass, reserved.Status.ExpiresAt.UTC().Format(time.RFC3339))
	got = waitForAssignment(t, held, "PoolEnabled=False", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionPoolEnabled, metav1.ConditionFalse, v1alpha1.ReasonPoolDisabled)
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionPoolEnabled).Message; msg != disabledMsg {
		t.Errorf("PoolDisabled message = %q, want %q", msg, disabledMsg)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != reserved.Status.Device ||
		!hasCondition(got, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved) {
		t.Errorf("after the pool was switched off: %s, want Reserved as before", describe(got))
	}
	waitForEvent(t, held, corev1.EventTypeWarning, eventPoolDisabled)

	// The renewal is held while the pool is off.
	if err := updateAssignment(testCtx(t), held, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatalf("edit duration: %v", err)
	}
	got = waitForAssignment(t, held, "duration edit observed, renewal pending", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionPoolEnabled)
		return g.Status.ObservedGeneration == g.Generation && g.Generation > reserved.Generation &&
			c != nil && strings.Contains(c.Message, "renewal pending: pool disabled")
	})
	if !got.Status.ExpiresAt.Equal(reserved.Status.ExpiresAt) {
		t.Errorf("expiresAt = %s after a renewal on a pool switched off, want %s", got.Status.ExpiresAt, reserved.Status.ExpiresAt)
	}

	// A new assignment waits, without a claim.
	waiting := createAssignment(t, ns, "pool-off-waiting", time.Hour)
	got = waitForAssignment(t, waiting, "phase Pending, reason PoolDisabled", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonPoolDisabled)
	})
	wantWait := fmt.Sprintf("pool %s is switched off by an administrator: the request waits until it is switched on again", testDeviceClass)
	if msg := reservedCondition(got).Message; msg != wantWait {
		t.Errorf("PoolDisabled message = %q, want %q", msg, wantWait)
	}
	// It has nothing running to keep: PoolEnabled says it waits.
	if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionPoolEnabled); c == nil ||
		c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.ReasonPoolDisabled || c.Message != wantWait {
		t.Errorf("PoolEnabled of a waiting assignment = %+v, want False, PoolDisabled, %q", c, wantWait)
	}
	assertNoClaim(t, waiting)

	patchPoolSpec(t, testDeviceClass, map[string]any{"enabled": true})
	renewed := heldDurationAnchor(t, reserved).Add(2 * time.Hour)
	got = waitForAssignment(t, held, "PoolEnabled=True and the renewal applied", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionPoolEnabled, metav1.ConditionTrue, v1alpha1.ReasonPoolEnabled) &&
			g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(renewed)
	})
	if got.Status.Phase != v1alpha1.PhaseReserved {
		t.Errorf("after switching the pool on: %s, want Reserved", describe(got))
	}
	waitForEvent(t, held, corev1.EventTypeNormal, eventPoolEnabled)
	waitForPod(t, waiting)
}

// poolGetClient fails every Get with err.
type poolGetClient struct {
	client.Client
	err error
}

func (c poolGetClient) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return c.err
}

// TestPoolEnabledReadErrors: a GPUPool kind the API server does not serve
// counts as switched on, as a missing object does (the pool policy fails
// open without GPUPools too); any other read error is returned.
func TestPoolEnabledReadErrors(t *testing.T) {
	noKind := &meta.NoKindMatchError{GroupKind: v1alpha1.GroupVersion.WithKind("GPUPool").GroupKind()}
	for _, tt := range []struct {
		err     error
		on, bad bool
	}{
		{apierrors.NewNotFound(v1alpha1.GroupVersion.WithResource("gpupools").GroupResource(), "p"), true, false},
		{noKind, true, false},
		{errors.New("connection refused"), false, true},
	} {
		r := &GPUReservationReconciler{client: poolGetClient{err: tt.err}}
		on, _, _, err := r.poolEnabled(context.Background(), "p")
		if on != tt.on || (err != nil) != tt.bad {
			t.Errorf("read error %v: on=%v err=%v, want on=%v error=%v", tt.err, on, err, tt.on, tt.bad)
		}
	}
}

// poolSpecClient answers every Get of a GPUPool with spec.
type poolSpecClient struct {
	client.Client
	spec v1alpha1.GPUPoolSpec
}

func (c poolSpecClient) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	gp, ok := obj.(*v1alpha1.GPUPool)
	if !ok {
		return fmt.Errorf("unexpected %T", obj)
	}
	gp.Spec = c.spec
	return nil
}

// TestPoolEnabledReadsStrictOrder (decision 83): the same read gives the
// pool's strict order, honoured on a whole-card pool only.
func TestPoolEnabledReadsStrictOrder(t *testing.T) {
	for _, tt := range []struct {
		spec v1alpha1.GPUPoolSpec
		want bool
	}{
		{v1alpha1.GPUPoolSpec{Enabled: new(true), Default: new(false), Mode: v1alpha1.PoolModeWholeCard, StrictOrder: true}, true},
		{v1alpha1.GPUPoolSpec{Enabled: new(true), Default: new(false), Mode: v1alpha1.PoolModeWholeCard}, false},
		{v1alpha1.GPUPoolSpec{Enabled: new(true), Default: new(false), Mode: v1alpha1.PoolModeSliced, StrictOrder: true}, false},
	} {
		r := &GPUReservationReconciler{client: poolSpecClient{spec: tt.spec}}
		_, mode, strict, err := r.poolEnabled(context.Background(), "p")
		if err != nil || strict != tt.want {
			t.Errorf("mode %s, strictOrder %v: strict %v (mode %s, err %v), want %v",
				tt.spec.Mode, tt.spec.StrictOrder, strict, mode, err, tt.want)
		}
	}
}

// TestPoolStateUnreadable: while the GPUPool cannot be read, PoolEnabled is
// Unknown (PoolUnreadable) and says that a renewal is held.
func TestPoolStateUnreadable(t *testing.T) {
	r := &GPUReservationReconciler{recorder: record.NewFakeRecorder(4)}
	ga := &v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Pool: "p"}}
	setCondition(ga, v1alpha1.ConditionPoolEnabled, metav1.ConditionTrue, v1alpha1.ReasonPoolEnabled, "pool p is enabled")
	pending := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	r.applyPoolState(ga, false, poolGate{}, errors.New("connection refused"), &pending)
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionPoolEnabled)
	if c == nil || c.Status != metav1.ConditionUnknown || c.Reason != v1alpha1.ReasonPoolUnreadable ||
		!strings.Contains(c.Message, "connection refused") || !strings.Contains(c.Message, "renewal pending") ||
		!strings.Contains(c.Message, pending.Format(time.RFC3339)) {
		t.Errorf("PoolEnabled = %+v, want Unknown, PoolUnreadable, the error and the renewal held", c)
	}
}

// TestQuietConflict (C3-14): an update conflict is a quiet requeue
// (controller-runtime logs a returned error at ERROR), however it is wrapped:
// by %w, or by errors.Join with nil (reconcileActive joins its error with the
// team, pool and rule errors, nil on the common path) or with another
// conflict. A conflict joined with a real error, and any other error, stay
// errors.
func TestQuietConflict(t *testing.T) {
	conflict := apierrors.NewConflict(schema.GroupResource{Group: "opengpuaas.io", Resource: "gpureservations"}, "r", errors.New("the object has been modified"))
	other := errors.New("boom")
	joinedWithError := errors.Join(other, fmt.Errorf("patch status: %w", conflict))
	for _, tt := range []struct {
		name    string
		err     error
		wantErr error
		wantReq time.Duration
	}{
		{"no error", nil, nil, 0},
		{"wrapped conflict", fmt.Errorf("remove finalizer: %w", conflict), nil, conflictRequeue},
		{"conflict joined with nil", errors.Join(fmt.Errorf("patch: %w", conflict), nil, nil), nil, conflictRequeue},
		{"active path join", errors.Join(errors.Join(conflict, nil), nil), nil, conflictRequeue},
		{"conflicts joined", errors.Join(conflict, fmt.Errorf("delete: %w", conflict)), nil, conflictRequeue},
		{"conflict joined with an error", joinedWithError, joinedWithError, 0},
		{"other error", other, other, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			key := types.NamespacedName{Namespace: "ns", Name: tt.name}
			res, err := quietConflict(key, ctrl.Result{}, tt.err)
			//nolint:errorlint // identity on purpose: the error must come back unchanged, not merely contain wantErr
			if err != tt.wantErr || res.RequeueAfter != tt.wantReq {
				t.Errorf("quietConflict = %v, %v; want %v, %v", res, err, tt.wantReq, tt.wantErr)
			}
		})
	}
}

// TestQuietConflictCountsQuietOnes: the manager of the suite reconciles
// in the background and may count a conflict of its own, so the counter is
// compared with >=.
func TestQuietConflictCountsQuietOnes(t *testing.T) {
	conflict := apierrors.NewConflict(schema.GroupResource{Group: "opengpuaas.io", Resource: "gpureservations"}, "r", errors.New("modified"))
	key := types.NamespacedName{Namespace: "ns", Name: "counted"}
	before := plainCounter(t, reconcileConflicts)
	for i := 0; i < maxConflictRun; i++ {
		if _, err := quietConflict(key, ctrl.Result{}, conflict); err != nil {
			t.Fatal(err)
		}
	}
	quiet := plainCounter(t, reconcileConflicts)
	if quiet-before < maxConflictRun {
		t.Errorf("counted %v quiet conflicts, want at least %d", quiet-before, maxConflictRun)
	}
	if _, err := quietConflict(key, ctrl.Result{}, conflict); err == nil {
		t.Fatal("the conflict past the run is still quiet")
	}
}

// TestQuietConflictGivesUpWhenItRepeats: a conflict that never resolves is
// quiet for maxConflictRun passes, then an error again, so the workqueue's
// backoff and the ERROR line return; a pass that is not a conflict resets it.
func TestQuietConflictGivesUpWhenItRepeats(t *testing.T) {
	conflict := apierrors.NewConflict(schema.GroupResource{Group: "opengpuaas.io", Resource: "gpureservations"}, "r", errors.New("modified"))
	key := types.NamespacedName{Namespace: "ns", Name: "repeats"}
	for i := 1; i <= maxConflictRun; i++ {
		if _, err := quietConflict(key, ctrl.Result{}, conflict); err != nil {
			t.Fatalf("conflict %d: %v, want a quiet requeue", i, err)
		}
	}
	if _, err := quietConflict(key, ctrl.Result{}, conflict); err == nil {
		t.Fatalf("conflict %d in a row is still quiet", maxConflictRun+1)
	}
	if _, err := quietConflict(key, ctrl.Result{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := quietConflict(key, ctrl.Result{}, conflict); err != nil {
		t.Errorf("first conflict after a clean pass: %v, want a quiet requeue", err)
	}
}

// plainCounter reads a counter without labels.
func plainCounter(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// TestTellHeldRenewal (final campaign, S15): a renewal that the team and the
// pool allow but a gone slice or an unhealthy card holds back is told with one
// Warning event per edit of the spec, not silently left unapplied.
func TestTellHeldRenewal(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := metav1.NewTime(created.Add(4 * time.Hour))
	pending := created.Add(6 * time.Hour)
	gone := metav1.Condition{Type: v1alpha1.ConditionDevicePublished, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonCardGone}
	sick := metav1.Condition{Type: v1alpha1.ConditionCardHealthy, Status: metav1.ConditionFalse, Reason: "Unhealthy"}
	for _, tt := range []struct {
		name    string
		cond    *metav1.Condition
		pending *time.Time
		allowed bool
		want    string
	}{
		{"slice gone", &gone, &pending, true, "no longer published"},
		{"card unhealthy", &sick, &pending, true, "unhealthy"},
		{"nothing pending", &gone, nil, true, ""},
		{"held for another reason already", &gone, &pending, false, ""},
		{"healthy", nil, &pending, true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := record.NewFakeRecorder(4)
			r := &GPUReservationReconciler{recorder: rec, warned: &sync.Map{}}
			ga := &v1alpha1.GPUReservation{
				ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", UID: "u1", Generation: 2},
				Status:     v1alpha1.GPUReservationStatus{ExpiresAt: &end},
			}
			if tt.cond != nil {
				ga.Status.Conditions = []metav1.Condition{*tt.cond}
			}
			r.tellHeldRenewal(ga, tt.pending, tt.allowed, "")
			r.tellHeldRenewal(ga, tt.pending, tt.allowed, "") // the next reconcile: no second event
			close(rec.Events)
			var got []string
			for e := range rec.Events {
				got = append(got, e)
			}
			switch {
			case tt.want == "" && len(got) != 0:
				t.Errorf("events %q, want none", got)
			case tt.want != "" && (len(got) != 1 || !strings.HasPrefix(got[0], "Warning "+eventRenewalHeld+" ") || !strings.Contains(got[0], tt.want) ||
				!strings.Contains(got[0], end.UTC().Format(time.RFC3339))):
				t.Errorf("events %q, want one Warning %s naming %q and the expiry", got, eventRenewalHeld, tt.want)
			}
		})
	}
}

// TestTellHeldRenewalPool: what holds a renewal in a managed pool is told once
// each: the node may leave while the pool could not be checked.
func TestTellHeldRenewalPool(t *testing.T) {
	rec := record.NewFakeRecorder(8)
	r := &GPUReservationReconciler{recorder: rec, warned: &sync.Map{}}
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", UID: "u1", Generation: 2}}
	for _, hold := range []string{poolUncheckedHold, poolUncheckedHold, nodeLeftHold, poolUncheckedHold, nodeLeftHold} {
		r.tellHeldRenewal(ga, new(time.Now()), true, hold)
	}
	close(rec.Events)
	var got []string
	for e := range rec.Events {
		got = append(got, e)
	}
	if len(got) != 2 || !strings.Contains(got[0], poolUncheckedHold) || !strings.Contains(got[1], nodeLeftHold) {
		t.Errorf("events %q, want one for each of the two holds", got)
	}
	r.forgetWarned("u1")
	r.warned.Range(func(k, _ any) bool { t.Errorf("%v is kept after the reservation", k); return true })
}

// heldDurationAnchor returns the first hold recorded for a Timed reservation
// under the installed Reserved default. A missing anchor must fail the test,
// not silently fall back to creation.
func heldDurationAnchor(t *testing.T, g *v1alpha1.GPUReservation) time.Time {
	t.Helper()
	if g.Status.ReservedAt == nil {
		t.Fatalf("no first hold recorded: %s", describe(g))
	}
	return g.Status.ReservedAt.Time
}

// expiresAt is the stored expiry of g, in UTC.
func expiresAt(t *testing.T, g *v1alpha1.GPUReservation) time.Time {
	t.Helper()
	if g.Status.ExpiresAt == nil {
		t.Fatalf("no expiry: %s", describe(g))
	}
	return g.Status.ExpiresAt.Time.UTC()
}

// TestDurationCountsFromReserved (decision 85): with reservationDurationFrom
// Reserved a request expires at creation + duration while it waits (one that
// never gets a GPU still ends), and once placed at its first Reserved +
// duration, in status.reservedAt, with one DurationStarted event: the time
// it waited no longer shortens it. A lost and re-placed hold keeps the
// anchor and the stop date.
func TestDurationCountsFromReserved(t *testing.T) {
	if initialParams[reservation.ParamDurationFrom] != reservation.DurationFromReserved {
		t.Fatal("expected Reserved in the installed 0.3 parameters")
	}
	eventually(t, waitTimeout, "the installed duration origin", func(context.Context) (bool, string) {
		return testReconciler.teamPublisher.Settings().DurationFromReserved, "duration origin is not Reserved"
	})
	ga := createAssignment(t, newNamespace(t, true), "from-reserved", time.Hour)
	created := ga.CreationTimestamp.UTC()
	pending := waitForAssignment(t, ga, "an expiry while it waits", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil
	})
	if got := expiresAt(t, pending); !got.Equal(created.Add(time.Hour)) || pending.Status.ReservedAt != nil {
		t.Fatalf("waiting: expires %s, reservedAt %v; want %s from the creation and no reservedAt", got, pending.Status.ReservedAt, created.Add(time.Hour))
	}
	time.Sleep(2 * time.Second) // it waits for a GPU
	reserve(t, ga)
	placed := waitForAssignment(t, ga, "status.reservedAt set", func(g *v1alpha1.GPUReservation) bool { return g.Status.ReservedAt != nil })
	start := transition(t, placed, v1alpha1.ConditionReserved)
	waited := start.Sub(created)
	if got := expiresAt(t, placed); !placed.Status.ReservedAt.Time.UTC().Equal(start) || !got.Equal(start.Add(time.Hour)) ||
		got.Sub(created.Add(time.Hour)) != waited || waited < 2*time.Second {
		t.Errorf("placed: reservedAt %v, expires %s; want %s and %s (%s later than from the creation)",
			placed.Status.ReservedAt, got, start, start.Add(time.Hour), waited)
	}
	waitForEvent(t, ga, corev1.EventTypeNormal, eventDurationStarted)

	loseAndPlaceAgain(t, placed)
	again := waitForAssignment(t, ga, "reserved again", func(g *v1alpha1.GPUReservation) bool { return g.Status.Phase == v1alpha1.PhaseReserved })
	if !again.Status.ReservedAt.Equal(placed.Status.ReservedAt) || !expiresAt(t, again).Equal(start.Add(time.Hour)) {
		t.Errorf("after a loss: reservedAt %v, expires %s; want both kept (%v, %s)", again.Status.ReservedAt, expiresAt(t, again),
			placed.Status.ReservedAt, start.Add(time.Hour))
	}
	if n := countEvents(t, ga, corev1.EventTypeNormal, eventDurationStarted); n != 1 {
		t.Errorf("%d DurationStarted events, want 1", n)
	}
}

// TestDurationFromReservedKeepsExistingStopDate (decision 85): with the
// Creation override a request that waited still expires at creation +
// duration; one that held before the setting was switched on keeps its stop
// date and gets no reservedAt, even when it loses its hold and is placed
// again.
func TestDurationFromReservedKeepsExistingStopDate(t *testing.T) {
	setReadSetting(t, reservation.ParamDurationFrom, reservation.DurationFromCreation,
		func(s Settings) bool { return s.DurationFromReserved }, false, true)
	ga := createAssignment(t, newNamespace(t, true), "from-creation", time.Hour)
	created := ga.CreationTimestamp.UTC()
	time.Sleep(2 * time.Second)
	held := reserve(t, ga)
	if got := expiresAt(t, held); !got.Equal(created.Add(time.Hour)) || held.Status.ReservedAt != nil {
		t.Fatalf("setting off: expires %s, reservedAt %v; want %s from the creation", got, held.Status.ReservedAt, created.Add(time.Hour))
	}
	setReadSetting(t, reservation.ParamDurationFrom, reservation.DurationFromReserved,
		func(s Settings) bool { return s.DurationFromReserved }, true, true)
	loseAndPlaceAgain(t, held)
	again := waitForAssignment(t, ga, "reserved again", func(g *v1alpha1.GPUReservation) bool { return g.Status.Phase == v1alpha1.PhaseReserved })
	if !expiresAt(t, again).Equal(created.Add(time.Hour)) || again.Status.ReservedAt != nil {
		t.Errorf("held before the switch: expires %s, reservedAt %v; want %s kept and none", expiresAt(t, again), again.Status.ReservedAt,
			created.Add(time.Hour))
	}
}

// remakeClient deletes any object (or answers deleteErr) and finds none: the
// claim of TestClaimRecreatedSurvivesDroppedWrite and no allocation pod.
type remakeClient struct {
	client.Client
	deleteErr error
}

func (c remakeClient) Delete(context.Context, client.Object, ...client.DeleteOption) error {
	return c.deleteErr
}

func (remakeClient) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, key.Name)
}

// TestClaimRecreatedSurvivesDroppedWrite: the claim deleted to be made again
// is an action already taken, so its ClaimRecreated event is emitted even
// when the status write of the reconcile fails (a conflict on a status read
// from a stale cache): the retry makes the claim, not the event, again.
func TestClaimRecreatedSurvivesDroppedWrite(t *testing.T) {
	rec := record.NewFakeRecorder(4)
	buf := &eventBuffer{target: rec}
	r := &GPUReservationReconciler{client: remakeClient{}, apiReader: remakeClient{}, recorder: buf, events: buf}
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "g", Namespace: "ns"}}
	claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "gpur-g", Namespace: "ns", UID: "u", ResourceVersion: "1"}}
	if err := r.recreateClaim(t.Context(), ga, claim, "it does not rule out GPU-A-0"); err != nil {
		t.Fatal(err)
	}
	buf.dropped = true
	buf.flush(nil)
	if len(rec.Events) != 1 {
		t.Fatalf("%d events, want the ClaimRecreated event", len(rec.Events))
	}
	if e := <-rec.Events; !strings.Contains(e, eventClaimRecreated+" claim gpur-g is made again") {
		t.Errorf("event = %q", e)
	}
}

// TestClaimRecreatedNotRepeatedWhenAlreadyGone: a reconcile that starts from a
// cache still holding the deleted claim finds it gone (NotFound); it took no
// action, so it sends no second ClaimRecreated event (E18).
func TestClaimRecreatedNotRepeatedWhenAlreadyGone(t *testing.T) {
	rec := record.NewFakeRecorder(4)
	buf := &eventBuffer{target: rec}
	gone := remakeClient{deleteErr: apierrors.NewNotFound(schema.GroupResource{Resource: "resourceclaims"}, "gpur-g")}
	r := &GPUReservationReconciler{client: gone, apiReader: gone, recorder: buf, events: buf}
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "g", Namespace: "ns"}}
	claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "gpur-g", Namespace: "ns", UID: "u", ResourceVersion: "1"}}
	if err := r.recreateClaim(t.Context(), ga, claim, "it does not rule out GPU-A-0"); err != nil {
		t.Fatal(err)
	}
	buf.flush(nil)
	if len(rec.Events) != 0 {
		t.Fatalf("%d events, want none: %q", len(rec.Events), <-rec.Events)
	}
}
