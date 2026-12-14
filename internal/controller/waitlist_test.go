package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/quota"
)

// The waiting list when a pool is full (Part B): the reservations of a pool
// that wait for capacity, per size (or the pool's whole cards), in creation
// order; the oldest that fits places next.

const waitPool = "wait.example.com"

// waiter is a reservation of waitPool created at second sec that waits for
// capacity: size is a memory ("40Gi") or, with a "cards:" prefix, a number
// of whole cards ("cards:2").
func waiter(name string, sec int, size string) v1alpha1.GPUReservation {
	ga := queueAssignment(name, waitPool, sec, v1alpha1.PhasePending, v1alpha1.ReasonNoCapacity)
	if n, ok := strings.CutPrefix(size, "cards:"); ok {
		ga.Spec.Cards = ptr.To(int32(n[0] - '0'))
		return ga
	}
	ga.Spec.Memory = ptr.To(resource.MustParse(size))
	return ga
}

func ptrs(l []v1alpha1.GPUReservation) []*v1alpha1.GPUReservation {
	out := make([]*v1alpha1.GPUReservation, 0, len(l))
	for i := range l {
		out = append(out, &l[i])
	}
	return out
}

// TestWaitingListMembership: only a Pending reservation of the pool whose
// Reserved condition is NoCapacity, with no claim, none created by this
// process and not being deleted, is on the list; the list is in creation
// order, then namespace, then name.
func TestWaitingListMembership(t *testing.T) {
	in := func(name string, sec int) v1alpha1.GPUReservation { return waiter(name, sec, "40Gi") }
	out := func(name string, phase v1alpha1.GPUReservationPhase, reason string) v1alpha1.GPUReservation {
		ga := queueAssignment(name, waitPool, 0, phase, reason)
		ga.Spec.Memory = ptr.To(resource.MustParse("40Gi"))
		return ga
	}
	all := []v1alpha1.GPUReservation{
		queueAssignment("self", waitPool, 9, v1alpha1.PhasePending, ""),
		in("late", 5),
		in("z-tie", 3), in("a-tie", 3),
		in("first", 1),
		out("queued", v1alpha1.PhasePending, v1alpha1.ReasonQueued),
		out("over-quota", v1alpha1.PhaseFailed, v1alpha1.ReasonOverQuota),
		out("pool-off", v1alpha1.PhasePending, v1alpha1.ReasonPoolDisabled),
		out("unknown-size", v1alpha1.PhaseFailed, v1alpha1.ReasonUnknownSize),
		out("expired", v1alpha1.PhaseExpired, v1alpha1.ReasonNoCapacity),
		in("with-claim", 0),
		in("just-created", 0),
		in("deleting", 0),
	}
	other := waiter("other-pool", 0, "40Gi")
	other.Spec.Pool = "other.example.com"
	all = append(all, other)
	tie := &all[2]
	tie.Namespace = "a-ns" // the namespace breaks a tie before the name
	byName := map[string]*v1alpha1.GPUReservation{}
	for i := range all {
		byName[all[i].Name] = &all[i]
	}
	byName["deleting"].DeletionTimestamp = ptr.To(metav1.Now())
	byName["deleting"].Finalizers = []string{Finalizer}
	claim := queueClaim(byName["with-claim"], false)
	claims := map[types.NamespacedName]*resourcev1.ResourceClaim{{Namespace: claim.Namespace, Name: claim.Name}: claim}
	created := map[types.NamespacedName]createdClaim{{Namespace: "ns", Name: "just-created"}: {uid: "uid-just-created"}}

	v := buildQueueView(byName["self"], waitPool, all, claims, created, queueLimit{})
	if want := []string{"first", "z-tie", "a-tie", "late"}; !slices.Equal(names(v.Capacity), want) {
		t.Errorf("waiting list = %v, want %v", names(v.Capacity), want)
	}
	for _, n := range []string{"queued", "over-quota", "pool-off", "deleting"} {
		if OnWaitingList(byName[n]) {
			t.Errorf("%s is on the waiting list", n)
		}
	}
	if !OnWaitingList(byName["first"]) {
		t.Error("first is not on the waiting list")
	}
}

// TestWaitingPlace: the position counts the members of the same size
// created before; the length counts them all, the reservation included. A
// whole-card pool has one list, whatever the number of cards.
func TestWaitingPlace(t *testing.T) {
	members := ptrs([]v1alpha1.GPUReservation{
		waiter("w1", 1, "40Gi"), waiter("x1", 2, "80Gi"), waiter("w2", 3, "40Gi"), waiter("w4", 9, "40Gi"),
	})
	for _, tt := range []struct {
		name             string
		self             v1alpha1.GPUReservation
		position, length int32
	}{
		{"third of four 40Gi", waiter("w3", 5, "40Gi"), 3, 4},
		{"first of a size", waiter("x0", 0, "80Gi"), 1, 2},
		{"alone in its size", waiter("y1", 0, "20Gi"), 1, 1},
		{"same quantity, other spelling", waiter("w0", 0, "40960Mi"), 1, 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := waitingPlace(&tt.self, members)
			if got.Position != tt.position || got.Length != tt.length {
				t.Errorf("place = %d of %d, want %d of %d", got.Position, got.Length, tt.position, tt.length)
			}
		})
	}
	cards := ptrs([]v1alpha1.GPUReservation{waiter("c2", 1, "cards:2"), waiter("c1", 2, "cards:1")})
	self := waiter("c3", 3, "cards:1")
	if got := waitingPlace(&self, cards); got.Position != 3 || got.Length != 3 {
		t.Errorf("whole cards: place = %d of %d, want 3 of 3", got.Position, got.Length)
	}
}

