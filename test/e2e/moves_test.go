//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// Moving unused reservations. The installed controller runs with
// --move-unused-reservations=false (deploy/base); the policy parameter keys
// moveUnusedReservations and moveInterval override it without a rollout,
// which is how this test switches it on. The kubeconfig user is a cluster
// administrator, whom policy-params-protection lets change the parameters.
const (
	moveOnKey       = "moveUnusedReservations"
	moveIntervalKey = "moveInterval"
	// moveInterval is the test's interval: the shortest time between two
	// moves of a pool and how often moves are evaluated.
	moveInterval = 20 * time.Second
)

// setMoveKeys sets the move keys of the policy parameters; empty values
// remove them.
func setMoveKeys(t *testing.T, on, interval string) {
	t.Helper()
	val := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	body, err := json.Marshal(map[string]any{"data": map[string]any{moveOnKey: val(on), moveIntervalKey: val(interval)}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: policyNamespace, Name: policyParams}}
	if err := k8sClient.Patch(ctx, cm, client.RawPatch(types.MergePatchType, body)); err != nil {
		t.Fatalf("set %s=%q and %s=%q in %s/%s: %v", moveOnKey, on, moveIntervalKey, interval, policyNamespace, policyParams, err)
	}
}

// TestUnusedReservationMoves, on the first pool (two cards of four 20Gi
// partitions and a full device). The smallest deterministic layout with a
// worthwhile move, given that packing always fills the fuller card first:
//
//  1. B is reserved on the empty pool, on some card P, and a consumer pod
//     runs on its claim: B is never moved;
//  2. three fillers F1..F3 fill P (packing);
//  3. A is created: P is full, so A lands on the other card, Q, alone;
//  4. the fillers are deleted: P holds B (one of four partitions, with a
//     consumer), Q holds A alone, without a consumer.
//
// Moving A onto P leaves Q empty and one partly used card instead of two,
// so the controller moves it: A's claim is deleted and made again under the
// same name, preferring P, and A is Reserved again on P with Moving=False,
// reason ReservationMoved, and a ReservationMoved event naming both cards;
// its expiry is unchanged. B's claim and pod are untouched and the pod
// keeps running. The keys are set from the start (with A alone next to a
// full card, or a filler on the full card, no move is worthwhile) so the
// controller sees them on the refreshes that the test's own claims trigger,
// and removed when the test ends.
func TestUnusedReservationMoves(t *testing.T) {
	requireAssignmentAPI(t)
	waitFirstPoolFree(t)
	setMoveKeys(t, "true", moveInterval.String())
	t.Cleanup(func() { setMoveKeys(t, "", "") })
	ns := newTestNamespace(t, "moves")
	optIn(t, ns)

	// 1. B with a consumer.
	b := reserveOne(t, ns, "e2e-move-b")
	p := b.Status.Card
	pod := consumerPod(ns, "consumer-b", b.Status.ClaimName)
	if err := k8sClient.Create(opContext(t), pod); err != nil {
		t.Fatalf("create consumer pod: %v", err)
	}
	t.Cleanup(func() { deletePodAndWait(t, pod) })
	var running corev1.Pod
	poll(t, 3*time.Minute, "consumer pod Running", func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &running); err != nil {
			return false, err.Error()
		}
		return running.Status.Phase == corev1.PodRunning, string(running.Status.Phase)
	})
	bClaim := getClaim(t, ns, b.Status.ClaimName)
	if !reservedForUID(bClaim, running.UID) {
		t.Fatalf("B's claim is not reserved for its consumer pod %s", running.UID)
	}

	// 2. Fill P.
	var fillers []*v1alpha1.GPUAssignment
	for i := 1; i < partitionsPerCard; i++ {
		f := reserveOne(t, ns, fmt.Sprintf("e2e-move-f%d", i))
		if f.Status.Card != p {
			t.Fatalf("filler %s on card %q, want %q next to B", f.Name, f.Status.Card, p)
		}
		fillers = append(fillers, f)
	}

	// 3. A on the other card, alone.
	a := reserveOne(t, ns, "e2e-move-a")
	q := a.Status.Card
	if q == p {
		t.Fatalf("A on card %q, want the other card: %s is full", q, p)
	}
	aClaim := getClaim(t, ns, a.Status.ClaimName)
	t.Logf("B on %s with consumer %s, fillers on %s, A alone on %s (device %s)", p, pod.Name, p, q, a.Status.Device)

	// 4. Release the fillers.
	for _, f := range fillers {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := k8sClient.Delete(ctx, f); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete filler %s: %v", f.Name, err)
		}
		cancel()
	}
	pool := firstPool()
	poll(t, 3*time.Minute, "fillers released", func(ctx context.Context) (bool, string) {
		held, err := poolAllocations(ctx, pool)
		if err != nil {
			return false, err.Error()
		}
		for _, h := range held {
			if strings.Contains(h, "e2e-move-f") {
				return false, strings.Join(held, ", ")
			}
		}
		return true, strings.Join(held, ", ")
	})

	// The move: within the interval of the refresh that saw the fillers go,
	// plus the time to allocate the new claim.
	moved := waitForAssignment(t, a, 3*moveInterval+3*time.Minute, "A moved to card "+p, func(g *v1alpha1.GPUAssignment) bool {
		for _, c := range g.Status.Conditions {
			if c.Type == v1alpha1.ConditionMoving && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonReservationMoved {
				return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Card == p
			}
		}
		return false
	})
	newClaim := getClaim(t, ns, moved.Status.ClaimName)
	if moved.Status.ClaimName != a.Status.ClaimName || newClaim.UID == aClaim.UID {
		t.Errorf("A's claim after the move: %s (UID %s), want %s made again (old UID %s)", moved.Status.ClaimName, newClaim.UID, a.Status.ClaimName, aClaim.UID)
	}
	if !moved.Status.ExpiresAt.Equal(a.Status.ExpiresAt) {
		t.Errorf("A's expiry %s after the move, want it unchanged at %s", moved.Status.ExpiresAt, a.Status.ExpiresAt)
	}
	wantPreferredOn(t, moved, p)
	if events := eventsWithReason(t, ns, "ReservationMoved"); len(events) == 0 ||
		!strings.Contains(strings.Join(events, "\n"), fmt.Sprintf("moved from card %s to card %s", q, p)) {
		t.Errorf("ReservationMoved events %v, want one from card %s to card %s", events, q, p)
	}
	t.Logf("A moved from %s (device %s) to %s (device %s)", q, a.Status.Device, p, moved.Status.Device)

	// B untouched, its pod still running.
	if c := getClaim(t, ns, b.Status.ClaimName); c.UID != bClaim.UID || allocatedDevice(c) != allocatedDevice(bClaim) || !reservedForUID(c, running.UID) {
		t.Errorf("B's claim changed: UID %s (was %s), device %s (was %s)", c.UID, bClaim.UID, allocatedDevice(c), allocatedDevice(bClaim))
	}
	var now corev1.Pod
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(pod), &now); err != nil {
		t.Fatalf("get consumer pod: %v", err)
	}
	restarts := func(pd *corev1.Pod) int32 {
		if len(pd.Status.ContainerStatuses) == 0 {
			return 0
		}
		return pd.Status.ContainerStatuses[0].RestartCount
	}
	if now.UID != running.UID || now.Status.Phase != corev1.PodRunning || restarts(&now) != restarts(&running) {
		t.Errorf("consumer pod: UID %s phase %s restarts %d, want %s Running with %d restarts", now.UID, now.Status.Phase, restarts(&now), running.UID, restarts(&running))
	}
	var gotB v1alpha1.GPUAssignment
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(b), &gotB); err != nil {
		t.Fatal(err)
	}
	for _, c := range gotB.Status.Conditions {
		if c.Type == v1alpha1.ConditionMoving {
			t.Errorf("B has a Moving condition %s/%s: %s", c.Status, c.Reason, c.Message)
		}
	}
}
