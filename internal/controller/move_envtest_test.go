package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// Moving unused reservations on pool b (two cards GPU-B-0 and GPU-B-1, each
// with two 40Gi partitions and an 80Gi full device; see
// createDeviceClasses). The suite's controller runs with the setting off;
// the tests switch it on through the policy parameter keys, as an
// administrator does without a rollout, with a one second interval.

// setMoveParams sets the move keys of the parameter ConfigMap (an empty
// value removes the key) and asks the controller to evaluate at once.
func setMoveParams(t *testing.T, on, interval string) {
	t.Helper()
	val := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	body, err := json.Marshal(map[string]any{"data": map[string]any{MoveUnusedReservationsKey: val(on), MoveIntervalKey: val(interval)}})
	if err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: policyParamsKey.Namespace, Name: policyParamsKey.Name}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := adminClient.Patch(ctx, cm, client.RawPatch(types.MergePatchType, body)); err != nil {
		t.Fatalf("set the move keys to %q, %q: %v", on, interval, err)
	}
	pokeMoves()
}

// pokeMoves makes the sizes publisher refresh now, which evaluates moves.
func pokeMoves() {
	m := testReconciler.moves
	m.mu.Lock()
	n := m.notify
	m.mu.Unlock()
	if n != nil {
		n()
	}
}

// moveCount returns gpuportal_reservation_moves_total of the pool and result.
func moveCount(t *testing.T, pool, result string) float64 {
	t.Helper()
	f := gather(t)[metricReservationMoves]
	if f == nil {
		return 0
	}
	for _, m := range f.GetMetric() {
		if labelValue(m, "pool") == pool && labelValue(m, "result") == result {
			return m.GetCounter().GetValue()
		}
	}
	return 0
}

// movingCondition returns the assignment's Moving condition.
func movingCondition(g *v1alpha1.GPUAssignment) *metav1.Condition {
	return meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionMoving)
}

// addPodEntry adds a pod's entry to the claim, as the scheduler does when a
// pod that references the claim is scheduled.
func addPodEntry(t *testing.T, ga *v1alpha1.GPUAssignment, name string) types.UID {
	t.Helper()
	uid := types.UID("pod-" + name + "-" + randomSuffix(t))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(name, uid))
	})
	return uid
}

// moveLayout reserves A alone on GPU-B-0 and B on GPU-B-1 with a consumer
// pod: A could free GPU-B-0 by joining B, B has a consumer. It returns both
// once reserved, with B's consumer entry in place; the cleanups drop the
// entry and release both.
func moveLayout(t *testing.T, prefix string) (a, b *v1alpha1.GPUAssignment, bPod types.UID) {
	t.Helper()
	a, b, bPod, _ = moveLayoutHolding(t, prefix, false)
	return a, b, bPod
}

// moveLayoutHolding is moveLayout; with hold, A's allocation pod is kept
// after A is reserved, Failed and terminating (a test finalizer holds it),
// as a cache or a slow kubelet may still show it. It is returned, and the
// cleanup lets it go.
func moveLayoutHolding(t *testing.T, prefix string, hold bool) (a, b *v1alpha1.GPUAssignment, bPod types.UID, held *corev1.Pod) {
	t.Helper()
	requirePoolBFree(t)
	ns := newNamespace(t, true)
	a = createAssignment(t, ns, prefix+"-a", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, a) })
	waitPackedClaim(t, a, testCardB)
	if !hold {
		reserveThrough(t, a, "gpu-0-partition-0", SubRequestPreferred)
	} else {
		held = waitForPod(t, a)
		ctx := testCtx(t)
		updatePod := func(what string, status bool, mutate func(*corev1.Pod)) {
			t.Helper()
			err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				var p corev1.Pod
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(held), &p); err != nil {
					return err
				}
				mutate(&p)
				if status {
					return k8sClient.Status().Update(ctx, &p)
				}
				return k8sClient.Update(ctx, &p)
			})
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
		updatePod("hold the allocation pod", false, func(p *corev1.Pod) { p.Finalizers = append(p.Finalizers, testHoldFinalizer) })
		t.Cleanup(func() { releasePod(t, held) })
		allocateThrough(t, a, held, testDriverB, testSlicePool, "gpu-0-partition-0", SubRequestPreferred)
		eventually(t, waitTimeout, "the held allocation pod terminating", func(ctx context.Context) (bool, string) {
			var p corev1.Pod
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(held), &p)
			return err == nil && !p.DeletionTimestamp.IsZero(), fmt.Sprint(err)
		})
		// As the kubelet reports a killed pod.
		updatePod("fail the held allocation pod", true, func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed })
		removeEntry(t, a, held.UID)
		waitForAssignment(t, a, "A Reserved", func(g *v1alpha1.GPUAssignment) bool {
			return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Card == testCardB
		})
	}

	b = createAssignment(t, ns, prefix+"-b", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, b) })
	// The claim prefers GPU-B-0, next to A; the scheduler, as it may, puts
	// it on GPU-B-1 through "any".
	waitPackedClaim(t, b, testCardB)
	reserveThrough(t, b, "gpu-1-partition-0", SubRequestAny)
	bPod = addPodEntry(t, b, "app-b")
	// Removed before the release, which waits for consumers.
	t.Cleanup(func() { removeEntry(t, b, bPod) })
	waitForAssignment(t, b, "B with its consumer", func(g *v1alpha1.GPUAssignment) bool {
		return len(g.Status.Consumers) == 1 && g.Status.Consumers[0] == "app-b"
	})
	return a, b, bPod, held
}

