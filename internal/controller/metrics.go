package controller

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/notify"
	"github.com/fwissem/opengpuaas/internal/placement"
)

// Metrics of the pools and of placement (docs/architecture.md, section 5,
// "Observability"), served by the manager's metrics endpoint. The labels
// are bounded: pools come from --pools, sizes and cards from the driver's
// ResourceSlices, reasons and results from the fixed sets below.
const (
	metricPoolDevices        = "opengpuaas_pool_devices"
	metricCardRemainingRatio = "opengpuaas_card_remaining_ratio"
	metricPlacements         = "opengpuaas_placements_total"
	metricRequestsRejected   = "opengpuaas_requests_rejected_total"
	metricQueueLength        = "opengpuaas_queue_length"
	metricFullCardOnlyCards  = "opengpuaas_full_card_only_cards"
	metricExpiryPodsStopped  = "opengpuaas_expiry_pods_stopped_total"
	metricExpiryPodsForced   = "opengpuaas_expiry_pods_force_stopped_total"
	metricExpiryDeleted      = "opengpuaas_expiry_assignments_deleted_total"
	metricIdleReleased       = "opengpuaas_reservations_idle_released_total"
	metricReclaims           = "opengpuaas_reclaims_total"
	metricStalePruned        = "opengpuaas_claim_stale_consumers_pruned_total"
	metricClaimsOrphaned     = "opengpuaas_claims_orphaned_total"
	metricPoolInfo           = "opengpuaas_pool_info"
	// metricRefusedDeleted counts the reservations refused for good at
	// admission that the controller deleted after refusedReservationTTL (F3).
	metricRefusedDeleted = "opengpuaas_refused_reservations_deleted_total"

	// Card health (Part B): the unhealthy cards by bounded reason, and the
	// transitions of cards between healthy and unhealthy.
	metricCardsUnhealthy        = "opengpuaas_cards_unhealthy"
	metricCardHealthTransitions = "opengpuaas_card_health_transitions_total"

	// Values of the to label of metricCardHealthTransitions.
	transitionUnhealthy = "unhealthy"
	transitionHealthy   = "healthy"

	// Maintenance mode (Part B): the cards in maintenance, and (state
	// metrics) the reservations still running on them, by state.
	metricCardsInMaintenance             = "opengpuaas_cards_in_maintenance"
	metricReservationsOnMaintenanceCards = "opengpuaas_reservations_on_maintenance_cards"

	// Values of the state label of the maintenance metrics.
	maintenanceScheduled = "scheduled"
	maintenanceStarted   = "started"

	// The activity source (--activity-source): its health, its polls and the
	// join of allocated devices to its readings.
	metricActivitySourceUp         = "opengpuaas_activity_source_up"
	metricActivitySourceInfo       = "opengpuaas_activity_source_info"
	metricActivityPolls            = "opengpuaas_activity_polls_total"
	metricActivityPollDuration     = "opengpuaas_activity_poll_duration_seconds"
	metricActivityDevicesUnmatched = "opengpuaas_activity_devices_unmatched"

	// GPU nodes whose driver publishes no device (decision 59, PH-2).
	metricNodesWithoutDevices = "opengpuaas_nodes_without_devices"
	// Nodes of a pool's driver that advertise device-plugin GPUs (decision 69).
	metricPoolNodesWithDevicePluginGPUs = "opengpuaas_pool_nodes_with_device_plugin_gpus"

	// The usage histories (decision 38): their writes by kind and result,
	// and their size as this leader last wrote them.
	metricUsageHistoryWrites = "opengpuaas_usage_history_writes_total"
	metricUsageHistoryBytes  = "opengpuaas_usage_history_bytes"

	// Update conflicts the reconcile of a reservation turned into a requeue.
	metricReconcileConflicts = "opengpuaas_reconcile_conflicts_total"
	metricRequestsHeld       = "opengpuaas_new_requests_held"
	metricPoolRequestsHeld   = "opengpuaas_pool_requests_held"

	// The billing record (decision 16): holds that are not in it, and the
	// health of its store and of the leader's ledger.
	metricBillingHoldNotRecorded = "opengpuaas_billing_hold_not_recorded_total"
	metricBillingStoreUnwritable = "opengpuaas_billing_store_unwritable"
	metricBillingLedgerReady     = "opengpuaas_billing_ledger_ready"
	metricBillingUpdateErrors    = "opengpuaas_billing_update_errors_total"
	metricBillingClockDifference = "opengpuaas_billing_clock_difference_seconds"

	// Values of the result label of metricActivityPolls.
	pollOK          = "ok"
	pollError       = "error"
	pollSignalError = "signal_error"

	// Values of the state label of metricPoolDevices.
	stateTotal = "total"
	stateFree  = "free"
	stateHeld  = "held"
	// stateUnhealthy: devices that would be free on an unhealthy card.
	stateUnhealthy = "unhealthy"
	// stateMaintenance: devices that would be free on a healthy card in
	// maintenance now.
	stateMaintenance = "maintenance"

	// Values of the result label of metricPlacements.
	placementPosition  = "position"
	placementPreferred = "preferred"
	placementFallback  = "fallback"
	placementNone      = "none"

	// The billing record's event counters (decision 16); the figures are in
	// billing_metrics.go.
	metricBillingRecordWrites    = "opengpuaas_billing_record_writes_total"
	metricBillingWriteFailures   = "opengpuaas_billing_store_write_failures_total"
	metricBillingRecordsRetired  = "opengpuaas_billing_records_retired_total"
	metricBillingOrphansClosed   = "opengpuaas_billing_orphans_closed_total"
	metricBillingSplitsExhausted = "opengpuaas_billing_splits_exhausted_total"

	// metricUnmanagedNodesReadFailures counts the failed lists of the nodes
	// outside OpenGPUaaS (decision 88). Alert on
	// increase(opengpuaas_unmanaged_nodes_read_failures_total[15m]) > 0:
	// new placements wait meanwhile.
	metricUnmanagedNodesReadFailures = "opengpuaas_unmanaged_nodes_read_failures_total"

	// Values of the result label of metricBillingRecordWrites.
	writeOK       = "ok"
	writeConflict = "conflict"
	writeError    = "error"

	// Values of the operation label of metricBillingWriteFailures.
	opCreate = "create"
	opUpdate = "update"
	opDelete = "delete"
)

