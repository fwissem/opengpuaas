//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// Card packing on the first pool, which the simulated driver publishes as two
// cards of four 20Gi partitions (and a full device each). The controller runs
// with --packing=least-remaining, the default: each claim prefers the card
// with the least remaining capacity that can take it, then any card. With
// --position-preference=true (an overlay; deploy/base sets false) it prefers
// first, on that card, the lowest free partition (alternative "position"),
// so a claim honoured on its card was allocated through "gpu/position" or
// "gpu/preferred", whichever the setting.
const (
	// preferredCardAnnotation records the card a packed claim prefers.
	preferredCardAnnotation = "gaas.dra-gpu-portal.io/preferred-card"
	// preferredPositionAnnotation records the position a claim prefers.
	preferredPositionAnnotation = "gaas.dra-gpu-portal.io/preferred-position"
	requestPreferred            = "gpu/preferred"
	requestPosition             = "gpu/position"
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

// onPreferredCard reports whether a claim was allocated through an
// alternative that names its preferred card: "position" or "preferred".
func onPreferredCard(request string) bool {
	return request == requestPreferred || request == requestPosition
}

// wantPreferredOn checks that the assignment's claim was allocated through
// its position or preferred alternative on the card.
func wantPreferredOn(t *testing.T, ga *v1alpha1.GPUAssignment, card string) {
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
	if !onPreferredCard(request) || preferred != next.Status.Card {
		t.Errorf("allocated through %q preferring %q, want %q or %q preferring the card it landed on, %q", request, preferred, requestPosition, requestPreferred, next.Status.Card)
	}
	t.Logf("with %s full, the next slice is on card %s through %s", card, next.Status.Card, request)
}

// eventsWithReason returns the messages of the namespace's events with the
// reason.
func eventsWithReason(t *testing.T, ns, reason string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var list corev1.EventList
	if err := k8sClient.List(ctx, &list, client.InNamespace(ns)); err != nil {
		t.Fatalf("list events of %s: %v", ns, err)
	}
	var out []string
	for _, e := range list.Items {
		if e.Reason == reason {
			out = append(out, e.InvolvedObject.Name+": "+e.Message)
		}
	}
	return out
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
	optIn(t, ns)

	first := reserveOne(t, ns, "e2e-many-0")
	card := first.Status.Card
	t.Logf("first slice on card %s, device %s", card, first.Status.Device)

	var batch []*v1alpha1.GPUAssignment
	for i := 1; i < partitionsPerCard; i++ {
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
		wantPreferredOn(t, got, card)
	}
	if fallbacks := eventsWithReason(t, ns, "PlacementFallback"); len(fallbacks) > 0 {
		t.Errorf("PlacementFallback events: %v, want none", fallbacks)
	}
}

// TestQueuedThenReserved creates two 20Gi assignments together on the empty
// first pool. The second waits for the first's placement (reason Queued)
// unless the first was reserved before the controller looked at the second;
// both end Reserved on the same card, the second through its preferred
// alternative.
func TestQueuedThenReserved(t *testing.T) {
	requireAssignmentAPI(t)
	waitFirstPoolFree(t)
	ns := newTestNamespace(t, "queued")
	optIn(t, ns)

	first, second := newAssignment(ns, "e2e-queue-1"), newAssignment(ns, "e2e-queue-2")
	createAssignment(t, first)
	createAssignment(t, second)

	// Poll fast: the wait lasts as long as one allocation.
	sawQueued := ""
	got := &v1alpha1.GPUAssignment{}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(second), got)
		cancel()
		if err == nil {
			for _, c := range got.Status.Conditions {
				if c.Type == v1alpha1.ConditionReserved && c.Reason == "Queued" && sawQueued == "" {
					sawQueued = c.Message
				}
			}
			if got.Status.Phase == v1alpha1.PhaseReserved && got.Status.Card != "" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s not Reserved within 3m: phase %q, error %v", second.Name, got.Status.Phase, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if sawQueued != "" {
		t.Logf("%s was queued: %s", second.Name, sawQueued)
		if want := "waiting for the placement of " + ns + "/" + first.Name; !strings.HasPrefix(sawQueued, want) {
			t.Errorf("Queued message %q, want it to start with %q", sawQueued, want)
		}
	} else {
		t.Logf("%s was not seen queued: the first was placed before the controller looked at it (events: %v)",
			second.Name, eventsWithReason(t, ns, "Queued"))
	}
	firstGot := waitForAssignment(t, first, 3*time.Minute, "phase Reserved with a card", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Card != ""
	})
	t.Logf("first on card %s, second on card %s", firstGot.Status.Card, got.Status.Card)
	wantPreferredOn(t, got, firstGot.Status.Card)
}