// releasePod removes the test finalizer of a held pod.
func releasePod(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	ctx := testCtx(t)
	var p corev1.Pod
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &p); err != nil {
		if !apierrors.IsNotFound(err) {
			t.Errorf("get held pod: %v", err)
		}
		return
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &p); err != nil {
			return err
		}
		p.Finalizers = slices.DeleteFunc(p.Finalizers, func(f string) bool { return f == testHoldFinalizer })
		return k8sClient.Update(ctx, &p)
	})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Errorf("release held pod: %v", err)
	}
}

// TestReservationMove: with the setting off nothing moves. Switched on
// through the policy parameters, A (alone on GPU-B-0, no consumer) moves to
// GPU-B-1 next to B: Moving is true while its claim is made again (new UID,
// same name, preferring GPU-B-1) and the phase stays Reserved; once the
// scheduler (the test) reserves it on GPU-B-1, Moving is false with reason
// ReservationMoved, an event names both cards, the counter counts it and
// the expiry is unchanged. B, which has a consumer, never moves.
func TestReservationMove(t *testing.T) {
	a, b, _ := moveLayout(t, "mv")
	t.Cleanup(func() { setMoveParams(t, "", "") })
	ctx := testCtx(t)
	aBefore, err := getAssignment(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	aClaim, err := getClaim(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	bClaim, err := getClaim(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	moved := moveCount(t, testPoolB, moveMoved)

	// Off: an explicit "false" with a short interval moves nothing.
	setMoveParams(t, "false", "1s")
	notMoved := func(ctx context.Context) string {
		if c, err := getClaim(ctx, a); err != nil || c.UID != aClaim.UID {
			return fmt.Sprintf("with the setting off, A's claim: %v (UID %s, want %s)", err, c.UID, aClaim.UID)
		}
		if g, err := getAssignment(ctx, a); err != nil || movingCondition(g) != nil {
			return fmt.Sprintf("with the setting off, A has a Moving condition: %v %s", err, describe(g))
		}
		return ""
	}
	// Same total window as the former 2.5 s + poke + 0.5 s sleeps.
	consistently(t, 2500*time.Millisecond, "A not moved", notMoved)
	pokeMoves()
	consistently(t, 500*time.Millisecond, "A not moved after a poke", notMoved)

	// On.
	setMoveParams(t, "true", "1s")
	waitForAssignment(t, a, "A Moving, still Reserved", func(g *v1alpha1.GPUAssignment) bool {
		c := movingCondition(g)
		return c != nil && c.Status == metav1.ConditionTrue && c.Reason == v1alpha1.ReasonReservationMoving &&
			g.Status.Phase == v1alpha1.PhaseReserved
	})
	waitForEvent(t, a, corev1.EventTypeNormal, eventReservationMoving)
	eventually(t, waitTimeout, "A's claim made again", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, a)
		if err != nil {
			return false, err.Error()
		}
		return c.UID != aClaim.UID, "same UID " + string(c.UID)
	})
	// The new claim prefers GPU-B-1, the fuller card.
	newClaim, err := getClaim(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	wantPackedClaim(t, newClaim, testPoolB, testDriverB, "40Gi", testCardB1)
	pod := waitForPod(t, a)
	if g, err := getAssignment(ctx, a); err != nil || g.Status.Phase != v1alpha1.PhaseReserved ||
		g.Status.Card != testCardB || g.Status.ResourcePool != testSlicePool || !meta.IsStatusConditionTrue(g.Status.Conditions, v1alpha1.ConditionReserved) {
		t.Errorf("while the claim is made again: %v %s, want Reserved on %s", err, describe(g), testCardB)
	}
	// A reconcile whose cache still shows the old claim, reserved, as
	// before the release: nothing is concluded from it.
	abandoned := moveCount(t, testPoolB, moveAbandoned)
	eventually(t, waitTimeout, "the controller's cache shows A moving", func(ctx context.Context) (bool, string) {
		var g v1alpha1.GPUAssignment
		err := testReconciler.client.Get(ctx, client.ObjectKeyFromObject(a), &g)
		return err == nil && isMoving(&g), fmt.Sprint(err)
	})
	stale := *testReconciler
	stale.client = staleClaimClient{Client: testReconciler.client, key: claimKey(a), stale: aClaim}
	if _, err := stale.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err != nil {
		t.Fatalf("reconcile with the stale claim: %v", err)
	}
	if g, err := getAssignment(ctx, a); err != nil || !isMoving(g) || g.Status.Phase != v1alpha1.PhaseReserved {
		t.Fatalf("after a reconcile seeing the old claim: %v %s, want still moving", err, describe(g))
	}
	if n := moveCount(t, testPoolB, moveAbandoned); n != abandoned {
		t.Fatalf("abandoned counter %v after the stale reconcile, want %v", n, abandoned)
	}
	if err := k8sClient.Get(ctx, podKey(a), &corev1.Pod{}); err != nil {
		t.Fatalf("the allocation pod after the stale reconcile: %v", err)
	}
	allocateThrough(t, a, pod, testDriverB, testSlicePool, "gpu-1-partition-1", SubRequestPreferred)
	waitForPodGone(t, a)
	removeEntry(t, a, pod.UID)
	got := waitForAssignment(t, a, "A moved to GPU-B-1", func(g *v1alpha1.GPUAssignment) bool {
		c := movingCondition(g)
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Card == testCardB1 &&
			c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonReservationMoved
	})
	if aBefore.Status.ResourcePool != testSlicePool {
		t.Errorf("before the move: resourcePool %q, want %q", aBefore.Status.ResourcePool, testSlicePool)
	}
	if got.Status.Device != "gpu-1-partition-1" || got.Status.ResourcePool != testSlicePool || got.Status.ClaimName != aBefore.Status.ClaimName {
		t.Errorf("after the move: %s", describe(got))
	}
	if !got.Status.ExpiresAt.Equal(aBefore.Status.ExpiresAt) {
		t.Errorf("expiresAt = %s, want it unchanged at %s", got.Status.ExpiresAt, aBefore.Status.ExpiresAt)
	}
	want := fmt.Sprintf("moved from card %s to card %s (device gpu-0-partition-0 to gpu-1-partition-1)", testCardB, testCardB1)
	if c := movingCondition(got); c.Message != want {
		t.Errorf("Moving message %q, want %q", c.Message, want)
	}
	waitForEvent(t, a, corev1.EventTypeNormal, eventReservationMoved)
	if n := countEvents(t, a, corev1.EventTypeWarning, eventAllocationLost); n != 0 {
		t.Errorf("%d AllocationLost events during the move, want none", n)
	}
	eventually(t, waitTimeout, "moved counter", func(context.Context) (bool, string) {
		n := moveCount(t, testPoolB, moveMoved)
		return n == moved+1, fmt.Sprintf("%v, want %v", n, moved+1)
	})

	// B never moves; nothing else moves either (GPU-B-0 is empty, GPU-B-1 full).
	consistently(t, 2500*time.Millisecond, "B never moves", func(ctx context.Context) string {
		if c, err := getClaim(ctx, b); err != nil || c.UID != bClaim.UID {
			return fmt.Sprintf("B's claim: %v (UID %s, want %s)", err, c.UID, bClaim.UID)
		}
		if g, err := getAssignment(ctx, b); err != nil || movingCondition(g) != nil || g.Status.Device != "gpu-1-partition-0" {
			return fmt.Sprintf("B: %v %s, want no move", err, describe(g))
		}
		return ""
	})
	if c, err := getClaim(ctx, a); err != nil || c.UID != newClaim.UID {
		t.Errorf("A's claim after the move: %v (UID %s, want %s)", err, c.UID, newClaim.UID)
	}
	if n := moveCount(t, testPoolB, moveMoved); n != moved+1 {
		t.Errorf("moved counter %v, want %v", n, moved+1)
	}
}

// TestReservationMoveAbandoned: a pod that the scheduler reserves A's claim
// for between the last check and the release (the hook adds its entry
// there) makes the guarded release fail: the move is abandoned, A keeps its
// claim (same UID) and device, Moving is false with reason MoveAbandoned,
// and the abandoned counter counts it.
func TestReservationMoveAbandoned(t *testing.T) {
	a, _, _ := moveLayout(t, "mva")
	ctx := testCtx(t)
	aClaim, err := getClaim(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	abandoned := moveCount(t, testPoolB, moveAbandoned)
	lateUID := types.UID("pod-late-" + randomSuffix(t))
	hooked := hookMove(t, true, func(ctx context.Context, claim *resourcev1.ResourceClaim) error {
		return editClaimStatus(ctx, claim, func(c *resourcev1.ResourceClaim) {
			c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry("late", lateUID))
		})
	})
	t.Cleanup(func() { setMoveParams(t, "", "") })
	setMoveParams(t, "true", "1s")

	waitHook(t, hooked)
	t.Cleanup(func() { removeEntry(t, a, lateUID) })
	got := waitForAssignment(t, a, "A's move abandoned", func(g *v1alpha1.GPUAssignment) bool {
		c := movingCondition(g)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonMoveAbandoned
	})
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != "gpu-0-partition-0" || got.Status.Card != testCardB {
		t.Errorf("after the abandoned move: %s, want Reserved on gpu-0-partition-0", describe(got))
	}
	c, err := getClaim(ctx, a)
	if err != nil || c.UID != aClaim.UID || c.Status.Allocation == nil || ourEntry(c, a) == nil {
		t.Fatalf("A's claim after the abandoned move: %v, UID %s (want %s), allocated %v, reserved %v",
			err, c.UID, aClaim.UID, c.Status.Allocation != nil, ourEntry(c, a) != nil)
	}
	waitForEvent(t, a, corev1.EventTypeNormal, eventMoveAbandoned)
	eventually(t, waitTimeout, "abandoned counter", func(context.Context) (bool, string) {
		n := moveCount(t, testPoolB, moveAbandoned)
		return n == abandoned+1, fmt.Sprintf("%v, want %v", n, abandoned+1)
	})
	// A now has a consumer: it is never picked again.
	waitForAssignment(t, a, "A with its consumer", func(g *v1alpha1.GPUAssignment) bool {
		return len(g.Status.Consumers) == 1 && g.Status.Consumers[0] == "late"
	})
	consistently(t, 2500*time.Millisecond, "A never picked again", func(ctx context.Context) string {
		if c, err := getClaim(ctx, a); err != nil || c.UID != aClaim.UID {
			return fmt.Sprintf("A's claim later: %v (UID %s, want %s)", err, c.UID, aClaim.UID)
		}
		if n := moveCount(t, testPoolB, moveAbandoned); n != abandoned+1 {
			return fmt.Sprintf("abandoned counter %v, want %v", n, abandoned+1)
		}
		return ""
	})
}

// staleClaimClient answers a Get of one claim with a stale copy, as a
// lagging cache would.
type staleClaimClient struct {
	client.Client
	key   client.ObjectKey
	stale *resourcev1.ResourceClaim
}

func (c staleClaimClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if rc, ok := obj.(*resourcev1.ResourceClaim); ok && key == c.key {
		c.stale.DeepCopyInto(rc)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// hookMove installs a hook before the release (release) or before the
// deletion of the next move. It runs in the controller's reconcile, so it
// returns an error instead of failing the test; the channel carries it.
func hookMove(t *testing.T, release bool, f func(ctx context.Context, claim *resourcev1.ResourceClaim) error) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	h := func(ctx context.Context, claim *resourcev1.ResourceClaim) { done <- f(ctx, claim) }
	if release {
		testReconciler.moves.setHooks(h, nil)
	} else {
		testReconciler.moves.setHooks(nil, h)
	}
	t.Cleanup(func() { testReconciler.moves.setHooks(nil, nil) })
	return done
}

// waitHook waits for the hook to have run without error.
func waitHook(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("hook: %v", err)
		}
	case <-time.After(waitTimeout):
		t.Fatal("the move did not reach the hook")
	}
}

// editClaimStatus changes the claim's status as the control plane, without
// the testing.T helpers (it runs in a hook).
func editClaimStatus(ctx context.Context, claim *resourcev1.ResourceClaim, mutate func(*resourcev1.ResourceClaim)) error {
	var cur resourcev1.ResourceClaim
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), &cur); err != nil {
		return err
	}
	mutate(&cur)
	return k8sClient.Status().Update(ctx, &cur)
}