var (
	poolDevices = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricPoolDevices,
		Help: "Devices of a GPU pool per size: all of them (state=total), those that could be allocated now (state=free, each counted on its own), those that would be free but are held back on cards reserved for whole-card use (state=held), those that would be free but whose card the driver reports unhealthy (state=unhealthy), and those that would be free on a card in maintenance now (state=maintenance). total - free - held - unhealthy - maintenance are in use or blocked by a device in use.",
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
	expiryPodsStopped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricExpiryPodsStopped,
		Help: "Deletions the controller made of pods that still used the claim of a deleted reservation past its stop date (its deletion date, expiry plus --expiry-grace, or now for a reservation reclaimed now): one per deletion, a re-deletion with the stop grace period of a pod already terminating included; " + metricExpiryPodsForced + " counts those made with the stop grace period.",
	}, []string{"pool"})
	expiryPodsForceStopped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricExpiryPodsForced,
		Help: "The deletions counted in " + metricExpiryPodsStopped + " that were made with the stop grace period (stopGracePeriod), shorter than the pod's own (event ForcedStop); a subset, never added to it.",
	}, []string{"pool"})
	expiryDeleted = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricExpiryDeleted,
		Help: "Assignments the controller deleted at their deletion date (expiry plus --expiry-grace).",
	}, []string{"pool"})
	idleReleased = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricIdleReleased,
		Help: "Reservations the controller released for inactivity (no GPU activity for idleReleaseDelay, after the warning) and deleted. Not counted in " + metricExpiryDeleted + ".",
	}, []string{"pool"})
	// PromQL: increase(opengpuaas_refused_reservations_deleted_total[1h]) by
	// reason; the stock per namespace is sum by (namespace)
	// (opengpuaas_assignments).
	refusedDeleted = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricRefusedDeleted,
		Help: "Reservations refused for good at admission (OverCreationLimit, OverStock) that the controller deleted refusedReservationTTL after the refusal, by reason. They held no GPU and leave no billing record.",
	}, []string{"reason"})
	reclaims = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricReclaims,
		Help: "Reservations reclaimed now (Reclaim now), counted once when the controller applies the reclaim (condition Reclaimed), with pods or without. The pods it stops count in " + metricExpiryPodsStopped + ".",
	}, []string{"pool"})
	staleConsumersPruned = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricStalePruned,
		Help: "Entries of deleted pods that the controller removed from the status.reservedFor of its claims (decision 46: the resourceclaim controller does not prune a claim that carries the reservation's entry).",
	}, []string{"pool"})
	// PromQL: increase(opengpuaas_claims_orphaned_total[1h]) > 0 alerts: a
	// cluster administrator must release the claim (decision 54).
	claimsOrphaned = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricClaimsOrphaned,
		Help: "Deleted reservations whose claim lost its owner reference but still holds them (Released False ClaimOrphaned, decision 54), counted once when the condition is set. The reservation stays, billed, until a cluster administrator releases the claim and removes its finalizer.",
	}, []string{"pool"})
	// The readable name is a label of this one gauge only, so that a join
	// can show it; no other series carries a name, a device name or a card
	// number, which change when cards are added.
	poolInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricPoolInfo,
		Help: "One series per listed GPU pool, always 1, carrying its readable name (status.readableName of its GPUPool) and its model, for joins with the metrics labelled by pool.",
	}, []string{"pool", "name", "model"})
	fullCardOnlyCards = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricFullCardOnlyCards,
		Help: "Cards of a GPU pool reserved for whole-card use (spec.wholeCardOnlyCards of its GPUPool) that the pool has: they take requests of their full size only.",
	}, []string{"pool"})
	cardsUnhealthy = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricCardsUnhealthy,
		Help: "Cards of a GPU pool the driver reports unhealthy (a NoSchedule or NoExecute taint on one of their devices), by reason: memory_errors, off_bus or other. They take no new reservation.",
	}, []string{"pool", "reason"})
	cardHealthTransitions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricCardHealthTransitions,
		Help: "Cards of a GPU pool that turned unhealthy (to=unhealthy) or healthy again (to=healthy), counted by the leader from one refresh of the pool's inventory to the next; the first refresh after a start counts nothing.",
	}, []string{"pool", "to"})
	cardsInMaintenance = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricCardsInMaintenance,
		Help: "Cards of a GPU pool in maintenance (spec.maintenance of its GPUPool), by state: scheduled before the date, started from it. Only entries that name a card of the pool count.",
	}, []string{"pool", "state"})

	// The source gauges have no label: a vector without labels serves no
	// series until it is set, so a controller with no source serves none and
	// an alert on source_up == 0 stays silent there.
	activitySourceUp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricActivitySourceUp,
		Help: "1 after a successful read of the activity source, 0 after a failed one. No series without a source.",
	}, nil)
	activitySourceInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricActivitySourceInfo,
		Help: "Always 1, labelled with the activity source the controller runs with (--activity-source): none, prometheus or simulated.",
	}, []string{"source"})
	activityPolls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricActivityPolls,
		Help: "Polls of the activity source, by result: ok; error (the source or the cache could not be read); signal_error (the source was read, but the reservations due for a status write could not all be handed to the reconciler before the poll's deadline).",
	}, []string{"result"})
	activityPollDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    metricActivityPollDuration,
		Help:    "Duration of one poll of the activity source: the cache reads and the source's read.",
		Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20},
	})
	activityDevicesUnmatched = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricActivityDevicesUnmatched,
		Help: "Allocated devices of the reservations whose usage was unknown in the last successful poll: a device the attributes cannot name, or one the source does not report.",
	}, nil)
	// nodesWithoutDevices is set by the sizes publisher, for the drivers of
	// the listed pools. Alert:
	//   max by (driver) (opengpuaas_nodes_without_devices) > 0 for 10m
	nodesWithoutDevices = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricNodesWithoutDevices,
		Help: "Nodes the GPU Operator labels as holding GPUs (nvidia.com/gpu.present=true or nvidia.com/mig.config.state=success) whose ResourceSlices of a pool's driver publish no device, by driver: restart the driver's kubelet plugin pod on them (a Warning NoDevicesPublished event names each).",
	}, []string{"driver"})
	// poolNodesWithDevicePluginGPUs is set by the sizes publisher, for the
	// drivers of the listed pools (decision 69). Alert
	// OpenGPUaaSDevicePluginGPUsOnPoolNode:
	//   max by (driver) (opengpuaas_pool_nodes_with_device_plugin_gpus) > 0 for 10m
	poolNodesWithDevicePluginGPUs = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricPoolNodesWithDevicePluginGPUs,
		Help: "Nodes with a ResourceSlice of a pool's driver whose allocatable resources hold a device-plugin GPU (nvidia.com/gpu, nvidia.com/gpu.shared, nvidia.com/mig-*), by driver: a pod of a namespace with no team can take a card of the pool there outside any reservation; switch the device plugin off on those nodes (a Warning DevicePluginGPUs event names each).",
	}, []string{"driver"})

	// historyWrites counts the history writes by kind (reservation, card,
	// pool) and result (written, skipped, conflict, failed; dropped: slots
	// past the pending bound; capped: cards past the card bound). Alert:
	//   sum by (kind) (rate(opengpuaas_usage_history_writes_total{result="failed"}[15m])) > 0
	historyWrites = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricUsageHistoryWrites,
		Help: "Writes of the usage histories (GPUUsageHistory, GPUPoolHistory) by kind and result; dropped counts slots lost past the pending bound, capped cards past the card bound.",
	}, []string{"kind", "result"})
	// reconcileConflicts counts the update conflicts of a reservation's
	// reconcile that were requeued quietly (C3-14); one that repeats
	// maxConflictRun times for an object is returned as an error again.
	reconcileConflicts = prometheus.NewCounter(prometheus.CounterOpts{
		Name: metricReconcileConflicts,
		Help: "Update conflicts of a GPUReservation reconcile requeued after a short delay, not returned as an error.",
	})
	// requestsHeld is kept by freshCopy.run; 0 on a controller that does not
	// lead.
	requestsHeld = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: metricRequestsHeld,
		Help: "1 while a controller that has started does not see the whole cluster yet: no new reservation is placed, everything else goes on.",
	})
	// poolRequestsHeld is kept by tendSlot, for the managed pools only
	// (poolslot.go): no series on a site without one.
	poolRequestsHeld = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricPoolRequestsHeld,
		Help: "1 while a managed pool places no new reservation, because the answer to a request for a GPU is not known, or the pool cannot be read or written, by pool.",
	}, []string{"pool"})
	// historyBytes is the serialised size of every history as this leader
	// last wrote it, by kind; reset at election. At most (measured
	// reservations + cards) x 18 KiB, plus pools x 44 KiB.
	historyBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricUsageHistoryBytes,
		Help: "Serialised size in bytes of the usage histories as this leader last wrote them, by kind (reservation, card, pool).",
	}, []string{"kind"})

	billingHoldNotRecorded = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricBillingHoldNotRecorded,
		Help: "Holds of a GPU released without being in their billing record (a BillingHoldNotRecorded Warning each), by reason: no_team, namespace_gone, card_memory_unknown, record_full, store_unwritable, attributes_unknown, record_deleted, no_record, unknown.",
	}, []string{"reason"})
	// Without labels, served once set: by the leader, after its first
	// record write or read, or ledger rebuild.
	billingStoreUnwritable = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricBillingStoreUnwritable,
		Help: "1 after a failed write or read of a billing record (the records are not being kept up to date), 0 after a successful write.",
	}, nil)
	// Without labels too, served from the first write of a record.
	billingClockDifference = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricBillingClockDifference,
		Help: "How far the controller's clock was ahead of the API server's at the last write of a billing record, in seconds (negative: behind; 0: within that write). From 300 on, bills are set aside as impossible. Alert on abs() > 60.",
	}, nil)
	billingUpdateErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: metricBillingUpdateErrors,
		Help: "Reconciles whose billing record could not be brought up to date (a failed read or write, prices that cannot be read, or a conflict twice), retried at 15 s, or with a growing delay once the GPU is freed and only the finalizer waits.",
	})
	billingLedgerReady = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricBillingLedgerReady,
		Help: "1 once the leader's billing ledger is rebuilt from the store, 0 while it is not (no retention run; the records are read by name).",
	}, nil)
	billingRecordWrites = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricBillingRecordWrites,
		Help: "Put attempts of a billing record (GPUUsageRecord) by the controller, creates and updates (deletes are not counted here), by result: ok; conflict (changed since read: read again and retried once); error (the write failed, or the record was deleted since read).",
	}, []string{"result"})
	billingWriteFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricBillingWriteFailures,
		Help: "Writes of a billing record that failed, by operation (create, update, delete): a store that cannot be written. A conflict and a record deleted since read are not failures of the store.",
	}, []string{"operation"})
	billingRecordsRetired = prometheus.NewCounter(prometheus.CounterOpts{
		Name: metricBillingRecordsRetired,
		Help: "Ended billing records the keeper deleted past the retention (billingRetentionMonths).",
	})
	billingOrphansClosed = prometheus.NewCounter(prometheus.CounterOpts{
		Name: metricBillingOrphansClosed,
		Help: "Billing records the keeper closed as Orphaned, at the time it found them (an estimated end): their reservation went without its release.",
	})
	billingSplitsExhausted = prometheus.NewCounter(prometheus.CounterOpts{
		Name: metricBillingSplitsExhausted,
		Help: "Billing records that ran out of intervals: their open interval records no further change of team, organisation, level, kind or price until it closes (SplitsExhausted).",
	})
	unmanagedNodesReadFailures = prometheus.NewCounter(prometheus.CounterOpts{
		Name: metricUnmanagedNodesReadFailures,
		Help: "Failed lists of the nodes labelled opengpuaas.io/managed=false: new placements wait meanwhile, and the published figures keep the nodes last read.",
	})
)

