package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// The envtest control plane has no scheduler, kubelet or kube-controller-manager.
// The tests play their part: they allocate the claim when the allocation pod
// appears, and drop the reservedFor entry of a pod that is gone.

const (
	waitTimeout = 15 * time.Second
	pollEvery   = 100 * time.Millisecond
	// testHoldFinalizer stands in for resource.kubernetes.io/delete-protection,
	// so a deleted claim stays visible until the test lets it go.
	testHoldFinalizer = "test.dra-gpu-portal.io/hold"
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

// newNamespace creates a namespace, opted in when optIn is true. envtest has
// no namespace controller, so namespaces are not deleted afterwards.
func newNamespace(t *testing.T, optIn bool) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ga-" + randomSuffix(t)}}
	if optIn {
		ns.Labels = map[string]string{testOptInLabel: "true"}
	}
	if err := k8sClient.Create(testCtx(t), ns); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	return ns.Name
}

func createAssignment(t *testing.T, ns, name string, d time.Duration, mutate ...func(*v1alpha1.GPUAssignment)) *v1alpha1.GPUAssignment {
	t.Helper()
	ga := &v1alpha1.GPUAssignment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: v1alpha1.GPUAssignmentSpec{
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

func getAssignment(ctx context.Context, ga *v1alpha1.GPUAssignment) (*v1alpha1.GPUAssignment, error) {
	var got v1alpha1.GPUAssignment
	err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &got)
	return &got, err
}

func describe(ga *v1alpha1.GPUAssignment) string {
	var conds []string
	for _, c := range ga.Status.Conditions {
		conds = append(conds, fmt.Sprintf("%s=%s/%s(%s)", c.Type, c.Status, c.Reason, c.Message))
	}
	return fmt.Sprintf("phase=%q claim=%q device=%q consumers=%v finalizers=%v conditions=%v",
		ga.Status.Phase, ga.Status.ClaimName, ga.Status.Device, ga.Status.Consumers, ga.Finalizers, conds)
}

// waitForAssignment waits until check accepts the assignment.
func waitForAssignment(t *testing.T, ga *v1alpha1.GPUAssignment, what string, check func(*v1alpha1.GPUAssignment) bool) *v1alpha1.GPUAssignment {
	t.Helper()
	var got *v1alpha1.GPUAssignment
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

func hasCondition(ga *v1alpha1.GPUAssignment, condType string, status metav1.ConditionStatus, reason string) bool {
	c := meta.FindStatusCondition(ga.Status.Conditions, condType)
	return c != nil && c.Status == status && c.Reason == reason
}

func claimKey(ga *v1alpha1.GPUAssignment) client.ObjectKey {
	return client.ObjectKey{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}
}

func podKey(ga *v1alpha1.GPUAssignment) client.ObjectKey {
	return client.ObjectKey{Namespace: ga.Namespace, Name: AllocationPodName(ga.Name)}
}

func getClaim(ctx context.Context, ga *v1alpha1.GPUAssignment) (*resourcev1.ResourceClaim, error) {
	var claim resourcev1.ResourceClaim
	err := k8sClient.Get(ctx, claimKey(ga), &claim)
	return &claim, err
}

func waitForPod(t *testing.T, ga *v1alpha1.GPUAssignment) *corev1.Pod {
	t.Helper()
	var pod corev1.Pod
	eventually(t, waitTimeout, "allocation pod created", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, podKey(ga), &pod)
		return err == nil, fmt.Sprint(err)
	})
	return &pod
}

func waitForPodGone(t *testing.T, ga *v1alpha1.GPUAssignment) {
	t.Helper()
	eventually(t, waitTimeout, "allocation pod deleted", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, podKey(ga), &corev1.Pod{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
}

// updateClaimStatus applies mutate to the latest claim and writes its status.
func updateClaimStatus(t *testing.T, ga *v1alpha1.GPUAssignment, mutate func(*resourcev1.ResourceClaim)) {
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

func updateClaim(t *testing.T, ga *v1alpha1.GPUAssignment, mutate func(*resourcev1.ResourceClaim)) {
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

func removeEntry(t *testing.T, ga *v1alpha1.GPUAssignment, uid types.UID) {
	t.Helper()
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = slices.DeleteFunc(c.Status.ReservedFor, func(r resourcev1.ResourceClaimConsumerReference) bool {
			return r.UID == uid
		})
	})
}

// allocate plays the scheduler: it allocates the claim for the allocation pod.
func allocate(t *testing.T, ga *v1alpha1.GPUAssignment, pod *corev1.Pod) {
	t.Helper()
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
			Results: []resourcev1.DeviceRequestAllocationResult{{
				Request: RequestName, Driver: testDriver, Pool: "node-a", Device: "gpu-0-partition-0",
			}},
		}}
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(pod.Name, pod.UID))
	})
}

