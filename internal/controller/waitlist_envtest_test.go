package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The waiting list on pool b (Part B): with its 40Gi devices taken, the
// waiters get their places in creation order, the oldest places first when a
// device frees, the status is written only when the place or the message
// changes, the gate
// holds a waiter without a NoCapacity, Queued, NoCapacity flap, and a
// request over quota never joins the list.

// aloneOnPoolB is the end of the NoCapacity message of the only member of
// its list on pool b.
func aloneOnPoolB(what string) string {
	return ": position 1 in the waiting list for " + what + " in pool " + testPoolB + " (best effort)"
}

// waitPlace waits until the reservation waits for capacity at position of
// length, its message saying so, and returns it.
func waitPlace(t *testing.T, ga *v1alpha1.GPUReservation, position, length int32) *v1alpha1.GPUReservation {
	t.Helper()
	text := fmt.Sprintf("position %d in the waiting list for 40Gi in pool %s (best effort)", position, testPoolB)
	return waitForAssignment(t, ga, text, func(g *v1alpha1.GPUReservation) bool {
		w, c := g.Status.Waiting, reservedCondition(g)
		return OnWaitingList(g) && w != nil && w.Position == position && w.Length == length &&
			c != nil && len(c.Message) > len(text) && c.Message[len(c.Message)-len(text):] == text
	})
}

// fillPoolB40 takes pool b's card 1 whole and both 40Gi partitions of card
// 0, and returns the claim of partition 0, whose deletion frees one 40Gi
// device.
func fillPoolB40(t *testing.T, ns string) func() {
	t.Helper()
	requirePoolBFree(t)
	first := blockerClaim(t, ns, "wl-block-0", "gpu-0-partition-0")
	blockerClaim(t, ns, "wl-block-1", "gpu-0-partition-1")
	blockerClaim(t, ns, "wl-block-card-1", "gpu-1-full")
	return func() {
		if err := k8sClient.Delete(testCtx(t), first); err != nil {
			t.Fatalf("delete claim: %v", err)
		}
	}
}

// TestWaitingListOldestFirst: two waiters get positions 1 and 2; a release
// places the first, not the second, and the second moves to position 1 with
// no Queued flap and one NoCapacity event in all. A periodic look that
// changes nothing writes no status (its resourceVersion is unchanged).
func TestWaitingListOldestFirst(t *testing.T) {
	ns := newNamespace(t, true)
	release := fillPoolB40(t, ns)
	w1 := createAssignment(t, ns, "wl-1", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, w1) })
	waitPlace(t, w1, 1, 1)
	w2 := createAssignment(t, ns, "wl-2", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, w2) })
	waitPlace(t, w2, 2, 2)
	// A join does not requeue the others: the first's length follows at its
	// next periodic look.
	waitForAssignmentWithin(t, noCapacityRequeue+waitTimeout, w1, "the first at 1 of 2", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Waiting != nil && g.Status.Waiting.Length == 2
	})

	// Nothing changes: no status write for a whole periodic look.
	before, err := getAssignment(testCtx(t), w2)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(noCapacityRequeue + 2*time.Second)
	after, err := getAssignment(testCtx(t), w2)
	if err != nil {
		t.Fatal(err)
	}
	if after.ResourceVersion != before.ResourceVersion {
		t.Errorf("the second was written without a change: %s, then %s", describe(before), describe(after))
	}
	queuedBefore := countEvents(t, w2, corev1.EventTypeNormal, eventQueued)

	release()
	waitClaimed(t, w1)
	if g, err := getAssignment(testCtx(t), w2); err != nil {
		t.Fatal(err)
	} else if !OnWaitingList(g) {
		t.Fatalf("the second left the list while the first places: %s", describe(g))
	}
	reserveOn(t, w1, "gpu-0-partition-0")
	waitPlace(t, w2, 1, 1)
	assertNoClaim(t, w2)
	if n := countEvents(t, w2, corev1.EventTypeNormal, eventQueued); n != queuedBefore {
		t.Errorf("Queued events of the second went from %d to %d: the gate flapped its reason", queuedBefore, n)
	}
	if n := countEvents(t, w2, corev1.EventTypeWarning, eventNoCapacity); n != 1 {
		t.Errorf("NoCapacity events of the second = %d, want 1", n)
	}
}

