package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Whole-card pools (docs/architecture.md section 5): pool b's two cards are
// on one node (poolBSlices), so switching pool b to WholeCard gives a pool
// of two whole cards of 80Gi.

// wholeCardPoolB switches pool b to whole cards until the test ends, once
// no claim holds a device of it, and waits until its GPUPool says two cards
// per node.
func wholeCardPoolB(t *testing.T) {
	t.Helper()
	requirePoolBFree(t)
	switchPoolBToWholeCards(t)
}

// switchPoolBToWholeCards switches pool b to whole cards until the test
// ends, whatever it holds.
func switchPoolBToWholeCards(t *testing.T) {
	t.Helper()
	// The controller may not have made it yet: at the start of the suite, or
	// after a test that deletes it.
	waitGPUPool(t, testPoolB, "GPUPool created", func(*v1alpha1.GPUPool) bool { return true })
	t.Cleanup(func() { patchPoolSpec(t, testPoolB, map[string]any{"mode": string(v1alpha1.PoolModeSliced)}) })
	patchPoolSpec(t, testPoolB, map[string]any{"mode": string(v1alpha1.PoolModeWholeCard)})
	waitGPUPool(t, testPoolB, "pool b in whole cards, two per node", func(gp *v1alpha1.GPUPool) bool {
		return gp.Spec.Mode == v1alpha1.PoolModeWholeCard && gp.Status.CardsPerNode == 2
	})
}

// cardsOnPoolB asks for n whole cards of pool b.
func cardsOnPoolB(n int32) func(*v1alpha1.GPUReservation) {
	return func(g *v1alpha1.GPUReservation) {
		g.Spec.Pool = testPoolB
		wholeCards(n)(g)
	}
}

// reserveCards plays the scheduler for a claim of several devices of pool b
// and takes the reservation to Reserved.
func reserveCards(t *testing.T, ga *v1alpha1.GPUReservation, devices ...string) *v1alpha1.GPUReservation {
	t.Helper()
	pod := waitForPod(t, ga)
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		var results []resourcev1.DeviceRequestAllocationResult
		for _, d := range devices {
			results = append(results, resourcev1.DeviceRequestAllocationResult{
				Request: RequestName, Driver: testDriverB, Pool: testSlicePool, Device: d,
			})
		}
		c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{Results: results}}
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(pod.Name, pod.UID))
	})
	waitForPodGone(t, ga)
	removeEntry(t, ga, pod.UID)
	return waitForAssignment(t, ga, "phase Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
}

// TestWholeCardTooManyCards: more cards than one node of the pool holds is
// refused for good (TooManyCards), without a claim. Admission does not see
// it: the reconciler tests' namespaces are outside the pool policy.
func TestWholeCardTooManyCards(t *testing.T) {
	wholeCardPoolB(t)
	ga := createAssignment(t, newNamespace(t, true), "three-cards", time.Hour, cardsOnPoolB(3))
	waitRefused(t, ga, v1alpha1.ReasonTooManyCards, tooManyCardsMessage(testPoolB, 3, 2))
}