// TestWaitingMessages: the position, the list and best effort, for a size
// and for whole cards, and the words when a free device goes to an older
// reservation.
func TestWaitingMessages(t *testing.T) {
	slice := waiter("s", 0, "40Gi")
	if got, want := waitingText(&slice, "B", v1alpha1.GPUReservationWaiting{Position: 3, Length: 5}),
		"position 3 in the waiting list for 40Gi in pool B (best effort)"; got != want {
		t.Errorf("slice: %q, want %q", got, want)
	}
	cards := waiter("c", 0, "cards:2")
	if got, want := waitingText(&cards, "C", v1alpha1.GPUReservationWaiting{Position: 1, Length: 2}),
		"position 1 in the waiting list for whole cards in pool C (best effort)"; got != want {
		t.Errorf("whole cards: %q, want %q", got, want)
	}
	if got, want := withPlace("the reservation waits for a release", "position 1"),
		"the reservation waits for a release: position 1"; got != want {
		t.Errorf("withPlace: %q, want %q", got, want)
	}
	if got, want := withPlace("The request waits until cards are released.", "position 1"),
		"The request waits until cards are released: position 1"; got != want {
		t.Errorf("withPlace after a full stop: %q, want %q", got, want)
	}
	if got, want := olderTurnMessage(&slice, "B"),
		"Pool B has a free 40Gi device for an older reservation; the reservation waits for a release"; got != want {
		t.Errorf("older turn, slice: %q, want %q", got, want)
	}
	if got, want := olderTurnMessage(&cards, "C"),
		"Pool C has free whole cards for an older reservation; the reservation waits for a release"; got != want {
		t.Errorf("older turn, whole cards: %q, want %q", got, want)
	}
}

// TestOlderFitting: a request that fits waits for the oldest member of the
// pool's list created before it that fits now; members that do not fit, or
// created after it, do not hold it back.
func TestOlderFitting(t *testing.T) {
	now := time.Unix(1_800_001_000, 0)
	free := func(sizes ...string) func(*v1alpha1.GPUReservation) bool {
		return func(m *v1alpha1.GPUReservation) bool {
			if n, whole := m.Spec.WholeCards(); whole {
				return slices.Contains(sizes, "cards:"+string(rune('0'+n)))
			}
			return slices.Contains(sizes, listName(m))
		}
	}
	for _, tt := range []struct {
		name    string
		members []v1alpha1.GPUReservation
		self    v1alpha1.GPUReservation
		fits    func(*v1alpha1.GPUReservation) bool
		want    string
	}{
		{"an older 40Gi that fits goes first", []v1alpha1.GPUReservation{waiter("old", 1, "40Gi")}, waiter("new", 5, "40Gi"), free("40Gi"), "old"},
		{"an older 80Gi that does not fit holds nothing", []v1alpha1.GPUReservation{waiter("old", 1, "80Gi")}, waiter("new", 5, "40Gi"), free("40Gi"), ""},
		{"an older 80Gi that fits goes before a 40Gi", []v1alpha1.GPUReservation{waiter("old", 1, "80Gi")}, waiter("new", 5, "40Gi"), free("40Gi", "80Gi"), "old"},
		{"a younger one that fits holds nothing", []v1alpha1.GPUReservation{waiter("young", 9, "40Gi")}, waiter("new", 5, "40Gi"), free("40Gi"), ""},
		{"the oldest of several that fit", []v1alpha1.GPUReservation{waiter("a", 1, "20Gi"), waiter("b", 2, "40Gi")}, waiter("new", 5, "40Gi"), free("40Gi", "20Gi"), "a"},
		{"whole cards: a 1-card request goes past a 2-card one that does not fit",
			[]v1alpha1.GPUReservation{waiter("two", 1, "cards:2")}, waiter("one", 5, "cards:1"), free("cards:1"), ""},
		{"whole cards: an older 1-card request that fits goes first",
			[]v1alpha1.GPUReservation{waiter("one", 1, "cards:1")}, waiter("two", 5, "cards:1"), free("cards:1"), "one"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q := &poolQueue{}
			older, skipped := q.olderFitting(&tt.self, ptrs(tt.members), tt.fits, now)
			got := ""
			if older != nil {
				got = older.Name
			}
			if got != tt.want || len(skipped) != 0 {
				t.Errorf("older = %q, skipped %v; want %q, none", got, names(skipped), tt.want)
			}
		})
	}
}

