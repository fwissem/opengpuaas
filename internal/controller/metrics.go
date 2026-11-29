package controller

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/inventory"
	"github.com/fwissem/dra-gpu-portal/internal/placement"
)

// Metrics of the pools and of placement (docs/architecture.md, section 5,
// "Observability"), served by the manager's metrics endpoint. The labels
// are bounded: pools come from --pools, sizes and cards from the driver's
// ResourceSlices, reasons and results from the fixed sets below.
const (
	metricPoolDevices        = "gpuportal_pool_devices"
	metricCardRemainingRatio = "gpuportal_card_remaining_ratio"
	metricPlacements         = "gpuportal_placements_total"
	metricRequestsRejected   = "gpuportal_requests_rejected_total"
	metricQueueLength        = "gpuportal_queue_length"
	metricFullCardOnlyCards  = "gpuportal_full_card_only_cards"
	metricReservationMoves   = "gpuportal_reservation_moves_total"
	metricExpiryPodsStopped  = "gpuportal_expiry_pods_stopped_total"
	metricExpiryDeleted      = "gpuportal_expiry_assignments_deleted_total"

	// Values of the state label of metricPoolDevices.
	stateTotal = "total"
	stateFree  = "free"
	stateHeld  = "held"

	// Values of the result label of metricPlacements.
	placementPosition  = "position"
	placementPreferred = "preferred"
	placementFallback  = "fallback"
	placementNone      = "none"

	// Values of the result label of metricReservationMoves.
	moveMoved     = "moved"
	moveAbandoned = "abandoned"
	moveFailed    = "failed"
)

var (
	poolDevices = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricPoolDevices,
		Help: "Devices of a GPU pool per size: all of them (state=total), those that could be allocated now (state=free, each counted on its own), and those that would be free but are held back on cards reserved for whole-card use (state=held). total - free - held are in use or blocked by a device in use.",
	}, []string{"pool", "size", "state"})
	cardRemainingRatio = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricCardRemainingRatio,
		Help: "What remains of a card of a GPU pool, from 0 (full) to 1 (unused): the mean of its counters' remaining over offered, or its free devices over its devices for a card without counters.",
	}, []string{"pool", "card"})
	placements = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricPlacements,
		Help: "Placements of claims: allocated at the preferred position of the preferred card (position), elsewhere on the preferred card (preferred), on another card (fallback), or created without a preferred card (none).",
	}, []string{"pool", "result"})
	requestsRejected = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricRequestsRejected,
		Help: "Assignments refused or held back by the controller, by reason, counted when the reason is first reported.",
	}, []string{"reason"})
	queueLength = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricQueueLength,
		Help: "Assignments of a GPU pool waiting for the placement of another request of the pool to finish (reason Queued, --serialize-per-pool).",
	}, []string{"pool"})
	reservationMoves = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricReservationMoves,
		Help: "Moves of unused reservations to a fuller card (--move-unused-reservations): reserved again on the new card (moved), given up before the claim was released or because a pod started to use it (abandoned), or released but not reserved again (failed).",
	}, []string{"pool", "result"})
	expiryPodsStopped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricExpiryPodsStopped,
		Help: "Pods the controller deleted because they still used the claim of an assignment past its deletion date (expiry plus --expiry-grace).",
	}, []string{"pool"})
	expiryDeleted = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricExpiryDeleted,
		Help: "Assignments the controller deleted at their deletion date (expiry plus --expiry-grace).",
	}, []string{"pool"})
	fullCardOnlyCards = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricFullCardOnlyCards,
		Help: "Cards of a GPU pool reserved for whole-card use (fullCardOnly.<pool> of the policy parameters) that the pool has: they take requests of their full size only.",
	}, []string{"pool"})
)

// rejectionReasons are the values of the reason label of metricRequestsRejected.
var rejectionReasons = []string{
	v1alpha1.ReasonUnknownPool, v1alpha1.ReasonUnknownSize, v1alpha1.ReasonNoCapacity,
	v1alpha1.ReasonNoPoolAccess, v1alpha1.ReasonQuotaExceeded, v1alpha1.ReasonRejected, v1alpha1.ReasonMarkingTooLarge,
}

func init() {
	metrics.Registry.MustRegister(poolDevices, cardRemainingRatio, placements, requestsRejected, queueLength, fullCardOnlyCards, reservationMoves,
		expiryPodsStopped, expiryDeleted)
	// Every reason starts at zero, so a rate is defined before the first refusal.
	for _, r := range rejectionReasons {
		requestsRejected.WithLabelValues(r)
	}
}

