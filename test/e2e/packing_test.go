//go:build e2e && dynamic

package e2e

import (
	"fmt"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Dynamic MIG only (decision 26): on static MIG the layout is fixed and
// nothing is packed (static_test.go).
//
// Card packing on the first pool, which the simulated driver publishes as two
// cards of four 20Gi partitions (and a full device each). The controller runs
// with --packing=least-remaining, the default: each claim prefers the card
// with the least remaining capacity that can take it, then any card. With
// --position-preference=true (an overlay; deploy/base sets false) it prefers
// first, on that card, the lowest free partition (alternative "position"),
// so a claim honoured on its card was allocated through "gpu/position" or
// "gpu/preferred", whichever the setting.
const (
	// preferredPositionAnnotation records the position a claim prefers.
	preferredPositionAnnotation = "opengpuaas.io/preferred-position"
	requestPreferred            = "gpu/preferred"
	requestPosition             = "gpu/position"
	// partitionsPerCard is the simulated first pool's 20Gi partitions per card.
	partitionsPerCard = 4
)

// allocationRequest returns the request of the claim's first allocation
// result ("gpu/preferred" or "gpu/any" for a packed claim) and the card the
// claim prefers.
func allocationRequest(t *testing.T, ga *v1alpha1.GPUReservation) (request, preferred string) {
	t.Helper()
	claim := getClaim(t, ga.Namespace, ga.Status.ClaimName)
	if claim.Status.Allocation == nil || len(claim.Status.Allocation.Devices.Results) == 0 {
		t.Fatalf("claim %s is not allocated", claim.Name)
	}
	return claim.Status.Allocation.Devices.Results[0].Request, claim.Annotations[preferredCardAnnotation]
}

// onPreferredCard reports whether a claim was allocated through an
// alternative that names its preferred card: "position" or "preferred".
func onPreferredCard(request string) bool {
	return request == requestPreferred || request == requestPosition
}

// wantPreferredOn checks that the assignment's claim was allocated through
// its position or preferred alternative on the card.
func wantPreferredOn(t *testing.T, ga *v1alpha1.GPUReservation, card string) {
	t.Helper()
	request, preferred := allocationRequest(t, ga)
	if ga.Status.Card != card {
		t.Errorf("%s: status.card = %q, want %q", ga.Name, ga.Status.Card, card)
	}
	if !onPreferredCard(request) || preferred != card {
		t.Errorf("%s: allocated through %q preferring %q, want %q or %q preferring %q", ga.Name, request, preferred, requestPosition, requestPreferred, card)
	}
}

// TestPackingFillsUsedCardFirst reserves a 20Gi slice, which lands on some
// card C, then a second one, which must land on C too, allocated through the
// claim's preferred alternative.
func TestPackingFillsUsedCardFirst(t *testing.T) {
	requireAssignmentAPI(t)
	waitFirstPoolFree(t)
	ns := newTestNamespace(t, "pack-used")
	joinTeam(t, ns)

	first := reserveOne(t, ns, "e2e-pack-1")
	card := first.Status.Card
	t.Logf("first slice on card %s, device %s", card, first.Status.Device)
	second := reserveOne(t, ns, "e2e-pack-2")
	wantPreferredOn(t, second, card)
	t.Logf("second slice on card %s, device %s", second.Status.Card, second.Status.Device)
}

// TestPackingFallsBack fills card C, then reserves one more 20Gi slice: with C
// full, the card the controller prefers is the other card (the one with the
// least remaining capacity among those that fit), so the slice lands there,
// still through the preferred alternative. The scheduler's fallback to "any"
// is covered by the envtest suite (TestPackingFallback).
func TestPackingFallsBack(t *testing.T) {
	requireAssignmentAPI(t)
	waitFirstPoolFree(t)
	ns := newTestNamespace(t, "pack-full")
	joinTeam(t, ns)

	first := reserveOne(t, ns, "e2e-fill-0")
	card := first.Status.Card
	for i := 1; i < partitionsPerCard; i++ {
		ga := reserveOne(t, ns, fmt.Sprintf("e2e-fill-%d", i))
		wantPreferredOn(t, ga, card)
	}
	t.Logf("card %s holds %d slices", card, partitionsPerCard)

	next := reserveOne(t, ns, "e2e-next-card")
	request, preferred := allocationRequest(t, next)
	if next.Status.Card == card {
		t.Errorf("status.card = %q: the slice landed on the full card", next.Status.Card)
	}
	if !onPreferredCard(request) || preferred != next.Status.Card {
		t.Errorf("allocated through %q preferring %q, want %q or %q preferring the card it landed on, %q", request, preferred, requestPosition, requestPreferred, next.Status.Card)
	}
	t.Logf("with %s full, the next slice is on card %s through %s", card, next.Status.Card, request)
}

// TestPackingManyAtOnce puts one slice on card C, then creates three 20Gi
// assignments at once. The controller places the requests of a pool one at
// a time (--serialize-per-pool, on by default), so each claim is made after
// the previous one is reserved and prefers C, the card with the least
// remaining capacity, until C is full: C holds four slices, so the three all
// land there, through the claim's preferred alternative, and the scheduler
// never falls back (no PlacementFallback event).
func TestPackingManyAtOnce(t *testing.T) {
	requireAssignmentAPI(t)
	waitFirstPoolFree(t)
	ns := newTestNamespace(t, "pack-many")
	joinTeam(t, ns)

	first := reserveOne(t, ns, "e2e-many-0")
	card := first.Status.Card
	t.Logf("first slice on card %s, device %s", card, first.Status.Device)

	var batch []*v1alpha1.GPUReservation
	for i := 1; i < partitionsPerCard; i++ {
		ga := newAssignment(ns, fmt.Sprintf("e2e-many-%d", i))
		createAssignment(t, ga)
		batch = append(batch, ga)
	}
	for _, ga := range batch {
		got := waitForAssignment(t, ga, 3*time.Minute, "phase Reserved with a card", func(g *v1alpha1.GPUReservation) bool {
			return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Card != ""
		})
		request, preferred := allocationRequest(t, got)
		t.Logf("%s: card %s through %s (preferred %s)", got.Name, got.Status.Card, request, preferred)
		wantPreferredOn(t, got, card)
	}
	if fallbacks := eventsWithReason(t, ns, "PlacementFallback"); len(fallbacks) > 0 {
		t.Errorf("PlacementFallback events: %v, want none", fallbacks)
	}
}

// TestQueuedThenReservedPacked creates two 20Gi assignments together on the
// empty first pool (queuedThenReserved: the second is queued behind the
// first's placement, both end Reserved); the second lands on the first's
// card, through its preferred alternative.
func TestQueuedThenReservedPacked(t *testing.T) {
	first, second := queuedThenReserved(t, "queued-packed")
	wantPreferredOn(t, second, first.Status.Card)
}