// TestOlderFittingNeverSkipsWithoutOwnTurn: a head whose own reconcile never
// had the turn (it did not run, the gate held the pool, or the device went
// elsewhere first) is never skipped, however old the younger request's first
// look: no clock is started by a younger member.
func TestOlderFittingNeverSkipsWithoutOwnTurn(t *testing.T) {
	start := time.Unix(1_800_001_000, 0)
	head, self := waiter("head", 1, "40Gi"), waiter("next", 5, "40Gi")
	members := ptrs([]v1alpha1.GPUReservation{head})
	fits := func(*v1alpha1.GPUReservation) bool { return true }
	q := &poolQueue{}
	for _, at := range []time.Duration{0, headTurnTTL + time.Second, 2 * time.Hour} {
		if older, skipped := q.olderFitting(&self, members, fits, start.Add(at)); older == nil || len(skipped) != 0 {
			t.Errorf("at +%s: older %v, skipped %v; want the head, none skipped", at, older, names(skipped))
		}
	}
	if len(q.turns) != 0 {
		t.Errorf("a younger member recorded a turn: %v", q.turns)
	}
}

// TestOlderFittingSkipsAStuckHead: a head whose own reconcile had the turn
// and did not place holds the pool for headTurnTTL, then is skipped; it
// stays skipped across releases while the pool is full in between, until it
// places (claimCreated) or leaves the list.
func TestOlderFittingSkipsAStuckHead(t *testing.T) {
	start := time.Unix(1_800_001_000, 0)
	head, self := waiter("stuck", 1, "40Gi"), waiter("next", 5, "40Gi")
	members := ptrs([]v1alpha1.GPUReservation{head})
	fits := func(*v1alpha1.GPUReservation) bool { return true }
	full := func(*v1alpha1.GPUReservation) bool { return false }
	q := newPoolQueues(true, 0).pool(waitPool)
	q.missedOwnTurn(head.UID, start)
	if older, _ := q.olderFitting(&self, members, fits, start.Add(headTurnTTL)); older == nil {
		t.Fatal("the head is skipped at exactly the TTL")
	}
	q.missedOwnTurn(head.UID, start.Add(30*time.Second)) // a second miss keeps the first time
	older, skipped := q.olderFitting(&self, members, fits, start.Add(headTurnTTL+time.Second))
	if older != nil || !slices.Equal(names(skipped), []string{"stuck"}) {
		t.Fatalf("past the TTL: older %v, skipped %v; want none and [stuck]", older, names(skipped))
	}
	// The pool is full again, then two releases: still skipped at once.
	q.olderFitting(&self, members, full, start.Add(5*time.Minute))
	for _, at := range []time.Duration{10 * time.Minute, 20 * time.Minute} {
		if older, skipped := q.olderFitting(&self, members, fits, start.Add(at)); older != nil || len(skipped) != 1 {
			t.Errorf("release at +%s: older %v, skipped %v; want the stuck head skipped", at, older, names(skipped))
		}
	}
	if got := q.turns[head.UID].misses; got != 2 {
		t.Errorf("misses = %d, want 2", got)
	}
	// Placing forgets the record.
	queueTurn{q: q}.claimCreated(&head)
	if _, ok := q.turns[head.UID]; ok {
		t.Error("the record stays after the head placed")
	}
	// A member gone from the list is forgotten; self's own record is kept.
	q.missedOwnTurn(head.UID, start)
	q.missedOwnTurn(self.UID, start)
	q.olderFitting(&self, nil, fits, start.Add(time.Hour))
	if _, ok := q.turns[head.UID]; ok {
		t.Error("the record of a member gone stays")
	}
	if _, ok := q.turns[self.UID]; !ok {
		t.Error("the caller's own record is dropped")
	}
}

