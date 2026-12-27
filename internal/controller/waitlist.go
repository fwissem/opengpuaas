package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The waiting list when a pool is full (Part B, docs/architecture.md section
// 5, "Packing"). It is derived state, no object: the reservations of a pool
// that wait for capacity (OnWaitingList), one list per size, or one for the
// whole cards of a whole-card pool, in creation order (queueCompare). Under
// the pool's lock the oldest member that fits now places next; a request
// that fits waits while an older member fits too, unless that member had its
// own turn headTurnTTL or more ago and did not take it (missedOwnTurn). In a
// whole-card pool in strict order (decision 83) an older member also holds
// back when it does not fit now but one node's usable cards could hold it
// (holdsBack). The
// place is shown in status.waiting and in the NoCapacity message; it is
// informational and best effort, never read back. A change in the pool wakes
// the oldest member only, which passes the wake on if it does not place
// (wakeTurn, decision 81); a join wakes nobody. Quota is
// never a wait (O1), except decision 71 (QuotaHeldByUnpublished, outside
// this list); otherwise a refusal is final.

const (
	// waitlistCards is the list, and the size label, of whole cards.
	waitlistCards = "cards"
	// headTurnTTL is how long after its first turn not taken (its own
	// reconcile fitted, had the turn, made no claim) a member stops holding
	// back younger requests.
	headTurnTTL = time.Minute
	// olderTurnRecheck is when a request held back for an older member looks
	// again: the member's placement normally requeues it first.
	olderTurnRecheck = 5 * time.Second

	metricWaitingListLength = "opengpuaas_waiting_list_length"
	metricWaitingListOldest = "opengpuaas_waiting_list_oldest_seconds"
)

// OnWaitingList reports whether ga waits for capacity: Pending, Reserved
// False with NoCapacity, not being deleted. buildQueueView also leaves out
// a member with a claim, or one this process has just created.
func OnWaitingList(ga *v1alpha1.GPUReservation) bool {
	return ga.DeletionTimestamp.IsZero() && ga.Status.Phase == v1alpha1.PhasePending &&
		waitsForPool(ga, v1alpha1.ReasonNoCapacity)
}

// sameList reports whether a and b wait in the same list of their pool: the
// same size, or both whole cards.
func sameList(a, b *v1alpha1.GPUReservation) bool {
	_, aWhole := a.Spec.WholeCards()
	_, bWhole := b.Spec.WholeCards()
	if aWhole || bWhole {
		return aWhole == bWhole
	}
	as, bs := a.Spec.SliceSize(), b.Spec.SliceSize()
	return as.Cmp(bs) == 0
}

// waitingPlace is the place of self in its list among the members of its
// pool (self left out): 1 plus the members of its list created before it,
// and the length of the list with self.
func waitingPlace(self *v1alpha1.GPUReservation, members []*v1alpha1.GPUReservation) v1alpha1.GPUReservationWaiting {
	w := v1alpha1.GPUReservationWaiting{Position: 1, Length: 1}
	for _, m := range members {
		if m.UID == self.UID || !sameList(m, self) {
			continue
		}
		w.Length++
		if queueBefore(m, self) {
			w.Position++
		}
	}
	return w
}

// listName names the list of ga in a message: its size, or whole cards.
func listName(ga *v1alpha1.GPUReservation) string {
	if _, whole := ga.Spec.WholeCards(); whole {
		return "whole cards"
	}
	size := ga.Spec.SliceSize()
	return size.String()
}

// waitingText says the place of ga in the waiting list of pool.
func waitingText(ga *v1alpha1.GPUReservation, pool string, w v1alpha1.GPUReservationWaiting) string {
	return fmt.Sprintf("position %d in the waiting list for %s in pool %s (best effort)", w.Position, listName(ga), pool)
}

// withPlace appends the place to a NoCapacity message.
func withPlace(msg, place string) string {
	return strings.TrimSuffix(msg, ".") + ": " + place
}

// olderTurnMessage says that pool has room for ga, promised to an older
// reservation of its waiting list.
func olderTurnMessage(ga *v1alpha1.GPUReservation, pool string) string {
	what := "a free " + listName(ga) + " device"
	if _, whole := ga.Spec.WholeCards(); whole {
		what = "free whole cards"
	}
	return fmt.Sprintf("Pool %s has %s"+pools.OlderTurnSuffix, pool, what)
}

// strictOrderMessage says that pool serves its waiting list in strict order
// (decision 83) and that an older request for cards whole cards goes first.
func strictOrderMessage(pool string, cards int32) string {
	return fmt.Sprintf(pools.StrictOrderMessage+"an older request for %d whole %s goes first; "+
		"the reservation waits for it", pool, cards, cardWord(int(cards)))
}

// waitInList holds back ga with NoCapacity, msg and its place in the waiting
// list of pool as the view v read it under the pool's lock.
func (r *GPUReservationReconciler) waitInList(ga *v1alpha1.GPUReservation, pool, msg string, v queueView) {
	place := waitingPlace(ga, v.Capacity)
	r.waitNoCapacity(ga, withPlace(msg, waitingText(ga, pool, place)))
	ga.Status.Waiting = &place
	if ga.Status.JoinedWaitingListAt == nil {
		joined := metav1.NewTime(v.lim.Now)
		ga.Status.JoinedWaitingListAt = &joined
	}
}

// overWaitingLimit returns the refusal of ga, about to join its waiting list
// in the view's pool, past its team's limits there (decision 80), "" when it
// may join: the administrator's count perTeam of the team's members of the
// pool's lists (0 none), and the portal's join rule, the team's quota and the
// namespace's cap counting what the team holds plus its members of the same
// list (quota.Check). A reservation that ever had a place on a list
// (status.joinedWaitingListAt) is never judged again. A claim that may not
// exist refuses nobody (sure).
func (v queueView) overWaitingLimit(ga *v1alpha1.GPUReservation, req quota.Request, limits quota.Limits,
	cardMemory *resource.Quantity, perTeam int) string {
	if OnWaitingList(ga) || ga.Status.JoinedWaitingListAt != nil {
		return ""
	}
	mine := v.Waiters[req.Team]
	if perTeam > 0 && len(mine) >= perTeam {
		// The real count: members keep their places when the limit is lowered.
		noun := "requests"
		if len(mine) == 1 {
			noun = "request"
		}
		return fmt.Sprintf("team %s already has %d %s waiting for pool %s and may have at most %d; "+
			"delete what it no longer needs, then request again", req.Team, len(mine), noun, req.Pool, perTeam)
	}
	held := v.sure(v.Held[req.Team])
	for _, m := range mine {
		if sameList(m, ga) {
			// Same shape as ga: whole cards only when cardMemory is known.
			h, _ := quota.HoldingOf(m, reservation.LifetimeActive(m), cardMemory)
			held = append(held, h)
		}
	}
	d := quota.Check(req, limits, held)
	if d.Allowed {
		return ""
	}
	after := d.Used.DeepCopy()
	after.Add(req.Memory)
	who := fmt.Sprintf("team %s cannot wait past its GPU quota in pool %s", req.Team, req.Pool)
	if d.Reason == v1alpha1.ReasonOverNamespaceCap {
		who = fmt.Sprintf("namespace %s cannot wait past its cap in pool %s (team %s)", req.Namespace, req.Pool, req.Team)
	}
	return fmt.Sprintf("%s: what it holds and its requests already waiting for %s come to %s of %s; "+
		"this request of %s would bring them to %s. A request waits in line only within the limit: "+
		"release a reservation or delete a waiting request, or ask an administrator to raise the limit, then request again",
		who, listName(ga), d.Used.String(), d.Limit.String(), req.Memory.String(), after.String())
}

// missedTurn is a member's own record of turns it had and did not take: when
// its own reconcile first fitted under the pool's lock, had the turn, and did
// not create its claim, and how many times since.
type missedTurn struct {
	first  time.Time
	misses int
}

// missedOwnTurn records that member uid, on its own reconcile under the pool's
// lock, fits and has the turn; claimCreated forgets it when the claim is
// made, so a record that stays is a turn not taken. Nothing is recorded while
// the gate holds the pool (takeTurn returns first) or while an older member
// fits (waitForOlder holds it). q.mu is held.
func (q *poolQueue) missedOwnTurn(uid types.UID, now time.Time) {
	if q.turns == nil {
		q.turns = map[types.UID]missedTurn{}
	}
	m := q.turns[uid]
	if m.misses == 0 {
		m.first = now
	}
	m.misses++
	q.turns[uid] = m
}

// olderFitting returns the oldest member of the pool's waiting list (members,
// in queue order) created before self that fits now, which goes first. A
// member is skipped (returned in skipped) only when it has had a real turn:
// its own reconcile fitted, had the turn and did not place, headTurnTTL or
// more ago (missedOwnTurn). The record stays while the pool is full again, so
// a stuck member stays skipped across releases; it goes when the member
// places or leaves the list. q.mu is held.
func (q *poolQueue) olderFitting(self *v1alpha1.GPUReservation, members []*v1alpha1.GPUReservation,
	fits func(*v1alpha1.GPUReservation) bool, now time.Time) (older *v1alpha1.GPUReservation, skipped []*v1alpha1.GPUReservation) {
	listed := make(map[types.UID]bool, len(members)+1)
	listed[self.UID] = true
	for _, m := range members {
		listed[m.UID] = true
	}
	for uid := range q.turns {
		if !listed[uid] {
			delete(q.turns, uid)
		}
	}
	for _, m := range members {
		if !queueBefore(m, self) || !fits(m) {
			continue
		}
		if t := q.turns[m.UID]; t.misses > 0 && now.Sub(t.first) > headTurnTTL {
			skipped = append(skipped, m)
			continue
		}
		return m, skipped
	}
	return nil, skipped
}

// waitForOlder applies the waiting list to ga, which fits now in pool:
// when an older member of the list fits too, or holds it back in strict
// order (holdsBack), that member places first and ga waits with NoCapacity
// at its place. It returns when to look again, 0 when ga goes on. turn holds
// the pool's lock.
func (r *GPUReservationReconciler) waitForOlder(ctx context.Context, ga *v1alpha1.GPUReservation, pool *inventory.Pool,
	turn queueTurn, v queueView, strict strictRule) time.Duration {
	if turn.q == nil {
		return 0
	}
	older, skipped := turn.q.olderFitting(ga, v.Capacity, holdsBack(pool, strict), v.lim.Now)
	for _, s := range skipped {
		r.warnOnce(ctx, "waitlist-head/"+string(s.UID), fmt.Sprintf(
			"reservation %s/%s had its turn in the waiting list of pool %s more than %s ago without taking it; letting others proceed",
			s.Namespace, s.Name, pool.Name, headTurnTTL), "pool", pool.Name, "misses", turn.q.turns[s.UID].misses)
	}
	if older == nil {
		if OnWaitingList(ga) {
			turn.q.missedOwnTurn(ga.UID, v.lim.Now) // forgotten by claimCreated when it places
		}
		return 0
	}
	// An older member that fits places within seconds; one that holds ga
	// back in strict order without fitting waits for a release, which wakes
	// the list (wakeOldest), so ga looks again at its periodic look.
	recheck := olderTurnRecheck
	if !fitsNow(pool)(older) {
		recheck = noCapacityRequeue
	}
	msg := olderTurnMessage(ga, pool.Name)
	if n, whole := older.Spec.WholeCards(); strict.on && whole {
		msg = strictOrderMessage(pool.Name, n)
	}
	// Written only when the place or the message changes, so a member held
	// at each look writes nothing; the message follows the current reason
	// even at the same place (a freed card held back in strict order is not
	// "no free card").
	place := waitingPlace(ga, v.Capacity)
	if OnWaitingList(ga) && ga.Status.Waiting != nil && *ga.Status.Waiting == place {
		if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil &&
			c.Message == withPlace(msg, waitingText(ga, pool.Name, place)) {
			return recheck
		}
	}
	r.waitInList(ga, pool.Name, msg, v)
	return recheck
}

// strictRule is the strict order of a whole-card pool for one reconcile
// (decision 83): on, and the pool's nodes whose Ready condition is True
// (readyNodes). The zero value is off.
type strictRule struct {
	on    bool
	ready map[string]bool
}

// holdsBack tells whether an older member of the pool's waiting list goes
// before a younger one that fits: when it fits now (fitsNow), or, in strict
// order (decision 83, whole-card pools), when its whole cards fit one node's
// usable cards even if none is free now (usableCardsPerNode), so that a head
// that can never place holds nothing.
func holdsBack(pool *inventory.Pool, strict strictRule) func(*v1alpha1.GPUReservation) bool {
	fits := fitsNow(pool)
	if !strict.on {
		return fits
	}
	most := usableCardsPerNode(pool, strict.ready)
	return func(m *v1alpha1.GPUReservation) bool {
		if n, whole := m.Spec.WholeCards(); whole && int(n) <= most {
			return true
		}
		return fits(m)
	}
}

// usableCardsPerNode is the largest number of cards on one node of the pool
// that can be taken whole (Card.Whole), are healthy and not withdrawn for
// maintenance, on a node of ready; a card without a node is never counted
// (WholeCards). A dead node whose slices are still published so never lets a
// head hold the others back.
func usableCardsPerNode(pool *inventory.Pool, ready map[string]bool) int {
	cards, most := map[string]int{}, 0
	for i := range pool.Cards {
		c := &pool.Cards[i]
		if c.Node == "" || !ready[c.Node] || !c.Whole() || c.Health != inventory.HealthOK || c.Withdrawn {
			continue
		}
		cards[c.Node]++
		most = max(most, cards[c.Node])
	}
	return most
}

// readyNodes reads, uncached, the nodes of the pool's cards and returns those
// whose Ready condition is True. A node gone, without the condition, False or
// Unknown, or that cannot be read (forbidden included) is left out: the
// strict order fails towards today's oldest-that-fits.
func (r *GPUReservationReconciler) readyNodes(ctx context.Context, pool *inventory.Pool) map[string]bool {
	ready, seen := map[string]bool{}, map[string]bool{}
	for i := range pool.Cards {
		name := pool.Cards[i].Node
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		var node corev1.Node
		if err := r.apiReader.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
			if !apierrors.IsNotFound(err) {
				logf.FromContext(ctx).V(1).Info("read a node for the strict order; its cards do not count", "node", name, "error", err.Error())
			}
			continue
		}
		for _, c := range node.Status.Conditions {
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
				ready[name] = true
			}
		}
	}
	return ready
}

