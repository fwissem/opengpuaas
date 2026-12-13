package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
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
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The waiting list when a pool is full (Part B, docs/architecture.md section
// 5, "Packing"). It is derived state, no object: the reservations of a pool
// that wait for capacity (OnWaitingList), one list per size, or one for the
// whole cards of a whole-card pool, in creation order (queueCompare). Under
// the pool's lock the oldest member that fits now places next; a request
// that fits waits while an older member fits too, unless that member had its
// own turn headTurnTTL or more ago and did not take it (missedOwnTurn). The
// place is shown in status.waiting and in the NoCapacity message; it is
// informational and best effort, never read back. Members are requeued when
// one leaves the list (leftWaitingListPredicate), not on a join. Quota is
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
	return fmt.Sprintf("Pool %s has %s for an older reservation; the reservation waits for a release", pool, what)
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
// (status.joinedWaitingListAt) is never judged again.
func (v queueView) overWaitingLimit(ga *v1alpha1.GPUReservation, req quota.Request, limits quota.Limits,
	cardMemory *resource.Quantity, perTeam int) string {
	if OnWaitingList(ga) || ga.Status.JoinedWaitingListAt != nil {
		return ""
	}
	mine := v.Waiters[req.Team]
	if perTeam > 0 && len(mine) >= perTeam {
		return fmt.Sprintf("team %s already has as many requests on the waiting lists of pool %s as the administrator allows "+
			"(waitingPerTeam %d); delete one it no longer needs, then request again", req.Team, req.Pool, perTeam)
	}
	held := slices.Clone(v.Held[req.Team])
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
// when an older member of the list fits too, that member places first and
// ga waits with NoCapacity at its place. It returns when to look again, 0
// when ga goes on. turn holds the pool's lock.
func (r *GPUReservationReconciler) waitForOlder(ctx context.Context, ga *v1alpha1.GPUReservation, pool *inventory.Pool,
	turn queueTurn, v queueView) time.Duration {
	if turn.q == nil {
		return 0
	}
	best, _ := pool.WholeCards()
	fits := func(m *v1alpha1.GPUReservation) bool {
		if n, whole := m.Spec.WholeCards(); whole {
			return int(n) <= best
		}
		return pool.FreeFor(m.Spec.SliceSize()) > 0
	}
	older, skipped := turn.q.olderFitting(ga, v.Capacity, fits, v.lim.Now)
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
	// The hold is internal: a member keeps its message while its place is
	// unchanged, so a release writes its status once, not twice.
	place := waitingPlace(ga, v.Capacity)
	if OnWaitingList(ga) && ga.Status.Waiting != nil && *ga.Status.Waiting == place {
		return olderTurnRecheck
	}
	r.waitInList(ga, pool.Name, olderTurnMessage(ga, pool.Name), v)
	return olderTurnRecheck
}

// waitingAssignmentsOfPool lists the members of the pool's waiting lists,
// except the one with UID except.
func (r *GPUReservationReconciler) waitingAssignmentsOfPool(ctx context.Context, pool string, except types.UID) []reconcile.Request {
	return r.assignmentsOfPoolWhere(ctx, pool, except, OnWaitingList)
}

// waitersForAssignment maps a reservation that left its pool's waiting list
// (leftWaitingListPredicate) to the members still on it, whose place moves
// up. Draining a list of n members costs O(n²) reconciles, by design; each
// writes only when its place changed.
func (r *GPUReservationReconciler) waitersForAssignment(ctx context.Context, obj client.Object) []reconcile.Request {
	ga, ok := obj.(*v1alpha1.GPUReservation)
	if !ok {
		return nil
	}
	return r.waitingAssignmentsOfPool(ctx, ga.Spec.Pool, ga.UID)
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
