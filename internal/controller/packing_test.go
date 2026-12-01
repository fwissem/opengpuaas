package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// Card packing on pool b, whose two cards (see createDeviceClasses) each
// hold two 40Gi partitions. The tests play the scheduler: they allocate the
// claim through the alternative the scheduler would take.

// placementCount returns the value of opengpuaas_placements_total for the
// pool and result.
func placementCount(t *testing.T, pool, result string) float64 {
	t.Helper()
	f := gather(t)[metricPlacements]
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

func labelValue(m *dto.Metric, name string) string {
	for _, l := range m.GetLabel() {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}

// waitPackedClaim waits for the assignment's claim and checks that it
// prefers card.
func waitPackedClaim(t *testing.T, ga *v1alpha1.GPUReservation, card string) *resourcev1.ResourceClaim {
	t.Helper()
	waitForAssignment(t, ga, "phase Pending with a claim", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
	})
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatalf("get claim: %v", err)
	}
	wantPackedClaim(t, claim, testPoolB, testDriverB, "40Gi", card)
	return claim
}

// reserveThrough takes the assignment to Reserved on the device, allocated
// through the named alternative, and returns it.
func reserveThrough(t *testing.T, ga *v1alpha1.GPUReservation, device, alternative string) *v1alpha1.GPUReservation {
	t.Helper()
	pod := waitForPod(t, ga)
	allocateThrough(t, ga, pod, testDriverB, testSlicePool, device, alternative)
	waitForPodGone(t, ga)
	removeEntry(t, ga, pod.UID)
	got := waitForAssignment(t, ga, "phase Reserved with a card", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Card != ""
	})
	waitForEvent(t, ga, corev1.EventTypeNormal, eventReserved)
	return got
}

// TestPackingPrefersUsedCard: with one 40Gi partition of card 0 taken, the
// claim of a 40Gi assignment prefers card 0 (the card with the least
// remaining capacity that fits) and, allocated there as the scheduler would
// through "preferred", records no fallback.
func TestPackingPrefersUsedCard(t *testing.T) {
	requirePoolBFree(t)
	ns := newNamespace(t, true)
	blockerClaim(t, ns, "used", "gpu-0-partition-0")
	preferredBefore := placementCount(t, testPoolB, placementPreferred)

	ga := createAssignment(t, ns, "packed", time.Hour, onPool(testPoolB, "40Gi"))
	// Released even when the test fails: the next tests need pool b free.
	t.Cleanup(func() { releaseAssignment(t, ga) })
	waitPackedClaim(t, ga, testCardB)
	got := reserveThrough(t, ga, "gpu-0-partition-1", SubRequestPreferred)
	if got.Status.Card != testCardB {
		t.Errorf("status.card = %q, want %q", got.Status.Card, testCardB)
	}
	if n, err := eventCount(testCtx(t), ga, corev1.EventTypeNormal, eventPlacementFallback); err != nil || n != 0 {
		t.Errorf("%s events = %d (%v), want none", eventPlacementFallback, n, err)
	}
	if after := placementCount(t, testPoolB, placementPreferred); after <= preferredBefore {
		t.Errorf("%s{result=preferred} = %v, want more than %v (other tests may add to it)", metricPlacements, after, preferredBefore)
	}
}

// TestPackingFallback: with card 0 full, the claim prefers card 1, the only
// card that fits. When card 1 is taken before the scheduler places the
// claim and card 0 frees up, the scheduler allocates through "any" on card
// 0, and the controller records the fallback in an event and the metric.
func TestPackingFallback(t *testing.T) {
	requirePoolBFree(t)
	ns := newNamespace(t, true)
	full := blockerClaim(t, ns, "card-0-full", "gpu-0-full")
	fallbackBefore := placementCount(t, testPoolB, placementFallback)

	ga := createAssignment(t, ns, "falls-back", time.Hour, onPool(testPoolB, "40Gi"))
	// Released even when the test fails: the next tests need pool b free.
	t.Cleanup(func() { releaseAssignment(t, ga) })
	waitPackedClaim(t, ga, testCardB1)

	// The cards change places before the claim is scheduled.
	blockerClaim(t, ns, "card-1-full", "gpu-1-full")
	if err := k8sClient.Delete(testCtx(t), full); err != nil {
		t.Fatalf("delete claim: %v", err)
	}
	got := reserveThrough(t, ga, "gpu-0-partition-0", SubRequestAny)
	if got.Status.Card != testCardB {
		t.Errorf("status.card = %q, want %q", got.Status.Card, testCardB)
	}
	waitForEvent(t, ga, corev1.EventTypeNormal, eventPlacementFallback)
	if after := placementCount(t, testPoolB, placementFallback); after <= fallbackBefore {
		t.Errorf("%s{result=fallback} = %v, want more than %v", metricPlacements, after, fallbackBefore)
	}
}