// TestWaitingListYoungerWaits: when a device frees, a younger member, woken
// by the same release, does not take it, whichever of the two runs first:
// it is held for the older one (step 5, waitForOlder) or by the gate. The
// "for an older reservation" wording is asserted deterministically in
// TestWaitForOlder; here only the order is checked.
func TestWaitingListYoungerWaits(t *testing.T) {
	ns := newNamespace(t, true)
	release := fillPoolB40(t, ns)
	w1 := createAssignment(t, ns, "wly-1", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, w1) })
	waitPlace(t, w1, 1, 1)
	young := createAssignment(t, ns, "wly-2", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, young) })
	waitPlace(t, young, 2, 2)

	release()
	waitClaimed(t, w1)
	reserveOn(t, w1, "gpu-0-partition-0")
	waitPlace(t, young, 1, 1)
	assertNoClaim(t, young)
}

// TestWaitingListWakePassesOn (decision 81): a release wakes only the oldest
// member of the pool's waiting lists; when it does not fit (an 80Gi request
// while a 40Gi device frees), it passes the wake to the oldest member after
// it that fits, which places at once, well before its own periodic look
// (noCapacityRequeue): nobody is stranded behind a head that does not fit.
func TestWaitingListWakePassesOn(t *testing.T) {
	ns := newNamespace(t, true)
	release := fillPoolB40(t, ns)
	// Named in queue order too: two creations in one second order by name.
	head := createAssignment(t, ns, "wlp-1-80", time.Hour, onPool(testPoolB, "80Gi"))
	t.Cleanup(func() { releaseAssignment(t, head) })
	waitForAssignment(t, head, "on the waiting list", OnWaitingList)
	next := createAssignment(t, ns, "wlp-2-40", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, next) })
	waitPlace(t, next, 1, 1)

	// Its own periodic look is noCapacityRequeue away: only the wake passed
	// on by the head can place it sooner.
	release()
	waitForAssignmentWithin(t, noCapacityRequeue/3, next, "placed by the wake the head passed on", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation)
	})
	if g, err := getAssignment(testCtx(t), head); err != nil {
		t.Fatal(err)
	} else if !OnWaitingList(g) {
		t.Errorf("the head that does not fit left the list: %s", describe(g))
	}
}

// testNodeReady creates pool b's Node (testNode) until the test ends, its
// Ready condition status.
func testNodeReady(t *testing.T, status corev1.ConditionStatus) {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: testNode}}
	if err := adminClient.Create(testCtx(t), node); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := client.IgnoreNotFound(adminClient.Delete(ctx, node)); err != nil {
			t.Errorf("delete node %s: %v", node.Name, err)
		}
	})
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}
	if err := adminClient.Status().Update(testCtx(t), node); err != nil {
		t.Fatal(err)
	}
}

