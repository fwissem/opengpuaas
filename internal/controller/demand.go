package controller

import (
	"slices"
	"sync/atomic"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/demand"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// demandFigures are the pools' demand figures (internal/demand), kept in
// memory by the leader: refusals from the reconciler, samples from the sizes
// publisher. Building the reconciler starts them empty for its pools.
var demandFigures atomic.Pointer[demand.Tracker]

func init() {
	demandFigures.Store(demand.New(nil, time.Now))
}

// initDemand starts the demand figures of pools from nothing, and their
// counters at zero.
func initDemand(pools []string) {
	demandFigures.Store(demand.New(pools, time.Now))
	for _, p := range pools {
		requestsWaited.WithLabelValues(p)
		for _, r := range refusalReasons() {
			requestsRejectedByPool.WithLabelValues(p, r)
		}
	}
}

// refusalReasons are the values of the reason label of
// metricRequestsRejectedByPool: those of metricRequestsRejected but
// NoCapacity, a wait (metricRequestsWaited), and UnknownPool, which has no
// configured pool to label.
func refusalReasons() []string {
	return slices.DeleteFunc(slices.Clone(rejectionReasons), func(r string) bool {
		return r == v1alpha1.ReasonNoCapacity || r == v1alpha1.ReasonUnknownPool
	})
}

// countDemand counts a refusal of reason by pool, or a wait for capacity,
// for a pool the tracker keeps.
func countDemand(t *demand.Tracker, pool, reason string) {
	if !slices.Contains(t.Pools(), pool) {
		return
	}
	switch {
	case reason == v1alpha1.ReasonNoCapacity:
		requestsWaited.WithLabelValues(pool).Inc()
	case slices.Contains(refusalReasons(), reason):
		requestsRejectedByPool.WithLabelValues(pool, reason).Inc()
		t.Refuse(pool, reason)
		// The pool history's day (decision 38), stored by the history writer.
		historyDays.Load().Refuse(pool, reason, time.Now())
	}
}

// sampleDemand records the state of each pool: the devices its reservations
// hold, whether it is full (invs, Rule 2: the driver's slices) and the
// requests waiting for capacity.
func sampleDemand(t *demand.Tracker, pools []string, invs map[string]*inventory.Pool, items []v1alpha1.GPUReservation) {
	inUse, waiting := map[string]int{}, map[string]int{}
	for i := range items {
		a := &items[i]
		switch {
		case holdsDevices(a):
			inUse[a.Spec.Pool] += max(len(a.Status.Devices), 1)
		case a.DeletionTimestamp.IsZero() && waitsForPool(a, v1alpha1.ReasonNoCapacity, v1alpha1.ReasonQueued):
			waiting[a.Spec.Pool]++
		}
	}
	for _, p := range pools {
		t.Sample(p, inUse[p], poolFull(invs[p]), waiting[p])
	}
}

// holdsDevices tells whether a reservation holds its devices: its claim
// stays allocated until the release has finished.
func holdsDevices(a *v1alpha1.GPUReservation) bool {
	switch a.Status.Phase {
	case v1alpha1.PhaseReserved, v1alpha1.PhaseReleasing, v1alpha1.PhaseExpired:
		return a.Status.Device != ""
	}
	return false
}

// poolFull tells that the pool offers sizes and has no free device of any.
func poolFull(p *inventory.Pool) bool {
	return p != nil && len(p.Sizes) > 0 && !slices.ContainsFunc(p.Sizes, func(s inventory.Size) bool { return s.Free > 0 })
}