// switchMovesOff sets moveUnusedReservations to false from a hook, so that
// an assignment left eligible is not picked again.
func switchMovesOff(ctx context.Context) error {
	body, err := json.Marshal(map[string]any{"data": map[string]any{MoveUnusedReservationsKey: "false"}})
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: policyParamsKey.Namespace, Name: policyParamsKey.Name}}
	return adminClient.Patch(ctx, cm, client.RawPatch(types.MergePatchType, body))
}

// TestReservationMoveOptedOut: the lone reservation of a namespace that was
// opted out is never moved: its claim could not be made again.
func TestReservationMoveOptedOut(t *testing.T) {
	a, _, _ := moveLayout(t, "mvo")
	ctx := testCtx(t)
	aClaim, err := getClaim(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	setOptIn(t, a.Namespace, false)
	waitForAssignment(t, a, "NamespaceEnabled false", func(g *v1alpha1.GPUAssignment) bool {
		return hasCondition(g, v1alpha1.ConditionNamespaceEnabled, metav1.ConditionFalse, v1alpha1.ReasonNamespaceDisabled)
	})
	t.Cleanup(func() { setMoveParams(t, "", "") })
	setMoveParams(t, "true", "1s")
	notMoved := func(ctx context.Context) string {
		if c, err := getClaim(ctx, a); err != nil || c.UID != aClaim.UID {
			return fmt.Sprintf("A's claim in the opted-out namespace: %v (UID %s, want %s)", err, c.UID, aClaim.UID)
		}
		if g, err := getAssignment(ctx, a); err != nil || movingCondition(g) != nil {
			return fmt.Sprintf("A in the opted-out namespace has a Moving condition: %v %s", err, describe(g))
		}
		return ""
	}
	// Same total window as the former 2.5 s + poke + 0.5 s sleeps.
	consistently(t, 2500*time.Millisecond, "A not moved", notMoved)
	pokeMoves()
	consistently(t, 500*time.Millisecond, "A not moved after a poke", notMoved)
}

// TestReservationMoveAbandonedOnClaimEdit: a change of the claim that does
// not touch reservedFor (a label) between the check and the release also
// makes the guarded release fail: abandoned, claim untouched.
func TestReservationMoveAbandonedOnClaimEdit(t *testing.T) {
	a, _, _ := moveLayout(t, "mve")
	ctx := testCtx(t)
	aClaim, err := getClaim(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	abandoned := moveCount(t, testPoolB, moveAbandoned)
	hooked := hookMove(t, true, func(ctx context.Context, claim *resourcev1.ResourceClaim) error {
		var cur resourcev1.ResourceClaim
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), &cur); err != nil {
			return err
		}
		cur.Labels["test.dra-gpu-portal.io/touched"] = "true"
		if err := k8sClient.Update(ctx, &cur); err != nil {
			return err
		}
		return switchMovesOff(ctx)
	})
	t.Cleanup(func() { setMoveParams(t, "", "") })
	setMoveParams(t, "true", "1s")
	waitHook(t, hooked)
	got := waitForAssignment(t, a, "A's move abandoned", func(g *v1alpha1.GPUAssignment) bool {
		c := movingCondition(g)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonMoveAbandoned
	})
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != "gpu-0-partition-0" {
		t.Errorf("after the abandoned move: %s", describe(got))
	}
	c, err := getClaim(ctx, a)
	if err != nil || c.UID != aClaim.UID || c.Status.Allocation == nil || ourEntry(c, a) == nil {
		t.Fatalf("A's claim after the abandoned move: %v, UID %s (want %s)", err, c.UID, aClaim.UID)
	}
	eventually(t, waitTimeout, "abandoned counter", func(context.Context) (bool, string) {
		n := moveCount(t, testPoolB, moveAbandoned)
		return n == abandoned+1, fmt.Sprintf("%v, want %v", n, abandoned+1)
	})
}

