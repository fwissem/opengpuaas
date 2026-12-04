package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// The waiting list when a pool is full (Part B, docs/architecture.md section
// 5, "Packing"). It is derived state, no object: the reservations of a pool
// that wait for capacity (OnWaitingList), one list per size, or one for the
// whole cards of a whole-card pool, in creation order (queueCompare). Under
// the pool's lock the oldest member that fits now places next; a request
// that fits waits while an older member fits too. The place is shown in
// status.waiting and in the NoCapacity message; it is informational and best
// effort, never read back. Quota is never a wait (O1): a refusal is final.

const (
	// waitlistCards is the list, and the size label, of whole cards.
	waitlistCards = "cards"
	// headTurnTTL bounds how long an older member that fits may hold back
	// younger requests without taking its turn; then it is skipped.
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
	return fmt.Sprintf("position %d of %d in the waiting list for %s in pool %s (best effort)", w.Position, w.Length, listName(ga), pool)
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
}

// olderFitting returns the oldest member of the pool's waiting list (members,
// in queue order) created before self that fits now, which goes first. A member that has held back
// younger requests for more than headTurnTTL is skipped (returned in
// skipped); its turn starts again once it no longer fits. q.mu is held.
func (q *poolQueue) olderFitting(self *v1alpha1.GPUReservation, members []*v1alpha1.GPUReservation,
	fits func(*v1alpha1.GPUReservation) bool, now time.Time) (older *v1alpha1.GPUReservation, skipped []*v1alpha1.GPUReservation) {
	if q.turns == nil {
		q.turns = map[types.UID]time.Time{}
	}
	listed := make(map[types.UID]bool, len(members))
	for _, m := range members {
		listed[m.UID] = true
	}
	for uid := range q.turns {
		if !listed[uid] {
			delete(q.turns, uid)
		}
	}
	for _, m := range members {
		if !fits(m) {
			delete(q.turns, m.UID)
			continue
		}
		if older != nil || !queueBefore(m, self) {
			continue
		}
		since, ok := q.turns[m.UID]
		if !ok {
			since = now
			q.turns[m.UID] = now
		}
		if now.Sub(since) > headTurnTTL {
			skipped = append(skipped, m)
			continue
		}
		older = m
	}
	return older, skipped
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
			"reservation %s/%s has had its turn in the waiting list of pool %s for more than %s without taking it; letting others proceed",
			s.Namespace, s.Name, pool.Name, headTurnTTL), "pool", pool.Name)
	}
	if older == nil {
		return 0
	}
	r.waitInList(ga, pool.Name, olderTurnMessage(ga, pool.Name), v)
	return olderTurnRecheck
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