// rejectionReasons are the values of the reason label of metricRequestsRejected.
var rejectionReasons = []string{
	v1alpha1.ReasonUnknownPool, v1alpha1.ReasonUnknownSize, v1alpha1.ReasonNoCapacity,
	v1alpha1.ReasonOverQuota, v1alpha1.ReasonOverNamespaceCap,
	v1alpha1.ReasonPoolNotOpen, v1alpha1.ReasonNamespaceResourceQuota,
	v1alpha1.ReasonRejected, v1alpha1.ReasonNoTeamLabel, v1alpha1.ReasonMarkingTooLarge,
	v1alpha1.ReasonNoLevel, v1alpha1.ReasonBelowLevel,
	v1alpha1.ReasonTooManyCards, v1alpha1.ReasonPoolModeMismatch, v1alpha1.ReasonCardMemoryUnknown,
	v1alpha1.ReasonOverLifetimeLimit, v1alpha1.ReasonMIGModeMismatch, v1alpha1.ReasonOverCreationLimit,
	v1alpha1.ReasonOverStock, v1alpha1.ReasonNoDevicePublished, v1alpha1.ReasonQuotaHeldByUnpublished,
	v1alpha1.ReasonOverWaitingLimit, v1alpha1.ReasonUnmanagedCardUnnamed,
}

