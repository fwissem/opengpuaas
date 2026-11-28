package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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
	requirePoolBFree(t)
	ns := newNamespace(t, true)
	a = createAssignment(t, ns, prefix+"-a", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, a) })
	waitPackedClaim(t, a, testCardB)
	reserveThrough(t, a, "gpu-0-partition-0", SubRequestPreferred)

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
	return a, b, bPod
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
	time.Sleep(2500 * time.Millisecond)
	pokeMoves()
	time.Sleep(500 * time.Millisecond)
	if c, err := getClaim(ctx, a); err != nil || c.UID != aClaim.UID {
		t.Fatalf("with the setting off, A's claim: %v (UID %s, want %s)", err, c.UID, aClaim.UID)
	}
	if g, _ := getAssignment(ctx, a); movingCondition(g) != nil {
		t.Fatalf("with the setting off, A has a Moving condition: %s", describe(g))
	}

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
		g.Status.Card != testCardB || !meta.IsStatusConditionTrue(g.Status.Conditions, v1alpha1.ConditionReserved) {
		t.Errorf("while the claim is made again: %v %s, want Reserved on %s", err, describe(g), testCardB)
	}
	allocateThrough(t, a, pod, testDriverB, testSlicePool, "gpu-1-partition-1", SubRequestPreferred)
	waitForPodGone(t, a)
	removeEntry(t, a, pod.UID)
	got := waitForAssignment(t, a, "A moved to GPU-B-1", func(g *v1alpha1.GPUAssignment) bool {
		c := movingCondition(g)
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Card == testCardB1 &&
			c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonReservationMoved
	})
	if got.Status.Device != "gpu-1-partition-1" || got.Status.ClaimName != aBefore.Status.ClaimName {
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
	time.Sleep(2500 * time.Millisecond)
	if c, err := getClaim(ctx, b); err != nil || c.UID != bClaim.UID {
		t.Errorf("B's claim: %v (UID %s, want %s)", err, c.UID, bClaim.UID)
	}
	if g, _ := getAssignment(ctx, b); movingCondition(g) != nil || g.Status.Device != "gpu-1-partition-0" {
		t.Errorf("B: %s, want no move", describe(g))
	}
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
	hooked := make(chan error, 1)
	// Runs in the controller's reconcile: no t.Fatal there.
	testReconciler.moves.setBeforeRelease(func(ctx context.Context, claim *resourcev1.ResourceClaim) {
		testReconciler.moves.setBeforeRelease(nil)
		var cur resourcev1.ResourceClaim
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), &cur)
		if err == nil {
			cur.Status.ReservedFor = append(cur.Status.ReservedFor, podEntry("late", lateUID))
			err = k8sClient.Status().Update(ctx, &cur)
		}
		hooked <- err
	})
	t.Cleanup(func() { testReconciler.moves.setBeforeRelease(nil) })
	t.Cleanup(func() { setMoveParams(t, "", "") })
	setMoveParams(t, "true", "1s")

	select {
	case err := <-hooked:
		if err != nil {
			t.Fatalf("add the late pod's entry: %v", err)
		}
	case <-time.After(waitTimeout):
		t.Fatal("the move did not reach the release")
	}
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
	time.Sleep(2500 * time.Millisecond)
	if c, err := getClaim(ctx, a); err != nil || c.UID != aClaim.UID {
		t.Errorf("A's claim later: %v (UID %s, want %s)", err, c.UID, aClaim.UID)
	}
	if n := moveCount(t, testPoolB, moveAbandoned); n != abandoned+1 {
		t.Errorf("abandoned counter %v, want %v", n, abandoned+1)
	}
}