// TestPackingNoneKeepsExactClaim: with --packing=none, and when no card can
// be preferred because its devices lack the card attribute, the claim keeps
// the exact request.
func TestPackingNoneKeepsExactClaim(t *testing.T) {
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUReservationSpec{Pool: testPoolB, Memory: resource.MustParse("40Gi")},
	}
	class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: testPoolB}}
	pool := &inventory.Pool{Name: testPoolB, Cards: []inventory.Card{{
		ID: "node/gpu-0", Attribute: testCardB,
		Sizes: []inventory.Size{{Memory: resource.MustParse("40Gi"), Total: 2, Free: 2}},
	}}}
	want := buildClaim(ga, testPoolB, testDriverB, nil)
	ctx := context.Background()

	off := &GPUReservationReconciler{cfg: Config{Packing: PackingNone, CardAttribute: testCardAttribute}}
	if got, card := off.place(ctx, ga, class, pool, want); got != want || card != "" {
		t.Errorf("packing none: place = %+v, %q; want the exact claim", got.Spec, card)
	}

	on := &GPUReservationReconciler{cfg: Config{Packing: PackingLeastRemaining, CardAttribute: testCardAttribute}}
	got, card := on.place(ctx, ga, class, pool, want)
	if card != testCardB || len(got.Spec.Devices.Requests[0].FirstAvailable) != 2 {
		t.Errorf("packing least-remaining: place = %+v, %q; want alternatives preferring %s", got.Spec, card, testCardB)
	}

	pool.Cards[0].Attribute = ""
	if got, card := on.place(ctx, ga, class, pool, want); got != want || card != "" {
		t.Errorf("card without attribute: place = %+v, %q; want the exact claim", got.Spec, card)
	}
	pool.Cards[0].Sizes[0].Free = 0
	if got, card := on.place(ctx, ga, class, pool, want); got != want || card != "" {
		t.Errorf("no card fits: place = %+v, %q; want the exact claim", got.Spec, card)
	}
}

// TestPackedClaimFoundByName: a packed claim the controller created, found
// again by name (as after a restart), is accepted as the assignment's claim
// even when the inventory would now prefer another card.
func TestPackedClaimFoundByName(t *testing.T) {
	requirePoolBFree(t)
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "found", time.Hour, onPool(testPoolB, "40Gi"))
	// Released even when the test fails: the next tests need pool b free.
	t.Cleanup(func() { releaseAssignment(t, ga) })
	waitPackedClaim(t, ga, testCardB)
	// Card 0 fills up: a new claim would prefer card 1.
	blockerClaim(t, ns, "fills-card-0", "gpu-0-full")
	// Deleting the allocation pod requeues the assignment, which verifies
	// the claim found by name before making a new pod for it.
	pod := waitForPod(t, ga)
	if err := k8sClient.Delete(testCtx(t), pod); err != nil {
		t.Fatalf("delete allocation pod: %v", err)
	}
	eventually(t, waitTimeout, "a new allocation pod", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		err := k8sClient.Get(ctx, podKey(ga), &cur)
		return err == nil && cur.UID != pod.UID, fmt.Sprint(err)
	})
	got, err := getAssignment(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhasePending || hasCondition(got, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNameConflict) {
		t.Errorf("after the new pod: %s, want Pending without NameConflict", describe(got))
	}
	var claim resourcev1.ResourceClaim
	if err := k8sClient.Get(testCtx(t), client.ObjectKey{Namespace: ns, Name: ClaimName(ga.Name)}, &claim); err != nil {
		t.Fatal(err)
	}
	if claim.Annotations[AnnotationPreferredCard] != testCardB {
		t.Errorf("claim prefers %q, want it unchanged (%s)", claim.Annotations[AnnotationPreferredCard], testCardB)
	}
}