func init() {
	metrics.Registry.MustRegister(poolDevices, cardRemainingRatio, placements, requestsRejected, queueLength, fullCardOnlyCards,
		expiryPodsStopped, expiryPodsForceStopped, expiryDeleted, idleReleased, reclaims, staleConsumersPruned, claimsOrphaned, refusedDeleted, poolInfo,
		cardsUnhealthy, cardHealthTransitions, cardsInMaintenance,
		activitySourceUp, activitySourceInfo, activityPolls, activityPollDuration, activityDevicesUnmatched, nodesWithoutDevices,
		poolNodesWithDevicePluginGPUs,
		billingHoldNotRecorded, billingStoreUnwritable, billingLedgerReady, billingUpdateErrors, billingClockDifference,
		billingRecordWrites, billingWriteFailures, billingRecordsRetired, billingOrphansClosed, billingSplitsExhausted,
		historyWrites, historyBytes, reconcileConflicts, requestsHeld, poolRequestsHeld, policyParamsPresent, unmanagedNodesReadFailures)
	// The maintenance webhook (decision 87), served even when it is off.
	metrics.Registry.MustRegister(notify.Collectors()...)
	// Every reason starts at zero, so a rate is defined before the first refusal.
	for _, r := range rejectionReasons {
		requestsRejected.WithLabelValues(r)
	}
	for _, k := range []string{historyReservation, historyCard, historyPool} {
		historyBytes.WithLabelValues(k)
		for _, r := range []string{historyWritten, historySkipped, historyConflict, historyFailed, historyDropped, historyCapped} {
			historyWrites.WithLabelValues(k, r)
		}
	}
	for _, r := range holdReasons {
		billingHoldNotRecorded.WithLabelValues(r)
	}
	for _, r := range finalRefusals {
		refusedDeleted.WithLabelValues(r)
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
		poolDevices.WithLabelValues(p.Name, s.Memory.String(), stateUnhealthy).Set(float64(s.Unhealthy))
		poolDevices.WithLabelValues(p.Name, s.Memory.String(), stateMaintenance).Set(float64(s.Maintenance))
	}
	sick := map[string]int{"memory_errors": 0, "off_bus": 0, "other": 0}
	away := map[string]int{maintenanceScheduled: 0, maintenanceStarted: 0}
	now := time.Now()
	for _, c := range p.Cards {
		cardRemainingRatio.WithLabelValues(p.Name, c.ID).Set(placement.RemainingRatio(c))
		if c.Health != inventory.HealthOK {
			sick[healthLabel(c.Health)]++
		}
		switch {
		case c.Maintenance == nil:
		case c.Maintenance.After(now):
			away[maintenanceScheduled]++
		default:
			away[maintenanceStarted]++
		}
	}
	for reason, n := range sick {
		cardsUnhealthy.WithLabelValues(p.Name, reason).Set(float64(n))
	}
	for state, n := range away {
		cardsInMaintenance.WithLabelValues(p.Name, state).Set(float64(n))
	}
	setPublishedSizes(p.Name, sizes)
}