// TestWaitForOlder: the placement rule on an inventory under the pool's
// lock. A younger request that fits waits (NoCapacity, "for an older
// reservation", its place, the 5 s recheck) while an older member fits too;
// it goes on when the older does not fit, or was skipped; a member that has
// the turn records it; a member whose place and message are unchanged is not
// touched, and one whose place is unchanged gets the current message.
func TestWaitForOlder(t *testing.T) {
	now := time.Unix(1_800_001_000, 0)
	slices40 := &inventory.Pool{Name: "p", Sizes: []inventory.Size{
		{Memory: resource.MustParse("40Gi"), Total: 2, Free: 1}, {Memory: resource.MustParse("80Gi"), Total: 1},
	}}
	oneCard := &inventory.Pool{Name: "p", Cards: []inventory.Card{
		{Node: "n", WholeDevice: true, Members: []inventory.Device{{Name: "c0", Free: true}}},
		{Node: "n", WholeDevice: true, Members: []inventory.Device{{Name: "c1"}}},
	}}
	run := func(pool *inventory.Pool, self *v1alpha1.GPUReservation, q *poolQueue, members ...v1alpha1.GPUReservation) time.Duration {
		r := &GPUReservationReconciler{recorder: record.NewFakeRecorder(4), warned: &sync.Map{}}
		v := queueView{Capacity: ptrs(members), lim: queueLimit{Now: now}}
		return r.waitForOlder(context.Background(), self, pool, queueTurn{q: q}, v, strictRule{})
	}

	young := queueAssignment("young", waitPool, 9, "", "")
	young.Spec.Memory = ptr.To(resource.MustParse("40Gi"))
	if wait := run(slices40, &young, &poolQueue{}, waiter("old", 1, "40Gi")); wait != olderTurnRecheck {
		t.Fatalf("an older 40Gi fits: wait %s, want %s", wait, olderTurnRecheck)
	}
	want := "Pool p has a free 40Gi device for an older reservation; the reservation waits for a release: " +
		"position 2 in the waiting list for 40Gi in pool p (best effort)"
	if c := reservedCondition(&young); !OnWaitingList(&young) || c.Message != want || *young.Status.Waiting != (v1alpha1.GPUReservationWaiting{Position: 2, Length: 2}) {
		t.Errorf("held: %+v %+v, want %q at 2 of 2", c, young.Status.Waiting, want)
	}
	// Held again with the same place and reason: the condition is untouched,
	// so nothing is written.
	before := *reservedCondition(&young)
	if wait := run(slices40, &young, &poolQueue{}, waiter("old", 1, "40Gi")); wait != olderTurnRecheck || *reservedCondition(&young) != before {
		t.Errorf("held again: wait %s, condition %+v; want it unchanged from %+v", wait, *reservedCondition(&young), before)
	}
	// Same place, but the message is from an earlier reason (review of #245):
	// it follows the current one.
	young.Status.Conditions[0].Message = "No free 40Gi slice: position 2 in the waiting list for 40Gi in pool p (best effort)"
	if wait := run(slices40, &young, &poolQueue{}, waiter("old", 1, "40Gi")); wait != olderTurnRecheck || reservedCondition(&young).Message != want {
		t.Errorf("held with a stale message: wait %s, message %q; want %q", wait, reservedCondition(&young).Message, want)
	}

	fresh := queueAssignment("fresh", waitPool, 9, "", "")
	fresh.Spec.Memory = ptr.To(resource.MustParse("40Gi"))
	if wait := run(slices40, &fresh, &poolQueue{}, waiter("big", 1, "80Gi")); wait != 0 || reservedReason(&fresh) != "" {
		t.Errorf("an older 80Gi does not fit: wait %s, reason %q; want it to go on", wait, reservedReason(&fresh))
	}
	stuck := waiter("stuck", 1, "40Gi")
	q := &poolQueue{}
	q.missedOwnTurn(stuck.UID, now.Add(-2*headTurnTTL))
	if wait := run(slices40, &fresh, q, stuck); wait != 0 || reservedReason(&fresh) != "" {
		t.Errorf("the older one was skipped: wait %s, reason %q; want it to go on", wait, reservedReason(&fresh))
	}

	// A member with the turn records it; nothing is recorded for a new request.
	head := waiter("head", 1, "40Gi")
	q = &poolQueue{}
	if wait := run(slices40, &head, q, waiter("later", 5, "40Gi")); wait != 0 || q.turns[head.UID].misses != 1 {
		t.Errorf("the head with the turn: wait %s, record %+v; want 0 and one miss", wait, q.turns[head.UID])
	}
	if _, ok := q.turns[fresh.UID]; ok {
		t.Error("a new request recorded a turn")
	}

	// Whole cards: a 1-card request goes past an older 2-card one that does
	// not fit, and waits for an older 1-card one that does.
	one := queueAssignment("one", waitPool, 9, "", "")
	one.Spec.Cards = ptr.To(int32(1))
	if wait := run(oneCard, &one, &poolQueue{}, waiter("two", 1, "cards:2")); wait != 0 {
		t.Errorf("an older 2-card request with one card free: wait %s, want 0", wait)
	}
	if wait := run(oneCard, &one, &poolQueue{}, waiter("first", 1, "cards:1")); wait != olderTurnRecheck ||
		!strings.HasPrefix(reservedCondition(&one).Message, "Pool p has free whole cards for an older reservation") {
		t.Errorf("an older 1-card request: wait %s, %+v", wait, reservedCondition(&one))
	}
}

// TestTakeTurnKeepsNoCapacity: a reservation on the waiting list that the
// gate holds keeps its NoCapacity reason, message and place (no flap to
// Queued, no event); a reservation without a capacity verdict goes Queued.
func TestTakeTurnKeepsNoCapacity(t *testing.T) {
	flight := queueAssignment("flight", waitPool, 0, v1alpha1.PhasePending, v1alpha1.ReasonWaitingForAllocation)
	v := queueView{InFlight: []*v1alpha1.GPUReservation{&flight}, Since: map[types.UID]time.Time{}}
	rec := record.NewFakeRecorder(4)
	r := &GPUReservationReconciler{queues: newPoolQueues(true, 0), recorder: rec}

	member := waiter("member", 5, "40Gi")
	member.Status.Conditions[0].Message = "full: position 2 of 2"
	member.Status.Waiting = &v1alpha1.GPUReservationWaiting{Position: 2, Length: 2}
	before := member.DeepCopy()
	if wait := r.takeTurn(context.Background(), &member, waitPool, v); wait <= 0 {
		t.Fatalf("the gate did not hold the member: %s", wait)
	}
	if !equalStatus(before, &member) {
		t.Errorf("status changed under the gate: %+v, want %+v", member.Status, before.Status)
	}
	if len(rec.Events) != 0 {
		t.Errorf("event under the gate: %s", <-rec.Events)
	}

	fresh := queueAssignment("fresh", waitPool, 6, "", "")
	r.takeTurn(context.Background(), &fresh, waitPool, v)
	if reservedReason(&fresh) != v1alpha1.ReasonQueued {
		t.Errorf("a new request under the gate: reason %q, want Queued", reservedReason(&fresh))
	}
}

