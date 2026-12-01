package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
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

// newNamespace creates a namespace, opted in when optIn is true, with a quota
// of 100 devices for each pool (access is the quota). envtest has no namespace
// controller, so namespaces are not deleted afterwards.
func newNamespace(t *testing.T, optIn bool) string {
	t.Helper()
	ns := newNamespaceWithoutPools(t, optIn)
	grantPool(t, ns, testDeviceClass, 100)
	grantPool(t, ns, testPoolB, 100)
	return ns
}

// newNamespaceWithoutPools creates a namespace that has no quota, so no access
// to any pool.
func newNamespaceWithoutPools(t *testing.T, optIn bool) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ga-" + randomSuffix(t)}}
	if optIn {
		ns.Labels = map[string]string{testOptInLabel: "true"}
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
			Memory:    resource.MustParse("20Gi"),
			Duration:  metav1.Duration{Duration: d},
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
		c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
			Results: []resourcev1.DeviceRequestAllocationResult{{
				Request: request, Driver: driver, Pool: pool, Device: device,
			}},
		}}
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(pod.Name, pod.UID))
	})
}

// wantPackedClaim checks that the claim has the packed shape: one request
// gpu with the alternatives preferred (the card attribute is card, and the
// size) then any (the size), of the class, and the card in the annotation.
func wantPackedClaim(t *testing.T, claim *resourcev1.ResourceClaim, class, driver, size, card string) {
	t.Helper()
	sizeCEL := `device.capacity["` + driver + `"].memory == quantity("` + size + `")`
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

func TestAssignmentRejectedOutsideOptIn(t *testing.T) {
	ns := newNamespace(t, false)
	ga := createAssignment(t, ns, "rejected", time.Hour)

	got := waitForAssignment(t, ga, "phase Failed, reason Rejected", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonRejected)
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).Message; !strings.Contains(msg, testOptInLabel) {
		t.Errorf("rejection message %q does not name the opt-in label", msg)
	}
	if controllerutil.ContainsFinalizer(got, Finalizer) {
		t.Error("rejected assignment carries the finalizer")
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Errorf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, got.Generation)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionNamespaceEnabled); c != nil {
		t.Errorf("rejected assignment has condition %s=%s, want none", c.Type, c.Status)
	}
	assertNoClaim(t, ga)

	// Opting the namespace in re-evaluates the assignment through the namespace watch.
	ctx := testCtx(t)
	var nsObj corev1.Namespace
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: ns}, &nsObj); err != nil {
		t.Fatal(err)
	}
	nsObj.Labels = map[string]string{testOptInLabel: "true"}
	if err := k8sClient.Update(ctx, &nsObj); err != nil {
		t.Fatalf("label namespace: %v", err)
	}
	waitForAssignment(t, ga, "phase Pending after opt-in", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && g.Status.ClaimName != ""
	})
	waitForPod(t, ga)
}

func TestAssignmentRejectedDurationAboveMax(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "too-long", testMaxDuration+time.Hour)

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
		g.Spec.Duration = metav1.Duration{Duration: time.Hour}
	}); err != nil {
		t.Fatalf("shorten duration: %v", err)
	}
	waitForAssignment(t, ga, "phase Pending after the fix", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && g.Status.ObservedGeneration == g.Generation
	})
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

	uid := types.UID("user-pod-" + randomSuffix(t))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry("user-pod", uid))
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
	if want := got.CreationTimestamp.Add(2 * time.Second); !got.Status.ExpiresAt.Time.Equal(want) {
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

func TestAssignmentDeletionWithConsumer(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "in-use", time.Hour)
	reserve(t, ga)

	uid := types.UID("user-pod-" + randomSuffix(t))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry("user-pod", uid))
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
	want := "pool other.example.com is not offered; pools: " + testDeviceClass + ", " + testPoolB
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
		g.Spec.Memory = resource.MustParse("40Gi")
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