// strictHeadAndYounger switches pool b to whole cards in strict order, takes
// both its cards with blocker claims, and makes a 2-card head and a younger
// 1-card request wait; it returns the two and the claims of cards 0 and 1.
func strictHeadAndYounger(t *testing.T) (head, young *v1alpha1.GPUReservation, card0, card1 client.Object) {
	t.Helper()
	// Run alone, the test may start before the controller creates the GPUPool.
	waitGPUPool(t, testPoolB, "pool b's GPUPool", func(*v1alpha1.GPUPool) bool { return true })
	wholeCardPoolB(t)
	t.Cleanup(func() { patchPoolSpec(t, testPoolB, map[string]any{"strictOrder": nil}) })
	patchPoolSpec(t, testPoolB, map[string]any{"strictOrder": true})
	ns := newNamespace(t, true)
	card0 = blockerClaim(t, ns, "strict-block-0", "gpu-0-full")
	card1 = blockerClaim(t, ns, "strict-block-1", "gpu-1-full")
	// Named in queue order too: two creations in one second order by name.
	head = createAssignment(t, ns, "strict-1-two", time.Hour, cardsOnPoolB(2))
	t.Cleanup(func() { releaseAssignment(t, head) })
	waitForAssignment(t, head, "on the waiting list", OnWaitingList)
	young = createAssignment(t, ns, "strict-2-one", time.Hour, cardsOnPoolB(1))
	t.Cleanup(func() { releaseAssignment(t, young) })
	waitForAssignment(t, young, "on the waiting list", OnWaitingList)
	return head, young, card0, card1
}

// TestWaitingListStrictOrderNodeNotReady (decision 83, review of #234): the
// cards of a node whose Ready condition is not True do not count for the
// strict order, so a head they alone could hold holds nothing: the younger
// one takes the free card at once.
func TestWaitingListStrictOrderNodeNotReady(t *testing.T) {
	testNodeReady(t, corev1.ConditionUnknown)
	_, young, _, card1 := strictHeadAndYounger(t)
	if err := k8sClient.Delete(testCtx(t), card1); err != nil {
		t.Fatalf("delete claim: %v", err)
	}
	waitClaimed(t, young)
}

// TestWaitingListStrictOrder (decision 83): on pool b in whole cards with
// strict order on and its node Ready, an older 2-card head holds back a
// younger 1-card request while one card is free (the head does not fit it):
// the younger one keeps its place and gets no claim. When the second card
// frees, the head places first and the younger one stays on the list.
func TestWaitingListStrictOrder(t *testing.T) {
	testNodeReady(t, corev1.ConditionTrue)
	head, young, card0, card1 := strictHeadAndYounger(t)

	if err := k8sClient.Delete(testCtx(t), card1); err != nil {
		t.Fatalf("delete claim: %v", err)
	}
	// The wake goes to the head, which holds the younger one back and passes
	// it to nobody; the younger one's own periodic look holds it too. Its
	// message follows to the strict-order reason at the same place
	// (TestWaitingListStrictOrderReasonFollows, TestWaitForOlderStrictMessage).
	time.Sleep(noCapacityRequeue + 2*time.Second)
	if g, err := getAssignment(testCtx(t), young); err != nil {
		t.Fatal(err)
	} else if !OnWaitingList(g) || g.Status.Waiting == nil || g.Status.Waiting.Position != 2 {
		t.Fatalf("the younger one did not wait behind the head with a card free: %s", describe(g))
	}
	assertNoClaim(t, young)

	if err := k8sClient.Delete(testCtx(t), card0); err != nil {
		t.Fatalf("delete claim: %v", err)
	}
	waitClaimed(t, head)
	if g, err := getAssignment(testCtx(t), young); err != nil {
		t.Fatal(err)
	} else if !OnWaitingList(g) {
		t.Errorf("the younger one left the list while the head places: %s", describe(g))
	}
}