// TestWholeCardNoCapacityWaits: two cards while one is held wait with
// NoCapacity and the most free on one node; the release of the first
// reservation places them, on one claim of two devices, named together.
func TestWholeCardNoCapacityWaits(t *testing.T) {
	wholeCardPoolB(t)
	ns := newNamespace(t, true)
	// spec.cards absent: one card.
	first := createAssignment(t, ns, "one-card", time.Hour, cardsOnPoolB(1), func(g *v1alpha1.GPUReservation) { g.Spec.Cards = nil })
	got := reserveCards(t, first, "gpu-0-full")
	if !slices.Equal(got.Status.Devices, []string{"gpu-0-full"}) || got.Status.Device != "gpu-0-full" {
		t.Errorf("one card: devices %v, device %q", got.Status.Devices, got.Status.Device)
	}

	second := createAssignment(t, ns, "two-cards", time.Hour, cardsOnPoolB(2))
	waitNoCapacity(t, second, strings.TrimSuffix(wholeCardsNoCapacityMessage(testPoolB, 2, 1), ".")+aloneOnPoolB("whole cards"))

	releaseAssignment(t, first)
	waitHeld(t, second)
	claim, err := getClaim(testCtx(t), second)
	if err != nil {
		t.Fatal(err)
	}
	if ex := claim.Spec.Devices.Requests[0].Exactly; ex == nil || ex.Count != 2 {
		t.Errorf("claim request %+v, want an exact request of two devices", claim.Spec.Devices.Requests[0])
	}
	got = reserveCards(t, second, "gpu-1-full", "gpu-0-full")
	if !slices.Equal(got.Status.Devices, []string{"gpu-1-full", "gpu-0-full"}) || got.Status.Device != "gpu-1-full" ||
		got.Status.ResourcePool != testSlicePool {
		t.Errorf("two cards: devices %v, device %q, resource pool %q", got.Status.Devices, got.Status.Device, got.Status.ResourcePool)
	}
	if want := testModelB + " #1 and #2, whole cards"; got.Status.ReadableDevice != want {
		t.Errorf("readable device %q, want %q", got.Status.ReadableDevice, want)
	}
	releaseAssignment(t, second)
}

// TestWholeCardQuotaCountsCards: two cards of 80Gi count 160Gi against the
// team's quota: over a limit of 80Gi, the request is refused (OverQuota).
func TestWholeCardQuotaCountsCards(t *testing.T) {
	serializeOff(t)
	wholeCardPoolB(t)
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testPoolB, "80Gi"))
	ga := createAssignment(t, namespaceOfTeam(t, team), "two-cards-over", time.Hour, cardsOnPoolB(2))
	waitOverQuota(t, ga, "160Gi", "80Gi")
}

// TestPoolModeMismatchUnplaced: a request whose shape does not fit the
// pool's mode fails with PoolModeMismatch before a claim exists; a
// reservation placed before a mode change keeps its device, unflagged (O9).
func TestPoolModeMismatchUnplaced(t *testing.T) {
	requirePoolBFree(t)
	ns := newNamespace(t, true)
	placed := createAssignment(t, ns, "placed-slice", time.Hour, onPool(testPoolB, "40Gi"))
	reserveOn(t, placed, "gpu-0-partition-0")

	switchPoolBToWholeCards(t)
	slice := createAssignment(t, ns, "slice-on-whole", time.Hour, onPool(testPoolB, "40Gi"))
	waitRefused(t, slice, v1alpha1.ReasonPoolModeMismatch, modeMismatchMessage(testPoolB, true))
	cards := createAssignment(t, ns, "cards-on-sliced", time.Hour, wholeCards(1))
	waitRefused(t, cards, v1alpha1.ReasonPoolModeMismatch, modeMismatchMessage(testDeviceClass, false))

	consistently(t, 3*time.Second, "the placed slice stays Reserved", func(ctx context.Context) string {
		g, err := getAssignment(ctx, placed)
		if err != nil {
			return err.Error()
		}
		if g.Status.Phase != v1alpha1.PhaseReserved || g.Status.Device != "gpu-0-partition-0" ||
			!hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved) {
			return describe(g)
		}
		return ""
	})
	releaseAssignment(t, placed)
}

// addOddCardToPoolB publishes, on another node, a card of pool b whose whole
// size is 40Gi, so that pool b's cards differ in memory, until the returned
// func or the test's end removes it.
func addOddCardToPoolB(t *testing.T) func() {
	t.Helper()
	odd := testSlice(testDriverB, "node-x", testDevice("gpu-x", testModelB, "GPU-B-X", "40Gi"))
	odd.Spec.AllNodes, odd.Spec.NodeName = nil, ptr.To("other-node")
	if err := k8sClient.Create(testCtx(t), odd); err != nil {
		t.Fatal(err)
	}
	removed := false
	remove := func() {
		if !removed {
			removed = true
			_ = k8sClient.Delete(context.Background(), odd)
		}
	}
	t.Cleanup(remove)
	return remove
}