// TestAdmittedAssignmentSurvivesOptOut checks that admission is not re-run
// once the assignment is admitted: removing the namespace label keeps it, and
// the NamespaceEnabled condition and events report the change both ways.
func TestAdmittedAssignmentSurvivesOptOut(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "opt-out", time.Hour)
	reserved := reserve(t, ga)

	enabledMsg := fmt.Sprintf("namespace %s is enabled for GPU assignments", ns)
	got := waitForAssignment(t, ga, "NamespaceEnabled=True", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionNamespaceEnabled, metav1.ConditionTrue, v1alpha1.ReasonNamespaceEnabled)
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionNamespaceEnabled).Message; msg != enabledMsg {
		t.Errorf("NamespaceEnabled message = %q, want %q", msg, enabledMsg)
	}
	// The recorder sends events in order: once Reserved is there, an event
	// for the first NamespaceEnabled condition would be too.
	waitForEvent(t, reserved, corev1.EventTypeNormal, eventReserved)
	if n := countEvents(t, reserved, corev1.EventTypeNormal, eventNsEnabled); n != 0 {
		t.Errorf("%d NamespaceEnabled events on the first reconcile, want none", n)
	}

	setOptIn(t, ns, false)
	disabledMsg := fmt.Sprintf("namespace %s is no longer enabled for GPU assignments: this assignment keeps running until it expires at %s; "+
		"it cannot be renewed and new assignments are refused", ns, reserved.Status.ExpiresAt.UTC().Format(time.RFC3339))
	got = waitForAssignment(t, ga, "NamespaceEnabled=False after opt-out", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionNamespaceEnabled, metav1.ConditionFalse, v1alpha1.ReasonNamespaceDisabled)
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionNamespaceEnabled).Message; msg != disabledMsg {
		t.Errorf("NamespaceDisabled message = %q, want %q", msg, disabledMsg)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved ||
		!hasCondition(got, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved) ||
		got.Status.Device != reserved.Status.Device || !got.Status.ExpiresAt.Equal(reserved.Status.ExpiresAt) {
		t.Errorf("after opt-out: %s, want Reserved as before", describe(got))
	}
	if !controllerutil.ContainsFinalizer(got, Finalizer) {
		t.Error("after opt-out the assignment lost its finalizer")
	}
	waitForEvent(t, reserved, corev1.EventTypeWarning, eventNsDisabled)

	// An opted-out namespace's assignment cannot be renewed: a longer
	// duration (admission would refuse it; the suite binds the policy to
	// other namespaces) leaves the expiry where it was.
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatalf("edit duration: %v", err)
	}
	got = waitForAssignment(t, ga, "duration edit observed, renewal pending", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionNamespaceEnabled)
		return g.Generation > reserved.Generation && g.Status.ObservedGeneration == g.Generation &&
			c != nil && strings.Contains(c.Message, "renewal pending: namespace disabled")
	})
	if !got.Status.ExpiresAt.Equal(reserved.Status.ExpiresAt) {
		t.Errorf("expiresAt = %s after a renewal in an opted-out namespace, want %s", got.Status.ExpiresAt, reserved.Status.ExpiresAt)
	}
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventNsDisabled); n != 1 {
		t.Errorf("%d NamespaceDisabled events after the pending renewal, want 1", n)
	}

	// A consumer appearing proves reconciles keep running after the label went.
	ctx := testCtx(t)
	uid := types.UID("user-pod-" + randomSuffix(t))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry("user-pod", uid))
	})
	got = waitForAssignment(t, ga, "consumer listed after opt-out", func(g *v1alpha1.GPUReservation) bool {
		return slices.Equal(g.Status.Consumers, []string{"user-pod"})
	})
	if got.Status.Phase != v1alpha1.PhaseReserved ||
		!hasCondition(got, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved) ||
		!hasCondition(got, v1alpha1.ConditionNamespaceEnabled, metav1.ConditionFalse, v1alpha1.ReasonNamespaceDisabled) {
		t.Errorf("after opt-out: %s, want Reserved with NamespaceEnabled=False", describe(got))
	}
	claim, err := getClaim(ctx, ga)
	if err != nil || ourEntry(claim, ga) == nil || claim.Status.Allocation == nil {
		t.Errorf("after opt-out the reservation or allocation is gone: err=%v", err)
	}

	setOptIn(t, ns, true)
	got = waitForAssignment(t, ga, "NamespaceEnabled=True after re-enabling", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionNamespaceEnabled, metav1.ConditionTrue, v1alpha1.ReasonNamespaceEnabled)
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionNamespaceEnabled).Message; msg != enabledMsg {
		t.Errorf("NamespaceEnabled message = %q, want %q", msg, enabledMsg)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved {
		t.Errorf("after re-enabling: %s, want Reserved", describe(got))
	}
	// Once enabled again, the renewal applies.
	renewed := reserved.CreationTimestamp.Add(2 * time.Hour)
	waitForAssignment(t, ga, "renewal applied after re-enabling", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(renewed)
	})
	waitForEvent(t, reserved, corev1.EventTypeNormal, eventNsEnabled)
	if n := countEvents(t, reserved, corev1.EventTypeWarning, eventNsDisabled); n != 1 {
		t.Errorf("%d NamespaceDisabled events, want exactly one", n)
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
// before expiry moves expiresAt to creation + the new duration, later
// (Renewed) or earlier (Shortened), and leaves the reservation alone.
func TestAssignmentRenewAndShorten(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "renew", time.Hour)
	before := reserve(t, ga)
	created := before.CreationTimestamp.Time

	for _, step := range []struct {
		d      time.Duration
		reason string
	}{{3 * time.Hour, v1alpha1.ReasonRenewed}, {30 * time.Minute, v1alpha1.ReasonShortened}} {
		if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
			g.Spec.Duration = metav1.Duration{Duration: step.d}
		}); err != nil {
			t.Fatalf("set duration %s: %v", step.d, err)
		}
		want := created.Add(step.d)
		got := waitForAssignment(t, ga, fmt.Sprintf("expiresAt at creation + %s", step.d), func(g *v1alpha1.GPUReservation) bool {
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

// TestAssignmentRenewBound checks that a duration edited above the maximum
// after admission neither rejects the assignment nor extends it beyond
// creation + --max-duration.
func TestAssignmentRenewBound(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "edit-duration", time.Hour)
	before := reserve(t, ga)

	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = metav1.Duration{Duration: testMaxDuration * 2}
	}); err != nil {
		t.Fatalf("edit duration: %v", err)
	}
	want := before.CreationTimestamp.Add(testMaxDuration)
	got := waitForAssignment(t, ga, "expiresAt at the bound", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation && g.Generation > before.Generation &&
			g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(want)
	})
	if got.Status.Phase != v1alpha1.PhaseReserved {
		t.Errorf("after the edit: %s, want Reserved", describe(got))
	}
}

