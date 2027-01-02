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

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Whole-card pools (docs/architecture.md section 5). The simulated driver's
// third pool (hack/sim-driver, pool C) holds two whole cards of 80Gi on the
// development cluster's single node; its DeviceClass selects full devices
// only.
var wholeCardPool = card.third.name

// requireWholeCardPool fails unless pool C is deployed, and makes it a
// whole-card pool until the test ends (a no-op when it is one already).
func requireWholeCardPool(t *testing.T) {
	t.Helper()
	requireAssignmentAPI(t)
	if !slices.Contains(deployedPools(t), wholeCardPool) {
		t.Fatalf("pool %s is not deployed: the whole-card scenarios need the simulated driver's pool C", wholeCardPool)
	}
	setPoolSpec(t, wholeCardPool, map[string]any{"mode": string(v1alpha1.PoolModeWholeCard)})
	poll(t, 2*time.Minute, fmt.Sprintf("%s in whole cards, %d per node", wholeCardPool, card.third.cards), func(ctx context.Context) (bool, string) {
		var gp v1alpha1.GPUPool
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: wholeCardPool}, &gp); err != nil {
			return false, err.Error()
		}
		return gp.Spec.IsWholeCard() && int(gp.Status.CardsPerNode) == card.third.cards, fmt.Sprintf("mode %q, cardsPerNode %d", gp.Spec.Mode, gp.Status.CardsPerNode)
	})
}

// cardsAssignment asks for n whole cards of pool C.
func cardsAssignment(ns, name string, n int32) *v1alpha1.GPUReservation {
	ga := newAssignment(ns, name)
	ga.Spec.Pool, ga.Spec.Memory, ga.Spec.Cards = wholeCardPool, nil, &n
	return ga
}

// TestWholeCardsOnOneNode: two whole cards land on one node: the
// reservation lists two devices of one resource pool, and the claim's
// allocation carries one node selector naming one node.
func TestWholeCardsOnOneNode(t *testing.T) {
	requireWholeCardPool(t)
	ns := newTestNamespace(t, "whole")
	joinTeam(t, ns)
	got := reserved(t, cardsAssignment(ns, "two-cards", 2))
	if len(got.Status.Devices) != 2 || got.Status.ResourcePool == "" || !strings.HasSuffix(got.Status.ReadableDevice, "whole cards") {
		t.Errorf("devices %v, resource pool %q, readable %q; want two whole cards of one resource pool",
			got.Status.Devices, got.Status.ResourcePool, got.Status.ReadableDevice)
	}
	var claim resourcev1.ResourceClaim
	if err := k8sClient.Get(opCtx(t), client.ObjectKey{Namespace: ns, Name: got.Status.ClaimName}, &claim); err != nil {
		t.Fatalf("get claim: %v", err)
	}
	a := claim.Status.Allocation
	if a == nil || len(a.Devices.Results) != 2 || a.Devices.Results[0].Pool != a.Devices.Results[1].Pool {
		t.Fatalf("allocation %+v, want two devices of one resource pool", a)
	}
	if ns := a.NodeSelector; ns == nil || len(ns.NodeSelectorTerms) != 1 || len(ns.NodeSelectorTerms[0].MatchFields) != 1 ||
		len(ns.NodeSelectorTerms[0].MatchFields[0].Values) != 1 {
		t.Errorf("allocation node selector %+v, want one term naming one node", ns)
	}
}

// TestWholeCardsWaitForANode: with one card held, two cards wait with
// NoCapacity and the most free on one node; the release of the first
// reservation places them.
func TestWholeCardsWaitForANode(t *testing.T) {
	requireWholeCardPool(t)
	ns := newTestNamespace(t, "whole-wait")
	joinTeam(t, ns)
	first := reserved(t, cardsAssignment(ns, "one-card", 1))
	second := cardsAssignment(ns, "two-cards", 2)
	createAssignment(t, second)
	if msg := waitNoCapacity(t, second); !strings.Contains(msg, "the most free on one node is 1") {
		t.Errorf("NoCapacity message %q, want the most free on one node", msg)
	}
	assertNoClaim(t, second)
	deleteAssignment(t, first)
	got := waitReserved(t, second)
	if len(got.Status.Devices) != 2 {
		t.Errorf("devices %v, want two", got.Status.Devices)
	}
}