// fitsNow tells whether a member of the pool's waiting list fits in the
// inventory read now: its whole cards on one node, or a free device of its
// size.
func fitsNow(pool *inventory.Pool) func(*v1alpha1.GPUReservation) bool {
	best, _ := pool.WholeCards()
	return func(m *v1alpha1.GPUReservation) bool {
		if n, whole := m.Spec.WholeCards(); whole {
			return int(n) <= best
		}
		return pool.FreeFor(m.Spec.SliceSize()) > 0
	}
}

// The wake of a waiting list (decision 81, step 11e security L1): a change in
// a pool (a claim released or its users changed, a member leaving the list)
// wakes only the oldest member of the pool's waiting lists (wakeOldest), not
// every member, so draining a list of n costs O(n) reconciles, not O(n²). A
// woken member that does not place passes the wake on (wakeTurn): under the
// pool's lock, to the oldest member after it that fits the inventory it read;
// when its reconcile ends before the lock, to the next member. It passes
// nothing when it places, when the gate holds it (the claim in flight wakes
// the pool again) or when an older member fits (that one places). A wake only
// goes forward in queue order, so a chain ends. The places of the other
// members follow at their periodic look (noCapacityRequeue).

// wakeSet is the members woken by a change of their pool and not reconciled
// since. Shared by the per-reconcile copies; nil records nothing.
type wakeSet struct {
	mu    sync.Mutex
	woken map[types.NamespacedName]struct{}
}