// TestReservationMoveKeptAfterRelease: a pod that the scheduler allocates
// the released claim for, before the controller deletes it, makes the
// deletion's precondition fail: the claim is left alone and reserved again
// for A, and the outcome is read from the device it holds: the same, so
// the move is abandoned.
func TestReservationMoveKeptAfterRelease(t *testing.T) {
	a, _, _ := moveLayout(t, "mvk")
	ctx := testCtx(t)
	aClaim, err := getClaim(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	abandoned := moveCount(t, testPoolB, moveAbandoned)
	lateUID := types.UID("pod-late-" + randomSuffix(t))
	hooked := hookMove(t, false, func(ctx context.Context, claim *resourcev1.ResourceClaim) error {
		return editClaimStatus(ctx, claim, func(c *resourcev1.ResourceClaim) {
			c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
				Results: []resourcev1.DeviceRequestAllocationResult{{
					Request: RequestName + "/" + SubRequestPreferred, Driver: testDriverB, Pool: testSlicePool, Device: "gpu-0-partition-0",
				}},
			}}
			c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry("late", lateUID))
		})
	})
	t.Cleanup(func() { setMoveParams(t, "", "") })
	setMoveParams(t, "true", "1s")
	waitHook(t, hooked)
	t.Cleanup(func() { removeEntry(t, a, lateUID) })
	got := waitForAssignment(t, a, "A's move ended on the old claim", func(g *v1alpha1.GPUAssignment) bool {
		c := movingCondition(g)
		return c != nil && c.Status == metav1.ConditionFalse && g.Status.Phase == v1alpha1.PhaseReserved
	})
	if c := movingCondition(got); c.Reason != v1alpha1.ReasonMoveAbandoned || got.Status.Device != "gpu-0-partition-0" {
		t.Errorf("after the move: %s, want MoveAbandoned on gpu-0-partition-0", describe(got))
	}
	c, err := getClaim(ctx, a)
	if err != nil || c.UID != aClaim.UID || ourEntry(c, a) == nil {
		t.Fatalf("A's claim: %v, UID %s (want %s), reserved %v", err, c.UID, aClaim.UID, err == nil && ourEntry(c, a) != nil)
	}
	waitForAssignment(t, a, "A with the late consumer", func(g *v1alpha1.GPUAssignment) bool {
		return len(g.Status.Consumers) == 1 && g.Status.Consumers[0] == "late"
	})
	eventually(t, waitTimeout, "abandoned counter", func(context.Context) (bool, string) {
		n := moveCount(t, testPoolB, moveAbandoned)
		return n == abandoned+1, fmt.Sprintf("%v, want %v", n, abandoned+1)
	})
}