// reserve takes an assignment from creation to Reserved, playing the
// scheduler and the resourceclaim controller.
func reserve(t *testing.T, ga *v1alpha1.GPUAssignment) *v1alpha1.GPUAssignment {
	t.Helper()
	pod := waitForPod(t, ga)
	allocate(t, ga, pod)
	waitForPodGone(t, ga)
	// The resourceclaim controller drops the entry of a pod that is gone.
	removeEntry(t, ga, pod.UID)
	return waitForAssignment(t, ga, "phase Reserved", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
}

func ourEntry(claim *resourcev1.ResourceClaim, ga *v1alpha1.GPUAssignment) *resourcev1.ResourceClaimConsumerReference {
	for i := range claim.Status.ReservedFor {
		if claim.Status.ReservedFor[i].UID == ga.UID {
			return &claim.Status.ReservedFor[i]
		}
	}
	return nil
}

func assertNoClaim(t *testing.T, ga *v1alpha1.GPUAssignment) {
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

	got := waitForAssignment(t, ga, "phase Failed, reason Rejected", func(g *v1alpha1.GPUAssignment) bool {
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
	waitForAssignment(t, ga, "phase Pending after opt-in", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhasePending && g.Status.ClaimName != ""
	})
	waitForPod(t, ga)
}

func TestAssignmentRejectedDurationAboveMax(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "too-long", testMaxDuration+time.Hour)

	got := waitForAssignment(t, ga, "phase Failed, reason Rejected", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonRejected)
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).Message; !strings.Contains(msg, "exceeds the maximum") {
		t.Errorf("rejection message %q does not mention the maximum", msg)
	}
	assertNoClaim(t, ga)

	// Fixing the spec recovers.
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUAssignment) {
		g.Spec.Duration = metav1.Duration{Duration: time.Hour}
	}); err != nil {
		t.Fatalf("shorten duration: %v", err)
	}
	waitForAssignment(t, ga, "phase Pending after the fix", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhasePending && g.Status.ObservedGeneration == g.Generation
	})
}

func TestAssignmentPendingToReserved(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "reserve-me", 72*time.Hour)

	pending := waitForAssignment(t, ga, "phase Pending", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
	})
	if pending.Status.ClaimName != "gpua-reserve-me" {
		t.Errorf("claimName = %q, want gpua-reserve-me", pending.Status.ClaimName)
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
	reqs := claim.Spec.Devices.Requests
	if len(reqs) != 1 || reqs[0].Name != RequestName || reqs[0].Exactly == nil {
		t.Fatalf("claim requests = %+v, want one exact request %q", reqs, RequestName)
	}
	ex := reqs[0].Exactly
	if ex.DeviceClassName != testDeviceClass || ex.AllocationMode != resourcev1.DeviceAllocationModeExactCount || ex.Count != 1 {
		t.Errorf("claim request = %+v", ex)
	}
	wantCEL := `device.capacity["gpu.example.com"].memory == quantity("20Gi")`
	if len(ex.Selectors) != 1 || ex.Selectors[0].CEL == nil || ex.Selectors[0].CEL.Expression != wantCEL {
		t.Errorf("claim selectors = %+v, want %s", ex.Selectors, wantCEL)
	}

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
	reserved := waitForAssignment(t, ga, "phase Reserved", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved)
	})
	if reserved.Status.Device != "gpu-0-partition-0" {
		t.Errorf("device = %q, want gpu-0-partition-0", reserved.Status.Device)
	}
	if len(reserved.Status.Consumers) != 0 {
		t.Errorf("consumers = %v, want none (the allocation pod is not a consumer)", reserved.Status.Consumers)
	}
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
	waitForAssignment(t, ga, "consumers list the user pod", func(g *v1alpha1.GPUAssignment) bool {
		return slices.Equal(g.Status.Consumers, []string{"user-pod"})
	})

	removeEntry(t, ga, uid)
	got := waitForAssignment(t, ga, "consumers empty again", func(g *v1alpha1.GPUAssignment) bool {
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
	got := waitForAssignment(t, ga, "phase Expired", func(g *v1alpha1.GPUAssignment) bool {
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
	waitForAssignment(t, ga, "phase Releasing with the finalizer", func(g *v1alpha1.GPUAssignment) bool {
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
	waitForAssignment(t, ga, "consumers list the user pod", func(g *v1alpha1.GPUAssignment) bool {
		return slices.Equal(g.Status.Consumers, []string{"user-pod"})
	})
	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatalf("delete assignment: %v", err)
	}

	got := waitForAssignment(t, ga, "phase Releasing, reason ClaimInUse", func(g *v1alpha1.GPUAssignment) bool {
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

	got := waitForAssignment(t, ga, "claim name set", func(g *v1alpha1.GPUAssignment) bool {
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

func TestAssignmentUsesDeviceClassDriver(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "other-class", time.Hour, func(g *v1alpha1.GPUAssignment) {
		g.Spec.DeviceClassName = otherDeviceClass
	})
	var claim *resourcev1.ResourceClaim
	eventually(t, waitTimeout, "claim created", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, ga)
		claim = c
		return err == nil, fmt.Sprint(err)
	})
	ex := claim.Spec.Devices.Requests[0].Exactly
	want := fmt.Sprintf(`device.capacity[%q].memory == quantity("20Gi")`, otherDriver)
	if ex.DeviceClassName != otherDeviceClass || ex.Selectors[0].CEL.Expression != want {
		t.Errorf("request = class %q selector %q, want class %q selector %q",
			ex.DeviceClassName, ex.Selectors[0].CEL.Expression, otherDeviceClass, want)
	}
}

func TestAssignmentMissingDeviceClass(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "no-class", time.Hour, func(g *v1alpha1.GPUAssignment) {
		g.Spec.DeviceClassName = "missing.example.com"
	})
	waitForAssignment(t, ga, "reason DeviceClassNotFound", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonDeviceClassNotFound)
	})
	if _, err := getClaim(testCtx(t), ga); !apierrors.IsNotFound(err) {
		t.Errorf("claim without a device class: got %v, want not found", err)
	}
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

	got := waitForAssignment(t, ga, "reason Unschedulable", func(g *v1alpha1.GPUAssignment) bool {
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
	ga := &v1alpha1.GPUAssignment{ObjectMeta: metav1.ObjectMeta{Name: "patch", Namespace: ns, UID: "11111111-2222-3333-4444-555555555555"}}
	claim := buildClaim(ga, testDeviceClass, testDriver)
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