// TestAssignmentRenewNamespaceBound checks that the namespace's own maximum
// (annotation MaxDurationAnnotation), lower than --max-duration, caps a
// renewal as admission would.
func TestAssignmentRenewNamespaceBound(t *testing.T) {
	ns := newNamespace(t, true)
	ctx := testCtx(t)
	var obj corev1.Namespace
	if err := adminClient.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
		t.Fatal(err)
	}
	obj.Annotations = map[string]string{MaxDurationAnnotation: "3h"}
	if err := adminClient.Update(ctx, &obj); err != nil {
		t.Fatalf("annotate namespace: %v", err)
	}
	ga := createAssignment(t, ns, "ns-bound", time.Hour)
	before := reserve(t, ga)

	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = metav1.Duration{Duration: 10 * time.Hour}
	}); err != nil {
		t.Fatalf("edit duration: %v", err)
	}
	want := before.CreationTimestamp.Add(3 * time.Hour)
	waitForAssignment(t, ga, "expiresAt at the namespace bound", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(want)
	})
	waitForEvent(t, ga, corev1.EventTypeNormal, v1alpha1.ReasonRenewed)
	// Stable: the bound read on every change gives the same expiry.
	consistently(t, time.Second, "expiresAt stable", func(ctx context.Context) string {
		if got, err := getAssignment(ctx, ga); err != nil || got.Status.ExpiresAt == nil || !got.Status.ExpiresAt.Time.Equal(want) {
			return fmt.Sprintf("expiresAt moved: %v %v", got.Status.ExpiresAt, err)
		}
		if n, err := eventCount(ctx, ga, corev1.EventTypeNormal, v1alpha1.ReasonRenewed); err != nil || n != 1 {
			return fmt.Sprintf("Renewed events = %d (err %v), want 1", n, err)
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
		g.Spec.Duration = metav1.Duration{Duration: time.Hour}
	}); err != nil {
		t.Fatalf("renew: %v", err)
	}
	want := expired.CreationTimestamp.Add(time.Hour)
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
		g.Spec.Duration = metav1.Duration{Duration: time.Second}
	}); err != nil {
		t.Fatalf("shorten: %v", err)
	}
	waitForAssignment(t, ga, "expired again", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired &&
			hasCondition(g, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed)
	})
	waitForEvent(t, ga, corev1.EventTypeNormal, v1alpha1.ReasonShortened)
}