// poolMetricsMu serialises the refreshes of the pool gauges, which remove a
// pool's series before setting them again.
var poolMetricsMu sync.Mutex

// recordPool sets the pool gauges from an inventory read with the allocated
// claims. Series of sizes or cards the pool no longer has are removed.
func recordPool(p *inventory.Pool) {
	if p == nil {
		return
	}
	poolMetricsMu.Lock()
	defer poolMetricsMu.Unlock()
	poolDevices.DeletePartialMatch(prometheus.Labels{"pool": p.Name})
	cardRemainingRatio.DeletePartialMatch(prometheus.Labels{"pool": p.Name})
	sizes := make([]resource.Quantity, 0, len(p.Sizes))
	for _, s := range p.Sizes {
		sizes = append(sizes, s.Memory)
		poolDevices.WithLabelValues(p.Name, s.Memory.String(), stateTotal).Set(float64(s.Total))
		poolDevices.WithLabelValues(p.Name, s.Memory.String(), stateFree).Set(float64(s.Free))
		poolDevices.WithLabelValues(p.Name, s.Memory.String(), stateHeld).Set(float64(s.Held))
	}
	for _, c := range p.Cards {
		cardRemainingRatio.WithLabelValues(p.Name, c.ID).Set(placement.RemainingRatio(c))
	}
	setPublishedSizes(p.Name, sizes)
}

// forgetPool removes the gauges of a pool whose DeviceClass is gone.
func forgetPool(name string) {
	poolMetricsMu.Lock()
	defer poolMetricsMu.Unlock()
	poolDevices.DeletePartialMatch(prometheus.Labels{"pool": name})
	cardRemainingRatio.DeletePartialMatch(prometheus.Labels{"pool": name})
	fullCardOnlyCards.DeleteLabelValues(name)
	setPublishedSizes(name, nil)
}

// recordFullCardOnly sets the number of the pool's cards reserved for
// whole-card use. The sizes publisher refreshes it.
func recordFullCardOnly(pool string, n int) {
	fullCardOnlyCards.WithLabelValues(pool).Set(float64(n))
}

// countRejection counts a refusal or hold-back of the given reason.
func countRejection(reason string) {
	requestsRejected.WithLabelValues(reason).Inc()
}

// recordQueueLength sets the number of assignments queued on the pool.
func recordQueueLength(pool string, n int) {
	queueLength.WithLabelValues(pool).Set(float64(n))
}

// initMoveMetrics starts every result of every pool at zero.
func initMoveMetrics(pools []string) {
	for _, p := range pools {
		for _, r := range []string{moveMoved, moveAbandoned, moveFailed} {
			reservationMoves.WithLabelValues(p, r)
		}
	}
}

// initExpiryMetrics starts the expiry counters of every pool at zero.
func initExpiryMetrics(pools []string) {
	for _, p := range pools {
		expiryPodsStopped.WithLabelValues(p)
		expiryDeleted.WithLabelValues(p)
	}
}

// countMove counts the outcome of a reservation move of the pool.
func countMove(pool, result string) {
	reservationMoves.WithLabelValues(pool, result).Inc()
}

// countPlacement counts a placement result of the pool.
func countPlacement(pool, result string) {
	placements.WithLabelValues(pool, result).Inc()
}

// afterCommit runs f once the reconcile's status is written, with its
// events and metric updates, so that in-memory state follows only the
// status that was stored: a reconcile that started from a stale cache and
// lost its write changes nothing. Outside a reconcile it runs f at once.
func (r *GPUAssignmentReconciler) afterCommit(f func()) { r.count(f) }

// count applies a metric update once the reconcile's status is written, as
// its events are; outside a reconcile it applies it at once.
func (r *GPUAssignmentReconciler) count(f func()) {
	if r.events == nil {
		f()
		return
	}
	r.events.count(f)
}

// MetricNames returns the names of the series of the controller's own
// metrics, as Prometheus stores them: a histogram's _bucket, _sum and _count
// series instead of its name. Checks of dashboards and alerts built on the
// metrics use it.
func MetricNames() []string {
	return []string{
		metricPoolDevices, metricCardRemainingRatio, metricPlacements, metricRequestsRejected, metricQueueLength,
		metricFullCardOnlyCards, metricReservationMoves, metricExpiryPodsStopped, metricExpiryDeleted,
		metricAssignments, metricAssignmentsExpiring, metricAssignmentsExpired, metricQuotaHard, metricQuotaUsed,
		metricTimeToReserved + "_bucket", metricTimeToReserved + "_sum", metricTimeToReserved + "_count",
	}
}