func newWakeSet() *wakeSet { return &wakeSet{woken: map[types.NamespacedName]struct{}{}} }

// add records that key was woken.
func (w *wakeSet) add(key types.NamespacedName) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.woken[key] = struct{}{}
}

// take tells whether key was woken, and forgets it.
func (w *wakeSet) take(key types.NamespacedName) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.woken[key]
	delete(w.woken, key)
	return ok
}

// wakeTurn is one reconcile's part in a wake: whether it was woken, the
// reservation it judged (self, mutated in place, so its state at the end),
// and, once decided under the pool's lock, whom it passes the wake to.
type wakeTurn struct {
	woken   bool
	self    *v1alpha1.GPUReservation
	decided bool
	next    *v1alpha1.GPUReservation
}

// saw records the reservation the reconcile judges.
func (w *wakeTurn) saw(ga *v1alpha1.GPUReservation) {
	if w != nil {
		w.self = ga
	}
}

// decide, under the pool's lock with the inventory pool, picks whom a woken
// member that did not place passes the wake to; none when stop (it placed,
// or the gate or an older member holds it). In strict order (decision 83) a
// member that holds back the younger ones (holdsBack) passes it to nobody,
// and one too large for any usable node to the oldest after it that holds
// back or fits. Without an inventory (a failed read) nothing is decided:
// passWake then goes to the next member.
func (w *wakeTurn) decide(ga *v1alpha1.GPUReservation, members []*v1alpha1.GPUReservation, pool *inventory.Pool,
	stop bool, strict strictRule) {
	if w == nil || !w.woken || pool == nil {
		return
	}
	w.decided = true
	holds := holdsBack(pool, strict)
	if stop || (strict.on && holds(ga)) {
		return
	}
	w.next = nextToWake(ga, members, holds)
}