// TestWaitingListStrictOrderReasonFollows (review of #245): the younger
// 1-card request joins at place 2 of 2 while both cards are taken and says
// no node has a free card; when one card frees and the 2-card head holds it
// back, its place stays 2 of 2 but its message must follow the new reason
// (strict order), not keep the "No node has 1 free whole card" it had.
func TestWaitingListStrictOrderReasonFollows(t *testing.T) {
	testNodeReady(t, corev1.ConditionTrue)
	_, young, _, card1 := strictHeadAndYounger(t)
	waitForAssignment(t, young, "no free card at 2 of 2", func(g *v1alpha1.GPUReservation) bool {
		c := reservedCondition(g)
		return g.Status.Waiting != nil && g.Status.Waiting.Position == 2 && c != nil &&
			strings.Contains(c.Message, "No node has 1 free whole card")
	})

	if err := k8sClient.Delete(testCtx(t), card1); err != nil {
		t.Fatalf("delete claim: %v", err)
	}
	strict := fmt.Sprintf(pools.StrictOrderMessage, testPoolB)
	waitForAssignmentWithin(t, noCapacityRequeue+waitTimeout, young, "the strict-order reason at 2 of 2",
		func(g *v1alpha1.GPUReservation) bool {
			c := reservedCondition(g)
			return OnWaitingList(g) && g.Status.Waiting != nil && g.Status.Waiting.Position == 2 &&
				c != nil && strings.HasPrefix(c.Message, strict)
		})
	assertNoClaim(t, young)
}

// TestWaitingListNotForQuota: a request over its team's quota while the pool
// is full is refused (Failed, OverQuota) and never gets a place; the list
// is unchanged.
func TestWaitingListNotForQuota(t *testing.T) {
	ns := newNamespace(t, true)
	fillPoolB40(t, ns)
	w1 := createAssignment(t, ns, "wlq-1", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, w1) })
	waitPlace(t, w1, 1, 1)

	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testPoolB, "20Gi"))
	over := createAssignment(t, namespaceOfTeam(t, team), "wlq-over", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, over) })
	if got := waitOverQuota(t, over); got.Status.Waiting != nil {
		t.Errorf("a request over quota has a place: %+v", got.Status.Waiting)
	}
	if g, err := getAssignment(testCtx(t), w1); err != nil {
		t.Fatal(err)
	} else if g.Status.Waiting == nil || *g.Status.Waiting != (v1alpha1.GPUReservationWaiting{Position: 1, Length: 1}) {
		t.Errorf("the list moved for a request over quota: %s", describe(g))
	}
}

// TestWaitingListBoundByTeamQuota (decision 80): a request joins the waiting
// list only while what its team holds in the pool, plus its requests already
// waiting in that list, plus this one, stays within the team's quota (the
// portal's own rule, now the controller's for oc too). The one over is
// refused for good (Failed, OverWaitingLimit) with no place; the members
// keep theirs, and another team still joins.
func TestWaitingListBoundByTeamQuota(t *testing.T) {
	fillPoolB40(t, newNamespace(t, true))
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testPoolB, "80Gi"))
	ns := namespaceOfTeam(t, team)
	w1 := createAssignment(t, ns, "wlt-1", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, w1) })
	waitPlace(t, w1, 1, 1)
	w2 := createAssignment(t, ns, "wlt-2", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, w2) })
	waitPlace(t, w2, 2, 2)

	over := createAssignment(t, ns, "wlt-3", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, over) })
	if got := waitRefused(t, over, v1alpha1.ReasonOverWaitingLimit, "team "+team, "80Gi of 80Gi", "120Gi"); got.Status.Waiting != nil {
		t.Errorf("a request over the waiting limit has a place: %+v", got.Status.Waiting)
	}
	stayOnList(t, "the members keep their places", w1, w2)

	other := createAssignment(t, newNamespace(t, true), "wlt-other", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, other) })
	waitPlace(t, other, 3, 3)
}

// TestWaitingListCountPerTeam (decision 80): with waitingPerTeam 1, a team
// without a quota has at most one request on the pool's waiting lists; the
// second is refused for good (OverWaitingLimit) with a message that does not
// show the settings key.
func TestWaitingListCountPerTeam(t *testing.T) {
	fillPoolB40(t, newNamespace(t, true))
	setWaitingPerTeam(t, "1", 1)
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testPoolB, ""))
	ns := namespaceOfTeam(t, team)
	w1 := createAssignment(t, ns, "wlc-1", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, w1) })
	waitPlace(t, w1, 1, 1)
	over := createAssignment(t, ns, "wlc-2", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, over) })
	waitRefused(t, over, v1alpha1.ReasonOverWaitingLimit, "team "+team, "already has 1 request waiting")
	stayOnList(t, "the member keeps its place", w1)
}