// TestWholeCardClaimKeptWhenCardMemoryChanges: a card of another memory
// joining the pool after a whole-card claim was made neither holds the
// reservation back nor fails it: the claim is checked against the card
// memory recorded on it, and the reservation reaches Reserved.
func TestWholeCardClaimKeptWhenCardMemoryChanges(t *testing.T) {
	wholeCardPoolB(t)
	ga := createAssignment(t, newNamespace(t, true), "claim-kept", time.Hour, cardsOnPoolB(1))
	waitHeld(t, ga)
	addOddCardToPoolB(t)
	waitGPUPool(t, testPoolB, "pool b's card memory unknown", func(gp *v1alpha1.GPUPool) bool { return gp.Status.CardMemory == nil })
	got := reserveCards(t, ga, "gpu-0-full")
	if hasCondition(got, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonCardMemoryUnknown) {
		t.Errorf("reserved reservation says CardMemoryUnknown: %s", describe(got))
	}
	releaseAssignment(t, ga)
}

// TestWholeCardQuotaFailsClosed: once the pool's cards differ in memory, a
// held whole card is not counted 0. Outside the pool's lock it is charged
// the largest published size, so a renewal over a lowered limit is held
// (WithinQuota False); under the lock a sliced request waits
// (CardMemoryUnknown) instead of being placed past the limit.
func TestWholeCardQuotaFailsClosed(t *testing.T) {
	serializeOff(t)
	wholeCardPoolB(t)
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testPoolB, "80Gi"))
	ns := namespaceOfTeam(t, team)
	held := createAssignment(t, ns, "held-card", time.Hour, cardsOnPoolB(1))
	reserveCards(t, held, "gpu-0-full")

	addOddCardToPoolB(t)
	waitGPUPool(t, testPoolB, "pool b's card memory unknown", func(gp *v1alpha1.GPUPool) bool { return gp.Status.CardMemory == nil })

	// The renewal path: the limit lowered below the card, then a renewal.
	setTeamPools(t, team, teamPool(testPoolB, "40Gi"))
	before, err := getAssignment(testCtx(t), held)
	if err != nil {
		t.Fatal(err)
	}
	if err := updateAssignment(testCtx(t), held, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatal(err)
	}
	got := waitForAssignment(t, held, "WithinQuota=False/OverQuota, renewal seen", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation &&
			hasCondition(g, v1alpha1.ConditionWithinQuota, metav1.ConditionFalse, v1alpha1.ReasonOverQuota)
	})
	if !got.Status.ExpiresAt.Equal(before.Status.ExpiresAt) {
		t.Errorf("expiresAt moved to %s, want the renewal held at %s", got.Status.ExpiresAt, before.Status.ExpiresAt)
	}

	// The placement path: pool b sliced again, a 40Gi slice of the team.
	patchPoolSpec(t, testPoolB, map[string]any{"mode": string(v1alpha1.PoolModeSliced)})
	slice := createAssignment(t, ns, "slice-past-limit", time.Hour, onPool(testPoolB, "40Gi"))
	waitForAssignment(t, slice, "Pending CardMemoryUnknown", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonCardMemoryUnknown)
	})
	assertNoClaim(t, slice)
	releaseAssignment(t, held)
}

// TestCardMemoryUnknownWaits: a whole-card pool whose cards differ in memory
// cannot count a request of whole cards, so it waits (CardMemoryUnknown)
// without a claim; once the cards agree again it is placed.
func TestCardMemoryUnknownWaits(t *testing.T) {
	serializeOff(t)
	wholeCardPoolB(t)
	removeOdd := addOddCardToPoolB(t)

	ga := createAssignment(t, newNamespace(t, true), "card-memory-unknown", time.Hour, cardsOnPoolB(1))
	got := waitForAssignment(t, ga, "Pending CardMemoryUnknown", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonCardMemoryUnknown)
	})
	if msg := reservedMessage(got); msg != cardMemoryUnknownMessage(testPoolB) {
		t.Errorf("message %q, want %q", msg, cardMemoryUnknownMessage(testPoolB))
	}
	assertNoClaim(t, ga)

	removeOdd()
	waitHeld(t, ga)
	releaseAssignment(t, ga)
}