// nextToWake is the oldest of members (in queue order) created after self
// that fits, or the first after self when fits is nil; nil when none.
func nextToWake(self *v1alpha1.GPUReservation, members []*v1alpha1.GPUReservation,
	fits func(*v1alpha1.GPUReservation) bool) *v1alpha1.GPUReservation {
	for _, m := range members {
		if m.UID != self.UID && queueBefore(self, m) && (fits == nil || fits(m)) {
			return m
		}
	}
	return nil
}

// passWake passes the wake of a woken member that did not place: to the
// member decide picked, or, when the reconcile ended before the pool's lock
// and the member is still on its list, to the next member. A member that
// left the list passes nothing there: its leave wakes the pool again.
func (r *GPUReservationReconciler) passWake(ctx context.Context) {
	w := r.wake
	if w == nil || !w.woken || w.self == nil {
		return
	}
	next := w.next
	if !w.decided && OnWaitingList(w.self) {
		members := r.poolMembers(ctx, w.self.Spec.Pool, "", OnWaitingList)
		slices.SortFunc(members, queueCompare)
		next = nextToWake(w.self, members, nil)
	}
	if next == nil {
		return
	}
	key := client.ObjectKeyFromObject(next)
	r.wakes.add(key)
	if r.wakeNext == nil {
		return
	}
	ev := event.GenericEvent{Object: &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}}
	select {
	case r.wakeNext <- ev:
	case <-ctx.Done():
	}
}