// TestWaitingListMemberNotJudgedAgain (decision 80, review of #224): a
// request that had a place on a waiting list is never judged by the bound
// again, even after it left the list for a while (here its namespace's level
// label removed and put back) and the bound was lowered meanwhile: both
// members come back to the list, neither is refused.
func TestWaitingListMemberNotJudgedAgain(t *testing.T) {
	fillPoolB40(t, newNamespace(t, true))
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testPoolB, ""))
	w1 := createAssignment(t, namespaceOfTeam(t, team), "wlj-1", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, w1) })
	waitPlace(t, w1, 1, 1)
	ns := namespaceOfTeam(t, team)
	w2 := createAssignment(t, ns, "wlj-2", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, w2) })
	// No fixed place: created in the same second, the two order by their
	// random namespaces' names.
	waitForAssignment(t, w2, "on the waiting list", OnWaitingList)

	// The second's namespace loses its level and gets it back while the
	// first stays on the list and the bound is lowered to one.
	setWaitingPerTeam(t, "1", 1)
	labelNamespace(t, ns, map[string]string{testTeamLabel: team})
	waitForAssignment(t, w2, "off the list without a level", func(g *v1alpha1.GPUReservation) bool { return !OnWaitingList(g) })
	labelNamespace(t, ns, map[string]string{testTeamLabel: team, testLevelLabel: testLevel})
	got := waitForAssignment(t, w2, "back on the list, or refused", func(g *v1alpha1.GPUReservation) bool {
		return OnWaitingList(g) || g.Status.Phase == v1alpha1.PhaseFailed
	})
	if !OnWaitingList(got) {
		t.Fatalf("a former member was judged again: %s", describe(got))
	}
	stayOnList(t, "both keep a place", w1, w2)
}

// setWaitingPerTeam sets waitingPerTeam until the test ends and waits until
// the controller reads it; the cleanup waits for the default.
func setWaitingPerTeam(t *testing.T, value string, want int) {
	t.Helper()
	t.Cleanup(func() {
		eventually(t, waitTimeout, "the controller reads no waiting limit", func(context.Context) (bool, string) {
			got := testReconciler.teamPublisher.Settings().WaitingPerTeam
			return got == 0, fmt.Sprint(got)
		})
	})
	setParamKey(t, reservation.ParamWaitingPerTeam, value)
	eventually(t, waitTimeout, "the controller reads waitingPerTeam "+value, func(context.Context) (bool, string) {
		got := testReconciler.teamPublisher.Settings().WaitingPerTeam
		return got == want, fmt.Sprint(got)
	})
}

// waitKeptPlace waits until the reservation is still a member of the waiting
// list at position of length while its pool publishes no 40Gi device, its
// message msg before the place.
func waitKeptPlace(t *testing.T, ga *v1alpha1.GPUReservation, msg string, position, length int32) {
	t.Helper()
	want := withPlace(msg,
		fmt.Sprintf("position %d in the waiting list for 40Gi in pool %s (best effort)", position, testPoolB))
	waitForAssignment(t, ga, want, func(g *v1alpha1.GPUReservation) bool {
		w, c := g.Status.Waiting, reservedCondition(g)
		return OnWaitingList(g) && w != nil && w.Position == position && w.Length == length &&
			c != nil && c.Message == want
	})
}

// stayOnList checks for a few seconds that every reservation stays a member
// of its waiting list.
func stayOnList(t *testing.T, what string, gas ...*v1alpha1.GPUReservation) {
	t.Helper()
	consistently(t, 3*time.Second, what, func(ctx context.Context) string {
		for _, ga := range gas {
			g, err := getAssignment(ctx, ga)
			if err != nil {
				return err.Error()
			}
			if !OnWaitingList(g) {
				return describe(g)
			}
		}
		return ""
	})
}