// TestPolicyPoolMode: gpureservation-pool-policy refuses on CREATE a size
// on a whole-card pool, a card count (or nothing) on a sliced pool, and
// more cards than one node holds; a pool without a GPUPool is left to the
// controller.
func TestPolicyPoolMode(t *testing.T) {
	waitPoolSizes(t)
	wholeCardPoolB(t)
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	create := func(mutate func(*v1alpha1.GPUReservation)) error {
		ga := plainAssignment(ns, "mode", time.Hour)
		mutate(ga)
		return alice.Create(testCtx(t), ga, client.DryRunAll)
	}
	eventually(t, waitTimeout, "a size on the whole-card pool denied", func(context.Context) (bool, string) {
		err := create(onPool(testPoolB, "80Gi"))
		return err != nil && strings.Contains(err.Error(), "takes whole cards"), fmt.Sprint(err)
	})
	for _, tc := range []struct {
		name   string
		mutate func(*v1alpha1.GPUReservation)
		want   string // empty: admitted
	}{
		{"a size on the whole-card pool", onPool(testPoolB, "80Gi"),
			"pool " + testPoolB + " takes whole cards: set spec.cards (1 to 2), not spec.memory"},
		{"cards on the sliced pool", wholeCards(1),
			"pool " + testDeviceClass + " is sliced: set spec.memory to one of its sizes (20Gi, 80Gi), not spec.cards"},
		{"neither on the sliced pool", func(g *v1alpha1.GPUReservation) { g.Spec.Memory = nil },
			"pool " + testDeviceClass + " is sliced: set spec.memory to one of its sizes (20Gi, 80Gi), not spec.cards"},
		{"three cards, two per node", cardsOnPoolB(3),
			"pool " + testPoolB + " has at most 2 cards on one node; 3 cannot be reserved together"},
		{"two cards", cardsOnPoolB(2), ""},
		{"one card by default", func(g *v1alpha1.GPUReservation) { g.Spec.Pool, g.Spec.Memory = testPoolB, nil }, ""},
		{"a size on the sliced pool", onPool(testDeviceClass, "20Gi"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := create(tc.mutate)
			if tc.want == "" {
				wantAllowed(t, tc.name, err)
			} else {
				wantPoolPolicyDenial(t, tc.name, err, tc.want)
			}
		})
	}

	// A pool listed in the parameters without a GPUPool: the controller
	// decides (PoolModeMismatch, TooManyCards).
	const extra = "gpu-extra.example.com"
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := patchParams(ctx, k8sClient, map[string]any{"pools": initialParams["pools"]}); err != nil {
			t.Errorf("restore pools: %v", err)
		}
	})
	if err := patchParams(testCtx(t), k8sClient, map[string]any{"pools": initialParams["pools"] + "," + extra}); err != nil {
		t.Fatal(err)
	}
	eventually(t, waitTimeout, "cards on a pool without a GPUPool admitted", func(context.Context) (bool, string) {
		err := create(func(g *v1alpha1.GPUReservation) { g.Spec.Pool = extra; wholeCards(5)(g) })
		return err == nil, fmt.Sprint(err)
	})
}