// wakeOldest wakes the oldest member of the pool's waiting lists other than
// the one with UID except, and records it.
func (r *GPUReservationReconciler) wakeOldest(ctx context.Context, pool string, except types.UID) []reconcile.Request {
	members := r.poolMembers(ctx, pool, except, OnWaitingList)
	if len(members) == 0 {
		return nil
	}
	key := client.ObjectKeyFromObject(slices.MinFunc(members, queueCompare))
	r.wakes.add(key)
	return []reconcile.Request{{NamespacedName: key}}
}

// waitersForAssignment maps a reservation that left its pool's waiting list
// (leftWaitingListPredicate) to the oldest member still on it (wakeOldest).
func (r *GPUReservationReconciler) waitersForAssignment(ctx context.Context, obj client.Object) []reconcile.Request {
	ga, ok := obj.(*v1alpha1.GPUReservation)
	if !ok {
		return nil
	}
	return r.wakeOldest(ctx, ga.Spec.Pool, ga.UID)
}

// leftWaitingListPredicate passes the update of a reservation from a member
// of its pool's waiting list to a non-member: placed, refused, switched off,
// expired, or its deletion started. A join passes nothing: the members'
// length refreshes at their next periodic look.
func leftWaitingListPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false }, // the deletion started earlier, an update
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ook := e.ObjectOld.(*v1alpha1.GPUReservation)
			n, nok := e.ObjectNew.(*v1alpha1.GPUReservation)
			return ook && nok && OnWaitingList(o) && !OnWaitingList(n)
		},
	}
}