// TestWholeCardsStrictOrder (decision 83): with pool C in strict order and
// one of its two cards held, a younger 1-card request waits behind an older
// 2-card one, with the strict-order message and no claim, though a card is
// free; the release of the held card places the 2-card request first. Pool C
// is shared: the test runs outside the parallel group and setPoolSpec
// restores spec.strictOrder.
func TestWholeCardsStrictOrder(t *testing.T) {
	requireWholeCardPool(t)
	setPoolSpec(t, wholeCardPool, map[string]any{"strictOrder": true})
	ns := newTestNamespace(t, "whole-strict")
	joinTeam(t, ns)
	first := reserved(t, cardsAssignment(ns, "one-card", 1))
	head := cardsAssignment(ns, "two-cards", 2)
	createAssignment(t, head)
	waitNoCapacity(t, head)
	young := cardsAssignment(ns, "younger-one-card", 1)
	createAssignment(t, young)
	want := "Pool " + wholeCardPool + " serves its waiting list in strict order: an older request for 2 whole cards goes first"
	if msg := waitNoCapacity(t, young); !strings.Contains(msg, want) {
		t.Errorf("NoCapacity message %q, want %q", msg, want)
	}
	assertNoClaim(t, young)
	deleteAssignment(t, first)
	if got := waitReserved(t, head); len(got.Status.Devices) != 2 {
		t.Errorf("devices %v, want two", got.Status.Devices)
	}
	assertNoClaim(t, young)
}

// TestPoolModeRefusesWrongShape: admission refuses a size on the whole-card
// pool, a card count on a sliced pool, and more cards than one node holds,
// each with its message. A real card is one pool: it is sliced for the second
// case, then takes whole cards for the other two.
func TestPoolModeRefusesWrongShape(t *testing.T) {
	ns := newTestNamespace(t, "whole-shape")
	joinTeam(t, ns)
	refused := func(ga *v1alpha1.GPUReservation, want string) {
		t.Helper()
		err := k8sClient.Create(opCtx(t), ga, client.DryRunAll)
		wantPolicyDenial(t, ga.Name, err, want)
		if err != nil && !strings.Contains(err.Error(), poolPolicy) {
			t.Errorf("%s: denied by %v, want %s", ga.Name, err, poolPolicy)
		}
	}
	cards := newAssignment(ns, "cards-on-sliced")
	one := int32(1)
	cards.Spec.Memory, cards.Spec.Cards = nil, &one
	sliced := "pool " + firstPool() + " is sliced: set spec.memory to one of its sizes"
	if card.real {
		// The one pool is sliced first, then takes whole cards.
		requireAssignmentAPI(t)
		setPoolSpec(t, firstPool(), map[string]any{"mode": string(v1alpha1.PoolModeSliced)})
		poll(t, time.Minute, "a card count refused on the sliced pool", func(ctx context.Context) (bool, string) {
			err := k8sClient.Create(ctx, cards.DeepCopy(), client.DryRunAll)
			return err != nil && strings.Contains(err.Error(), sliced), fmt.Sprint(err)
		})
		refused(cards.DeepCopy(), sliced)
	}
	requireWholeCardPool(t)
	slice := newAssignment(ns, "slice-on-whole")
	slice.Spec.Pool, slice.Spec.Memory = wholeCardPool, sliceOf(card.third.slice)
	n := int32(card.third.cards) //nolint:gosec // G115: one or two cards
	refused(slice, fmt.Sprintf("pool %s takes whole cards: set spec.cards (1 to %d), not spec.memory", wholeCardPool, n))
	if !card.real {
		refused(cards, sliced)
	}
	refused(cardsAssignment(ns, "too-many-cards", n+1),
		fmt.Sprintf("pool %s has at most %d cards on one node; %d cannot be reserved together", wholeCardPool, n, n+1))
}

// TestWholeCardQuotaCountsCards: a team quota of 80Gi on pool C takes one
// card (the team's usage is then 80Gi) and refuses one more (OverQuota).
func TestWholeCardQuotaCountsCards(t *testing.T) {
	requireWholeCardPool(t)
	team := newTeam(t, "whole-quota")
	setTeamPools(t, team, quotaPool(wholeCardPool, card.third.slice))
	ns := teamNamespaces(t, team, 1)[0]
	reserved(t, cardsAssignment(ns, "one-card", 1))
	poll(t, 2*time.Minute, "GPUTeam usage "+card.third.slice+" on "+wholeCardPool, func(ctx context.Context) (bool, string) {
		var gt v1alpha1.GPUTeam
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: team}, &gt); err != nil {
			return false, err.Error()
		}
		for _, u := range gt.Status.Usage {
			if u.Pool == wholeCardPool {
				return u.Used.String() == card.third.slice, "used " + u.Used.String()
			}
		}
		return false, fmt.Sprintf("usage %+v", gt.Status.Usage)
	})
	more := cardsAssignment(ns, "one-more", 1)
	createAssignment(t, more)
	waitOverQuota(t, more, card.third.times(2))
}