// forgetPool removes the gauges of a pool whose DeviceClass is gone.
func forgetPool(name string) {
	poolMetricsMu.Lock()
	defer poolMetricsMu.Unlock()
	poolDevices.DeletePartialMatch(prometheus.Labels{"pool": name})
	cardRemainingRatio.DeletePartialMatch(prometheus.Labels{"pool": name})
	cardsUnhealthy.DeletePartialMatch(prometheus.Labels{"pool": name})
	cardHealthTransitions.DeletePartialMatch(prometheus.Labels{"pool": name})
	cardsInMaintenance.DeletePartialMatch(prometheus.Labels{"pool": name})
	fullCardOnlyCards.DeleteLabelValues(name)
	setPublishedSizes(name, nil)
}

// recordPoolInfo sets the info series of a listed pool, replacing the one it
// had under another name or model. name and model are as the status holds
// them: at most 128 and 64 bytes.
func recordPoolInfo(pool, name, model string) {
	poolMetricsMu.Lock()
	defer poolMetricsMu.Unlock()
	poolInfo.DeletePartialMatch(prometheus.Labels{"pool": pool})
	poolInfo.WithLabelValues(pool, name, model).Set(1)
}

// recordFullCardOnly sets the number of the pool's cards reserved for
// whole-card use. The sizes publisher refreshes it.
func recordFullCardOnly(pool string, n int) {
	fullCardOnlyCards.WithLabelValues(pool).Set(float64(n))
}