// The waiting list gauges, computed at scrape time from the cache with the
// source of the state collector (stateMetrics), served by the leader only.
// Labels are bounded: pools from --pools, sizes the pool publishes, cards
// and unknown.
var (
	waitingListLengthDesc = prometheus.NewDesc(metricWaitingListLength,
		"Reservations in the waiting list of a pool and size (one the pool publishes, cards for whole cards, or unknown): "+
			"Pending with reason NoCapacity, in creation order. Zero when the list is empty.",
		[]string{"pool", "size"}, nil)
	waitingListOldestDesc = prometheus.NewDesc(metricWaitingListOldest,
		"Seconds since the creation of the first reservation of the waiting list of a pool and size; 0 when the list is empty.",
		[]string{"pool", "size"}, nil)

	waitlistMetrics = waitlistCollector{}
)

func init() {
	metrics.Registry.MustRegister(waitlistMetrics)
}

// waitlistFigure is the length of a list and the age of its first member.
type waitlistFigure struct {
	length int
	oldest float64
}

// waitlistFigures computes the figures of every list of the listed pools,
// keyed by [pool, size]: one per size each pool publishes and cards, zero
// when empty, and unknown for a member whose size the pool does not publish.
func waitlistFigures(gas []v1alpha1.GPUReservation, pools []string, now time.Time) map[[2]string]waitlistFigure {
	out := map[[2]string]waitlistFigure{}
	listed := make(map[string]bool, len(pools))
	poolSizesMu.RLock()
	for _, p := range pools {
		listed[p] = true
		out[[2]string{p, waitlistCards}] = waitlistFigure{}
		for _, s := range poolSizes[p] {
			out[[2]string{p, s.String()}] = waitlistFigure{}
		}
	}
	poolSizesMu.RUnlock()
	for i := range gas {
		ga := &gas[i]
		if !listed[ga.Spec.Pool] || !OnWaitingList(ga) {
			continue
		}
		size := waitlistCards
		if _, whole := ga.Spec.WholeCards(); !whole {
			size = sizeLabel(ga.Spec.Pool, ga.Spec.SliceSize())
		}
		k := [2]string{ga.Spec.Pool, size}
		f := out[k]
		f.length++
		f.oldest = max(f.oldest, now.Sub(ga.CreationTimestamp.Time).Seconds())
		out[k] = f
	}
	return out
}

// waitlistCollector serves the waiting list gauges.
type waitlistCollector struct{}

// Describe implements prometheus.Collector.
func (waitlistCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- waitingListLengthDesc
	ch <- waitingListOldestDesc
}

// Collect implements prometheus.Collector. A failed cache read is logged
// and serves nothing.
func (waitlistCollector) Collect(ch chan<- prometheus.Metric) {
	stateMetrics.mu.RLock()
	src, now := stateMetrics.src, stateMetrics.now()
	stateMetrics.mu.RUnlock()
	if src == nil || src.reader == nil {
		return
	}
	if src.elected != nil {
		select {
		case <-src.elected:
		default:
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), collectTimeout)
	defer cancel()
	var gas v1alpha1.GPUReservationList
	if err := src.reader.List(ctx, &gas); err != nil {
		logf.Log.WithName("metrics").Error(err, "collect the waiting list metrics")
		return
	}
	for k, f := range waitlistFigures(gas.Items, src.pools, now) {
		ch <- prometheus.MustNewConstMetric(waitingListLengthDesc, prometheus.GaugeValue, float64(f.length), k[0], k[1])
		ch <- prometheus.MustNewConstMetric(waitingListOldestDesc, prometheus.GaugeValue, f.oldest, k[0], k[1])
	}
}