// TestReservationMoveFailed: the namespace loses its quota for the pool
// after the release (the hook deletes it and waits for the controller's
// cache to see it): the claim cannot be made again, the assignment follows
// the normal path (Failed, NoPoolAccess) and the move ends as failed, with
// a Warning event and the failed counter.
func TestReservationMoveFailed(t *testing.T) {
	// A later reservation corrects the verdict only on the card the move
	// was going to (GPU-B-1), not on the source card.
	for _, tc := range []struct {
		name, device string
		corrected    bool
	}{
		{"target card", "gpu-1-partition-1", true},
		{"source card", "gpu-0-partition-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) { testReservationMoveFailed(t, tc.device, tc.corrected) })
	}
}

func testReservationMoveFailed(t *testing.T, device string, corrected bool) {
	a, _, _ := moveLayout(t, "mvf")
	failed := moveCount(t, testPoolB, moveFailed)
	name := quotaResource(testPoolB)
	poolQuotas := func(ctx context.Context, c client.Reader) ([]corev1.ResourceQuota, error) {
		var list corev1.ResourceQuotaList
		if err := c.List(ctx, &list, client.InNamespace(a.Namespace)); err != nil {
			return nil, err
		}
		var out []corev1.ResourceQuota
		for _, q := range list.Items {
			if _, ok := q.Spec.Hard[name]; ok {
				out = append(out, q)
			}
		}
		return out, nil
	}
	hooked := hookMove(t, false, func(ctx context.Context, _ *resourcev1.ResourceClaim) error {
		qs, err := poolQuotas(ctx, k8sClient)
		if err != nil {
			return err
		}
		for i := range qs {
			if err := k8sClient.Delete(ctx, &qs[i]); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			left, err := poolQuotas(ctx, testReconciler.client)
			if err != nil || len(left) == 0 {
				return err
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("the controller's cache still shows %d quotas", len(left))
			}
		}
	})
	t.Cleanup(func() { setMoveParams(t, "", "") })
	setMoveParams(t, "true", "1s")
	waitHook(t, hooked)
	got := waitForAssignment(t, a, "A's move failed", func(g *v1alpha1.GPUAssignment) bool {
		c := movingCondition(g)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonMoveFailed
	})
	if got.Status.Phase != v1alpha1.PhaseFailed || !hasCondition(got, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNoPoolAccess) {
		t.Errorf("after the failed move: %s, want Failed with NoPoolAccess", describe(got))
	}
	waitForEvent(t, a, corev1.EventTypeWarning, eventMoveFailed)
	eventually(t, waitTimeout, "failed counter", func(context.Context) (bool, string) {
		n := moveCount(t, testPoolB, moveFailed)
		return n == failed+1, fmt.Sprintf("%v, want %v", n, failed+1)
	})

	// The quota comes back: A gets a claim again and is reserved on the
	// device. On the target card the verdict is corrected (moved, counted
	// as moved, the failed count kept); anywhere else it stays.
	setMoveParams(t, "false", "")
	moved := moveCount(t, testPoolB, moveMoved)
	grantPool(t, a.Namespace, testPoolB, 100)
	pod := waitForPod(t, a)
	allocateThrough(t, a, pod, testDriverB, testSlicePool, device, "")
	waitForPodGone(t, a)
	removeEntry(t, a, pod.UID)
	got = waitForAssignment(t, a, "A reserved again on "+device, func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Device == device
	})
	c := movingCondition(got)
	switch {
	case corrected && (c == nil || c.Reason != v1alpha1.ReasonReservationMoved):
		t.Errorf("on the target card: %s, want the verdict corrected to ReservationMoved", describe(got))
	case !corrected && (c == nil || c.Reason != v1alpha1.ReasonMoveFailed):
		t.Errorf("on the source card: %s, want MoveFailed kept", describe(got))
	}
	want := moved
	if corrected {
		want++
	}
	eventually(t, waitTimeout, "moved counter", func(context.Context) (bool, string) {
		n := moveCount(t, testPoolB, moveMoved)
		return n == want, fmt.Sprintf("%v, want %v", n, want)
	})
	if n := moveCount(t, testPoolB, moveFailed); n != failed+1 {
		t.Errorf("failed counter %v after the reservation, want it kept at %v", n, failed+1)
	}
	if !corrected {
		// Nothing corrects it later either.
		consistentlyEvery(t, 1500*time.Millisecond, 500*time.Millisecond, "nothing corrects it later", func(context.Context) string {
			if n := moveCount(t, testPoolB, moveMoved); n != moved {
				return fmt.Sprintf("moved counter %v after a reservation on the source card, want %v", n, moved)
			}
			return ""
		})
		if g, err := getAssignment(testCtx(t), a); err != nil || movingCondition(g).Reason != v1alpha1.ReasonMoveFailed {
			t.Errorf("later: %v %s, want MoveFailed kept", err, describe(g))
		}
	}
}

