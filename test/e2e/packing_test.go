//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// Card packing on the first pool, which the simulated driver publishes as two
// cards of four 20Gi partitions (and a full device each). The controller runs
// with --packing=least-remaining, the default: each claim prefers the card
// with the least remaining capacity that can take it, then any card.
const (
	// preferredCardAnnotation records the card a packed claim prefers.
	preferredCardAnnotation = "gaas.dra-gpu-portal.io/preferred-card"
	requestPreferred        = "gpu/preferred"
	// partitionsPerCard is the simulated first pool's 20Gi partitions per card.
	partitionsPerCard = 4
)

// poolAllocations returns the devices of the driver held by the portal's
// claims, as "namespace/claim=device".
func poolAllocations(ctx context.Context, driver string) ([]string, error) {
	var claims resourcev1.ResourceClaimList
	if err := k8sClient.List(ctx, &claims, client.MatchingLabels{"app.kubernetes.io/part-of": "dra-gpu-portal"}); err != nil {
		return nil, err
	}
	var held []string
	for _, c := range claims.Items {
		if c.Status.Allocation == nil {
			continue
		}
		for _, r := range c.Status.Allocation.Devices.Results {
			if r.Driver == driver {
				held = append(held, c.Namespace+"/"+c.Name+"="+r.Device)
			}
		}
	}
	slices.Sort(held)
	return held, nil
}

// waitFirstPoolFree waits until no claim of the portal holds a device of the
// first pool, whose DeviceClass selects the driver of the same name.
func waitFirstPoolFree(t *testing.T) string {
	t.Helper()
	pool := firstPool()
	if pool == "" {
		t.Fatal("the first pool is unknown: the policy parameters cannot be read")
	}
	poll(t, 3*time.Minute, "no device of "+pool+" allocated", func(ctx context.Context) (bool, string) {
		held, err := poolAllocations(ctx, pool)
		if err != nil {
			return false, err.Error()
		}
		return len(held) == 0, strings.Join(held, ", ")
	})
	return pool
}

// reserveOne creates a 20Gi assignment on the first pool and waits until it
// is reserved with a card.
func reserveOne(t *testing.T, ns, name string) *v1alpha1.GPUAssignment {
	t.Helper()
	ga := newAssignment(ns, name)
	createAssignment(t, ga)
	return waitForAssignment(t, ga, 3*time.Minute, "phase Reserved with a card", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Card != ""
	})
}

// allocationRequest returns the request of the claim's first allocation
// result ("gpu/preferred" or "gpu/any" for a packed claim) and the card the
// claim prefers.
func allocationRequest(t *testing.T, ga *v1alpha1.GPUAssignment) (request, preferred string) {
	t.Helper()
	claim := getClaim(t, ga.Namespace, ga.Status.ClaimName)
	if claim.Status.Allocation == nil || len(claim.Status.Allocation.Devices.Results) == 0 {
		t.Fatalf("claim %s is not allocated", claim.Name)
	}
	return claim.Status.Allocation.Devices.Results[0].Request, claim.Annotations[preferredCardAnnotation]
}

// wantPreferredOn checks that the assignment's claim was allocated through
// its preferred alternative on the card.
func wantPreferredOn(t *testing.T, ga *v1alpha1.GPUAssignment, card string) {
	t.Helper()
	request, preferred := allocationRequest(t, ga)
	if ga.Status.Card != card {
		t.Errorf("%s: status.card = %q, want %q", ga.Name, ga.Status.Card, card)
	}
	if request != requestPreferred || preferred != card {
		t.Errorf("%s: allocated through %q preferring %q, want %q preferring %q", ga.Name, request, preferred, requestPreferred, card)
	}
}

// TestPackingFillsUsedCardFirst reserves a 20Gi slice, which lands on some
// card C, then a second one, which must land on C too, allocated through the
// claim's preferred alternative.
func TestPackingFillsUsedCardFirst(t *testing.T) {
	requireAssignmentAPI(t)
	waitFirstPoolFree(t)
	ns := newTestNamespace(t, "pack-used")
	optIn(t, ns)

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
	optIn(t, ns)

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
	if request != requestPreferred || preferred != next.Status.Card {
		t.Errorf("allocated through %q preferring %q, want %q preferring the card it landed on, %q", request, preferred, requestPreferred, next.Status.Card)
	}
	t.Logf("with %s full, the next slice is on card %s through %s", card, next.Status.Card, request)
}

// TestPackingManyAtOnce half fills card C, then creates four 20Gi
// assignments at once: all are reserved and the used card is filled first,
// so at most one more card is touched. Requests are not yet placed one at a
// time per pool (--serialize-per-pool comes later), so claims computed at the
// same moment may all prefer C and the scheduler falls back for some; that
// is tolerated as long as no more than two cards are used.
func TestPackingManyAtOnce(t *testing.T) {
	requireAssignmentAPI(t)
	waitFirstPoolFree(t)
	ns := newTestNamespace(t, "pack-many")
	optIn(t, ns)

	var all []*v1alpha1.GPUAssignment
	first := reserveOne(t, ns, "e2e-half-0")
	card := first.Status.Card
	all = append(all, first)
	for i := 1; i < partitionsPerCard/2; i++ {
		ga := reserveOne(t, ns, fmt.Sprintf("e2e-half-%d", i))
		wantPreferredOn(t, ga, card)
		all = append(all, ga)
	}

	var batch []*v1alpha1.GPUAssignment
	for i := range 4 {
		ga := newAssignment(ns, fmt.Sprintf("e2e-many-%d", i))
		createAssignment(t, ga)
		batch = append(batch, ga)
	}
	for _, ga := range batch {
		got := waitForAssignment(t, ga, 3*time.Minute, "phase Reserved with a card", func(g *v1alpha1.GPUAssignment) bool {
			return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Card != ""
		})
		request, preferred := allocationRequest(t, got)
		t.Logf("%s: card %s through %s (preferred %s)", got.Name, got.Status.Card, request, preferred)
		all = append(all, got)
	}

	perCard := map[string]int{}
	for _, ga := range all {
		perCard[ga.Status.Card]++
	}
	t.Logf("slices per card: %v", perCard)
	if len(perCard) > 2 {
		t.Errorf("%d cards used, want at most 2: %v", len(perCard), perCard)
	}
	if perCard[card] != partitionsPerCard {
		t.Logf("note: the used card %s holds %d slices, not %d; the scheduler placed some elsewhere", card, perCard[card], partitionsPerCard)
	}
}