// TestPolicyClaimWholeCardCount: controller-restrictions-claims admits the
// controller's exact request of 1 to maxWholeCards devices, and still
// refuses more, a count above one in an alternative, and constraints.
func TestPolicyClaimWholeCardCount(t *testing.T) {
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	on := policyNamespace(t, true, nil)
	wholeClaim := func(n int32) *resourcev1.ResourceClaim {
		ga := fakeAssignment(t, on)
		c := buildWholeCardClaim(ga, testPoolB, testDriverB, "type", *sliceOf("80Gi"))
		c.Spec.Devices.Requests[0].Exactly.Count = int64(n)
		if err := controllerutil.SetControllerReference(ga, c, testScheme); err != nil {
			t.Fatal(err)
		}
		return c
	}
	wantAllowed(t, "two whole cards", controller.Create(ctx, wholeClaim(2), client.DryRunAll))
	wantAllowed(t, "eight whole cards", controller.Create(ctx, wholeClaim(v1alpha1.MaxWholeCards), client.DryRunAll))
	wantDenied(t, "nine whole cards", controller.Create(ctx, wholeClaim(v1alpha1.MaxWholeCards+1), client.DryRunAll),
		"for exactly one device")

	packed := conformingClaim(t, on)
	r := &packed.Spec.Devices.Requests[0]
	sub := resourcev1.DeviceSubRequest{DeviceClassName: testDeviceClass, AllocationMode: resourcev1.DeviceAllocationModeExactCount,
		Count: 2, Selectors: r.Exactly.Selectors}
	preferred, anyCard := sub, sub
	preferred.Name, anyCard.Name = SubRequestPreferred, SubRequestAny
	anyCard.Count = 1
	r.Exactly, r.FirstAvailable = nil, []resourcev1.DeviceSubRequest{preferred, anyCard}
	packed.Annotations = map[string]string{AnnotationPreferredCard: testCardA}
	wantDenied(t, "an alternative of two devices", controller.Create(ctx, packed, client.DryRunAll), "each for exactly one device")

	constrained := wholeClaim(2)
	constrained.Spec.Devices.Constraints = []resourcev1.DeviceConstraint{{
		Requests: []string{RequestName}, MatchAttribute: ptr.To(resourcev1.FullyQualifiedName(testDriverB + "/model")),
	}}
	wantDenied(t, "two whole cards with a constraint", controller.Create(ctx, constrained, client.DryRunAll), "must have no configuration, constraints")
}

// TestPolicyGPUPoolCreateMode: the controller may create a GPUPool only in
// the Sliced mode.
func TestPolicyGPUPoolCreateMode(t *testing.T) {
	controller := clientAs(t, controllerIdentity)
	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: testPoolB},
		Spec: v1alpha1.GPUPoolSpec{DeviceClassName: testPoolB, Enabled: new(true), Default: new(false), Mode: v1alpha1.PoolModeWholeCard}}
	err := controller.Create(testCtx(t), gp, client.DryRunAll)
	if err == nil || !strings.Contains(err.Error(), "may create a GPUPool only for a pool it offers") {
		t.Errorf("controller creating a WholeCard GPUPool: got %v, want the write protection's denial", err)
	}
	// The control: the same object Sliced passes the policy and meets the
	// existing GPUPool, so the mode alone made the refusal.
	gp.Spec.Mode = v1alpha1.PoolModeSliced
	if err := controller.Create(testCtx(t), gp, client.DryRunAll); !apierrors.IsAlreadyExists(err) {
		t.Errorf("controller creating the Sliced GPUPool: got %v, want AlreadyExists", err)
	}
}

// TestPoolModeMismatchRecovers: a request failed for its shape is judged
// again: once the pool's mode is set back, it is placed.
func TestPoolModeMismatchRecovers(t *testing.T) {
	requirePoolBFree(t)
	switchPoolBToWholeCards(t)
	ga := createAssignment(t, newNamespace(t, true), "slice-waits-for-mode", time.Hour, onPool(testPoolB, "40Gi"))
	waitRefused(t, ga, v1alpha1.ReasonPoolModeMismatch, modeMismatchMessage(testPoolB, true))
	patchPoolSpec(t, testPoolB, map[string]any{"mode": string(v1alpha1.PoolModeSliced)})
	waitHeld(t, ga)
	releaseAssignment(t, ga)
}