// admitLater creates an assignment in a namespace that is not opted in yet,
// so the test can prepare objects before the controller acts on it.
func admitLater(t *testing.T, name string) (*v1alpha1.GPUReservation, func()) {
	t.Helper()
	ns := newNamespace(t, false)
	ga := createAssignment(t, ns, name, time.Hour)
	waitForAssignment(t, ga, "rejected while not opted in", func(g *v1alpha1.GPUReservation) bool {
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
		obj.Labels = map[string]string{testOptInLabel: "true"}
		if err := k8sClient.Update(ctx, &obj); err != nil {
			t.Fatalf("opt namespace in: %v", err)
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
	ga, optIn := admitLater(t, "mismatch")
	claim := buildClaim(ga, testDeviceClass, testDriver, nil)
	claim.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression = "true"
	if err := controllerutil.SetControllerReference(ga, claim, k8sClient.Scheme()); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Create(testCtx(t), claim); err != nil {
		t.Fatalf("create claim: %v", err)
	}
	// Already allocated for some pod: the controller must still not reserve it.
	allocate(t, ga, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "someone", UID: "12345678-0000-0000-0000-000000000001"}})

	optIn()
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
	ga, optIn := admitLater(t, "foreign")
	claim := buildClaim(ga, testDeviceClass, testDriver, nil)
	claim.Labels = nil
	if err := k8sClient.Create(testCtx(t), claim); err != nil {
		t.Fatalf("create claim: %v", err)
	}
	optIn()
	waitForConflict(t, ga, "not controlled by this assignment")
}

// TestAssignmentForeignAllocationPod: a pod with the allocation pod's name
// that the assignment does not control is reported and never deleted.
func TestAssignmentForeignAllocationPod(t *testing.T) {
	ga, optIn := admitLater(t, "foreign-pod")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: AllocationPodName(ga.Name), Namespace: ga.Namespace},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: testImage}}},
	}
	if err := k8sClient.Create(testCtx(t), pod); err != nil {
		t.Fatalf("create pod: %v", err)
	}
	optIn()
	waitForConflict(t, ga, "not controlled by this assignment")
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