func equalStatus(a, b *v1alpha1.GPUReservation) bool {
	return a.Status.Phase == b.Status.Phase && reservedReason(a) == reservedReason(b) &&
		a.Status.Conditions[0].Message == b.Status.Conditions[0].Message && *a.Status.Waiting == *b.Status.Waiting
}

// TestWaitersRequeuedOnLeave: only a reservation going from member to
// non-member (placed, refused, deletion started) passes the predicate, and
// it wakes the oldest other member of its pool, gate on or off (decision
// 81); a join or a change of a non-member passes nothing. The gate's own
// watch still wakes only the queued ones; a claim's change wakes both.
func TestWaitersRequeuedOnLeave(t *testing.T) {
	m1, m2 := waiter("m1", 1, "40Gi"), waiter("m2", 2, "40Gi")
	queued := queueAssignment("queued", waitPool, 3, v1alpha1.PhasePending, v1alpha1.ReasonQueued)
	elsewhere := waiter("elsewhere", 0, "40Gi")
	elsewhere.Spec.Pool = "other.example.com"
	all := []v1alpha1.GPUReservation{m1, m2, queued, elsewhere}

	member := waiter("leaving", 0, "40Gi")
	placed := queueAssignment("leaving", waitPool, 0, v1alpha1.PhasePending, v1alpha1.ReasonWaitingForAllocation)
	deleting := member.DeepCopy()
	deleting.DeletionTimestamp = ptr.To(metav1.Now())
	fresh := queueAssignment("leaving", waitPool, 0, "", "")
	reserved := queueAssignment("leaving", waitPool, 0, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	p := leftWaitingListPredicate()
	for _, tt := range []struct {
		name     string
		old, new *v1alpha1.GPUReservation
		want     bool
	}{
		{"placed", &member, &placed, true},
		{"deletion started", &member, deleting, true},
		{"joined", &fresh, &member, false},
		{"a non-member changes", &placed, &reserved, false},
		{"a member stays", &member, member.DeepCopy(), false},
	} {
		if got := p.Update(event.UpdateEvent{ObjectOld: tt.old, ObjectNew: tt.new}); got != tt.want {
			t.Errorf("%s: predicate %v, want %v", tt.name, got, tt.want)
		}
	}
	if p.Create(event.CreateEvent{Object: &member}) || p.Delete(event.DeleteEvent{Object: &member}) {
		t.Error("create and delete must not pass")
	}

	requeued := func(reqs []reconcile.Request) []string {
		var got []string
		for _, req := range reqs {
			got = append(got, req.Name)
		}
		slices.Sort(got)
		return got
	}
	for _, gate := range []bool{true, false} {
		r := &GPUReservationReconciler{client: gateReader{assignments: all}, queues: newPoolQueues(gate, 0)}
		if got, want := requeued(r.waitersForAssignment(context.Background(), &placed)), []string{"m1"}; !slices.Equal(got, want) {
			t.Errorf("gate %v: a leave requeued %v, want %v", gate, got, want)
		}
		var want []string
		if gate {
			want = []string{"queued"}
		}
		if got := requeued(r.queuedForAssignment(context.Background(), &placed)); !slices.Equal(got, want) {
			t.Errorf("gate %v: the gate's watch requeued %v, want %v", gate, got, want)
		}
		claim := buildClaim(&placed, waitPool, waitPool, nil)
		if want = append([]string{"m1"}, want...); !slices.Equal(requeued(r.queuedForClaim(context.Background(), claim)), want) {
			t.Errorf("gate %v: a claim change requeued %v, want %v", gate, requeued(r.queuedForClaim(context.Background(), claim)), want)
		}
	}
}

// TestPoolChangeWakesOnlyTheOldest (decision 81, step 11e security L1): a
// change in a pool wakes one waiting request, the oldest member of the
// pool's waiting lists, and one queued request, the oldest, not every
// waiter: draining a list of n costs O(n) reconciles, not O(n²). The member
// woken is recorded, so that it passes the wake on if it does not place
// (TestNextToWake). A request held by unpublished reservations' quota is
// still woken by a claim released: it is not on the list.
func TestPoolChangeWakesOnlyTheOldest(t *testing.T) {
	var all []v1alpha1.GPUReservation
	for i := 9; i >= 1; i-- { // out of creation order
		all = append(all, waiter("m"+string(rune('0'+i)), i, "40Gi"))
	}
	for i := 19; i >= 11; i-- {
		all = append(all, queueAssignment("q"+string(rune('a'+i-11)), waitPool, i, v1alpha1.PhasePending, v1alpha1.ReasonQueued))
	}
	held := queueAssignment("held", waitPool, 30, v1alpha1.PhasePending, v1alpha1.ReasonQuotaHeldByUnpublished)
	all = append(all, held)
	placed := queueAssignment("leaving", waitPool, 0, v1alpha1.PhasePending, v1alpha1.ReasonWaitingForAllocation)
	claim := buildClaim(&placed, waitPool, waitPool, nil)

	r := &GPUReservationReconciler{client: gateReader{assignments: all}, queues: newPoolQueues(true, 0), wakes: newWakeSet()}
	for name, tt := range map[string]struct {
		got  []reconcile.Request
		want []string
	}{
		"a member leaves":       {r.waitersForAssignment(context.Background(), &placed), []string{"m1"}},
		"the gate opens":        {r.queuedForAssignment(context.Background(), &placed), []string{"qa"}},
		"a claim's users":       {r.queuedForClaim(context.Background(), claim), []string{"m1", "qa"}},
		"a claim released":      {r.noCapacityAssignmentsForClaim(context.Background(), claim), []string{"held", "m1"}},
		"a member leaves again": {r.waitersForAssignment(context.Background(), &all[8]), []string{"m2"}},
	} {
		if got := requestNames(tt.got); !slices.Equal(got, tt.want) {
			t.Errorf("%s woke %v, want %v", name, got, tt.want)
		}
	}
	for _, name := range []string{"m1", "m2"} {
		if !r.wakes.take(types.NamespacedName{Namespace: "ns", Name: name}) {
			t.Errorf("the wake of %s is not recorded", name)
		}
	}
	if r.wakes.take(types.NamespacedName{Namespace: "ns", Name: "m3"}) {
		t.Error("m3 was recorded as woken")
	}
}

// TestPassWake (decision 81): a woken member passes the wake to the member
// decide picked; when its reconcile ended before the pool's lock still on
// the list, to the next member; never when it was not woken, when decide
// found nobody (it placed, or was held), or when it left the list (its leave
// wakes the pool again).
func TestPassWake(t *testing.T) {
	all := []v1alpha1.GPUReservation{waiter("m3", 3, "40Gi"), waiter("m1", 1, "40Gi"), waiter("m2", 2, "40Gi")}
	left := queueAssignment("m1", waitPool, 1, v1alpha1.PhasePending, v1alpha1.ReasonWaitingForAllocation)
	for _, tt := range []struct {
		name string
		turn wakeTurn
		want []string
	}{
		{"not woken", wakeTurn{self: &all[1]}, nil},
		{"ended before the lock", wakeTurn{woken: true, self: &all[1]}, []string{"m2"}},
		{"decided", wakeTurn{woken: true, self: &all[1], decided: true, next: &all[0]}, []string{"m3"}},
		{"placed or held", wakeTurn{woken: true, self: &all[1], decided: true}, nil},
		{"left the list", wakeTurn{woken: true, self: &left}, nil},
		{"the last one", wakeTurn{woken: true, self: &all[0]}, nil},
	} {
		r := &GPUReservationReconciler{client: gateReader{assignments: all}, wakes: newWakeSet(), wake: &tt.turn}
		r.passWake(context.Background())
		var got []string
		for _, name := range []string{"m1", "m2", "m3"} {
			if r.wakes.take(types.NamespacedName{Namespace: "ns", Name: name}) {
				got = append(got, name)
			}
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: woke %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestNextToWake (decision 81): a woken member that does not place passes
// the wake to the oldest member after it that fits now, never to one before
// it, so a chain of wakes ends; none fits, nobody. Without an inventory (the
// reconcile ended before the pool's lock) it passes to the next member.
func TestNextToWake(t *testing.T) {
	members := ptrs([]v1alpha1.GPUReservation{
		waiter("big", 1, "80Gi"), waiter("a", 2, "40Gi"), waiter("b", 3, "40Gi"), waiter("small", 4, "20Gi"),
	})
	fits40 := func(m *v1alpha1.GPUReservation) bool {
		size := m.Spec.SliceSize()
		return size.Cmp(resource.MustParse("40Gi")) == 0
	}
	name := func(m *v1alpha1.GPUReservation) string {
		if m == nil {
			return "nobody"
		}
		return m.Name
	}
	for _, tt := range []struct {
		self *v1alpha1.GPUReservation
		fits func(*v1alpha1.GPUReservation) bool
		want string
	}{
		{members[0], fits40, "a"},      // the head does not fit: the oldest after it that does
		{members[1], fits40, "b"},      // forward only
		{members[2], fits40, "nobody"}, // nobody after it fits
		{members[0], nil, "a"},         // no inventory: the next one
		{members[3], nil, "nobody"},    // the last one
	} {
		if got := name(nextToWake(tt.self, members, tt.fits)); got != tt.want {
			t.Errorf("after %s (inventory %v): woke %s, want %s", tt.self.Name, tt.fits != nil, got, tt.want)
		}
	}
}

// TestWaitlistFigures: the length and the age of the head of each list of a
// listed pool, from the cache: one series per published size and cards,
// zero when empty; a size the pool does not publish is unknown.
func TestWaitlistFigures(t *testing.T) {
	setPublishedSizes(waitPool, []resource.Quantity{resource.MustParse("40Gi"), resource.MustParse("80Gi")})
	t.Cleanup(func() { setPublishedSizes(waitPool, nil) })
	now := time.Unix(1_800_000_100, 0)
	odd := waiter("odd", 50, "30Gi")
	reserved := queueAssignment("reserved", waitPool, 0, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	reserved.Spec.Memory = ptr.To(resource.MustParse("40Gi"))
	unlisted := waiter("unlisted", 0, "40Gi")
	unlisted.Spec.Pool = "unlisted.example.com"
	gas := []v1alpha1.GPUReservation{waiter("w2", 40, "40Gi"), waiter("w1", 10, "40Gi"), waiter("c1", 70, "cards:1"), odd, reserved, unlisted}

	got := waitlistFigures(gas, []string{waitPool}, now)
	want := map[[2]string]waitlistFigure{
		{waitPool, "40Gi"}:        {length: 2, oldest: 90},
		{waitPool, "80Gi"}:        {},
		{waitPool, waitlistCards}: {length: 1, oldest: 30},
		{waitPool, labelUnknown}:  {length: 1, oldest: 50},
	}
	if len(got) != len(want) {
		t.Errorf("series %v, want %v", got, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%v = %+v, want %+v", k, got[k], w)
		}
	}
}

// strictPool is a whole-card pool of two nodes for the strict order
// (decision 83): n1 has two usable cards, one free; n2 has one free card, one
// unhealthy and one withdrawn for maintenance. One card is free on a node, and
// one node's usable cards hold two whole cards at most (n2's three cards
// count one).
func strictPool() *inventory.Pool {
	card := func(node, name string, free bool) inventory.Card {
		return inventory.Card{Node: node, WholeDevice: true, Members: []inventory.Device{{Name: name, Free: free}}}
	}
	sick, away := card("n2", "c3", false), card("n2", "c4", false)
	sick.Health, away.Withdrawn = inventory.HealthMemoryErrors, true
	return &inventory.Pool{Name: "p", Cards: []inventory.Card{
		card("n1", "c0", true), card("n1", "c1", false), card("n2", "c2", true), sick, away,
	}}
}

// bothReady is the strict order on strictPool with both nodes Ready.
var bothReady = strictRule{on: true, ready: map[string]bool{"n1": true, "n2": true}}

// TestOlderFittingStrict (decision 83): in strict order an older whole-card
// request holds back a younger one that fits, even when it does not fit now,
// unless it asks for more cards than one node's usable cards (published,
// healthy, not in maintenance, on a node whose Ready condition is True)
// hold; without strict order the oldest that fits goes first, as before.
func TestOlderFittingStrict(t *testing.T) {
	now := time.Unix(1_800_001_000, 0)
	two := []v1alpha1.GPUReservation{waiter("two", 1, "cards:2")}
	for _, tt := range []struct {
		name    string
		members []v1alpha1.GPUReservation
		strict  strictRule
		want    string
	}{
		{"strict: an older 2-card request that does not fit holds a 1-card one", two, bothReady, "two"},
		{"strict: a head larger than any usable node holds nothing",
			[]v1alpha1.GPUReservation{waiter("three", 1, "cards:3")}, bothReady, ""},
		{"strict: the oldest that could fit holds, past a larger one",
			[]v1alpha1.GPUReservation{waiter("three", 1, "cards:3"), waiter("two", 2, "cards:2")}, bothReady, "two"},
		{"strict: the cards of a node not Ready do not count", two, strictRule{on: true, ready: map[string]bool{"n2": true}}, ""},
		{"strict: no node known Ready, nothing holds", two, strictRule{on: true}, ""},
		{"strict off: a 1-card request passes", two, strictRule{}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			self := waiter("one", 5, "cards:1")
			older, _ := (&poolQueue{}).olderFitting(&self, ptrs(tt.members), holdsBack(strictPool(), tt.strict), now)
			got := ""
			if older != nil {
				got = older.Name
			}
			if got != tt.want {
				t.Errorf("older = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestWaitForOlderStrictMessage (decision 83): a request held back by the
// strict order waits with NoCapacity, says the pool serves its list in
// strict order and how many cards the older request asks for, with its place.
// An older request that does not fit waits for a release, which wakes the
// list: the held one looks again at its periodic look, not every 5 s; held
// by one that fits, it looks again in 5 s.
func TestWaitForOlderStrictMessage(t *testing.T) {
	now := time.Unix(1_800_001_000, 0)
	r := &GPUReservationReconciler{recorder: record.NewFakeRecorder(4), warned: &sync.Map{}}
	one := queueAssignment("one", waitPool, 9, "", "")
	one.Spec.Cards = ptr.To(int32(1))
	v := queueView{Capacity: ptrs([]v1alpha1.GPUReservation{waiter("two", 1, "cards:2")}), lim: queueLimit{Now: now}}
	if wait := r.waitForOlder(context.Background(), &one, strictPool(), queueTurn{q: &poolQueue{}}, v, bothReady); wait != noCapacityRequeue {
		t.Fatalf("held by the strict order: wait %s, want %s", wait, noCapacityRequeue)
	}
	fresh := queueAssignment("fresh", waitPool, 9, "", "")
	fresh.Spec.Cards = ptr.To(int32(1))
	v.Capacity = ptrs([]v1alpha1.GPUReservation{waiter("first", 1, "cards:1")})
	if wait := r.waitForOlder(context.Background(), &fresh, strictPool(), queueTurn{q: &poolQueue{}}, v, bothReady); wait != olderTurnRecheck {
		t.Errorf("held by an older one that fits: wait %s, want %s", wait, olderTurnRecheck)
	}
	want := "Pool p serves its waiting list in strict order: an older request for 2 whole cards goes first; " +
		"the reservation waits for it: position 2 in the waiting list for whole cards in pool p (best effort)"
	if c := reservedCondition(&one); !OnWaitingList(&one) || c.Message != want {
		t.Errorf("held: %+v, want %q", c, want)
	}
}

// TestWakeDecideStrict (decisions 81 and 83): in strict order a woken head
// that does not place passes the wake to nobody while it holds the younger
// ones back; a head too large for any usable node passes it to the oldest
// member after it that holds back or fits. Without strict order the wake
// goes to the oldest after it that fits.
func TestWakeDecideStrict(t *testing.T) {
	members := ptrs([]v1alpha1.GPUReservation{waiter("three", 1, "cards:3"), waiter("two", 2, "cards:2"), waiter("one", 3, "cards:1")})
	for _, tt := range []struct {
		self   int
		strict strictRule
		want   string
	}{
		{1, strictRule{}, "one"},
		{1, bothReady, "nobody"},
		{0, bothReady, "two"},
	} {
		w := &wakeTurn{woken: true}
		w.decide(members[tt.self], members, strictPool(), false, tt.strict)
		got := "nobody"
		if w.next != nil {
			got = w.next.Name
		}
		if got != tt.want {
			t.Errorf("woken %s (strict %v): passed to %s, want %s", members[tt.self].Name, tt.strict.on, got, tt.want)
		}
	}
}

// nodeStub answers Get of a Node from nodes (absent: not found) or with err.
type nodeStub struct {
	client.Reader
	nodes map[string]*corev1.Node
	err   error
}

func (s nodeStub) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if s.err != nil && key.Name == "broken" {
		return s.err
	}
	n, ok := s.nodes[key.Name]
	if !ok {
		return apierrors.NewNotFound(corev1.Resource("nodes"), key.Name)
	}
	out, isNode := obj.(*corev1.Node)
	if !isNode {
		return fmt.Errorf("unexpected %T", obj)
	}
	n.DeepCopyInto(out)
	return nil
}

// TestReadyNodes (decision 83, review of #234): a node of the pool counts as
// Ready for the strict order only when its Ready condition is True; False,
// Unknown, no condition, a node gone or a read error leave it out.
func TestReadyNodes(t *testing.T) {
	node := func(name string, status ...corev1.ConditionStatus) *corev1.Node {
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
		for _, s := range status {
			n.Status.Conditions = append(n.Status.Conditions, corev1.NodeCondition{Type: corev1.NodeReady, Status: s})
		}
		return n
	}
	stub := nodeStub{err: errors.New("connection refused"), nodes: map[string]*corev1.Node{
		"ready": node("ready", corev1.ConditionTrue), "down": node("down", corev1.ConditionFalse),
		"unknown": node("unknown", corev1.ConditionUnknown), "silent": node("silent"),
	}}
	pool := &inventory.Pool{}
	for _, n := range []string{"ready", "down", "unknown", "silent", "gone", "broken", ""} {
		pool.Cards = append(pool.Cards, inventory.Card{Node: n, WholeDevice: true})
	}
	r := &GPUReservationReconciler{apiReader: stub}
	got := r.readyNodes(context.Background(), pool)
	if len(got) != 1 || !got["ready"] {
		t.Errorf("ready nodes %v, want only ready", got)
	}
}

// TestWaitingLimitRefusalSpeaksPlainly: the refusal shown to a user names the
// number of requests waiting, never the settings key waitingPerTeam.
func TestWaitingLimitRefusalSpeaksPlainly(t *testing.T) {
	v := queueView{Waiters: map[string][]*v1alpha1.GPUReservation{"t": {{}, {}}}}
	msg := v.overWaitingLimit(&v1alpha1.GPUReservation{}, quota.Request{Team: "t", Pool: "p"}, quota.Limits{}, nil, 2)
	if strings.Contains(msg, "waitingPerTeam") {
		t.Errorf("the refusal shows the settings key: %q", msg)
	}
	if want := "team t already has 2 requests waiting for pool p"; !strings.Contains(msg, want) {
		t.Errorf("the refusal lacks %q: %q", want, msg)
	}
}

// TestWaitingLimitRefusalCountsWhatWaits (review of #245): members keep their
// places when an administrator lowers the limit (decision 80), so the refusal
// names the team's real count of waiting requests and the limit, not the
// limit as the count.
func TestWaitingLimitRefusalCountsWhatWaits(t *testing.T) {
	tests := []struct {
		name    string
		waiting int
		limit   int
		want    string
	}{
		{name: "over a lowered limit", waiting: 3, limit: 2,
			want: "team t already has 3 requests waiting for pool p and may have at most 2"},
		{name: "at the limit of one", waiting: 1, limit: 1,
			want: "team t already has 1 request waiting for pool p and may have at most 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			v := queueView{Waiters: map[string][]*v1alpha1.GPUReservation{"t": make([]*v1alpha1.GPUReservation, tt.waiting)}}
			msg := v.overWaitingLimit(&v1alpha1.GPUReservation{}, quota.Request{Team: "t", Pool: "p"}, quota.Limits{}, nil, tt.limit)
			if !strings.Contains(msg, tt.want) {
				t.Errorf("the refusal = %q, want it to contain %q", msg, tt.want)
			}
		})
	}
}