// countRejection counts a refusal or hold-back of the given reason, and by
// pool in the demand figures.
func countRejection(pool, reason string) {
	requestsRejected.WithLabelValues(reason).Inc()
	countDemand(demandFigures.Load(), pool, reason)
}

// recordQueueLength sets the number of assignments queued on the pool.
func recordQueueLength(pool string, n int) {
	queueLength.WithLabelValues(pool).Set(float64(n))
}

// initExpiryMetrics starts the expiry and idle release counters of every
// pool at zero.
func initExpiryMetrics(pools []string) {
	for _, p := range pools {
		expiryPodsStopped.WithLabelValues(p)
		expiryPodsForceStopped.WithLabelValues(p)
		expiryDeleted.WithLabelValues(p)
		idleReleased.WithLabelValues(p)
		reclaims.WithLabelValues(p)
		staleConsumersPruned.WithLabelValues(p)
		claimsOrphaned.WithLabelValues(p)
	}
}

// countPlacement counts a placement result of the pool.
func countPlacement(pool, result string) {
	placements.WithLabelValues(pool, result).Inc()
}

// count applies a metric update once the reconcile's status is written, as
// its events are; outside a reconcile it applies it at once.
func (r *GPUReservationReconciler) count(f func()) {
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
		metricFullCardOnlyCards, metricExpiryPodsStopped, metricExpiryPodsForced, metricExpiryDeleted, metricIdleReleased, metricReclaims,
		metricStalePruned, metricClaimsOrphaned, metricRefusedDeleted, metricPoolInfo,
		metricAssignments, metricAssignmentsExpiring, metricAssignmentsExpired,
		metricTeamQuotaLimit, metricTeamQuotaUsed, metricTeamPoolOpen, metricNamespaceQuotaUsed, metricNamespaceCap,
		metricNamespacesByLevel,
		metricAssignmentsByKind, metricLifetimeAwaitingApproval, metricTeamLifetimeLimit, metricTeamLifetimeUsed,
		metricTimeToReserved + "_bucket", metricTimeToReserved + "_sum", metricTimeToReserved + "_count",
		metricReservationsIdle, metricReservationsUnknown, metricReservationsOversized, metricReservationsIdleReleaseScheduled,
		metricPoolMIGMode, metricPoolMIGModeMismatch, metricReservationsNotPublished,
		metricCardsUnhealthy, metricCardHealthTransitions, metricReservationsCardUnhealthy,
		metricCardsInMaintenance, metricReservationsOnMaintenanceCards,
		metricActivitySourceUp, metricActivitySourceInfo, metricActivityPolls, metricActivityDevicesUnmatched, metricNodesWithoutDevices,
		metricPoolNodesWithDevicePluginGPUs,
		metricActivityPollDuration + "_bucket", metricActivityPollDuration + "_sum", metricActivityPollDuration + "_count",
		metricBillingHoldNotRecorded, metricBillingStoreUnwritable, metricBillingLedgerReady, metricBillingUpdateErrors, metricBillingClockDifference,
		metricBillingReservedGBHours, metricBillingReservedCardHours, metricBillingCostUnits, metricBillingAmount, metricBillingUnpricedGBHours,
		metricBillingUsedGPUHours, metricBillingNamespaceGBHours, metricBillingNamespaceCost, metricBillingOpenIntervals,
		metricBillingRecords, metricBillingNotCharged,
		metricBillingRecordWrites, metricBillingWriteFailures, metricBillingRecordsRetired, metricBillingOrphansClosed,
		metricBillingSplitsExhausted,
		metricRequestsRejectedByPool, metricRequestsWaited, metricRequestsWaiting, metricPoolInUsePeak, metricPoolFullSeconds,
		metricWaitingListLength, metricWaitingListOldest,
		metricUsageHistoryWrites, metricUsageHistoryBytes, metricReconcileConflicts, metricRequestsHeld, metricPoolRequestsHeld, metricPoolBeingRemoved,
		metricPolicyParamsPresent, metricUnmanagedNodesReadFailures,
		notify.MetricDeliveries, notify.MetricConfigured, notify.MetricQueueLength,
	}
}