// TestReservationMoveHoldBound: a move whose reconcile keeps failing before
// it can be decided (an injected fault) holds the pool past the serialize
// timeout, but not past the hold bound (the decision cap plus the timeout,
// from the start of the move); once the reconcile works again the stale
// Moving condition ends as MoveFailed, the cap having passed.
func TestReservationMoveHoldBound(t *testing.T) {
	grace := testReconciler.moves.quotaGrace()
	testReconciler.moves.setQuotaGrace(2 * time.Second)
	t.Cleanup(func() { testReconciler.moves.setQuotaGrace(grace) })
	a, _, _ := moveLayout(t, "mvh")
	c := testCtx(t)
	aClaim, err := getClaim(c, a)
	if err != nil {
		t.Fatal(err)
	}
	failed := moveCount(t, testPoolB, moveFailed)
	t.Cleanup(func() { testReconciler.moves.setFault(nil) })
	t.Cleanup(func() { setMoveParams(t, "", "") })
	setMoveParams(t, "true", "1s")
	eventually(t, waitTimeout, "A's claim made again", func(ctx context.Context) (bool, string) {
		cl, err := getClaim(ctx, a)
		return err == nil && cl.UID != aClaim.UID, fmt.Sprint(err)
	})
	testReconciler.moves.setFault(func(g *v1alpha1.GPUAssignment) error {
		if g.UID == a.UID {
			return errors.New("injected fault")
		}
		return nil
	})
	setMoveParams(t, "false", "")
	g, err := getAssignment(c, a)
	if err != nil || !isMoving(g) {
		t.Fatalf("A: %v %s, want moving", err, describe(g))
	}
	started := movingSince(g)
	bound := testReconciler.moveDecisionCap() + testReconciler.queues.timeout()
	inFlight := func(ctx context.Context) (bool, error) {
		v, err := queueSnapshot(ctx, testPoolB)
		return slices.Contains(names(v.InFlight), a.Name), err
	}
	// Past the serialize timeout, within the bound: held.
	// The window runs until half a second before the bound; the pool must
	// be held at every poll from half a second after the serialize timeout.
	heldFrom := testReconciler.queues.timeout() + 500*time.Millisecond
	checked := 0
	consistentlyEvery(t, time.Until(started.Add(bound-500*time.Millisecond)), 500*time.Millisecond, "A holds the pool", func(ctx context.Context) string {
		since := time.Since(started)
		if since < heldFrom || since >= bound-500*time.Millisecond {
			return ""
		}
		checked++
		if held, err := inFlight(ctx); err != nil || !held {
			return fmt.Sprintf("%s after the start (bound %s): A does not hold the pool (err %v)", since, bound, err)
		}
		return ""
	})
	if checked == 0 {
		t.Fatalf("no poll fell inside the held window [%s, %s) after the start: the test reached it too late to check anything", heldFrom, bound-500*time.Millisecond)
	}
	// Past the bound (one second for the second resolution of the start):
	// released, although Moving is still true.
	eventually(t, max(time.Until(started.Add(bound+time.Second)), time.Millisecond), "A released from the pool", func(ctx context.Context) (bool, string) {
		held, err := inFlight(ctx)
		return err == nil && !held, fmt.Sprintf("%s after the start (bound %s): A still holds the pool (err %v)", time.Since(started), bound, err)
	})
	if g, err := getAssignment(c, a); err != nil || !isMoving(g) {
		t.Fatalf("A while its reconcile fails: %v %s, want still moving", err, describe(g))
	}
	// The reconcile works again: past the cap, the move ends as failed.
	testReconciler.moves.setFault(nil)
	if err := k8sClient.Patch(c, a.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"test.dra-gpu-portal.io/poke":"1"}}}`))); err != nil {
		t.Fatalf("poke A: %v", err)
	}
	waitForAssignment(t, a, "A's move failed", func(g *v1alpha1.GPUAssignment) bool {
		m := movingCondition(g)
		return m != nil && m.Status == metav1.ConditionFalse && m.Reason == v1alpha1.ReasonMoveFailed
	})
	eventually(t, waitTimeout, "failed counter", func(context.Context) (bool, string) {
		n := moveCount(t, testPoolB, moveFailed)
		return n == failed+1, fmt.Sprintf("%v, want %v", n, failed+1)
	})
	// Dropped with the status write that ended the move.
	eventually(t, waitTimeout, "the move's entry dropped", func(context.Context) (bool, string) {
		_, ok := testReconciler.movingEntryOf(a)
		return !ok, "entry kept"
	})
}

// TestReservationMoveStaleAllocationPod: A's allocation pod from its first
// reservation is still there, Failed and terminating, when the move makes
// the claim again (as on a cluster where the kubelet is slow or the cache
// lags). The controller's normal path reports it (Unschedulable, "failed"),
// but it is not the new claim's pod: the move stays undecided, Moving true,
// nothing counted as failed. Once the old pod is gone a new one is made, the
// scheduler (the test) allocates the claim on GPU-B-1 and the move ends as
// moved.
func TestReservationMoveStaleAllocationPod(t *testing.T) {
	a, _, _, held := moveLayoutHolding(t, "mvp", true)
	ctx := testCtx(t)
	aClaim, err := getClaim(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	failed, moved := moveCount(t, testPoolB, moveFailed), moveCount(t, testPoolB, moveMoved)
	unschedulableBefore := countEvents(t, a, corev1.EventTypeWarning, eventUnschedulable)
	t.Cleanup(func() { setMoveParams(t, "", "") })
	setMoveParams(t, "true", "1s")
	eventually(t, waitTimeout, "A's claim made again", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, a)
		if err != nil {
			return false, err.Error()
		}
		return c.UID != aClaim.UID, "same UID"
	})
	setMoveParams(t, "false", "")
	// The normal path reports the old pod against the new claim: at that
	// moment the move must still be undecided and hold the pool, past the
	// suite's two second serialize timeout too.
	eventually(t, waitTimeout, "an Unschedulable event after the claim was made again", func(ctx context.Context) (bool, string) {
		n, err := eventCount(ctx, a, corev1.EventTypeWarning, eventUnschedulable)
		return err == nil && n > unschedulableBefore, fmt.Sprintf("%d events, err %v", n, err)
	})
	// Held at every poll for two serialize timeouts (plus half a second
	// each), the window of the former two-pass loop of sleeps.
	consistentlyEvery(t, 2*(testReconciler.queues.timeout()+500*time.Millisecond), 500*time.Millisecond, "the old allocation pod present", func(ctx context.Context) string {
		g, err := getAssignment(ctx, a)
		if err != nil || !isMoving(g) || g.Status.Phase != v1alpha1.PhaseReserved || g.Status.ResourcePool != testSlicePool {
			return fmt.Sprintf("%v %s, want still moving and Reserved", err, describe(g))
		}
		if n := moveCount(t, testPoolB, moveFailed); n != failed {
			return fmt.Sprintf("failed counter %v, want %v: the old pod is not the new claim's", n, failed)
		}
		v, err := queueSnapshot(ctx, testPoolB)
		if err != nil || !slices.Contains(names(v.InFlight), a.Name) {
			return fmt.Sprintf("the pool's gate: %v, in flight %v (stuck %v, timed out %v, waiting %v), want %s holding the pool",
				err, names(v.InFlight), names(v.Stuck), names(v.TimedOut), names(v.Waiting), a.Name)
		}
		return ""
	})

	releasePod(t, held)
	var pod corev1.Pod
	eventually(t, waitTimeout, "a new allocation pod", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, podKey(a), &pod)
		return err == nil && pod.UID != held.UID, fmt.Sprint(err)
	})
	allocateThrough(t, a, &pod, testDriverB, testSlicePool, "gpu-1-partition-1", SubRequestPreferred)
	waitForPodGone(t, a)
	removeEntry(t, a, pod.UID)
	got := waitForAssignment(t, a, "A moved", func(g *v1alpha1.GPUAssignment) bool {
		c := movingCondition(g)
		return g.Status.Phase == v1alpha1.PhaseReserved && c != nil && c.Reason == v1alpha1.ReasonReservationMoved
	})
	if got.Status.Device != "gpu-1-partition-1" {
		t.Errorf("after the move: %s", describe(got))
	}
	eventually(t, waitTimeout, "moved counter", func(context.Context) (bool, string) {
		n := moveCount(t, testPoolB, moveMoved)
		return n == moved+1, fmt.Sprintf("%v, want %v", n, moved+1)
	})
	if n := moveCount(t, testPoolB, moveFailed); n != failed {
		t.Errorf("failed counter %v, want %v", n, failed)
	}
}
