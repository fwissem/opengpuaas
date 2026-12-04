package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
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
		"position 3 of 5 in the waiting list for 40Gi in pool B (best effort)"; got != want {
		t.Errorf("slice: %q, want %q", got, want)
	}
	cards := waiter("c", 0, "cards:2")
	if got, want := waitingText(&cards, "C", v1alpha1.GPUReservationWaiting{Position: 1, Length: 2}),
		"position 1 of 2 in the waiting list for whole cards in pool C (best effort)"; got != want {
		t.Errorf("whole cards: %q, want %q", got, want)
	}
	if got, want := withPlace("the reservation waits for a release", "position 1 of 1"),
		"the reservation waits for a release: position 1 of 1"; got != want {
		t.Errorf("withPlace: %q, want %q", got, want)
	}
	if got, want := withPlace("The request waits until cards are released.", "position 1 of 1"),
		"The request waits until cards are released: position 1 of 1"; got != want {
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

// TestOlderFittingSkipsAStuckHead: a member that has had its turn for more
// than headTurnTTL without taking it no longer holds the pool, and is named
// once as skipped; its turn starts again once it no longer fits.
func TestOlderFittingSkipsAStuckHead(t *testing.T) {
	start := time.Unix(1_800_001_000, 0)
	head := waiter("stuck", 1, "40Gi")
	self := waiter("next", 5, "40Gi")
	members := ptrs([]v1alpha1.GPUReservation{head})
	fits := func(*v1alpha1.GPUReservation) bool { return true }
	q := &poolQueue{}
	if older, _ := q.olderFitting(&self, members, fits, start); older == nil {
		t.Fatal("the head that fits does not hold the next request")
	}
	if older, _ := q.olderFitting(&self, members, fits, start.Add(headTurnTTL)); older == nil {
		t.Fatal("the head is skipped at exactly the TTL")
	}
	older, skipped := q.olderFitting(&self, members, fits, start.Add(headTurnTTL+time.Second))
	if older != nil || !slices.Equal(names(skipped), []string{"stuck"}) {
		t.Fatalf("past the TTL: older %v, skipped %v; want none and [stuck]", older, names(skipped))
	}
	// No longer fitting forgets the turn: a later fit starts a new minute.
	q.olderFitting(&self, members, func(*v1alpha1.GPUReservation) bool { return false }, start.Add(2*headTurnTTL))
	if older, _ := q.olderFitting(&self, members, fits, start.Add(10*headTurnTTL)); older == nil {
		t.Error("a new fit after the head stopped fitting is skipped at once")
	}
	// A member gone from the list is forgotten.
	q.olderFitting(&self, nil, fits, start.Add(11*headTurnTTL))
	if len(q.turns) != 0 {
		t.Errorf("turns of members gone: %v", q.turns)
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

// TestWaitersRequeuedOnLeave: a reservation that leaves the waiting list
// (placed, failed, deleted) requeues the members of its pool, with the gate
// on or off; one that joins it requeues none of them, only the queued ones.
func TestWaitersRequeuedOnLeave(t *testing.T) {
	m1, m2 := waiter("m1", 1, "40Gi"), waiter("m2", 2, "40Gi")
	queued := queueAssignment("queued", waitPool, 3, v1alpha1.PhasePending, v1alpha1.ReasonQueued)
	elsewhere := waiter("elsewhere", 0, "40Gi")
	elsewhere.Spec.Pool = "other.example.com"
	all := []v1alpha1.GPUReservation{m1, m2, queued, elsewhere}

	placed := queueAssignment("placed", waitPool, 0, v1alpha1.PhasePending, v1alpha1.ReasonWaitingForAllocation)
	joined := waiter("joined", 4, "40Gi")
	deleted := waiter("deleted", 0, "40Gi")
	deleted.DeletionTimestamp = ptr.To(metav1.Now())
	for _, tt := range []struct {
		name    string
		gate    bool
		changed v1alpha1.GPUReservation
		want    []string
	}{
		{"placed, gate on", true, placed, []string{"m1", "m2", "queued"}},
		{"placed, gate off", false, placed, []string{"m1", "m2"}},
		{"deleted while waiting", true, deleted, []string{"m1", "m2", "queued"}},
		{"joined, gate on", true, joined, []string{"queued"}},
		{"joined, gate off", false, joined, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &GPUReservationReconciler{client: gateReader{assignments: all}, queues: newPoolQueues(tt.gate, 0)}
			var got []string
			for _, req := range r.queuedForAssignment(context.Background(), &tt.changed) {
				got = append(got, req.Name)
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("requeued %v, want %v", got, tt.want)
			}
		})
	}
	// A claim's reservation or deletion moves the members too.
	r := &GPUReservationReconciler{client: gateReader{assignments: all}, queues: newPoolQueues(false, 0)}
	claim := buildClaim(&placed, waitPool, waitPool, nil)
	var got []string
	for _, req := range r.queuedForClaim(context.Background(), claim) {
		got = append(got, req.Name)
	}
	slices.Sort(got)
	if want := []string{"m1", "m2"}; !slices.Equal(got, want) {
		t.Errorf("claim change requeued %v, want %v", got, want)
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