// initBillingMetrics starts the billing write counters at zero, with
// billing on.
func initBillingMetrics() {
	for _, r := range []string{writeOK, writeConflict, writeError} {
		billingRecordWrites.WithLabelValues(r)
	}
	for _, op := range []string{opCreate, opUpdate, opDelete} {
		billingWriteFailures.WithLabelValues(op)
	}
}

// clockDifference is how far this clock is ahead of the API server's, which
// dated a write written (to the second) that this clock saw go at before and
// answered at after: 0 when that fits, so that a slow answer is no difference.
func clockDifference(before, after, written time.Time) time.Duration {
	switch {
	case written.Add(time.Second).Before(before):
		return before.Sub(written.Add(time.Second))
	case written.After(after):
		return after.Sub(written)
	}
	return 0
}

// countedStore counts the writes of the billing records it passes on, and
// compares the clocks at each (decision 103).
type countedStore struct{ billing.Store }

// Put implements billing.Store.
func (s countedStore) Put(ctx context.Context, r billing.Record) (billing.Record, error) {
	before := time.Now()
	out, err := s.Store.Put(ctx, r)
	if err == nil && !out.Written.IsZero() {
		billingClockDifference.WithLabelValues().Set(clockDifference(before, time.Now(), out.Written).Seconds())
	}
	op := opUpdate
	if r.Version == "" {
		op = opCreate
	}
	switch {
	case err == nil:
		billingRecordWrites.WithLabelValues(writeOK).Inc()
	case errors.Is(err, billing.ErrGone): // deleted since read: no store failure
		billingRecordWrites.WithLabelValues(writeError).Inc()
	case errors.Is(err, billing.ErrConflict):
		billingRecordWrites.WithLabelValues(writeConflict).Inc()
	default:
		billingRecordWrites.WithLabelValues(writeError).Inc()
		billingWriteFailures.WithLabelValues(op).Inc()
	}
	return out, err
}

// Delete implements billing.Store.
func (s countedStore) Delete(ctx context.Context, r billing.Record) error {
	err := s.Store.Delete(ctx, r)
	if err != nil && !errors.Is(err, billing.ErrConflict) {
		billingWriteFailures.WithLabelValues(opDelete).Inc()
	}
	return err
}

// initActivityMetrics records the source the controller runs with and, with
// one, starts its poll counters at zero.
func initActivityMetrics(source string) {
	activitySourceInfo.WithLabelValues(source).Set(1)
	if source == ActivityNone {
		return
	}
	activityPolls.WithLabelValues(pollOK)
	activityPolls.WithLabelValues(pollError)
	activityPolls.WithLabelValues(pollSignalError)
}