// TestAssignmentQuotaExceeded: a used-up device quota holds the assignment
// back without a claim, and freeing a device lets it proceed.
func TestAssignmentQuotaExceeded(t *testing.T) {
	ns := newNamespace(t, true)
	quota := setDeviceQuota(t, ns, testDeviceClass, 1, 1)

	ga := createAssignment(t, ns, "waits-for-quota", time.Hour)
	got := waitForAssignment(t, ga, "phase Pending, reason QuotaExceeded", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonQuotaExceeded)
	})
	want := "the GPU quota of namespace " + ns + " is used up (1 of 1 devices of class " + testDeviceClass +
		"); the assignment waits until a device is released"
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).Message; msg != want {
		t.Errorf("message = %q, want %q", msg, want)
	}
	assertNoClaim(t, ga)
	waitForEvent(t, ga, corev1.EventTypeWarning, eventQuotaExceeded)
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventQuotaExceeded); n != 1 {
		t.Errorf("QuotaExceeded events = %d, want 1", n)
	}

	// A device is released: the quota change requeues the assignment.
	name := corev1.ResourceName(testDeviceClass + ".deviceclass.resource.k8s.io/devices")
	quota.Status.Used = corev1.ResourceList{name: resource.MustParse("0")}
	if err := k8sClient.Status().Update(testCtx(t), quota); err != nil {
		t.Fatalf("free quota: %v", err)
	}
	reserve(t, ga)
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
	if err := k8sClient.Create(ctx, claim); err != nil {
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

// TestApplyDurationBounds checks the bound of the expiry as admission reads
// it: the namespace annotation, else the parameters' maxDuration, then
// --max-duration; an invalid value bounds nothing beyond --max-duration.
func TestApplyDurationBounds(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const clusterMax = 168 * time.Hour
	for name, tt := range map[string]struct {
		reader     client.Reader
		annotation string
		spec       time.Duration
		want       time.Duration
	}{
		"params maxDuration":                 {paramsReader{map[string]string{"maxDuration": "2h"}}, "", 10 * time.Hour, 2 * time.Hour},
		"annotation replaces params":         {paramsReader{map[string]string{"maxDuration": "2h"}}, "3h", 10 * time.Hour, 3 * time.Hour},
		"invalid annotation":                 {paramsReader{map[string]string{"maxDuration": "2h"}}, "soon", 10 * time.Hour, 10 * time.Hour},
		"invalid params":                     {paramsReader{map[string]string{"maxDuration": "-1h"}}, "", 10 * time.Hour, 10 * time.Hour},
		"annotation above the cluster max":   {paramsReader{nil}, "500h", 300 * time.Hour, clusterMax},
		"no params":                          {paramsReader{nil}, "", 300 * time.Hour, clusterMax},
		"params unreadable (initial expiry)": {failingReader{}, "", 300 * time.Hour, clusterMax},
	} {
		t.Run(name, func(t *testing.T) {
			r := &GPUReservationReconciler{apiReader: tt.reader, recorder: record.NewFakeRecorder(4), cfg: Config{
				MaxDuration: clusterMax, OptInLabel: testOptInLabel,
				PolicyParams: types.NamespacedName{Namespace: "opengpuaas", Name: "params"},
			}}
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{testOptInLabel: "true"}}}
			if tt.annotation != "" {
				ns.Annotations = map[string]string{MaxDurationAnnotation: tt.annotation}
			}
			ga := &v1alpha1.GPUReservation{
				ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", CreationTimestamp: metav1.NewTime(created)},
				Spec:       v1alpha1.GPUReservationSpec{Duration: metav1.Duration{Duration: tt.spec}},
			}
			if pending := r.applyDuration(context.Background(), ga, ns, true); pending != nil {
				t.Fatalf("pending renewal %s", pending)
			}
			if got := ga.Status.ExpiresAt.Time.Sub(created); got != tt.want {
				t.Errorf("expiry after %s, want %s", got, tt.want)
			}
		})
	}

	// Unreadable parameters leave a stored expiry alone.
	r := &GPUReservationReconciler{apiReader: failingReader{}, recorder: record.NewFakeRecorder(4), cfg: Config{
		MaxDuration: clusterMax, OptInLabel: testOptInLabel, PolicyParams: types.NamespacedName{Namespace: "x", Name: "params"},
	}}
	at := metav1.NewTime(created.Add(time.Hour))
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", CreationTimestamp: metav1.NewTime(created)},
		Spec:       v1alpha1.GPUReservationSpec{Duration: metav1.Duration{Duration: 5 * time.Hour}},
		Status:     v1alpha1.GPUReservationStatus{ExpiresAt: &at},
	}
	r.applyDuration(context.Background(), ga, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{testOptInLabel: "true"}}}, true)
	if !ga.Status.ExpiresAt.Time.Equal(at.Time) {
		t.Errorf("expiry moved to %s with unreadable parameters", ga.Status.ExpiresAt)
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
	disabledMsg := fmt.Sprintf("pool %s is switched off by an administrator: this assignment keeps running until it expires at %s; "+
		"it cannot be renewed and new assignments wait", testDeviceClass, reserved.Status.ExpiresAt.UTC().Format(time.RFC3339))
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
		g.Spec.Duration = metav1.Duration{Duration: 2 * time.Hour}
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
	renewed := reserved.CreationTimestamp.Add(2 * time.Hour)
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
		on, err := r.poolEnabled(context.Background(), "p")
		if on != tt.on || (err != nil) != tt.bad {
			t.Errorf("read error %v: on=%v err=%v, want on=%v error=%v", tt.err, on, err, tt.on, tt.bad)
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
	r.applyPoolState(ga, false, errors.New("connection refused"), &pending)
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionPoolEnabled)
	if c == nil || c.Status != metav1.ConditionUnknown || c.Reason != v1alpha1.ReasonPoolUnreadable ||
		!strings.Contains(c.Message, "connection refused") || !strings.Contains(c.Message, "renewal pending") ||
		!strings.Contains(c.Message, pending.Format(time.RFC3339)) {
		t.Errorf("PoolEnabled = %+v, want Unknown, PoolUnreadable, the error and the renewal held", c)
	}
}