// TestWaitingListSurvivesNodeLoss (decision 57): when the pool's GPU node
// goes (its slices deleted), the members of the waiting list stay Pending
// NoCapacity at their places, never Failed, with a message saying the pool
// publishes no such device at the moment; a device freed meanwhile goes,
// once the node is back, to the oldest member.
func TestWaitingListSurvivesNodeLoss(t *testing.T) {
	ns := newNamespace(t, true)
	release := fillPoolB40(t, ns)
	w1 := createAssignment(t, ns, "wln-1", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, w1) })
	waitPlace(t, w1, 1, 1)
	w2 := createAssignment(t, ns, "wln-2", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, w2) })
	waitPlace(t, w2, 2, 2)

	emptyPoolB(t)
	stayOnList(t, "node away: both keep their places", w1, w2)
	// Nothing published: no list of sizes in the message.
	away := "Pool " + testPoolB + " has no device of this size online at the moment. No 40Gi device is published " +
		"(a GPU node down or restarting, or its cards re-cut); the reservation keeps its place and waits until " +
		"the driver publishes one again, and its time runs while it waits"
	waitKeptPlace(t, w1, away, 1, 2)
	waitKeptPlace(t, w2, away, 2, 2)
	release() // a 40Gi device frees while the node is away
	stayOnList(t, "node away, a device freed: both keep their places", w1, w2)
	assertNoClaim(t, w1)

	// The node is back with one free 40Gi device: the oldest takes it.
	for _, s := range poolBSlices() {
		if err := k8sClient.Create(testCtx(t), s); err != nil {
			t.Fatal(err)
		}
	}
	waitClaimed(t, w1)
	reserveOn(t, w1, "gpu-0-partition-0")
	waitPlace(t, w2, 1, 1)
	assertNoClaim(t, w2)
}

// TestWaitingListSurvivesSizeGone (decision 57): a member of the waiting list
// whose size the pool no longer publishes while it publishes others (a re-cut,
// or the node with that size down) keeps its place: its size was offered when
// it joined, so it is never failed UnknownSize. Its message names the sizes
// the pool publishes now, for a re-cut that is for good.
func TestWaitingListSurvivesSizeGone(t *testing.T) {
	ns := newNamespace(t, true)
	fillPoolB40(t, ns)
	w1 := createAssignment(t, ns, "wls-1", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, w1) })
	waitPlace(t, w1, 1, 1)

	recut := testSlice(testDriverB, "node-recut", testDevice("gpu-9-full", testModelB, "GPU-B-9", "80Gi"))
	emptyPoolB(t, recut)
	if err := k8sClient.Create(testCtx(t), recut); err != nil {
		t.Fatal(err)
	}
	waitGPUPool(t, testPoolB, "pool b offers only 80Gi", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, "80Gi") })
	stayOnList(t, "40Gi no longer published: kept on the list", w1)
	waitKeptPlace(t, w1, "Pool "+testPoolB+" has no device of this size online at the moment. No 40Gi device is published "+
		"(a GPU node down or restarting, or its cards re-cut); the reservation keeps its place and waits until "+
		"the driver publishes one again, and its time runs while it waits. Sizes published now: 80Gi; "+
		"if the cards were re-cut for good, delete it and request one of those", 1, 1)
	assertNoClaim(t, w1)
}

// waitForAssignmentWithin is waitForAssignment with its own timeout.
func waitForAssignmentWithin(t *testing.T, timeout time.Duration, ga *v1alpha1.GPUReservation, what string,
	check func(*v1alpha1.GPUReservation) bool) {
	t.Helper()
	eventually(t, timeout, ga.Name+": "+what, func(ctx context.Context) (bool, string) {
		g, err := getAssignment(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return check(g), describe(g)
	})
}
