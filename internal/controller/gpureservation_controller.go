package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/churn"
	"github.com/fwissem/opengpuaas/internal/history"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/notify"
	"github.com/fwissem/opengpuaas/internal/placement"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
	"github.com/fwissem/opengpuaas/internal/usage"
)

const (
	// reconcileTimeout bounds every API call made by one reconcile.
	reconcileTimeout = 30 * time.Second
	// mapTimeout bounds the list made when a namespace changes.
	mapTimeout = 10 * time.Second
	// shortRequeue is a fallback while waiting for a claim to be deleted; the
	// claim's events normally requeue the assignment first.
	shortRequeue = 2 * time.Second
	// inUseRequeue is used while pods still use the claim of a deleted assignment.
	inUseRequeue = 10 * time.Second
	// consumerRecheck is used while the claim of a reserved assignment lists
	// pods: nothing writes the claim when a user pod goes, and only
	// allocation pods are watched, so the stale entry would wait for an
	// unrelated event (decision 46).
	consumerRecheck = 30 * time.Second
	// missingClassRequeue is used while the requested DeviceClass is missing.
	missingClassRequeue = 30 * time.Second
	// podRejectedRequeue is used while the API server refuses the allocation
	// pod, for example because of a quota.
	podRejectedRequeue = 30 * time.Second
	// conflictRequeue is used when the status write lost to a newer version.
	conflictRequeue = 200 * time.Millisecond
	// quotaRequeue is used while a ResourceQuota of the namespace refuses the
	// claim (NamespaceResourceQuota); the controller does not watch quotas.
	quotaRequeue = 30 * time.Second
	// noCapacityRequeue is used while no device of the requested size is
	// free; a change of the pool's slices or the release of a claim normally
	// requeues the assignment first.
	noCapacityRequeue = 30 * time.Second
	// markingTooLargeRequeue is when an assignment held back by a marking too
	// large for one selector looks again; the GPUPool watch requeues it when
	// the list changes, this is the bound.
	markingTooLargeRequeue = 60 * time.Second
	// maxConcurrentReconciles is how many assignments are reconciled at once.
	maxConcurrentReconciles = 2
)

// Event reasons.
const (
	eventRejected = "Rejected"
	eventReserved = "Reserved"
	// eventDurationStarted: the duration now counts from the first hold
	// (reservationDurationFrom Reserved, decision 85); it says the new end.
	eventDurationStarted = "DurationStarted"
	eventExpired         = "Expired"
	eventUnschedulable   = "Unschedulable"
	eventPreparationLate = "PreparationLate"
	eventReleased        = "Released"
	eventClaimInUse      = "ClaimInUse"
	eventAllocationLost  = "AllocationLost"
	eventNameConflict    = "NameConflict"
	eventClaimDeleted    = "ClaimDeleted"
	eventPodRejected     = "PodRejected"
	eventNoCapacity      = "NoCapacity"
	eventPoolDisabled    = "PoolDisabled"
	eventPoolEnabled     = "PoolEnabled"
	// eventPoolBeingRemoved: the reservation's pool is being removed.
	eventPoolBeingRemoved = "PoolBeingRemoved"
	// eventPlacementFallback: the scheduler allocated a packed claim through
	// its "any" alternative, on another card than the preferred one.
	eventPlacementFallback = "PlacementFallback"
	// eventClaimRecreated: a claim not yet allocated was deleted to be made
	// again, because the whole-card marking changed under it.
	eventClaimRecreated = "ClaimRecreated"
	// eventMarkingTooLarge: the exclusion of the reserved cards does not fit
	// in one claim selector.
	eventMarkingTooLarge = "MarkingTooLarge"
	// eventPositionFallback: the scheduler allocated a claim with a position
	// alternative through "preferred": on the preferred card, not at the
	// preferred position. A fallback to "any" records eventPlacementFallback
	// only.
	eventPositionFallback = "PositionFallback"
)

// GPUReservationReconciler turns a GPUReservation into a ResourceClaim that is
// allocated and reserved for the assignment as long as it exists.
type GPUReservationReconciler struct {
	client    client.Client
	apiReader client.Reader
	// serverTime reads the API server's time (serverTime); nil: this node's
	// clock is right (tests). nodeNow is this node's clock, nil: time.Now.
	serverTime func(context.Context, client.ObjectKey) (time.Time, error)
	nodeNow    func() time.Time
	// clock, set on the per-reconcile copy, dates the turns of a hold.
	clock    *turnClock
	recorder record.EventRecorder
	cfg      Config
	// events is set on the per-reconcile copy of the reconciler; recorder
	// then writes to it.
	events *eventBuffer
	// warned remembers the missing device attributes already logged.
	warned *sync.Map
	// queues is the per-pool gate of --serialize-per-pool.
	queues *poolQueues
	// slots keeps the slots of the managed pools (poolslot.go); nil without
	// one.
	slots *poolSlots
	// fresh holds a new controller's first decision back until its copy of the
	// cluster is complete (freshcopy.go); nil: never.
	fresh *freshCopy
	// wakes are the waiting-list members a change of their pool woke, and
	// wakeNext the channel a member that did not place passes the wake on
	// through (decision 81); shared by the copies. wake is the per-reconcile
	// copy's part in a wake.
	wakes    *wakeSet
	wakeNext chan event.GenericEvent
	wake     *wakeTurn
	// position is --position-preference, resolved by Config.Validate; a
	// pointer so the per-reconcile copies share it (setPositionPreference).
	position *atomic.Bool
	// grace is --expiry-grace in nanoseconds, resolved by Config.Validate;
	// a pointer so the per-reconcile copies share it (setExpiryGrace).
	grace *atomic.Int64
	// releaseDelay and expiryDelay are --release-stop-delay and
	// --expiry-stop-delay in nanoseconds, shared the same way
	// (setStopDelays).
	releaseDelay, expiryDelay *atomic.Int64
	// teamPublisher publishes the GPUTeam statuses and holds the team keys.
	teamPublisher *TeamPublisher
	// The queue is shared. Only the per-reconcile copy holds pool identity.
	reservationNotices    interface{ Enqueue(notify.Event) }
	reservationNoticePool string
	// sizesPublisher writes the GPUPool statuses (set by SetupWithManager).
	sizesPublisher *SizesPublisher
	// usage is the activity poller; it holds nil with --activity-source=none.
	// A pointer so the per-reconcile copies share it.
	usage *atomic.Pointer[usagePoller]
	// usageChanged receives the reservations whose usage is due for a write.
	usageChanged chan event.GenericEvent
	// billing holds the store of the billing records and its ledger; nil
	// inside: billing is off (no application namespace). A pointer so the
	// per-reconcile copies share it.
	billing *atomic.Pointer[billingBackend]
	// creations is the churn limit's creation log (decision 32), fed by the
	// GPUReservation informer; creationsSynced tells when the handler has
	// seen the informer's initial list. creationWindow is the window in
	// nanoseconds: an hour, shortened by tests only. Pointers, so the
	// per-reconcile copies share them.
	creations       *churn.Log
	creationsSynced func() bool
	creationWindow  *atomic.Int64
	// history writes the usage histories (decision 38), fed by the usage
	// poller and the sizes publisher. A pointer, shared by the copies.
	history *historyWriter
}

// NewGPUReservationReconciler builds the reconciler from the manager.
func NewGPUReservationReconciler(mgr ctrl.Manager, cfg Config) (*GPUReservationReconciler, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid controller configuration: %w", err)
	}
	position := &atomic.Bool{}
	position.Store(cfg.PositionPreferenceOn())
	initTimeToReserved(cfg.Pools)
	initDemand(cfg.Pools)
	historyDays.Store(history.NewDays(cfg.Pools, refusalReasons()))
	initExpiryMetrics(cfg.Pools)
	initActivityMetrics(cfg.Activity.Source)
	grace := &atomic.Int64{}
	grace.Store(int64(*cfg.ExpiryGrace))
	releaseDelay, expiryDelay := &atomic.Int64{}, &atomic.Int64{}
	releaseDelay.Store(int64(*cfg.ReleaseStopDelay))
	expiryDelay.Store(int64(*cfg.ExpiryStopDelay))
	window := &atomic.Int64{}
	window.Store(int64(churn.Window))
	readDates(mgr.GetHTTPClient()) // before the manager starts: nothing uses it yet
	return &GPUReservationReconciler{
		serverTime:   serverTime(mgr.GetAPIReader()),
		position:     position,
		grace:        grace,
		releaseDelay: releaseDelay,
		expiryDelay:  expiryDelay,
		client:       mgr.GetClient(),
		apiReader:    mgr.GetAPIReader(),
		// The new events API recorder (GetEventRecorder) writes events.k8s.io
		// events; the controller's RBAC grants core events, which this one writes.
		//lint:ignore SA1019 core events are what the ClusterRole grants.
		recorder: mgr.GetEventRecorderFor(ControllerName),
		cfg:      cfg,
		warned:   &sync.Map{},
		queues:   newPoolQueues(cfg.SerializePerPool, cfg.SerializeTimeout),
		slots:    newPoolSlots(cfg, mgr.GetClient(), mgr.GetAPIReader()),
		fresh:    newFreshCopy(mgr.GetClient(), mgr.GetAPIReader()),
		wakes:    newWakeSet(),
		wakeNext: make(chan event.GenericEvent),

		usage:        &atomic.Pointer[usagePoller]{},
		usageChanged: make(chan event.GenericEvent),
		billing:      &atomic.Pointer[billingBackend]{},

		creations:      churn.New(time.Now),
		creationWindow: window,
		history:        newHistoryWriter(mgr.GetClient(), mgr.GetAPIReader(), cfg),
	}, nil
}

// reconcileRateLimiter is controller-runtime's per-item exponential backoff
// (with the overall bucket of 10 per second, burst 100) with the cap lowered
// from 1000 s to a minute: a persistent failure of any
// step (claim delete, allocation pod removal, finalizer or status patch)
// retries within a minute, so a release or an expiry is never held for
// minutes.
func reconcileRateLimiter() workqueue.TypedRateLimiter[reconcile.Request] {
	return workqueue.NewTypedMaxOfRateLimiter(
		workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](5*time.Millisecond, time.Minute),
		&workqueue.TypedBucketRateLimiter[reconcile.Request]{Limiter: rate.NewLimiter(rate.Limit(10), 100)},
	)
}

// SetupWithManager registers the reconciler and its watches.
func (r *GPUReservationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// The status of every GPUTeam, and the team label keys, read live; a
	// change of the keys re-evaluates every assignment (keysChanged).
	tp := NewTeamPublisher(mgr.GetCache(), r.client, r.cfg.PolicyParams)
	tp.pools = r.cfg.Pools
	tp.managed = r.cfg.ManagedPools
	tp.recorder = r.recorder
	tp.measuresIdle = r.cfg.Activity.Source != ActivityNone
	r.teamPublisher = tp
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &v1alpha1.GPUTeam{}, gpuTeamTeamField, func(o client.Object) []string {
		if gt, ok := o.(*v1alpha1.GPUTeam); ok {
			return []string{gt.Spec.Team}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("index GPUTeams by team: %w", err)
	}
	byPool := func(o client.Object) []string {
		if ga, ok := o.(*v1alpha1.GPUReservation); ok {
			return []string{ga.Spec.Pool}
		}
		return nil
	}
	idx := mgr.GetFieldIndexer()
	if err := idx.IndexField(context.Background(), &v1alpha1.GPUReservation{},
		gpuReservationPoolField, byPool); err != nil {
		return fmt.Errorf("index GPUReservations by pool: %w", err)
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &v1alpha1.GPUReservation{}, gpuReservationTeamField, func(o client.Object) []string {
		if ga, ok := o.(*v1alpha1.GPUReservation); ok && ga.Status.Team != "" {
			return []string{ga.Status.Team}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("index GPUReservations by team: %w", err)
	}
	if err := r.observeCreations(mgr); err != nil {
		return err
	}
	b := ctrl.NewControllerManagedBy(mgr).
		Named(ControllerName).
		// A panic is recovered, so a deferred turn.done always releases the
		// pool's lock (enterPool). The rate limiter caps the backoff of a
		// failing item at one minute (reconcileRateLimiter).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: maxConcurrentReconciles,
			RecoverPanic:            ptr.To(true),
			RateLimiter:             reconcileRateLimiter(),
		}).
		For(&v1alpha1.GPUReservation{}, builder.WithPredicates(readChangedPredicate())).
		Owns(&resourcev1.ResourceClaim{}).
		Owns(&corev1.Pod{}).
		Watches(&corev1.Namespace{},
			handler.EnqueueRequestsFromMapFunc(r.assignmentsInNamespace),
			builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Watches(&resourcev1.ResourceSlice{},
			handler.EnqueueRequestsFromMapFunc(r.assignmentsForSlice),
			builder.WithPredicates(sliceDevicesChangedPredicate())).
		// Owns requeues only the claim's own assignment; a released claim
		// also frees a device for the assignments waiting on its pool.
		Watches(&resourcev1.ResourceClaim{},
			handler.EnqueueRequestsFromMapFunc(r.noCapacityAssignmentsForClaim),
			builder.WithPredicates(claimReleasedPredicate())).
		// One placement at a time per pool: a reservation, a failure or a
		// deletion of an assignment releases the queued ones of its pool.
		Watches(&v1alpha1.GPUReservation{},
			handler.EnqueueRequestsFromMapFunc(r.queuedForAssignment),
			builder.WithPredicates(queueReleasePredicate())).
		// A reservation leaving its pool's waiting list moves the others up.
		Watches(&v1alpha1.GPUReservation{},
			handler.EnqueueRequestsFromMapFunc(r.waitersForAssignment),
			builder.WithPredicates(leftWaitingListPredicate())).
		Watches(&resourcev1.ResourceClaim{},
			handler.EnqueueRequestsFromMapFunc(r.queuedForClaim),
			builder.WithPredicates(claimReservationChangedPredicate())).
		// A claim gone (deleted, or its reservation released) lowers its
		// team's usage: the WithinQuota condition of the team's other
		// reservations of the pool is judged again.
		Watches(&resourcev1.ResourceClaim{},
			handler.EnqueueRequestsFromMapFunc(r.heldOfTeamForClaim),
			builder.WithPredicates(claimDeletedPredicate())).
		// An administrator switching a pool off or on (spec.enabled), or a
		// GPUPool created or deleted, re-evaluates the pool's assignments; so
		// does a change of its detected MIG mode or of its MIGModeMismatch
		// condition (the requests the gate holds). A new applied weight
		// (status.appliedPricing) splits the billing records of the pool's
		// reservations.
		Watches(&v1alpha1.GPUPool{},
			handler.EnqueueRequestsFromMapFunc(r.assignmentsOfPool),
			builder.WithPredicates(predicate.Or[client.Object](predicate.GenerationChangedPredicate{},
				migStatusChangedPredicate(), appliedPricingChangedPredicate()))).
		// A team switched off or on (spec.enabled), or a GPUTeam created or
		// deleted, re-evaluates the assignments admitted in the team.
		Watches(&v1alpha1.GPUTeam{},
			handler.EnqueueRequestsFromMapFunc(r.assignmentsOfTeam),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// A new applied discount splits the billing records of the
		// reservations in the team's namespaces.
		Watches(&v1alpha1.GPUTeam{},
			handler.EnqueueRequestsFromMapFunc(r.assignmentsBilledTo),
			builder.WithPredicates(discountsChangedPredicate())).
		WatchesRawSource(source.Channel(tp.keysChanged, handler.EnqueueRequestsFromMapFunc(r.allAssignments))).
		// A reservation whose usage is due for a write (the usage poller).
		WatchesRawSource(source.Channel(r.usageChanged, &handler.EnqueueRequestForObject{})).
		// A waiting-list member woken that did not place passes the wake on.
		WatchesRawSource(source.Channel(r.wakeNext, &handler.EnqueueRequestForObject{}))
	if r.slots != nil {
		// The deletion of a managed pool re-evaluates its assignments, and so
		// does another choice of its nodes or the operator's verdict on it.
		b = b.Watches(&v1alpha1.GPUPoolClass{}, handler.EnqueueRequestsFromMapFunc(r.assignmentsOfPool),
			builder.WithPredicates(poolClassChangedPredicate()))
		if err := mgr.Add(manager.RunnableFunc(r.tendSlots)); err != nil {
			return fmt.Errorf("add the slots of the managed pools: %w", err)
		}
	}
	if err := b.Complete(r); err != nil {
		return fmt.Errorf("set up %s: %w", ControllerName, err)
	}
	// The assignment and quota gauges, read from the cache at scrape time.
	stateMetrics.setSource(&stateSource{
		reader: mgr.GetCache(), pools: r.cfg.Pools, keys: tp.Keys, elected: mgr.Elected(),
		managed:         r.cfg.ManagedPools,
		newPoolsDefault: func() bool { return tp.Settings().NewPoolsDefault },
		levels:          func() teams.Levels { return tp.Settings().Levels },
	})
	// The first look of a new controller goes on without a request.
	if err := mgr.Add(manager.RunnableFunc(r.fresh.run)); err != nil {
		return fmt.Errorf("add the first look: %w", err)
	}
	// Once at start: warn about DeviceClasses that reach the pools' devices.
	if err := mgr.Add(manager.RunnableFunc(r.warnBypassingClasses)); err != nil {
		return fmt.Errorf("add the device class check: %w", err)
	}
	// The GPUPool of each pool, whose status sizes gpureservation-pool-policy
	// reads to refuse an unknown size at admission, and the pool metrics,
	// refreshed on the same triggers.
	p := r.newSizesPublisher(mgr.GetCache())
	tp.settingChanged = p.Notify
	demandFigures.Load().SetNotify(p.Notify)
	p.history = r.history
	p.nodeReader, p.recorder = r.apiReader, r.recorder
	r.sizesPublisher = p
	if err := mgr.Add(p); err != nil {
		return fmt.Errorf("add the sizes publisher: %w", err)
	}
	// Maintenance and opt-in reservation notices share one leader-only worker.
	if dir := r.cfg.MaintenanceWebhookDir; dir != "" {
		n := notify.New(dir, mgr.GetLogger().WithName("maintenance-webhook"), webhookFailed(mgr.GetCache(), r.recorder))
		n.SetTestHooks(notificationTestHooks(tp, r.apiReader, r.client, r.cfg.PolicyParams, r.recorder))
		n.SetReservationCheck(reservationCheck(r.apiReader, r.cfg.PolicyParams))
		p.notify = n.Enqueue
		r.reservationNotices = n
		if err := mgr.Add(n); err != nil {
			return fmt.Errorf("add the maintenance webhook: %w", err)
		}
	}
	if err := mgr.Add(r.history); err != nil {
		return fmt.Errorf("add the usage history writer: %w", err)
	}
	if err := mgr.Add(tp); err != nil {
		return fmt.Errorf("add the team publisher: %w", err)
	}
	// The billing records live in the application namespace, the namespace
	// of the parameters; read from the API server, never cached.
	if ns := r.cfg.PolicyParams.Namespace; ns != "" {
		store := &billing.CRStore{Reader: r.apiReader, Writer: r.client, Namespace: ns}
		ledger := &billing.Ledger{}
		r.billing.Store(&billingBackend{store: countedStore{Store: store}, ledger: ledger})
		p.lastPrice = lastTaken(ledger)
		initBillingMetrics()
		// The billing figures, read from the leader's ledger at scrape time.
		billingMetrics.setSource(&billingSource{
			ledger: ledger, reader: mgr.GetCache(), keys: tp.Keys, elected: mgr.Elected(), pools: r.cfg.Pools,
			measuresUsage: r.cfg.Activity.Source != ActivityNone, count: store.Count,
		})
		if err := mgr.Add(&billingKeeper{r: r, first: billingKeeperFirst, every: billingKeeperEvery, now: time.Now}); err != nil {
			return fmt.Errorf("add the billing keeper: %w", err)
		}
	} else {
		mgr.GetLogger().Info("billing records are off: no application namespace (--policy-params is not set)")
	}
	src, err := newActivitySource(r.cfg.Activity, r.apiReader, r.cfg.PolicyParams)
	if err != nil {
		return err
	}
	if src != nil {
		a := r.cfg.Activity
		p := r.newPoller(mgr.GetCache(), src, a)
		r.usage.Store(p)
		if err := mgr.Add(p); err != nil {
			return fmt.Errorf("add the usage poller: %w", err)
		}
	}
	return nil
}

// newPoller is the usage poller of this controller.
func (r *GPUReservationReconciler) newPoller(reader client.Reader, src usage.Source, a ActivityConfig) *usagePoller {
	p := newUsagePoller(reader, src, activityAttributes(a), a.Interval, r.idleSettings, r.usageChanged)
	p.clock = r.newTurnClock
	p.ready = func() bool { ok, _ := r.fresh.passed(); return ok }
	p.history = r.history
	return p
}

// activityAttributes are the device attributes the usage poller joins
// readings by: the configured ones, and the NVIDIA driver's MIG profile
// for the slices no instance attribute names (decision 59).
func activityAttributes(a ActivityConfig) usage.Attributes {
	return usage.Attributes{UUID: a.UUIDAttributes, Instance: a.InstanceAttribute, Profile: activityProfileAttribute}
}

// activityProfileAttribute is the device attribute of NVIDIA's DRA driver
// that carries a MIG device's profile (1g.10gb).
const activityProfileAttribute = "profile"

// newActivitySource builds the source of the activity configuration, nil
// for none. The simulated source reads its ConfigMap through reader in the
// namespace of params; the Prometheus source fails here when its CA cannot
// be read, so the controller does not start.
func newActivitySource(a ActivityConfig, reader client.Reader, params types.NamespacedName) (usage.Source, error) {
	switch a.Source {
	case ActivityPrometheus:
		prom, err := usage.NewPrometheus(usage.PrometheusConfig{URL: a.URL, Namespace: a.Namespace, CAFile: a.CAFile})
		if err != nil {
			return nil, fmt.Errorf("the prometheus activity source: %w", err)
		}
		return prom, nil
	case ActivitySimulated:
		return usage.NewSimulated(reader, types.NamespacedName{Namespace: params.Namespace, Name: usage.SimulatedConfigMap}), nil
	}
	return nil, nil
}

// assignmentsInNamespace maps a namespace, or an object in a namespace, to the
// assignments in it, so that a change of a namespace's team label
// re-evaluates them.
func (r *GPUReservationReconciler) assignmentsInNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	ns := obj.GetNamespace()
	if _, isNamespace := obj.(*corev1.Namespace); isNamespace {
		ns = obj.GetName()
	}
	if ns == "" {
		return nil
	}
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list, client.InNamespace(ns)); err != nil {
		logf.FromContext(ctx).Error(err, "list assignments of namespace", "namespace", ns)
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for _, ga := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ga.Namespace, Name: ga.Name}})
	}
	return reqs
}

// assignmentsForSlice maps a ResourceSlice change to the assignments of a
// pool that uses the slice's driver and that the change can affect
// (sliceAffects): reserved assignments on the slice's resource pool (their
// device may no longer be published, DevicePublished) or whose model is not
// known yet (the slice describing their device may just have appeared), and
// assignments held back because the pool does
// not offer their size (UnknownSize), publishes no device at all
// (NoDevicePublished) or has none free (NoCapacity), or for
// whole cards because no node holds as many (TooManyCards) or the cards
// differ in memory (CardMemoryUnknown), or because the driver's MIG mode
// disagrees with the setting (MIGModeMismatch), or over quota only because
// of flagged reservations, whose node may come back (QuotaHeldByUnpublished).
// An assignment whose pool's
// DeviceClass cannot be read is requeued anyway. Only the listed pools are
// read, each through the pool index and without copying (F19): an
// assignment of another pool is refused and no slice changes that.
func (r *GPUReservationReconciler) assignmentsForSlice(ctx context.Context, obj client.Object) []reconcile.Request {
	slice, ok := obj.(*resourcev1.ResourceSlice)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	var reqs []reconcile.Request
	for _, pool := range r.cfg.Pools {
		var list v1alpha1.GPUReservationList
		if err := r.client.List(ctx, &list, client.MatchingFields{gpuReservationPoolField: pool}, client.UnsafeDisableDeepCopy); err != nil {
			logf.FromContext(ctx).Error(err, "list assignments", "pool", pool)
			continue
		}
		var affected []reconcile.Request
		for _, ga := range list.Items {
			if sliceAffects(&ga, slice) {
				affected = append(affected, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ga.Namespace, Name: ga.Name}})
			}
		}
		if len(affected) == 0 {
			continue
		}
		var class resourcev1.DeviceClass
		if err := r.client.Get(ctx, client.ObjectKey{Name: pool}, &class); err == nil {
			if driver := DriverName(&class); driver != "" && driver != slice.Spec.Driver {
				continue
			}
		}
		reqs = append(reqs, affected...)
	}
	return reqs
}

// sliceAffects reports whether a change of the slice, of the driver of the
// assignment's pool, can affect the assignment: one held back for a reason
// the slices decide, or a reserved one on the slice's resource pool (its
// device lives there, DevicePublished), or a reserved one whose model or
// resource pool is not known yet (any slice may describe its device), or one
// whose claim waits for the scheduler (a card that turned unhealthy makes
// the claim again, verifyClaim).
func sliceAffects(ga *v1alpha1.GPUReservation, slice *resourcev1.ResourceSlice) bool {
	if ga.Status.Phase == v1alpha1.PhaseReserved {
		st := ga.Status
		return st.Model == "" || st.ResourcePool == "" || st.ResourcePool == slice.Spec.Pool.Name
	}
	return waitsForPool(ga, v1alpha1.ReasonUnknownSize, v1alpha1.ReasonNoDevicePublished, v1alpha1.ReasonNoCapacity,
		v1alpha1.ReasonCardMemoryUnknown, v1alpha1.ReasonTooManyCards, v1alpha1.ReasonMIGModeMismatch,
		v1alpha1.ReasonWaitingForAllocation, v1alpha1.ReasonUnschedulable, v1alpha1.ReasonQuotaHeldByUnpublished)
}

// assignmentsOfPool maps a GPUPool, or a GPUPoolClass, to the assignments of
// its pool.
func (r *GPUReservationReconciler) assignmentsOfPool(ctx context.Context, obj client.Object) []reconcile.Request {
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list, client.MatchingFields{gpuReservationPoolField: obj.GetName()}); err != nil {
		logf.FromContext(ctx).Error(err, "list assignments", "pool", obj.GetName())
		return nil
	}
	var reqs []reconcile.Request
	for _, ga := range list.Items {
		if ga.Spec.Pool == obj.GetName() {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ga.Namespace, Name: ga.Name}})
		}
	}
	return reqs
}

// waitsForPool reports whether the assignment's Reserved condition is false
// with one of the reasons.
func waitsForPool(ga *v1alpha1.GPUReservation, reasons ...string) bool {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	return c != nil && c.Status == metav1.ConditionFalse && slices.Contains(reasons, c.Reason)
}

// noCapacityAssignmentsForClaim maps the release of one of the controller's
// claims to the oldest member of the claim's pool's waiting list (wakeOldest,
// decision 81) and to the assignments waiting with QuotaHeldByUnpublished
// (the claim may be a flagged reservation's), on the claim's pool (its
// device class). A claim with no class requeues nothing (F10): the cache keeps
// the class of the claims of listed pools only, which only the controller can
// write (gpu-claim-write-protection, trimClaim).
func (r *GPUReservationReconciler) noCapacityAssignmentsForClaim(ctx context.Context, obj client.Object) []reconcile.Request {
	claim, ok := obj.(*resourcev1.ResourceClaim)
	if !ok {
		return nil
	}
	pool := claimClass(claim)
	return append(r.assignmentsOfPoolWhere(ctx, pool, "", func(ga *v1alpha1.GPUReservation) bool {
		return waitsForPool(ga, v1alpha1.ReasonQuotaHeldByUnpublished)
	}), r.wakeOldest(ctx, pool, "")...)
}

// claimClass returns the device class of a claim's first request that has
// one (an exact request, or the first of its alternatives), or "".
func claimClass(claim *resourcev1.ResourceClaim) string {
	for _, req := range claim.Spec.Devices.Requests {
		if c := claimRequestClass(req); c != "" {
			return c
		}
	}
	return ""
}

// claimReleasedPredicate passes the events that free a device: the deletion
// of a claim and an update that clears its allocation.
func claimReleasedPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ook := e.ObjectOld.(*resourcev1.ResourceClaim)
			n, nok := e.ObjectNew.(*resourcev1.ResourceClaim)
			return ook && nok && o.Status.Allocation != nil && n.Status.Allocation == nil
		},
	}
}

// appliedPricingChangedPredicate passes an update of a GPUPool whose
// status.appliedPricing changed.
func appliedPricingChangedPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ook := e.ObjectOld.(*v1alpha1.GPUPool)
			n, nok := e.ObjectNew.(*v1alpha1.GPUPool)
			return ook && nok && (!equality.Semantic.DeepEqual(o.Status.AppliedPricing, n.Status.AppliedPricing) ||
				!equality.Semantic.DeepEqual(o.Status.PricingByServerClock, n.Status.PricingByServerClock))
		},
	}
}

// sliceDevicesChangedPredicate passes the creation and deletion of a
// ResourceSlice, and an update only when what the status or the pool's
// inventory is read from changed: the driver, the pool and its generation,
// the shared counters, or the names, attributes, capacities, counter
// consumption and taints of the devices (taints are the card health signal,
// often changed in place without a new generation). A republish that changes
// nothing else requeues nothing.
func sliceDevicesChangedPredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ook := e.ObjectOld.(*resourcev1.ResourceSlice)
			n, nok := e.ObjectNew.(*resourcev1.ResourceSlice)
			if !ook || !nok {
				return false
			}
			return sliceDevicesChanged(&o.Spec, &n.Spec)
		},
	}
}

func sliceDevicesChanged(o, n *resourcev1.ResourceSliceSpec) bool {
	if o.Driver != n.Driver || o.Pool.Name != n.Pool.Name || o.Pool.Generation != n.Pool.Generation ||
		len(o.Devices) != len(n.Devices) || !equality.Semantic.DeepEqual(o.SharedCounters, n.SharedCounters) {
		return true
	}
	for i := range o.Devices {
		od, nd := &o.Devices[i], &n.Devices[i]
		if od.Name != nd.Name ||
			!equality.Semantic.DeepEqual(od.Attributes, nd.Attributes) ||
			!equality.Semantic.DeepEqual(od.Capacity, nd.Capacity) ||
			!equality.Semantic.DeepEqual(od.ConsumesCounters, nd.ConsumesCounters) ||
			!equality.Semantic.DeepEqual(od.Taints, nd.Taints) {
			return true
		}
	}
	return false
}

// Reconcile drives one assignment towards its desired state. The events it
// wants to record are emitted once its status is written.
func (r *GPUReservationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	buf := &eventBuffer{target: r.recorder}
	rr := *r
	rr.recorder, rr.events = buf, buf
	rr.wake = &wakeTurn{woken: r.wakes.take(req.NamespacedName)}
	res, err := rr.reconcile(ctx, req)
	rr.passWake(ctx)
	buf.flush(err)
	res, err = quietConflict(req.NamespacedName, res, err)
	if err != nil {
		// controller-runtime ignores RequeueAfter next to an error and logs a
		// warning each time; the workqueue's backoff paces the retry.
		res = ctrl.Result{}
	}
	return res, err
}

func (r *GPUReservationReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, reconcileTimeout)
	defer cancel()

	var ga v1alpha1.GPUReservation
	if err := r.client.Get(ctx, req.NamespacedName, &ga); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	complete, again := r.fresh.passed()
	if !complete {
		if act, err := r.whileBehind(ctx, &ga); err != nil {
			return ctrl.Result{}, err
		} else if !act {
			return ctrl.Result{RequeueAfter: again}, nil
		}
	}
	r.wake.saw(&ga)

	if !ga.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(&ga, Finalizer) {
		return ctrl.Result{}, nil
	}
	r.clock = r.newTurnClock(ctx, req.NamespacedName)
	if !ga.DeletionTimestamp.IsZero() {
		// Being deleted, it holds no room in the lifetime limit any more
		// (lifetimeHoldings), nor through an activation recorded here.
		if reservation.LifetimeActive(&ga) {
			r.forgetActivation(&ga)
		}
		orig := r.begin(ctx, &ga)
		// Before the release, which ends with the reservation gone. A failure
		// is retried and never holds the release: the profile goes with the
		// reservation at the latest.
		var profileWait time.Duration
		if orig.Status.OpenShiftAIProfile != "" {
			profileWait = r.keepProfile(ctx, orig, &ga, nil)
		}
		res, done, err := r.release(ctx, &ga)
		if done {
			return res, err
		}
		if profileWait > 0 && (res.RequeueAfter == 0 || profileWait < res.RequeueAfter) {
			res.RequeueAfter = profileWait
		}
		if res, err = r.finish(ctx, orig, &ga, res, err); err != nil || r.events.dropped {
			return res, err
		}
		// A long release (pods still use the claim) is billed too: the
		// record follows the status just stored, splits included. A fault
		// is retried at billingRetry, not with the workqueue's backoff,
		// so the release deadline holds; endBilling keeps the close.
		if wait := r.billOrRetry(ctx, &ga, r.namespaceOrNil(ctx, ga.Namespace)); wait > 0 &&
			(res.RequeueAfter == 0 || wait < res.RequeueAfter) {
			res.RequeueAfter = wait
		}
		return res, nil
	}

	// At a start or a leader change, nothing is judged before the team label
	// keys have been read once: no status, event or metric from a reconcile
	// that only lacks them.
	if !r.teamPublisher.Ready() {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	// Admission runs until the assignment is admitted, which the finalizer
	// records. An admitted assignment keeps its reservation when its spec is
	// edited, and when its namespace loses its team, which the TeamAccess
	// condition reports. The finalizer alone does not prove admission: a
	// user with edit rights may set it at creation or add it later. The
	// status, which only the controller writes, does: no phase yet, or a
	// refusal of admission, is judged again (the churn limit included).
	// A claim of its own with no phase is a first status write lost, not a
	// reservation never admitted: it goes on as admitted.
	hasFinalizer := controllerutil.ContainsFinalizer(&ga, Finalizer)
	judge := !hasFinalizer || notAdmitted(&ga)
	if judge && hasFinalizer && ga.Status.Phase == "" {
		held, err := r.holdsClaim(ctx, &ga)
		if err != nil {
			return ctrl.Result{}, err
		}
		judge = !held
	}
	if judge {
		// The churn limit decides only once its log holds the informer's
		// initial list; until then the request waits, neither admitted nor
		// refused.
		if !r.creationsReady() {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		reason, rejection, err := r.admit(ctx, &ga)
		if err == nil && rejection == "" && !complete && ga.Status.Team == "" {
			// Admission records the team for good (teamState), so not from a
			// namespace as it was: this one time it is read from the API
			// server. The churn limit and the stock need no such care: they
			// count what was made before this request, and a copy that shows
			// the request shows that too.
			r.readLive()
			reason, rejection, err = r.admit(ctx, &ga)
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		if rejection != "" && !complete {
			// Not refused on a copy that is behind: its namespace may have
			// changed, its claim may exist. Judged again once it can be.
			return ctrl.Result{RequeueAfter: again}, nil
		}
		if rejection != "" {
			orig := ga.DeepCopy()
			if reason == v1alpha1.ReasonSettingsUnreadable && hasFinalizer {
				// Never Pending with the finalizer, which would then read as
				// admitted; the key change requeues it (keysChanged).
				return ctrl.Result{}, nil
			}
			if reason == v1alpha1.ReasonSettingsUnreadable {
				// Not a refusal: the key change requeues it (keysChanged). A
				// refused assignment keeps its refusal until then, so the
				// same refusal is not counted twice.
				if ga.Status.Phase == v1alpha1.PhaseFailed {
					return ctrl.Result{}, nil
				}
				r.setPending(&ga, reason, rejection)
			} else {
				r.reject(&ga, reason, rejection)
				// Refused for good: deleted after refusedReservationTTL (F3).
				r.scheduleRefusedDeletion(&ga, time.Now())
			}
			var res ctrl.Result
			if hasFinalizer {
				// Admitted once: its first status was lost, and its claim is gone.
				res.RequeueAfter, err = r.dropLeftPod(ctx, &ga)
			}
			res, err = r.finish(ctx, orig, &ga, res, err)
			if err != nil || r.events.dropped {
				return res, err
			}
			return r.deleteRefused(ctx, orig, &ga, res)
		}
		if !hasFinalizer {
			before := ga.DeepCopy()
			controllerutil.AddFinalizer(&ga, Finalizer)
			// The optimistic lock makes a concurrent change fail the patch;
			// the error retries the reconcile with the workqueue's backoff.
			if err := r.client.Patch(ctx, &ga, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
				return ctrl.Result{}, fmt.Errorf("add finalizer: %w", err)
			}
		}
	}

	orig := r.begin(ctx, &ga)
	// The namespace of this reconcile decides the renewal and the TeamAccess
	// condition (and records status.team at admission). A failed read leaves
	// the expiry as it is (unless it is not set yet), holds a new placement
	// and fails the reconcile below.
	ns := &corev1.Namespace{}
	nsErr := r.client.Get(ctx, client.ObjectKey{Name: ga.Namespace}, ns)
	team := teamAccessState{status: metav1.ConditionUnknown, reason: v1alpha1.ReasonSettingsUnreadable}
	if nsErr != nil {
		ns, nsErr = nil, fmt.Errorf("get namespace %s: %w", ga.Namespace, nsErr)
		team.err = nsErr
	} else {
		team = r.teamState(ctx, &ga, ns)
	}
	// The pool's switch decides the renewal and the PoolEnabled condition in
	// the same way; while it cannot be read, a renewal is held.
	poolOn, mode, strict, poolErr := r.poolEnabled(ctx, ga.Spec.Pool)
	// A pool being removed is off for good, whatever its switch says.
	poolRemoved := false
	if poolErr == nil {
		poolRemoved, poolErr = r.slots.removed(ctx, r.client, ga.Spec.Pool)
		poolOn = poolOn && !poolRemoved
	}
	// The pool's access at the namespace's level and the team's quota
	// decide the renewal and the PoolAccess and WithinQuota conditions in
	// the same way.
	rules := r.poolRules(ctx, &ga, ns, team)
	rules.strictOrder, rules.poolRemoved = strict, poolRemoved
	// The settings of a managed pool must let it give what this reservation
	// asks: switched on, and a price in force.
	if poolErr == nil && !poolRemoved {
		rules.gate, poolErr = r.poolGate(ctx, r.client, &ga, rules.facts.Level)
		poolOn = poolOn && rules.gate.closed == ""
	}
	// The maximum of the namespace's level bounds an extension (decision
	// 20); while it is not known an extension is held: DurationAllowed is
	// Unknown without a level or maximum, and kept as it was while the
	// namespace cannot be read.
	settings := r.teamPublisher.Settings()
	_, maximum := levelMaximum(settings, ns)
	// A reservation whose device the driver no longer publishes, or whose
	// card is unhealthy, is not renewed (O4, card health), judged first when
	// an extension is pending; a MIG mode mismatch holds new placements only.
	r.refreshDevicePublished(ctx, &ga)
	// A card in maintenance bounds an extension at its date and holds a
	// Lifetime activation (Part B). While that cannot be told (a failed
	// read, or the card unknown during a republish) both are held, never
	// lifted, and the Maintenance condition stays as stored; a failed read
	// fails the reconcile below.
	maint, maintKnown, maintErr := r.maintenanceOf(ctx, &ga)
	maintRead := maintErr == nil && maintKnown
	allowed := poolErr == nil && poolOn && team.renewable() && rules.renewable() && maximum > 0 && maintRead
	// Asked whatever else holds a renewal: a Lifetime does not ask for all of it
	// (renewalBlocker), as when the maximum is not known.
	if poolErr == nil && r.slots.manages(ga.Spec.Pool) && asksForLonger(&ga, maximum, maint) {
		rules.longerHeld = r.longerHold(ctx, &ga, rules)
	}
	renewable := allowed && rules.longerHeld == ""
	pending := r.applyStoredDuration(orig, &ga, poolOn, maximum, renewable && !devicePublishedFalse(&ga) && !cardUnhealthy(&ga), maint)
	r.tellHeldRenewal(&ga, pending, allowed, rules.longerHeld)
	// A Lifetime request: its condition, and the activation of an approved
	// one. A failed read leaves both as they are; the reconcile returns it.
	var life lifetimeOutcome
	var lifeErr error
	// One instant for the Lifetime request and the deletion below: a request
	// past its grace is closed by the reconcile that deletes it, at the
	// latest.
	now := time.Now()
	if team.err == nil && poolErr == nil && rules.err == nil && maintErr == nil {
		blocked := renewalBlocker(ga.Spec.Pool, team, poolOn, rules)
		if blocked == "" {
			blocked = maintenanceHold(maint, maintKnown)
		}
		life, lifeErr = r.applyLifetime(ctx, &ga, blocked, rules, now)
	}
	res, err := r.reconcileActive(ctx, &ga, team, poolOn, mode, poolErr, &rules)
	poolOn = poolOn && rules.gate.closed == "" // read again before a claim
	if wait := rules.gate.wait(r.nodeTime()); wait > 0 && ga.Status.Phase != v1alpha1.PhaseFailed && (res.RequeueAfter == 0 || wait < res.RequeueAfter) {
		res.RequeueAfter = wait
	}
	pending = r.startDuration(orig, &ga, maximum, pending, maint)
	r.closeLifetimeRequest(&ga, now)
	if life.requeue > 0 && (res.RequeueAfter == 0 || life.requeue < res.RequeueAfter) {
		res.RequeueAfter = life.requeue
	}
	// Nothing watches what longerHold reads beside the class: look again.
	if rules.longerHeld != "" && (res.RequeueAfter == 0 || noCapacityRequeue < res.RequeueAfter) {
		res.RequeueAfter = noCapacityRequeue
	}
	if maintRead {
		if wait := r.applyMaintenance(&ga, maint, time.Now()); wait > 0 && (res.RequeueAfter == 0 || wait < res.RequeueAfter) {
			res.RequeueAfter = wait
		}
	}
	if !r.applyNodeLeft(orig, &ga, ns, pending, rules.longerHeld, poolErr) {
		r.applyDurationAllowed(&ga, ns, settings, pending)
	}
	if ns != nil {
		r.applyTeamState(&ga, team, pending)
		err = errors.Join(err, team.err)
	} else {
		err = errors.Join(err, nsErr)
	}
	if poolRemoved {
		r.applyPoolRemoved(&ga, pending)
	} else {
		r.applyPoolState(&ga, poolOn || !rules.tellsGate(), rules.gate, poolErr, pending)
	}
	r.applyPoolRules(&ga, rules, pending)
	r.applyUsage(ctx, &ga)
	if wait := r.keepProfile(ctx, orig, &ga, ns); wait > 0 && (res.RequeueAfter == 0 || wait < res.RequeueAfter) {
		res.RequeueAfter = wait
	}
	if wait := recordExpiryNotice(&ga.Status, settings, time.Now()); wait > 0 && (res.RequeueAfter == 0 || wait < res.RequeueAfter) {
		res.RequeueAfter = wait
	}
	recordReservationTransitions(orig, &ga, settings)
	err = errors.Join(err, poolErr, rules.err, lifeErr, maintErr)
	res, err = r.finish(ctx, orig, &ga, res, err)
	if life.activated && !r.events.committed {
		r.activationNotWritten(&ga, r.events.unanswered)
	}
	if err != nil || r.events.dropped {
		return res, err
	}
	// The billing record follows the status just stored. A billing fault
	// is retried, never in the way of the deletion below (expiry): a GPU
	// is never held for its billing.
	if wait := r.billOrRetry(ctx, &ga, ns); wait > 0 && (res.RequeueAfter == 0 || wait < res.RequeueAfter) {
		res.RequeueAfter = wait
	}
	// Past its deletion date, as published before this reconcile, an
	// expired assignment is deleted once its status is stored; the release
	// then stops the pods that use its claim. A date this reconcile set or
	// moved is acted on only once read back.
	if dueForDeletion(orig, &ga, now) {
		return r.deleteExpired(ctx, &ga)
	}
	if d := deletionRequeue(orig, &ga, now); d > 0 && (res.RequeueAfter == 0 || d < res.RequeueAfter) {
		res.RequeueAfter = d
	}
	return res, err
}

// begin returns ga as it was read and takes back, before a release or a
// reconcile reads the status, what no longer counts in it: a stored release for
// inactivity (withdrawIdleRelease), and the closes that are written, whose room
// an end of this reconcile may need. finish stores both.
func (r *GPUReservationReconciler) begin(ctx context.Context, ga *v1alpha1.GPUReservation) *v1alpha1.GPUReservation {
	orig := ga.DeepCopy()
	withdrawIdleRelease(ga)
	r.trimPending(ctx, ga)
	return orig
}

// keepProfile keeps the OpenShift AI hardware profile of the reservation
// (hwprofile.Keep) and returns when to look again. Its failure is told on the
// reservation and logged, and is no failure of the reconcile: OpenShift AI is
// another product. While the settings were never read nothing changes, or a
// parameter ConfigMap unreadable at a start would disable every profile. ns is
// the reservation's namespace, nil when it was not read.
func (r *GPUReservationReconciler) keepProfile(ctx context.Context, orig, ga *v1alpha1.GPUReservation, ns *corev1.Namespace) time.Duration {
	s, known := r.teamPublisher.inForce()
	if !known {
		return 0
	}
	offer := hwprofile.Offer{On: s.OpenShiftAIProfiles}
	if ns != nil {
		offer.Kueue = ptr.To(ns.Labels[hwprofile.KueueLabel] == "true")
	}
	if ga.Spec.OpenShiftAI {
		var pool v1alpha1.GPUPool
		switch err := r.client.Get(ctx, client.ObjectKey{Name: ga.Spec.Pool}, &pool); {
		case err == nil:
			offer.PoolOpen = ptr.To(pool.Spec.OpenShiftAI)
		case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
			offer.PoolOpen = ptr.To(false) // unlike spec.enabled: here off is the safe side
		default:
			logf.FromContext(ctx).Error(err, "read the GPUPool; the OpenShift AI hardware profile stays as it is", "pool", ga.Spec.Pool)
		}
	}
	wait, err := hwprofile.Keep(ctx, r.client, ga, orig.Status.OpenShiftAIProfile, offer, r.cfg.AllocationPodTolerationKeys)
	if err != nil {
		logf.FromContext(ctx).Error(err, "OpenShift AI hardware profile; retrying", "retryIn", wait.String())
	}
	was := meta.FindStatusCondition(orig.Status.Conditions, v1alpha1.ConditionOpenShiftAIReady)
	is := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionOpenShiftAIReady)
	// Once, not at every look at the name.
	if is != nil && is.Reason == v1alpha1.ReasonProfileNameTaken && (was == nil || was.Reason != is.Reason) {
		r.recorder.Event(ga, corev1.EventTypeWarning, v1alpha1.ReasonProfileNameTaken, is.Message)
	}
	return wait
}

// finish writes the status if it changed and logs phase changes.
func (r *GPUReservationReconciler) finish(ctx context.Context, orig, ga *v1alpha1.GPUReservation, res ctrl.Result, err error) (ctrl.Result, error) {
	if cerr := r.clock.failed(); cerr != nil { // a turn without its time is not written
		r.events.dropped = true
		return ctrl.Result{}, errors.Join(err, cerr)
	}
	ga.Status.ObservedGeneration = ga.Generation
	if !OnWaitingList(ga) {
		ga.Status.Waiting = nil // only a member of a waiting list has a place
	}
	if ga.Status.Phase == v1alpha1.PhaseFailed {
		// applyPoolRules judges no refused request, so what it wrote while the
		// request waited would stay for good. Here, the one write of every refusal.
		meta.RemoveStatusCondition(&ga.Status.Conditions, v1alpha1.ConditionPoolAccess)
		meta.RemoveStatusCondition(&ga.Status.Conditions, v1alpha1.ConditionWithinQuota)
	}
	if equality.Semantic.DeepEqual(orig.Status, ga.Status) {
		r.events.committed = true
		return res, err
	}
	// The optimistic lock makes a reconcile that started from a stale cache
	// fail instead of writing, and repeating, what another one has written.
	if perr := r.client.Status().Patch(ctx, ga, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); perr != nil {
		r.events.dropped, r.events.unanswered = true, !refused(perr)
		if apierrors.IsConflict(perr) && err == nil {
			return ctrl.Result{RequeueAfter: conflictRequeue}, nil
		}
		return ctrl.Result{}, errors.Join(err, fmt.Errorf("patch status: %w", perr))
	}
	r.events.committed = true
	r.enqueueReservationNotices(orig, ga)
	if endNotKept(orig, ga) && r.backend() != nil {
		r.holdNotRecorded(ctx, ga, holdPendingFull)
	}
	if orig.Status.Phase != ga.Status.Phase {
		logStateChange(ctx, ga)
	}
	return res, err
}

func logStateChange(ctx context.Context, ga *v1alpha1.GPUReservation) {
	logf.FromContext(ctx).Info("assignment state changed",
		"assignment", ga.Name,
		"namespace", ga.Namespace,
		"phase", ga.Status.Phase,
		"claim", ga.Status.ClaimName,
		"device", ga.Status.Device,
		"requester", ga.Spec.Requester,
	)
}

// admit returns the reason and a non-empty message when the controller
// refuses the assignment, or, with the reason SettingsUnreadable, when it
// cannot decide yet: the team label key, the level key, the levels or the
// level's maximum are not known, so the assignment waits (Pending) instead
// of being refused. A namespace without a configured level is refused
// (NoLevel).
func (r *GPUReservationReconciler) admit(ctx context.Context, ga *v1alpha1.GPUReservation) (string, string, error) {
	// The churn limit first, before any API read (decision 32): a creation
	// counts whatever else refuses it.
	if msg := r.overCreationLimit(ga); msg != "" {
		return v1alpha1.ReasonOverCreationLimit, msg, nil
	}
	// Then the stock of the namespace (F3), from the cache.
	switch msg, err := r.overStock(ctx, ga); {
	case err != nil:
		return "", "", err
	case msg != "":
		return v1alpha1.ReasonOverStock, msg, nil
	}
	var ns corev1.Namespace
	if err := r.client.Get(ctx, client.ObjectKey{Name: ga.Namespace}, &ns); err != nil {
		return "", "", fmt.Errorf("get namespace %s: %w", ga.Namespace, err)
	}
	// One read of the settings: the keys and the levels of one version.
	s, known := r.teamPublisher.inForce()
	if !known {
		return v1alpha1.ReasonSettingsUnreadable, settingsUnreadableMessage, nil
	}
	if s.Keys.TeamOf(ns.Labels) == "" {
		return v1alpha1.ReasonNoTeamLabel, fmt.Sprintf("namespace %s has no team: ask a cluster administrator to set the label %s", ga.Namespace, s.Keys.Team), nil
	}
	// No level, no GPU (decision 25); then the second line behind
	// gpureservation-policy rule (b), for an object admitted while the
	// settings differed: the maximum of the level.
	level := s.levelOf(ns.Labels)
	switch {
	case s.Keys.Level == "" || len(s.Levels) == 0:
		return v1alpha1.ReasonSettingsUnreadable, levelsUnreadableMessage, nil
	case s.Levels.Rank(level) == teams.NoRank:
		return v1alpha1.ReasonNoLevel, noLevelMessage(ga.Namespace, level, s.Keys.Level, s.Levels), nil
	case s.Reservation.Timed[level].Maximum <= 0:
		return v1alpha1.ReasonSettingsUnreadable, fmt.Sprintf("the Timed durations of level %s are not configured: new placements wait until an administrator sets %s%s",
			level, reservation.MaximumKeyPrefix, level), nil
	}
	var d *time.Duration // none (the CRD refuses it) is rejected as not positive; admitted ones always have one
	if ga.Spec.Duration != nil {
		d = &ga.Spec.Duration.Duration
	}
	if err := s.Reservation.Admit(level, d); err != nil {
		return v1alpha1.ReasonRejected, err.Error(), nil //nolint:nilerr // the validation error is the rejection reason shown to the user, not a failure of this call
	}
	if !r.cfg.offersPool(ga.Spec.Pool) {
		return v1alpha1.ReasonUnknownPool, unknownPoolMessage(ga.Spec.Pool, r.cfg.Pools), nil
	}
	return "", "", nil
}

// levelsUnreadableMessage is the Pending message of a request while the level
// key or the levels cannot be read.
const levelsUnreadableMessage = "the service levels cannot be read from the policy parameters (levelLabel, levels): " +
	"new requests wait until they can be read"

// noLevelMessage refuses a request from a namespace without a configured
// service level, in the words of gpureservation-policy's rule (a3).
func noLevelMessage(ns, level, key string, levels teams.Levels) string {
	if level == "" {
		return fmt.Sprintf("namespace %s has no GPU service level: ask a cluster administrator to set the label %s (levels: %s)",
			ns, key, strings.Join(levels, ", "))
	}
	return fmt.Sprintf("namespace %s has the GPU service level %s, which is not one of %s: "+
		"ask a cluster administrator to set the label %s", ns, level, strings.Join(levels, ", "), key)
}

// unknownPoolMessage says that pool is not offered and lists the pools that are.
func unknownPoolMessage(pool string, pools []string) string {
	if len(pools) == 0 {
		return fmt.Sprintf("pool %s is not offered: there is no pool now", pool)
	}
	return fmt.Sprintf("pool %s is not offered; pools: %s", pool, strings.Join(pools, ", "))
}

func (r *GPUReservationReconciler) reject(ga *v1alpha1.GPUReservation, reason, msg string) {
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != reason || prev.Message != msg {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventRejected, msg)
	}
	if prev == nil || prev.Reason != reason {
		r.count(func() { countRejection(ga.Spec.Pool, reason) })
	}
	ga.Status.Phase = v1alpha1.PhaseFailed
	r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, reason, msg)
}

// setCondition sets a condition of ga's status. The end of a hold (Reserved
// turning from True) is added, in the same write, to status.pendingCloses
// for the billing record (decision 86), unless the list is full (finish
// warns), and kept in status.holdEndedAt for a downgrade (decision 78). The
// hold billed is billedHold's: from a recovery after a pause, and none while
// paused, whose end is the pause (decision 85).
func setCondition(ga *v1alpha1.GPUReservation, condType string, status metav1.ConditionStatus, reason, msg string) bool {
	return setConditionAt(ga, time.Now(), true, condType, status, reason, msg)
}

// setConditionAt is setCondition at at. known is false when at is this node's
// clock and nothing says that it is right: a hold that begins or ends then is
// marked (status.undated) and its hours are not charged.
func setConditionAt(ga *v1alpha1.GPUReservation, at time.Time, known bool, condType string, status metav1.ConditionStatus, reason, msg string) bool {
	c := meta.FindStatusCondition(ga.Status.Conditions, condType)
	turned := c == nil || c.Status != status
	reserved := condType == v1alpha1.ConditionReserved && c != nil && c.Status == metav1.ConditionTrue
	held, since, _ := billedHold(ga) // the billed hold that ends here: its start, or its pause
	paused := pausedCards(ga)
	changed := meta.SetStatusCondition(&ga.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: ga.Generation,
		LastTransitionTime: metav1.NewTime(at),
	})
	if condType == v1alpha1.ConditionReserved && status == metav1.ConditionTrue && !reserved {
		ga.Status.BillingPausedAt, ga.Status.BilledSince = nil, nil // the last hold's; one still there is this hold's
		// A card still unhealthy is unhealthy when given: billed until it has recovered.
		for i := range ga.Status.CardStates {
			ga.Status.CardStates[i].BillingPaused, ga.Status.CardStates[i].UnhealthySince = false, nil
		}
	}
	// Neither moves an hour: a Lifetime's date, and CardHealthy of several
	// cards, whose cuts say it themselves (cut).
	if turned && condType != v1alpha1.ConditionLifetime && (condType != v1alpha1.ConditionCardHealthy || severalCards(ga) == 0) {
		markUndated(ga, held, known)
	}
	if reserved && status != metav1.ConditionTrue {
		ended := meta.FindStatusCondition(ga.Status.Conditions, condType).LastTransitionTime
		if !held {
			ended = since // paused: the billed hold ended at the pause, already in pendingCloses
		} else if ga.Status.BilledSince != nil {
			ended = metav1.NewTime(notBefore(ended.Time, since.Time))
		}
		ga.Status.HoldEndedAt = &ended
		closeReason := v1alpha1.UsageCloseAllocationLost
		if reason == v1alpha1.ReasonWaitingForClaimDeletion {
			closeReason = v1alpha1.UsageCloseReleased
		}
		if held {
			addPendingClose(ga, v1alpha1.PendingClose{Start: since, End: ended, Reason: string(closeReason), Undated: ga.Status.Undated, PausedCards: paused})
		}
		if closeReason != v1alpha1.UsageCloseReleased {
			ga.Status.CardStates = nil // other cards come; after a release pods can still use these
		}
	}
	return changed
}

// reconcileActive handles an admitted assignment that is not being deleted.
// It updates ga.Status in memory; the caller writes it. team, poolOn, mode
// and poolErr are the team access and the pool's switch and mode as the
// reconcile read them, once.
func (r *GPUReservationReconciler) reconcileActive(ctx context.Context, ga *v1alpha1.GPUReservation,
	team teamAccessState,
	poolOn bool, mode v1alpha1.PoolMode, poolErr error, rules *poolRulesState) (ctrl.Result, error) {
	st := &ga.Status
	now := time.Now()
	st.ClaimName = ClaimName(ga.Name)
	// The expiry's stop date as read: acted on only unchanged (expiryStop).
	storedStop := st.PodsStopAt.DeepCopy()
	// An active Lifetime has no expiry: it never expires and arms no timer.
	expired := isExpired(ga, now)
	timer := newRequeue()
	if st.ExpiresAt != nil && !expired {
		timer.at(st.ExpiresAt.Sub(now))
	}

	claim, created, retry, err := r.ensureClaim(ctx, ga, expired, team, poolOn, mode, poolErr, rules)
	if claim == nil && err == nil {
		// Here, whatever ensureClaim said: nothing else would look for the pod.
		var after time.Duration
		after, err = r.dropLeftPod(ctx, ga)
		timer.at(after)
	}
	if claim == nil || err != nil {
		r.applyExpiry(ga, expired)
		timer.at(retry)
		return timer.result(), err
	}
	offered := r.cfg.offersPool(ga.Spec.Pool)
	if claim.Status.Allocation == nil && (isReserved(ga) || !offered) {
		// A claim that lost its GPU ends the hold, and what is billed. A copy
		// that is older than the reservation says the same: a controller that
		// has just started may have reserved it from the API server
		// (whileBehind) before its copy shows the claim's GPU. So ask once. The
		// copy of a claim whose pool is no longer listed never shows a GPU
		// (trimClaim).
		if claim, err = r.claimNow(ctx, ga, claim); err != nil {
			r.applyExpiry(ga, expired)
			return ctrl.Result{}, err
		}
		if claim == nil {
			timer.at(shortRequeue) // judged once the copy shows what is there
			r.applyExpiry(ga, expired)
			return timer.result(), nil
		}
	}
	// The controller made it for this reservation, and its pool has left the
	// settings since.
	left := !offered && claim.Labels[LabelPartOf] == PartOfValue && claimClass(claim) == ga.Spec.Pool
	if left && claim.DeletionTimestamp.IsZero() && claim.Status.Allocation == nil {
		retry, err := r.dropUnlisted(ctx, ga, claim)
		r.applyExpiry(ga, expired)
		timer.at(retry)
		return timer.result(), err
	}
	if !created && claim.DeletionTimestamp.IsZero() && claim.Status.Allocation == nil {
		if stop, retry, err := r.takeBack(ctx, ga, claim, team, poolOn, poolErr, rules); stop || err != nil {
			r.applyExpiry(ga, expired)
			timer.at(retry)
			return timer.result(), err
		}
	}
	if !created && !left && claim.DeletionTimestamp.IsZero() && reservationIndex(claim.Status.ReservedFor, ga.UID) < 0 {
		// A claim found by name is reserved or allocated only if it is the
		// claim the assignment asks for. One whose pool left the settings has
		// its GPU, and the DeviceClass it would be compared with may be gone.
		ok, retry, err := r.verifyClaim(ctx, ga, claim)
		timer.at(retry)
		if !ok || err != nil {
			r.applyExpiry(ga, expired)
			return timer.result(), err
		}
	}

	switch {
	case !claim.DeletionTimestamp.IsZero():
		// Someone deleted the claim. Drop our entry so it can go; it is
		// recreated once it is gone, but in a pool that is being removed or is
		// not offered any more.
		if reservationIndex(claim.Status.ReservedFor, ga.UID) >= 0 {
			// The allocation pod may still be there, and would keep the claim.
			if _, err := r.removeAllocationPod(ctx, ga); err != nil {
				return ctrl.Result{}, err
			}
			next := "it will be recreated"
			switch {
			case rules.poolRemoved:
				next = "this reservation gets no other GPU: its pool is being removed"
			case !offered:
				next = "this reservation gets no other GPU while its pool is not offered"
			}
			r.recorder.Eventf(ga, corev1.EventTypeWarning, eventClaimDeleted, "claim %s is being deleted, %s", claim.Name, next)
		}
		if err := r.removeReservation(ctx, ga, claim); err != nil {
			return ctrl.Result{}, err
		}
		switch {
		case rules.poolRemoved:
			if err := r.requestRemoved(ctx, ga); err != nil {
				return ctrl.Result{}, err
			}
		case !offered:
			r.setPending(ga, v1alpha1.ReasonUnknownPool, unknownPoolMessage(ga.Spec.Pool, r.cfg.Pools))
			if _, err := r.dropLeftPod(ctx, ga); err != nil {
				r.applyExpiry(ga, expired)
				return ctrl.Result{}, err
			}
		default:
			r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, fmt.Sprintf("claim %s is being deleted, it will be recreated", claim.Name))
		}
		timer.at(shortRequeue)

	case claim.Status.Allocation == nil:
		if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionReserved); c != nil && c.Status == metav1.ConditionTrue {
			// One that is on a node already brings no other allocation.
			if _, err := r.removeAllocationPod(ctx, ga); err != nil {
				return ctrl.Result{}, err
			}
			r.recorder.Eventf(ga, corev1.EventTypeWarning, eventAllocationLost, "claim %s lost its allocation, allocating again", claim.Name)
		}
		wait, err := r.allocate(ctx, ga, claim, now, expired)
		if err != nil {
			r.applyExpiry(ga, expired)
			return ctrl.Result{}, err
		}
		timer.at(wait)

	default:
		recheck, err := r.reserve(ctx, ga, claim)
		if err != nil {
			return ctrl.Result{}, err
		}
		timer.at(recheck)
		if len(st.Consumers) > 0 {
			timer.at(consumerRecheck)
		}
		r.applyExpiry(ga, expired)
		timer.at(r.expiryStop(ctx, ga, claim, storedStop, now))
		return timer.result(), nil
	}

	r.applyExpiry(ga, expired)
	return timer.result(), nil
}

// ensureClaim returns the assignment's claim, creating it when missing, and
// whether this reconcile created it. A nil claim with a nil error means the
// status says why and retry says when to look again (zero: on the next event).
func (r *GPUReservationReconciler) ensureClaim(ctx context.Context, ga *v1alpha1.GPUReservation, expired bool,
	team teamAccessState, poolOn bool, mode v1alpha1.PoolMode, poolErr error,
	rules *poolRulesState) (*resourcev1.ResourceClaim, bool, time.Duration, error) {
	key := client.ObjectKey{Namespace: ga.Namespace, Name: ga.Status.ClaimName}
	claim := &resourcev1.ResourceClaim{}
	err := r.client.Get(ctx, key, claim)
	// A pool being removed, or that has left the settings.
	removed := poolErr == nil && rules.poolRemoved
	gone := removed || !r.cfg.offersPool(ga.Spec.Pool)
	if err == nil && gone && !hasOurMark(ga, claim) {
		// Only a read from the API server (readLive) shows it, the copy never
		// does: no claim of ours is there, and the same is done and said.
		err = apierrors.NewNotFound(resourcev1.Resource("resourceclaims"), key.Name)
	}
	created := false
	switch {
	case apierrors.IsNotFound(err):
		// No queue for quota (O1), nor past the waiting-list bound (decision
		// 80): a refusal stays until the reservation is deleted and requested
		// again.
		reason := reservedReason(ga)
		// Nor for the refusals for good of admission (finalRefusals: the churn
		// limit, decision 32, and the stock, F3).
		wasRefused := reason == v1alpha1.ReasonOverQuota || reason == v1alpha1.ReasonOverNamespaceCap ||
			reason == v1alpha1.ReasonOverWaitingLimit || slices.Contains(finalRefusals, reason)
		if ga.Status.Phase == v1alpha1.PhaseFailed && wasRefused && !expired {
			return nil, false, 0, nil
		}
		// A controller that has just started decides nothing on a copy that is
		// behind, and says nothing: the claim may exist. Asked here, before the
		// reads below, so that the requests that wait cost next to nothing;
		// enterPool asks again.
		if err := r.decide(ctx); errors.Is(err, errCopyBehind) {
			return nil, false, r.copyBehind(ctx, ga, err), nil
		} else if err != nil {
			return nil, false, 0, err
		}
		// Before the end, the team, the switch and the access: none can bring
		// a GPU any more.
		if gone {
			// A claim that runs may be missing in the copy only: go on with
			// the one the API server has, as after a create that finds it.
			if isReserved(ga) {
				if err := r.apiReader.Get(ctx, key, claim); client.IgnoreNotFound(err) != nil {
					return nil, false, 0, fmt.Errorf("get claim %s: %w", key, err)
				} else if err == nil && metav1.IsControlledBy(claim, ga) && hasOurMark(ga, claim) {
					return claim, false, 0, nil
				}
			}
			if removed {
				return nil, false, 0, r.requestRemoved(ctx, ga)
			}
			r.setPending(ga, v1alpha1.ReasonUnknownPool, unknownPoolMessage(ga.Spec.Pool, r.cfg.Pools))
			return nil, false, 0, nil
		}
		if expired {
			// Do not take a device for an assignment that has already ended.
			r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, "the reservation expired before a claim was created")
			return nil, false, 0, nil
		}
		// Without team access no new placement: a team switched off waits for
		// the GPUTeam watch, a namespace without its team for the namespace
		// watch, an unreadable key for the key change, unreadable GPUTeams
		// for the retry of the error the reconcile returns. A failed read of
		// the namespace holds it silently: the reconcile returns the error.
		if !team.renewable() {
			if team.err == nil || team.reason == v1alpha1.ReasonTeamUnreadable {
				r.setPending(ga, team.reason, teamPendingMessage(ga, team))
			}
			return nil, false, 0, nil
		}
		// A pool switched off takes no new reservation; the GPUPool watch
		// requeues the assignment when it is switched on again. An unreadable
		// GPUPool holds it too: PoolEnabled says so and the reconcile
		// returns the read error.
		if poolErr != nil {
			return nil, false, 0, nil
		}
		if !poolOn && rules.tellsGate() {
			r.setPending(ga, rules.gate.reason(), rules.gate.waits(ga.Spec.Pool))
			return nil, false, 0, nil
		}
		// A pool closed to the team is said so before anything is read of
		// it (this reconcile's access, read once); the check under the lock
		// below sees a change since. An unreadable access holds the request:
		// PoolAccess says so and the reconcile returns the error.
		if rules.accessErr != nil {
			return nil, false, 0, nil
		}
		if !rules.access.Open {
			r.poolNotOpen(ga, rules.access, rules.facts)
			return nil, false, 0, nil
		}
		if older, err := r.olderAtOpening(ctx, ga, rules.gate); err != nil {
			return nil, false, 0, err
		} else if older {
			if !waitsForPrice(ga) { // one that waited keeps its place
				r.slotHeld(ga, &slotWaitError{why: openingTurnText})
			}
			return nil, false, shortRequeue, nil
		}
		// The pool's mode decides the shape a new request must have: a
		// size on a sliced pool, whole cards on a whole-card pool. Checked
		// only before a claim exists: a mode change keeps what runs (O9).
		cards, whole := ga.Spec.WholeCards()
		if wholePool := mode == v1alpha1.PoolModeWholeCard; wholePool != whole {
			r.refuseShape(ga, v1alpha1.ReasonPoolModeMismatch, modeMismatchMessage(ga.Spec.Pool, wholePool))
			return nil, false, 0, nil
		}
		class, retry, err := r.poolClass(ctx, ga)
		if class == nil || err != nil {
			return nil, false, retry, err
		}
		className, driver := class.Name, r.driverOf(class)
		// The pool's inventory, as the driver publishes it: a size the pool
		// does not offer is refused. Cards reserved for whole-card use offer
		// only their full size. Cards in maintenance before the request's end
		// are left out. Whole cards need a card memory to be counted and a
		// node that holds as many cards. Nodes outside OpenGPUaaS leave the
		// pool, and the claim rules their cards out.
		opts := r.inventoryOptions()
		if opts.FullCardOnly, opts.Maintenance, err = r.cardSettings(ctx, className); err != nil {
			return nil, false, 0, err
		}
		opts.MaintenanceEnd = maintenanceEnd(ga, r.teamPublisher.Settings().DurationFromReserved, time.Now())
		// Unreadable nodes are not "none outside" (E13): no claim on a guess,
		// the reconcile is retried.
		if opts.UnmanagedNodes, err = unmanagedNodes(ctx, r.apiReader); err != nil {
			return nil, false, 0, err
		}
		// The nodes of a managed pool, from the API server: what is refused for
		// good below is never refused for a list of the cache. Under the lock
		// they are compared with those in force there.
		var nodes []string
		if r.slots.manages(className) {
			inForce, err := r.slots.inForce(ctx, className)
			if held, after := r.slotHeld(ga, err); held {
				return nil, false, after, nil
			}
			if err != nil {
				return nil, false, 0, err
			}
			nodes, _ = acceptedNodes(inForce)
			opts.Nodes = nodeSet(nodes)
		}
		pool, err := inventory.Read(ctx, r.client, class, driver, opts)
		if err != nil {
			return nil, false, 0, fmt.Errorf("read the inventory of pool %s: %w", className, err)
		}
		// A pool with cards in maintenance is read for this request's end:
		// its gauges are the publisher's, which read it for now.
		record := len(opts.Maintenance) == 0
		if record {
			recordPool(pool)
		}
		// The cluster's MIG mode against what the driver publishes, read
		// from the slices just now (never from a status): a disagreement
		// holds new placements on the pool, and only those.
		if why := migGate(rules.settings.MIGMode, pool.Mode); why != "" {
			r.migModeMismatch(ga, why)
			return nil, false, 0, nil
		}
		cardMemory, why := wholeCardMemory(pool)
		switch {
		case whole && cardMemory == nil:
			r.cardMemoryUnknown(ga, why)
			return nil, false, 0, nil
		case whole:
			if why := tooManyCards(pool, cards); why != "" {
				r.refuseShape(ga, v1alpha1.ReasonTooManyCards, why)
				return nil, false, 0, nil
			}
		case OnWaitingList(ga):
			// A member of the waiting list had its size offered when it
			// joined: while the pool publishes none of it (a node down, a
			// re-cut) it keeps its place below, never fails (decision 57).
		case len(pool.Cards) == 0:
			// No device published at all, so the size cannot be judged: it
			// waits. Devices without a memory capacity make cards but no
			// size: those fail UnknownSize below. Every node outside
			// OpenGPUaaS: no watch sees the label go, so look again.
			r.noDevicePublished(ga, pool)
			if len(pool.Unmanaged) > 0 {
				return nil, false, noCapacityRequeue, nil
			}
			return nil, false, 0, nil
		case !pool.Offers(ga.Spec.SliceSize()):
			r.unknownSize(ga, pool)
			return nil, false, 0, nil
		}
		// The claim: whole cards are selected by the card memory just read.
		var selected resource.Quantity
		if whole {
			selected = *cardMemory
		}
		want, err := r.claimFor(ga, driver, selected)
		if err != nil {
			return nil, false, 0, err
		}
		// Under the pool's lock, in this order: access, quota, the queue,
		// the inventory and the claim's creation. Every claim of the pool is
		// created under this lock, so two requests of a team cannot both see
		// its old usage.
		turn, v, err := r.enterPool(ctx, ga, className, cardMemory)
		if errors.Is(err, errCopyBehind) {
			return nil, false, r.copyBehind(ctx, ga, err), nil
		}
		if errors.Is(err, errCardMemoryUnknown) {
			// Whole cards held in the pool cannot be counted (its cards
			// differ in memory): no quota decision on a guess.
			r.cardMemoryUnknown(ga, heldCardsUnknownMessage(className))
			return nil, false, noCapacityRequeue, nil
		}
		if held, after := r.slotHeld(ga, err); held {
			return nil, false, after, nil
		}
		if err != nil {
			return nil, false, 0, err
		}
		defer turn.done()
		if turn.class != nil {
			if now, _ := acceptedNodes(turn.class); nodesHash(now) != nodesHash(nodes) {
				// Edited since the counts were read: start again.
				_, after := r.slotHeld(ga, &slotWaitError{after: conflictRequeue, why: poolChangingText})
				return nil, false, after, nil
			}
		}
		// A member woken by a change of its pool that does not place passes
		// the wake on, under the lock, with the inventory last read (decision
		// 81); heldBack: the gate or an older member holds it.
		heldBack := false
		// The strict order (decision 83) counts the cards of Ready nodes only,
		// read once per reconcile, uncached, for the pool's nodes.
		var strict strictRule
		if rules.strictOrder {
			strict = strictRule{on: true, ready: r.readyNodes(ctx, pool)}
		}
		defer func() { r.wake.decide(ga, v.Capacity, pool, created || heldBack, strict) }()
		// 1. Access, read again here (lastAccess); the GPUPool, GPUTeam and
		// Namespace watches requeue a closed one.
		access, facts, err := r.lastAccess(ctx, ga, turn.class != nil, *rules)
		var off *teamHeldError
		if held, after := r.slotHeld(ga, err); held {
			return nil, false, after, nil
		} else if errors.As(err, &off) {
			r.setPending(ga, off.team.reason, teamPendingMessage(ga, off.team))
			return nil, false, 0, nil
		} else if err != nil {
			return nil, false, 0, err
		}
		if !access.Open {
			r.poolNotOpen(ga, access, facts)
			return nil, false, 0, nil
		}
		// Of a managed pool, its settings too: they are what opens it.
		if turn.class != nil {
			gate, err := r.lastGate(ctx, ga, facts.Level, false)
			if held, after := r.slotHeld(ga, err); held {
				return nil, false, after, nil
			}
			if rules.gate = gate; gate.closed != "" {
				r.setPending(ga, gate.reason(), gate.waits(ga.Spec.Pool))
				return nil, false, 0, nil
			}
			if gate.otherShape {
				// Its mode was changed since the check above. What is asked
				// may have no price now, and is refused once the copy shows it.
				_, after := r.slotHeld(ga, &slotWaitError{after: conflictRequeue, why: poolChangingText})
				return nil, false, after, nil
			}
		}
		// 2. The team's quota, against what the team holds in the pool: a
		// refusal is final, never queued, unless the request is over only
		// because of reservations flagged DevicePublished False: then it
		// waits (decision 71). Whole cards count cards times the card
		// memory.
		memory, _ := quota.MemoryOf(ga, cardMemory)
		req := quota.Request{Team: ga.Status.Team, Pool: className, Namespace: ga.Namespace, Memory: memory}
		limits := quota.Limits{Team: access.Limit, Caps: access.Caps}
		held := v.Held[ga.Status.Team]
		if d := quota.Check(req, limits, held); !d.Allowed {
			// A refusal is for good, so a claim that may not exist is no
			// reason for one: the request waits until that is known.
			held = v.sure(held)
			if d = quota.Check(req, limits, held); d.Allowed {
				if OnWaitingList(ga) {
					// A member keeps its reason and its place, but it takes no
					// turn now: a free device is not kept for it (olderFitting).
					turn.q.missedOwnTurn(ga.UID, v.lim.Now)
				} else {
					r.setPending(ga, v1alpha1.ReasonQueued, quotaUnsureText)
				}
				return nil, false, queuedRequeue, nil
			}
			if msg, wait := quota.UnpublishedWait(d, req, limits, held); wait {
				r.quotaHeldByUnpublished(ga, msg)
				return nil, false, quotaRequeue, nil
			}
			r.overQuota(ga, d.Reason, d.Message(req))
			return nil, false, 0, nil
		}
		// 3. One placement at a time per pool (serialization on): wait while
		// another claim of the pool waits for the scheduler.
		if wait := r.takeTurn(ctx, ga, className, v); wait > 0 {
			heldBack = true
			return nil, false, wait, nil
		}
		// 4. A claim of the pool in flight may have been allocated since
		// the inventory was read: then place against the current one.
		if len(v.InFlight) > 0 {
			if pool, err = inventory.Read(ctx, r.client, class, driver, opts); err != nil {
				return nil, false, 0, fmt.Errorf("read the inventory of pool %s: %w", className, err)
			}
			if record {
				recordPool(pool)
			}
			// The driver may have changed mode between the two reads.
			if why := migGate(rules.settings.MIGMode, pool.Mode); why != "" {
				r.migModeMismatch(ga, why)
				return nil, false, 0, nil
			}
		}
		// A request about to join its waiting list does so only within its
		// team's limits there (decision 80): else it is refused for good.
		joinRefused := func() bool {
			msg := v.overWaitingLimit(ga, req, limits, cardMemory, rules.settings.WaitingPerTeam)
			if msg != "" {
				r.overQuota(ga, v1alpha1.ReasonOverWaitingLimit, msg)
			}
			return msg != ""
		}
		ruledOut := ga.Spec.SliceSize()
		if whole {
			if best, _ := pool.WholeCards(); int(cards) > best {
				if joinRefused() {
					return nil, false, 0, nil
				}
				r.waitInList(ga, className, wholeCardsNoCapacityMessage(className, cards, best), v)
				return nil, false, noCapacityRequeue, nil
			}
			ruledOut = *cardMemory
		} else if pool.FreeFor(ga.Spec.SliceSize()) == 0 {
			if joinRefused() {
				return nil, false, 0, nil
			}
			msg := noCapacityMessage(pool, ga.Spec.SliceSize())
			if !pool.Offers(ga.Spec.SliceSize()) {
				msg = noDeviceNowMessage(className, ga.Spec.SliceSize(), pool.SizeNames())
			}
			r.waitInList(ga, className, msg, v)
			return nil, false, noCapacityRequeue, nil
		}
		// 5. The waiting list: an older reservation waiting for capacity
		// that fits now goes first.
		if wait := r.waitForOlder(ctx, ga, pool, turn, v, strict); wait > 0 {
			heldBack = true
			return nil, false, wait, nil
		}
		// A card outside OpenGPUaaS the claim cannot name would be left to
		// the admission policy alone, which fails open: no claim.
		if n := unnamedOutside(pool, ruledOut); n > 0 {
			r.unnamedCardOutside(ga, className, n)
			return nil, false, markingTooLargeRequeue, nil
		}
		if _, tooLarge := exclusionTooLarge(pool, ruledOut, driver, r.cfg.CardAttribute); tooLarge {
			reserved, unhealthy := excludedCounts(pool, ruledOut)
			r.markingTooLarge(ga, className, reserved, unhealthy, maintenanceExcluded(pool, ruledOut), outsideExcluded(pool, ruledOut))
			return nil, false, markingTooLargeRequeue, nil
		}
		want, preferred := r.place(ctx, ga, class, pool, want)
		chooseNodes(want, nodes, pool, ruledOut, driver, r.cfg.CardAttribute)
		if r.slots.manages(className) {
			cards, known := r.slots.cardsOf(className)
			if !known {
				return nil, false, 0, fmt.Errorf("the cards of managed pool %s are not known", className) // checkInForce lets none pass
			}
			nameCards(want, cards.text)
		}
		// A managed pool: the slot is stored before the claim is made, and
		// left when the answer is certain. Without a certain one it stays, until
		// the next request in the pool, or tendSlots, settles it (enter).
		limited, cancel := r.slots.limitClaim(ctx, turn.class)
		defer cancel()
		if err := r.slots.takeSlot(limited, turn.class, ga); err != nil {
			if held, after := r.slotHeld(ga, err); held {
				return nil, false, after, nil
			}
			return nil, false, 0, err
		}
		if _, err = limitedClaim(limited); err == nil {
			err = r.client.Create(limited, want)
		}
		r.slots.claimAnswered(ctx, turn.class, ga, err)
		switch {
		case err == nil:
			claim, created = want, true
			turn.claimCreated(ga)
			// The team's usage as the lock saw it, for WithinQuota.
			rules.placed(ga, access, v.Held[ga.Status.Team], cardMemory)
			logf.FromContext(ctx).Info("created claim", "claim", want.Name, "namespace", want.Namespace,
				"deviceClass", className, "preferredCard", preferred)
			if preferred == "" {
				// Counted at once: the claim exists whatever happens to the status.
				countPlacement(className, placementNone)
			}
			r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, fmt.Sprintf("claim %s created, waiting for a device", want.Name))
		case apierrors.IsForbidden(err) && isQuotaRefusal(err):
			// A site's own ResourceQuota on the pool's devices: the API
			// server's word, retried; the controller does not read quotas.
			r.namespaceResourceQuota(ga, apiMessage(err))
			return nil, false, quotaRequeue, nil
		case apierrors.IsAlreadyExists(err):
			// The cache does not hold it: it is not labelled as ours, or the
			// cache lags. Ask the API server whose it is.
			if err := r.apiReader.Get(ctx, key, claim); err != nil {
				return nil, false, 0, fmt.Errorf("claim %s exists but cannot be read: %w", key.Name, err)
			}
			if metav1.IsControlledBy(claim, ga) && hasOurMark(ga, claim) {
				turn.claimCreated(ga) // made by a try that got no answer
			}
		default:
			if !refused(err) {
				turn.claimUnsure(ga)
			}
			return nil, false, 0, fmt.Errorf("create claim %s: %w", want.Name, err)
		}
	case err != nil:
		return nil, false, 0, fmt.Errorf("get claim %s: %w", key.Name, err)
	}

	if !metav1.IsControlledBy(claim, ga) {
		r.conflict(ga, fmt.Sprintf("claim %s exists and is not controlled by this reservation", claim.Name))
		return nil, false, 0, nil
	}
	if !hasOurMark(ga, claim) {
		// The copy would never show it: nothing would count it, or stop its
		// pods at the end.
		r.conflict(ga, fmt.Sprintf("claim %s exists and was not made by OpenGPUaaS", claim.Name))
		return nil, false, 0, nil
	}
	return claim, created, 0, nil
}

// hasOurMark tells whether the claim carries our label or the reservation's entry.
// A tenant can write neither, but can name the reservation as the owner of a
// claim of their own.
func hasOurMark(ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim) bool {
	return markedFor(claim, ga.UID)
}

func markedFor(claim *resourcev1.ResourceClaim, reservation types.UID) bool {
	return claim.Labels[LabelPartOf] == PartOfValue || reservationIndex(claim.Status.ReservedFor, reservation) >= 0
}

// quotaUnsureText is what a request is told that is over its quota only
// because of a claim that may not exist.
const quotaUnsureText = "The team's GPU quota may be used up: the cluster gave no clear answer about another request of the team. " +
	"This request goes on by itself once that is known."

// claimNow reads the reservation's claim, known from the copy, from the API
// server. It returns nil when that claim is gone, also when another object has
// its name by now: that one was checked by nobody (ensureClaim).
func (r *GPUReservationReconciler) claimNow(ctx context.Context, ga *v1alpha1.GPUReservation,
	known *resourcev1.ResourceClaim) (*resourcev1.ResourceClaim, error) {
	key, claim := client.ObjectKeyFromObject(known), &resourcev1.ResourceClaim{}
	switch err := r.apiReader.Get(ctx, key, claim); {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("get claim %s: %w", key, err)
	case claim.UID != known.UID || !metav1.IsControlledBy(claim, ga):
		return nil, nil
	}
	return claim, nil
}

// isQuotaRefusal reports whether the API server refused a create because of a
// ResourceQuota: the limit is reached, or the quota's usage is not computed
// yet.
func isQuotaRefusal(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "exceeded quota:") || strings.Contains(msg, "status unknown for quota")
}

// place applies the packing setting to the claim about to be created: with
// PackingLeastRemaining it returns the claim with the preferred card as its
// first alternative (buildClaim) and that card's attribute value, after one
// log line for the decision. It returns the exact claim and "" with
// PackingNone, on a pool that does not pack (inventory.Pool.Packs), or when
// no card can be preferred: none fits (the caller has
// checked that a device is free, so this is a race), or the chosen card's
// devices do not all carry the same card attribute, which the selector needs.
//
// With the position preference on (--position-preference), the claim also
// prefers, first, the device of the chosen card that leaves the most larger
// shapes available (placement.ChoosePosition), when one of its free devices
// of the size carries the position attribute.
//
// Cards reserved for whole-card use for which the size is not the full size,
// and unhealthy cards, are ruled out of the exact request and of "any"
// (buildClaimExcluding), in every mode; a whole-card claim rules out the
// unhealthy cards (the driver may taint a partition and leave the whole
// device untainted). With none to rule out, the exact claim is want itself.
func (r *GPUReservationReconciler) place(ctx context.Context, ga *v1alpha1.GPUReservation, class *resourcev1.DeviceClass, pool *inventory.Pool, want *resourcev1.ResourceClaim) (*resourcev1.ResourceClaim, string) {
	if _, whole := ga.Spec.WholeCards(); whole {
		// A device selector cannot see the node, so the fullest node cannot
		// be preferred: whole cards are never packed (O11). Unhealthy cards
		// and cards in maintenance (placement.Excluded) are ruled out.
		log := logf.FromContext(ctx).WithValues("assignment", ga.Name, "namespace", ga.Namespace, "pool", pool.Name, "size", requestText(ga))
		if excl := exclusionFor(pool, recordedCardMemory(want), r.cfg.CardAttribute); excl != nil {
			want = want.DeepCopy()
			sel := want.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL
			sel.Expression += ExclusionSelector(r.driverOf(class), excl.Attribute, excl.Cards)
			log = log.WithValues("excludedCards", exclusionValues(excl))
		}
		log.Info("placement decision", "card", "",
			"reason", "whole cards on one node; --packing and --position-preference do not apply to whole-card pools")
		return want, ""
	}
	excl := exclusionFor(pool, ga.Spec.SliceSize(), r.cfg.CardAttribute)
	exact := want
	if excl != nil {
		exact = buildClaimExcluding(ga, class.Name, r.driverOf(class), nil, excl)
		exact.OwnerReferences = want.OwnerReferences
	}
	log := logf.FromContext(ctx).WithValues("assignment", ga.Name, "namespace", ga.Namespace, "pool", pool.Name, "size", requestText(ga))
	if excl != nil {
		log = log.WithValues("excludedCards", exclusionValues(excl))
	}
	if !pool.Packs() {
		// A fixed layout (static MIG, decision 26): the card a slice takes
		// leaves the others as they are. The caller counts placement "none".
		log.Info("placement decision", "card", "",
			"reason", "static MIG: the layout is fixed, any free slice of the size; --packing and --position-preference do not apply")
		return exact, ""
	}
	if r.cfg.Packing == PackingNone {
		if excl != nil {
			log.Info("placement decision", "card", "", "reason", "packing none; any card but those reserved for whole-card use", "candidates", 0)
		}
		return exact, ""
	}
	choice, ok := placement.Choose(pool, ga.Spec.SliceSize())
	switch {
	case !ok:
		log.Info("placement decision", "card", "", "reason", "no card has a free device of the size; any card", "candidates", 0)
		return exact, ""
	case choice.Card.Attribute == "":
		log.Info("placement decision", "card", "", "cardID", choice.Card.ID,
			"reason", fmt.Sprintf("%s; its devices do not all carry the card attribute %s, so any card", choice.Reason, r.cfg.CardAttribute),
			"candidates", choice.Candidates)
		return exact, ""
	}
	pref := &cardPreference{Attribute: r.cfg.CardAttribute, Value: choice.Card.Attribute, Int: choice.Card.AttributeInt}
	if r.positionPreference() {
		if pos, ok := placement.ChoosePosition(choice.Card, ga.Spec.SliceSize()); ok {
			pref.Position = &positionPreference{Attribute: r.cfg.PositionAttribute, Value: pos.Value, Int: pos.Int}
			log = log.WithValues("position", pos.Value, "positionDevice", pos.Device, "positionReason", pos.Reason,
				"positionCandidates", pos.Candidates)
		} else {
			log = log.WithValues("position", "", "positionReason",
				fmt.Sprintf("no free device of the size on the card carries the position attribute %s; the card only", r.cfg.PositionAttribute))
		}
	}
	packed := buildClaimExcluding(ga, class.Name, r.driverOf(class), pref, excl)
	packed.OwnerReferences = want.OwnerReferences
	log.Info("placement decision", "card", choice.Card.Attribute, "cardID", choice.Card.ID,
		"reason", choice.Reason, "candidates", choice.Candidates)
	return packed, choice.Card.Attribute
}

// positionPreference reports whether --position-preference is on.
func (r *GPUReservationReconciler) positionPreference() bool {
	return r.position != nil && r.position.Load() && r.cfg.PositionAttribute != ""
}

// setPositionPreference switches the position preference at run time. The
// suite uses it to test both settings without a second manager.
func (r *GPUReservationReconciler) setPositionPreference(on bool) {
	r.position.Store(on)
}

// placementResult logs, once the claim is reserved, which alternative of a
// packed claim the scheduler used, counts it, and records an event when it
// was not the preferred card, and another when the claim asked for a
// position and got another device of the preferred card. A claim without
// alternatives was counted when it was created.
func (r *GPUReservationReconciler) placementResult(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim, res resourcev1.DeviceRequestAllocationResult) {
	sub := allocatedAlternative(res)
	if sub == "" {
		return
	}
	// The claim's class, not spec.pool: the spec may have been edited since
	// the claim was made, and the claim is what was placed.
	pool := claimClass(claim)
	preferred := claim.Annotations[AnnotationPreferredCard]
	fallback := sub == SubRequestAny
	log := logf.FromContext(ctx).WithValues("assignment", ga.Name, "namespace", ga.Namespace, "pool", pool,
		"size", requestText(ga), "preferredCard", preferred, "card", ga.Status.Card, "device", res.Device,
		"request", res.Request, "fallback", fallback)
	result := placementPreferred
	switch sub {
	case SubRequestPosition:
		result = placementPosition
	case SubRequestAny:
		result = placementFallback
	}
	positionAsked := hasPositionAlternative(claim)
	position := claim.Annotations[AnnotationPreferredPosition]
	if positionAsked {
		log = log.WithValues("preferredPosition", position)
	}
	log.Info("placement result", "result", result)
	r.count(func() { countPlacement(pool, result) })
	if fallback {
		r.recorder.Eventf(ga, corev1.EventTypeNormal, eventPlacementFallback,
			"claim %s was allocated device %s on card %s, not on the preferred card %s, which had no room left when the scheduler placed it",
			claim.Name, res.Device, cardOrUnknown(ga.Status.Card), preferred)
	}
	if positionAsked && sub != SubRequestPosition {
		log.Info("position not honoured", "result", result)
		// A fallback to "any" has its PlacementFallback event already.
		if sub == SubRequestPreferred {
			r.recorder.Eventf(ga, corev1.EventTypeNormal, eventPositionFallback,
				"the scheduler did not place the device at the preferred position %s on card %s; it used %s",
				position, preferred, res.Device)
		}
	}
}

func cardOrUnknown(card string) string {
	if card == "" {
		return "(unknown)"
	}
	return card
}

// inventoryOptions are the device attributes the pool inventory reads.
func (r *GPUReservationReconciler) inventoryOptions() inventory.Options {
	return inventory.Options{ProductAttribute: r.cfg.ProductAttribute, CardAttribute: r.cfg.CardAttribute, PositionAttribute: r.cfg.PositionAttribute,
		TypeAttribute: r.cfg.TypeAttribute, ParentAttribute: r.cfg.ParentAttribute}
}

// unknownSizeMessage says that the pool does not offer the size, lists the
// sizes it offers and proposes the nearest larger one, if any.
func unknownSizeMessage(pool *inventory.Pool, size resource.Quantity) string {
	sizes := "none"
	if names := pool.SizeNames(); len(names) > 0 {
		sizes = strings.Join(names, ", ")
	}
	msg := fmt.Sprintf("pool %s does not offer %s; sizes: %s", pool.Name, size.String(), sizes)
	if larger, ok := pool.NearestLarger(size); ok {
		msg += fmt.Sprintf(" (nearest larger: %s)", larger.String())
	}
	return msg
}

// unknownSize fails an assignment whose size the pool does not offer. No
// claim is created. The check runs again on every reconcile, and a change of
// the pool's slices requeues the assignment, so a size the driver starts to
// publish recovers it.
func (r *GPUReservationReconciler) unknownSize(ga *v1alpha1.GPUReservation, pool *inventory.Pool) {
	r.reject(ga, v1alpha1.ReasonUnknownSize, unknownSizeMessage(pool, ga.Spec.SliceSize()))
	clearDevice(&ga.Status)
}

// noDevicePublishedMessage is the message of a reservation held because its
// pool publishes no device at all (decision 50).
func noDevicePublishedMessage(pool string) string {
	return fmt.Sprintf("pool %s: its DeviceClass matches no published device right now (a GPU node down or restarting, "+
		"or a class selector that matches nothing); the reservation waits until a matching device is published", pool)
}

// noDeviceNowMessage is the NoCapacity message of a member of the waiting
// list whose pool publishes no device of its size at the moment (decision 57),
// naming the sizes it publishes now, if any, for a re-cut that is for good.
func noDeviceNowMessage(pool string, size resource.Quantity, published []string) string {
	msg := fmt.Sprintf(pools.NoDeviceNowMessage+" No %s device is published (a GPU node down or restarting, or its cards re-cut); "+
		"the reservation keeps its place and waits until the driver publishes one again",
		pool, size.String())
	if len(published) == 0 {
		return msg
	}
	return msg + ". Sizes published now: " + strings.Join(published, ", ") +
		"; if the cards were re-cut for good, delete it and request one of those"
}

// noDevicePublished holds a request whose pool publishes no device at all:
// Pending with NoDevicePublished, one Warning event and one count when it
// starts to wait, no claim. The slice watch requeues it (sliceAffects).
// When the pool's devices are all on nodes outside OpenGPUaaS the message
// says so (E23); no watch sees a label change, so ensureClaim requeues it.
func (r *GPUReservationReconciler) noDevicePublished(ga *v1alpha1.GPUReservation, pool *inventory.Pool) {
	msg := noDevicePublishedMessage(ga.Spec.Pool)
	if n := len(pool.Unmanaged); n > 0 {
		msg = fmt.Sprintf("pool %s: every node of the pool is outside OpenGPUaaS (%s on nodes labelled %s=%s); "+
			"the reservation waits until one of them is managed again",
			ga.Spec.Pool, cardsText(n), v1alpha1.LabelManaged, v1alpha1.LabelManagedFalse)
	}
	if len(pool.Unlisted) > 0 {
		// A pool of chosen nodes: the driver may publish cards elsewhere.
		msg = fmt.Sprintf("pool %s: none of the nodes chosen for the pool offers a GPU right now (a node down, restarting or outside OpenGPUaaS); "+
			"the reservation waits until one does", ga.Spec.Pool)
	}
	if reservedReason(ga) != v1alpha1.ReasonNoDevicePublished {
		r.recorder.Event(ga, corev1.EventTypeWarning, v1alpha1.ReasonNoDevicePublished, msg)
		r.count(func() { countRejection(ga.Spec.Pool, v1alpha1.ReasonNoDevicePublished) })
	}
	r.setPending(ga, v1alpha1.ReasonNoDevicePublished, msg)
}

// noCapacityMessage says that no device of the size is free in the pool,
// and how many cards that could have taken it are reserved for whole-card
// use (their held-back devices are not counted as in use), and how many
// devices would be free but are on unhealthy cards (not in use either). It
// begins with the portal's answer to the same request (pools.FullMessage,
// O14).
func noCapacityMessage(pool *inventory.Pool, size resource.Quantity) string {
	s, _ := pool.Size(size)
	reserved, waits := "", "a release"
	switch {
	case s.HeldCards == 1:
		reserved = ", 1 card reserved for whole-card use"
	case s.HeldCards > 1:
		reserved = fmt.Sprintf(", %d cards reserved for whole-card use", s.HeldCards)
	}
	if s.Unhealthy > 0 {
		reserved += fmt.Sprintf(", %d on unhealthy cards", s.Unhealthy)
		waits = "a release or a repair"
	}
	if s.Maintenance > 0 {
		reserved += fmt.Sprintf(", %d in maintenance", s.Maintenance)
	}
	msg := fmt.Sprintf(pools.FullMessage+" No free %s device in pool %s (%d of %d in use%s); the reservation waits for %s",
		pool.Name, size.String(), pool.Name, s.Total-s.Free-s.Held-s.Unhealthy-s.Maintenance, s.Total, reserved, waits)
	if s.Maintenance == 0 {
		return msg
	}
	// The earliest date of the withdrawn cards that offer the size: a
	// reservation ending before it could use any of them.
	var from time.Time
	for _, c := range pool.Cards {
		if c.Withdrawn && c.Maintenance != nil && c.Offers(size) && (from.IsZero() || c.Maintenance.Before(from)) {
			from = *c.Maintenance
		}
	}
	if s.Maintenance == 1 {
		return msg + fmt.Sprintf("; 1 free %s device is on a card in maintenance from %s: a reservation ending before then can use it",
			size.String(), maintenanceDate(from))
	}
	return msg + fmt.Sprintf("; %d free %s devices are on cards in maintenance from %s: a reservation ending before then can use them",
		s.Maintenance, size.String(), maintenanceDate(from))
}

// waitNoCapacity holds back an assignment with NoCapacity and msg: one
// Warning event and one count when it starts to wait.
func (r *GPUReservationReconciler) waitNoCapacity(ga *v1alpha1.GPUReservation, msg string) {
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != v1alpha1.ReasonNoCapacity {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventNoCapacity, msg)
		r.count(func() { countRejection(ga.Spec.Pool, v1alpha1.ReasonNoCapacity) })
	}
	r.setPending(ga, v1alpha1.ReasonNoCapacity, msg)
}

// markingTooLarge holds back an assignment whose claim selector would have to
// rule out more cards than fit (exclusionTooLarge): reserved cards reserved
// for whole-card use and unhealthy unhealthy ones (excludedCounts), away
// healthy ones in maintenance (maintenanceExcluded), outside those of nodes
// outside OpenGPUaaS (outsideExcluded).
func (r *GPUReservationReconciler) markingTooLarge(ga *v1alpha1.GPUReservation, pool string, reserved, unhealthy, away, outside int) {
	msg := fmt.Sprintf("the whole-card marking of pool %s names too many cards (%d) for one claim selector; reduce the list", pool, reserved)
	switch {
	case outside > 0:
		msg = fmt.Sprintf("pool %s has too many cards to rule out in one claim selector: %d reserved for whole-card use, %d unhealthy, "+
			"%d in maintenance and %d on nodes outside OpenGPUaaS; shorten the whole-card list, have the unhealthy cards repaired, "+
			"clear maintenance entries or return nodes to OpenGPUaaS", pool, reserved, unhealthy, away, outside)
	case away > 0:
		msg = fmt.Sprintf("pool %s has too many cards to rule out in one claim selector: %d reserved for whole-card use, %d unhealthy and %d in maintenance; "+
			"shorten the whole-card list, have the unhealthy cards repaired or clear maintenance entries", pool, reserved, unhealthy, away)
	case unhealthy > 0:
		msg = fmt.Sprintf("pool %s has too many cards to rule out in one claim selector: %d reserved for whole-card use and %d unhealthy; "+
			"shorten the whole-card list or have the unhealthy cards repaired", pool, reserved, unhealthy)
	}
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != v1alpha1.ReasonMarkingTooLarge {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventMarkingTooLarge, msg)
		r.count(func() { countRejection(ga.Spec.Pool, v1alpha1.ReasonMarkingTooLarge) })
	}
	r.setPending(ga, v1alpha1.ReasonMarkingTooLarge, msg)
}

// unnamedCardOutside holds back an assignment whose claim could not rule out
// n cards of nodes outside OpenGPUaaS that lack the card attribute
// (unnamedOutside): Pending with UnmanagedCardUnnamed, one Warning event and
// one count when it starts to wait, no claim.
func (r *GPUReservationReconciler) unnamedCardOutside(ga *v1alpha1.GPUReservation, pool string, n int) {
	msg := fmt.Sprintf("pool %s: %s on nodes outside OpenGPUaaS cannot be ruled out of a new claim, since their devices do not all carry "+
		"the card attribute %q; no new reservation is placed on this pool until those nodes are back in OpenGPUaaS or their driver "+
		"publishes the attribute. Reservations already running are not affected.", pool, cardsText(n), r.cfg.CardAttribute)
	if reservedReason(ga) != v1alpha1.ReasonUnmanagedCardUnnamed {
		r.recorder.Event(ga, corev1.EventTypeWarning, v1alpha1.ReasonUnmanagedCardUnnamed, msg)
		r.count(func() { countRejection(ga.Spec.Pool, v1alpha1.ReasonUnmanagedCardUnnamed) })
	}
	r.setPending(ga, v1alpha1.ReasonUnmanagedCardUnnamed, msg)
}

// cardsText is "1 card" or "<n> cards".
func cardsText(n int) string {
	if n == 1 {
		return "1 card"
	}
	return fmt.Sprintf("%d cards", n)
}

// verifyClaim checks that an existing claim, not yet reserved by the
// assignment, has the spec the controller would give it. On a mismatch the
// assignment fails with NameConflict and the claim is neither allocated nor
// reserved. A claim that only names other attributes, or another driver, the
// setting of before, is no mismatch: it is handed over with its card, and made
// again without one.
// The time is when to look again, also for a claim that is right.
func (r *GPUReservationReconciler) verifyClaim(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim) (bool, time.Duration, error) {
	// The nodes first: a claim of another list is no mismatch, which would end
	// the reservation.
	nodes, again, look, err := r.nodesChanged(ctx, ga, claim)
	if again || err != nil {
		return false, look, err
	}
	pool, hasCard := ga.Spec.Pool, claim.Status.Allocation != nil
	size := ga.Spec.SliceSize()
	_, whole := ga.Spec.WholeCards()
	if whole {
		size = recordedCardMemory(claim)
	}
	// The class gives the driver of a pool made by hand, and the cards a claim
	// may still get. A managed pool's claim that has its card asks for neither,
	// so it is handed over whatever became of the pool.
	var class *resourcev1.DeviceClass
	if !r.slots.manages(pool) || !hasCard {
		var retry time.Duration
		if class, retry, err = r.poolClass(ctx, ga); class == nil || err != nil {
			return false, retry, err
		}
	}
	asked, driver, changed := claim, "", false
	if r.slots.manages(pool) {
		named, rest, ok := cardsNamed(claim)
		if !ok {
			r.conflict(ga, fmt.Sprintf("claim %s does not match the reservation: it does not name the cards of pool %s", claim.Name, pool))
			return false, 0, nil
		}
		now, known := r.slots.cardsOf(pool)
		asked, driver, changed = rest, named.driver, known && now != named
	} else {
		driver = DriverName(class)
	}
	want, err := r.claimFor(ga, driver, recordedCardMemory(claim))
	if err != nil {
		return false, 0, err
	}
	if diff := claimMismatch(asked, want, driver, r.cfg.CardAttribute); diff != "" {
		if !madeForOtherAttributes(asked, want, driver, r.cfg.CardAttribute, size, whole) {
			r.conflict(ga, fmt.Sprintf("claim %s does not match the reservation: %s", claim.Name, diff))
			return false, 0, nil
		}
		changed = true
	}
	if hasCard {
		// Allocated: whatever the settings, the marking, health or
		// maintenance say now, the device is taken.
		return true, look, nil
	}
	if changed {
		return false, shortRequeue, r.recreateClaim(ctx, ga, claim, "the setting of the device attributes changed")
	}
	// Not allocated yet: if the whole-card marking changed since the claim
	// was made so that it could now land on a reserved card, or a card it may
	// land on turned unhealthy, went into maintenance before the request's
	// end or is on a node that left OpenGPUaaS, make it again. Whole cards are
	// ruled out by health, maintenance and node only (the marking does not
	// apply to them).
	reserved, maint, err := r.cardSettings(ctx, class.Name)
	if err != nil {
		return false, 0, err
	}
	opts := r.inventoryOptions()
	opts.Nodes = nodes
	opts.FullCardOnly, opts.Maintenance, opts.MaintenanceEnd = reserved, maint,
		maintenanceEnd(ga, r.teamPublisher.Settings().DurationFromReserved, time.Now())
	if opts.UnmanagedNodes, err = unmanagedNodes(ctx, r.apiReader); err != nil {
		return false, 0, err
	}
	inv, err := inventory.Read(ctx, r.client, class, driver, opts)
	switch {
	case err != nil && len(reserved) == 0 && len(maint) == 0 && len(opts.UnmanagedNodes) == 0:
		// Without a marking or maintenance only health could rule a card
		// out, and nothing is known while the driver republishes: keep the
		// claim, as before.
		return true, look, nil
	case err != nil:
		return false, 0, fmt.Errorf("read the inventory of pool %s: %w", class.Name, err)
	}
	excl := exclusionFor(inv, size, r.cfg.CardAttribute)
	why := unsafeUnderMarking(asked, excl, claimText(driver, r.cfg.TypeAttribute, size, whole), driver, r.cfg.CardAttribute)
	if why == "" {
		return true, look, nil
	}
	return false, shortRequeue, r.recreateClaim(ctx, ga, claim, why)
}

// deleteUnallocated deletes a claim that was read without an allocation. Its
// UID and resourceVersion are preconditions: a claim the scheduler allocated
// meanwhile is left alone, and gone is false. deleted tells that this call
// deleted it, not another one before.
func (r *GPUReservationReconciler) deleteUnallocated(ctx context.Context, claim *resourcev1.ResourceClaim) (gone, deleted bool, err error) {
	uid, rv := claim.UID, claim.ResourceVersion
	switch err := r.client.Delete(ctx, claim, client.Preconditions{UID: &uid, ResourceVersion: &rv}); {
	case apierrors.IsConflict(err):
		return false, false, nil
	case apierrors.IsNotFound(err):
		return true, false, nil
	case err != nil:
		return false, false, fmt.Errorf("delete claim %s: %w", claim.Name, err)
	}
	return true, true, nil
}

// dropUnlisted deletes a claim, just read from the API server without a GPU,
// whose pool has left the settings, and its allocation pod: the scheduler could
// still give it a GPU. One that got its GPU meanwhile is left alone, and after
// is when to look at it again. The end of a hold is told first, so that no
// failure below goes on billing it. The pod goes before the claim: once the
// claim is gone, nothing looks for the pod any more.
func (r *GPUReservationReconciler) dropUnlisted(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim) (after time.Duration, err error) {
	r.setPending(ga, v1alpha1.ReasonUnknownPool, unknownPoolMessage(ga.Spec.Pool, r.cfg.Pools))
	pod, err := r.allocationPodNow(ctx, ga)
	if err != nil {
		return 0, fmt.Errorf("get allocation pod: %w", err)
	}
	if pod != nil && pod.DeletionTimestamp.IsZero() {
		// A pod is placed after its claim got the GPU: so the claim is read
		// again after the pod, and a pod placed since then stays.
		if claim, err = r.claimNow(ctx, ga, claim); err != nil || claim != nil && claim.Status.Allocation != nil {
			return shortRequeue, err
		}
		if err := r.deletePodAsRead(ctx, pod, "its claim has no GPU, and its pool is not offered any more"); err != nil {
			return 0, err
		}
		if pod, err = r.allocationPodNow(ctx, ga); err != nil || pod != nil && pod.DeletionTimestamp.IsZero() {
			return shortRequeue, err
		}
		if claim == nil { // somebody else deleted it meanwhile
			return 0, nil
		}
	}
	gone, deleted, err := r.deleteUnallocated(ctx, claim)
	if !gone || err != nil {
		return shortRequeue, err
	}
	if deleted {
		// Sent at once, once, as in recreateClaim.
		r.actionEvent(ga, corev1.EventTypeNormal, eventClaimDeleted, "claim %s is deleted: it has no GPU, and pool %s is not offered any more", claim.Name, ga.Spec.Pool)
	}
	return 0, nil
}

// dropLeftPod deletes the allocation pod of a request whose claim is gone or
// going, whoever deleted it: nothing else would look for the pod. It stays, and
// after is when to look again, beside a claim of ours that only the copy does
// not show, and beside one that a user's pod still uses. hasOurMark tells that it
// is ours: the owner reference a tenant can write too. In an offered pool, where
// many requests wait without a claim, only a pod that the copy shows is asked for.
func (r *GPUReservationReconciler) dropLeftPod(ctx context.Context, ga *v1alpha1.GPUReservation) (after time.Duration, err error) {
	if r.cfg.offersPool(ga.Spec.Pool) {
		var seen corev1.Pod
		if err := r.client.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: AllocationPodName(ga.Name)}, &seen); apierrors.IsNotFound(err) {
			return 0, nil
		} else if err != nil {
			return 0, fmt.Errorf("get allocation pod: %w", err)
		}
	}
	pod, err := r.allocationPodNow(ctx, ga)
	if err != nil {
		return 0, fmt.Errorf("get allocation pod: %w", err)
	}
	if pod == nil || !pod.DeletionTimestamp.IsZero() {
		return 0, nil
	}
	claim := &resourcev1.ResourceClaim{}
	err = r.apiReader.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}, claim)
	if client.IgnoreNotFound(err) != nil {
		return 0, fmt.Errorf("get claim %s: %w", ClaimName(ga.Name), err)
	}
	if err == nil && hasOurMark(ga, claim) && metav1.IsControlledBy(claim, ga) &&
		(claim.DeletionTimestamp.IsZero() || len(podConsumers(claim.Status.ReservedFor, pod.UID)) > 0) {
		return shortRequeue, nil
	}
	// Looked at again: one that changed meanwhile is not deleted.
	return shortRequeue, r.deletePodAsRead(ctx, pod, "its claim is gone or going")
}

// recreateClaim deletes a claim that is not allocated (deleteUnallocated), and
// the allocation pod waiting for it, so that the next reconcile makes the claim
// again under the same name.
func (r *GPUReservationReconciler) recreateClaim(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim, why string) error {
	gone, deleted, err := r.deleteUnallocated(ctx, claim)
	if !gone || err != nil {
		return err
	}
	msg := fmt.Sprintf("claim %s is made again: %s", claim.Name, why)
	if deleted {
		logf.FromContext(ctx).Info("claim deleted to be made again", "claim", claim.Name,
			"namespace", claim.Namespace, "reason", why)
		// Sent at once, only by the reconcile that deleted the claim: the
		// retry after a failed status write or pod removal makes the claim
		// again but would not record this; one that finds it gone did nothing.
		r.actionEvent(ga, corev1.EventTypeNormal, eventClaimRecreated, "%s", msg)
	}
	if _, err := r.removeAllocationPod(ctx, ga); err != nil {
		return err
	}
	r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, msg)
	return nil
}

func (r *GPUReservationReconciler) conflict(ga *v1alpha1.GPUReservation, msg string) {
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != v1alpha1.ReasonNameConflict || prev.Message != msg {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventNameConflict, msg)
	}
	ga.Status.Phase = v1alpha1.PhaseFailed
	// The claim of its name may be another's: status.claimName names no
	// claim of a conflicting reservation, so gpureservation-ended-claim
	// never refuses that owner's pods once this one is deleted (decision
	// 68). The release falls back to ClaimName.
	ga.Status.ClaimName = ""
	clearDevice(&ga.Status)
	r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNameConflict, msg)
}

func (r *GPUReservationReconciler) setPending(ga *v1alpha1.GPUReservation, reason, msg string) {
	ga.Status.Phase = v1alpha1.PhasePending
	clearDevice(&ga.Status)
	r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, reason, msg)
}

// allocate makes sure the allocation pod exists while the claim is not
// allocated, and reports a pod the scheduler cannot place. It returns when to
// check again.
func (r *GPUReservationReconciler) allocate(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim, now time.Time, expired bool) (time.Duration, error) {
	waiting := fmt.Sprintf("claim %s created, waiting for a device", claim.Name)
	key := client.ObjectKey{Namespace: ga.Namespace, Name: AllocationPodName(ga.Name)}
	var pod corev1.Pod
	err := r.client.Get(ctx, key, &pod)
	switch {
	case apierrors.IsNotFound(err):
		if expired {
			r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, "the reservation expired before a device was allocated")
			return 0, nil
		}
		affinity, known, err := r.claimAffinity(ctx, ga, claim)
		if !known || err != nil {
			r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, waiting)
			return shortRequeue, err
		}
		newPod := buildAllocationPod(ga, claim.Name, r.cfg.AllocationPodImage, r.cfg.AllocationPodTolerationKeys)
		newPod.Spec.Affinity = affinity
		if err := controllerutil.SetControllerReference(ga, newPod, r.client.Scheme()); err != nil {
			return 0, fmt.Errorf("set owner of pod %s: %w", newPod.Name, err)
		}
		err = r.client.Create(ctx, newPod)
		switch {
		case err == nil:
			logf.FromContext(ctx).Info("created allocation pod", "pod", newPod.Name, "namespace", newPod.Namespace, "claim", claim.Name)
			r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, waiting)
			return 0, nil
		case apierrors.IsForbidden(err):
			// A quota or LimitRange of the namespace refuses the pod. This is
			// for the namespace's admin to fix, not a controller error.
			msg := fmt.Sprintf("allocation pod %s was refused: %s", newPod.Name, apiMessage(err))
			prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
			if prev == nil || prev.Reason != v1alpha1.ReasonPodRejected {
				r.recorder.Event(ga, corev1.EventTypeWarning, eventPodRejected, msg)
			}
			r.setPending(ga, v1alpha1.ReasonPodRejected, msg)
			return podRejectedRequeue, nil
		case apierrors.IsAlreadyExists(err):
			// Not in the cache: unlabelled, someone else's, or the cache lags.
			if err := r.apiReader.Get(ctx, key, &pod); err != nil {
				return 0, fmt.Errorf("allocation pod %s exists but cannot be read: %w", key.Name, err)
			}
		default:
			return 0, fmt.Errorf("create allocation pod %s: %w", newPod.Name, err)
		}
	case err != nil:
		return 0, fmt.Errorf("get allocation pod %s: %w", key.Name, err)
	}

	if !metav1.IsControlledBy(&pod, ga) {
		r.conflict(ga, fmt.Sprintf("pod %s exists and is not controlled by this reservation", pod.Name))
		return 0, nil
	}

	if wait, err := r.renewPod(ctx, ga, claim, &pod, now); wait > 0 || err != nil {
		r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, waiting)
		return wait, err
	}

	msg, recheck := unschedulable(&pod, now, r.cfg.UnschedulableAfter)
	if msg == "" {
		r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, waiting)
		return recheck, nil
	}
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != v1alpha1.ReasonUnschedulable {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventUnschedulable, msg)
	}
	r.setPending(ga, v1alpha1.ReasonUnschedulable, msg)
	if pod.Status.Phase == corev1.PodFailed {
		// Keep retrying: a new pod is created on the next reconcile.
		if err := r.deleteAllocationPod(ctx, ga, &pod); err != nil {
			return 0, err
		}
		// The error makes the workqueue back off before the new pod.
		return 0, fmt.Errorf("allocation pod %s failed, recreating it", pod.Name)
	}
	return 0, nil
}

// reserve adds the assignment's entry to an allocated claim, records the
// reserved state and removes the allocation pod in time (handOver). recheck is
// when to look again with no event (allocationRecheck while the allocation pod
// stays, nodeRecheck while its resource pool publishes no slice and its node
// exists), zero for the next event.
func (r *GPUReservationReconciler) reserve(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim) (time.Duration, error) {
	first := !meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if first {
		// Not from an old copy: it may be released, made again or Reserved.
		var now v1alpha1.GPUReservation
		if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(ga), &now); err != nil {
			return 0, fmt.Errorf("get reservation %s: %w", ga.Name, err)
		}
		if now.UID != ga.UID || now.ResourceVersion != ga.ResourceVersion {
			return conflictRequeue, nil
		}
	}
	if first || reservationIndex(claim.Status.ReservedFor, ga.UID) < 0 {
		// Read the claim from the API server, not the cache, so the patch's
		// test op does not fail on a stale copy, and handOver sees every pod.
		var fresh resourcev1.ResourceClaim
		if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(claim), &fresh); err != nil {
			return 0, fmt.Errorf("get claim %s: %w", claim.Name, err)
		}
		if fresh.UID != claim.UID || fresh.Status.Allocation == nil || !fresh.DeletionTimestamp.IsZero() {
			return 0, fmt.Errorf("claim %s changed while reserving it, retrying", claim.Name)
		}
		if reservationIndex(fresh.Status.ReservedFor, ga.UID) < 0 {
			data, err := reservePatch(&fresh, reservationEntry(ga))
			if err != nil {
				return 0, err
			}
			if err := r.client.Status().Patch(ctx, &fresh, client.RawPatch(types.JSONPatchType, data)); err != nil {
				return 0, fmt.Errorf("add reservation to claim %s: %w", claim.Name, err)
			}
			logf.FromContext(ctx).Info("reserved claim", "claim", claim.Name, "namespace", claim.Namespace)
		}
		claim = &fresh
	}

	// The reservation is in place: the allocation pod is no longer needed for it.
	allocUIDs, recheck, ready, err := r.handOver(ctx, ga, claim, time.Now())
	if err != nil || !ready {
		return recheck, err
	}

	st := &ga.Status
	results := claim.Status.Allocation.Devices.Results
	prevDevice, prevDevices := st.Device, st.Devices
	st.Device, st.ResourcePool, st.Devices = "", "", nil
	if len(results) > 0 {
		st.Device, st.ResourcePool = results[0].Device, results[0].Pool
		if _, whole := ga.Spec.WholeCards(); whole {
			// Every whole card; the API bounds the list (MaxWholeCards).
			for _, res := range results[:min(len(results), v1alpha1.MaxWholeCards)] {
				st.Devices = append(st.Devices, truncate(res.Device, maxReadableLength))
			}
		}
		otherDevice := st.Device != prevDevice || !slices.Equal(st.Devices, prevDevices)
		var sliceList resourcev1.ResourceSliceList
		if err := r.client.List(ctx, &sliceList); err != nil {
			return 0, fmt.Errorf("list resource slices: %w", err)
		}
		info, found := r.deviceInfo(ctx, sliceList.Items, results[0])
		// A device that left the slices keeps what was read while it was there.
		if found || st.Device != prevDevice {
			st.Model, st.Card = info.model, info.card
		}
		if node := nodeOf(sliceList.Items, results[0], claim.Status.Allocation); node != "" || st.Device != prevDevice {
			st.Node = node
		}
		prevName := st.ReadableDevice
		if otherDevice {
			prevName = "" // the name of another device
		}
		st.ReadableDevice = r.readableDevice(ctx, sliceList.Items, ga.Spec.Pool, st.Model, results[0], st.Devices, prevName)
		gone, again := r.nodeGone(ctx, ga, claim, sliceList.Items)
		if again && recheck == 0 {
			recheck = nodeRecheck
		}
		r.applyDevicePublished(ga, claim, sliceList.Items, gone)
		r.applyHealth(ctx, ga, claim, sliceList.Items, gone)
	} else {
		st.Model, st.Card, st.ReadableDevice, st.Node = "", "", "", ""
	}
	r.pruneStaleConsumers(ctx, ga, claim)
	st.Consumers = Consumers(claim.Status.ReservedFor, allocUIDs...)
	st.Phase = v1alpha1.PhaseReserved
	msg := fmt.Sprintf("claim %s is reserved, device %s", claim.Name, st.Device)
	prevReserved := meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionReserved)
	if !prevReserved {
		st.ClaimCreated = claim.CreationTimestamp.DeepCopy()
	}
	if r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, msg) {
		r.recorder.Event(ga, corev1.EventTypeNormal, eventReserved, msg)
	}
	if d, ok := reservedAfter(ga, prevReserved); ok {
		pool := ga.Spec.Pool
		r.count(func() {
			observeTimeToReserved(pool, d)
			historyDays.Load().Wait(pool, d, time.Now())
		})
	}
	// Once per allocation: when the assignment becomes reserved.
	if !prevReserved && len(results) > 0 {
		r.placementResult(ctx, ga, claim, results[0])
	}
	return recheck, nil
}

// applyDuration sets status.expiresAt as reservation.NextExpiry gives it
// (decision 20), from the creation time, spec.duration and maximum, the
// maximum of the namespace's level now (0: not known, no cap), on every
// reconcile: a change of spec.duration extends (later expiry, at most
// creation + maximum) or shortens (earlier expiry) the reservation, with a
// Normal event Renewed or Shortened. A lower maximum never moves a stored
// expiry earlier. An extension that moves nothing because the expiry is
// already at the bound gives a Warning event RenewalCapped, once per edit
// of the spec.
//
// An extension applies only for an edit of the spec not yet settled
// (durationSettledAt): once applied or capped at a generation, a stored
// expiry below creation + spec.duration never grows by itself when the
// maximum rises. An extension of a reservation that is not renewable
// (renewable false: TeamAccess not True, the pool not known to be switched
// on, a pool rule broken, or the level's maximum not known) is not applied
// (admission refuses the edit first; this is the controller's own guard):
// it keeps running to the expiry it had, the deferred expiry is returned so
// that the conditions say the renewal is pending, and the edit stays
// unsettled, so it applies once the reservation is renewable again.
// Shortening always applies.
//
// A reservation whose card is in maintenance (m, Part B) is extended to the
// date at most (maintenanceBound), with the maintenance's RenewalCapped
// message when that stops it.
func (r *GPUReservationReconciler) applyDuration(ga *v1alpha1.GPUReservation, maximum time.Duration, renewable bool,
	m *cardMaintenance) (pending *time.Time) {
	if ga.Spec.Duration == nil {
		return nil // the CRD requires one; without it the expiry stays as it is
	}
	if reservation.LifetimeActive(ga) {
		return nil // never expires: spec.duration is ignored
	}
	st := &ga.Status
	if st.ExpiresAt == nil && maximum <= 0 {
		// No first expiry while the level's maximum is not known (decision
		// 79, review L1): uncapped, it would be creation + a spec.duration
		// edited meanwhile, and a later maximum never moves it earlier.
		return nil
	}
	var prev *time.Time
	if st.ExpiresAt != nil {
		prev = &st.ExpiresAt.Time
	}
	edited := durationSettledAt(ga) != ga.Generation
	anchor, from := durationAnchor(ga)
	longest, byMaintenance := maintenanceBound(maximum, anchor, m)
	next, change := reservation.NextExpiry(anchor, prev, ga.Spec.Duration.Duration, longest, renewable)
	// The bound moved, the spec did not: nothing to apply. A held extension
	// is still returned as pending (what the user asked for), unless
	// DurationAllowed records this generation as settled already.
	c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionDurationAllowed)
	settledHere := c != nil && c.ObservedGeneration == ga.Generation
	if (change == reservation.Renewed && !edited) || (change == reservation.Deferred && settledHere) {
		change = reservation.None
	}
	switch change {
	case reservation.None:
		return nil
	case reservation.Deferred:
		t := next.UTC()
		return &t
	case reservation.Capped:
		switch {
		case edited && byMaintenance:
			r.recorder.Event(ga, corev1.EventTypeWarning, v1alpha1.ReasonRenewalCapped, maintenanceCappedMessage(ga, m, next))
		case edited:
			r.recorder.Eventf(ga, corev1.EventTypeWarning, v1alpha1.ReasonRenewalCapped,
				"spec.duration %s asks for more than the maximum of the namespace's level (%s from %s) allows: it still expires at %s",
				reservation.Format(ga.Spec.Duration.Duration), reservation.Format(maximum), from, next.UTC().Format(time.RFC3339))
		}
		return nil
	}
	old := st.ExpiresAt
	st.ExpiresAt = &metav1.Time{Time: next}
	if change == reservation.First {
		return nil
	}
	reason, verb := v1alpha1.ReasonShortened, "shortened"
	if change == reservation.Renewed {
		reason, verb = v1alpha1.ReasonRenewed, "renewed"
	}
	r.recorder.Eventf(ga, corev1.EventTypeNormal, reason, "the reservation was %s: duration %s, it now expires at %s instead of %s",
		verb, ga.Spec.Duration.Duration, next.UTC().Format(time.RFC3339), old.UTC().Format(time.RFC3339))
	return nil
}

// durationAnchor is reservation.DurationAnchor and its name for the
// messages (decision 85).
func durationAnchor(ga *v1alpha1.GPUReservation) (time.Time, string) {
	if ga.Status.ReservedAt != nil {
		return reservation.DurationAnchor(ga), "the first reservation"
	}
	return reservation.DurationAnchor(ga), "creation"
}

// startDuration counts the duration from the first hold when
// reservationDurationFrom is Reserved (decision 85): in the status write
// where condition Reserved first turns True (orig is the status before this
// reconcile) of a reservation that never held a device, it sets
// status.reservedAt to that turn's time, moves the expiry once to it +
// spec.duration (at most + the level maximum, or the maintenance date) and
// says so with a Normal event DurationStarted. A reservation that held
// before (a device, or an end of a hold, recorded) never gets one: its stop
// date does not move, nor does a later loss move the anchor.
//
// More time that is held back (pending, as applyDuration returns it) does not
// come with the GPU: what was granted is counted, and the rest is returned,
// from the new anchor. Nor does what a reservation asked for that ended before
// its GPU came, in a managed pool (applyStoredDuration).
func (r *GPUReservationReconciler) startDuration(orig, ga *v1alpha1.GPUReservation, maximum time.Duration, pending *time.Time, m *cardMaintenance) *time.Time {
	st := &ga.Status
	c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionReserved)
	if !r.teamPublisher.Settings().DurationFromReserved || ga.Spec.Duration == nil || reservation.LifetimeActive(ga) ||
		st.ReservedAt != nil || c == nil || c.Status != metav1.ConditionTrue ||
		meta.IsStatusConditionTrue(orig.Status.Conditions, v1alpha1.ConditionReserved) ||
		orig.Status.Device != "" || orig.Status.HoldEndedAt != nil {
		return pending
	}
	at := c.LastTransitionTime
	if r.clock.differs() { // the expiry is compared with this node's clock
		at = metav1.NewTime(r.clock.now())
	}
	counted := ga.Spec.Duration.Duration
	if st.ExpiresAt != nil && (pending != nil || r.slots.manages(ga.Spec.Pool) && isExpired(orig, at.Time)) {
		counted = min(counted, st.ExpiresAt.Sub(reservation.DurationAnchor(ga)))
	}
	st.ReservedAt = &at
	longest, _ := maintenanceBound(maximum, at.Time, m)
	next, _ := reservation.NextExpiry(at.Time, nil, counted, longest, true)
	if pending != nil {
		pending = nil
		if held, change := reservation.NextExpiry(at.Time, &next, ga.Spec.Duration.Duration, longest, false); change == reservation.Deferred {
			pending = &held
		}
	}
	const until = "runs as Timed until "
	told := until + expiryText(ga)
	st.ExpiresAt = &metav1.Time{Time: next}
	// applyLifetime ran before and named the expiry that moves here.
	if l := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionLifetime); l != nil {
		l.Message = strings.ReplaceAll(l.Message, told, until+expiryText(ga))
	}
	r.recorder.Eventf(ga, corev1.EventTypeNormal, eventDurationStarted,
		"the duration %s is counted from when the GPU was reserved (%s): the reservation now expires at %s",
		reservation.Format(counted), at.UTC().Format(time.RFC3339), next.UTC().Format(time.RFC3339))
	return pending
}

// eventRenewalHeld is the Warning event of a renewal that a gone slice or an
// unhealthy card holds back.
const eventRenewalHeld = "RenewalHeld"

// eventStoredTimeGranted is the Normal event of more time that was stored
// while the GPU's node was out of its pool, and is granted now.
const eventStoredTimeGranted = "StoredTimeGranted"

// tellHeldRenewal gives one Warning event per edit of the spec and cause for a renewal
// (pending, as applyDuration returns it) that the team and the pool allow
// (allowed) and only a gone slice, an unhealthy card or the nodes of a managed
// pool (hold, longerHold) hold back: it would otherwise stay silent, the
// expiry unchanged (final campaign, S15).
func (r *GPUReservationReconciler) tellHeldRenewal(ga *v1alpha1.GPUReservation, pending *time.Time, allowed bool, hold string) {
	if pending == nil || !allowed {
		return
	}
	why := hold
	switch {
	case hold != "":
	case devicePublishedFalse(ga):
		why = "its slice is no longer published by the driver"
	case cardUnhealthy(ga):
		why = "the driver reports its card unhealthy"
	default:
		return
	}
	if _, seen := r.warned.LoadOrStore(fmt.Sprintf("renewal-held/%s/%d/%s", ga.UID, ga.Generation, why), struct{}{}); seen {
		return
	}
	r.recorder.Eventf(ga, corev1.EventTypeWarning, eventRenewalHeld,
		"the renewal to %s is not applied: %s; the reservation still expires at %s",
		pending.UTC().Format(time.RFC3339), why, expiryText(ga))
}

// durationSettledAt is the generation whose spec.duration was settled
// (applied, capped or shortened; not held): the observedGeneration of
// DurationAllowed, or, before it is set (a reservation of 0.1 among them),
// the status's, so an upgrade re-extends nothing.
func durationSettledAt(ga *v1alpha1.GPUReservation) int64 {
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionDurationAllowed); c != nil {
		return c.ObservedGeneration
	}
	return ga.Status.ObservedGeneration
}

// levelMaximum is the namespace's service level under s and its Timed
// maximum: "" and 0 when ns is nil (not read) or has no level.
func levelMaximum(s Settings, ns *corev1.Namespace) (string, time.Duration) {
	if ns == nil {
		return "", 0
	}
	level := s.levelOf(ns.Labels)
	return level, s.Reservation.Timed[level].Maximum
}

// applyDurationAllowed sets the DurationAllowed condition from the expiry
// applyDuration left and the maximum of the namespace's level: True while
// the end date is within creation + maximum; False (MaximumLowered, a
// Warning event) once the maximum was lowered below it, which keeps the end
// date (decision 20) and caps every extension at a bound already passed;
// Unknown while the level or its maximum is not known (maximum 0), which
// holds an extension (pending, named in the message). Its observedGeneration
// is the generation settled (durationSettledAt): a held extension (pending)
// leaves it as it was. A namespace that could not be read (ns nil) leaves
// the condition as it was. An active Lifetime has no duration to bound: it
// carries no DurationAllowed.
func (r *GPUReservationReconciler) applyDurationAllowed(ga *v1alpha1.GPUReservation, ns *corev1.Namespace, s Settings, pending *time.Time) {
	if reservation.LifetimeActive(ga) {
		meta.RemoveStatusCondition(&ga.Status.Conditions, v1alpha1.ConditionDurationAllowed)
		return
	}
	if ns == nil {
		return
	}
	settled := ga.Generation
	if pending != nil {
		settled = durationSettledAt(ga)
	}
	defer func() {
		meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionDurationAllowed).ObservedGeneration = settled
	}()
	level, maximum := levelMaximum(s, ns)
	if maximum <= 0 {
		msg := "the namespace has no GPU service level with a known maximum duration: renewals are held"
		if level != "" {
			msg = fmt.Sprintf("the maximum duration of level %s is not known: renewals are held", level)
		}
		if pending != nil {
			msg += fmt.Sprintf(" (spec.duration asks for an expiry at %s)", pending.UTC().Format(time.RFC3339))
		}
		setCondition(ga, v1alpha1.ConditionDurationAllowed, metav1.ConditionUnknown, v1alpha1.ReasonSettingsUnreadable, msg)
		return
	}
	anchor, _ := durationAnchor(ga)
	bound := anchor.Add(maximum).Truncate(time.Second)
	within := ga.Status.ExpiresAt == nil || !ga.Status.ExpiresAt.Time.Truncate(time.Second).After(bound)
	r.applySwitch(ga, switchState{
		condition: v1alpha1.ConditionDurationAllowed,
		onReason:  v1alpha1.ReasonWithinMaximum, offReason: v1alpha1.ReasonMaximumLowered,
		onEvent: v1alpha1.ReasonWithinMaximum, offEvent: v1alpha1.ReasonMaximumLowered,
		onMsg: fmt.Sprintf("the end date is within the maximum of level %s (%s)", level, reservation.Format(maximum)),
		offMsg: fmt.Sprintf("keeps its end date %s; the maximum of level %s is now %s, so it cannot be extended",
			expiryText(ga), level, reservation.Format(maximum)),
	}, within)
}

// heldDevice tells that the reservation held a device, so pods may use its
// claim. One that expired before it was placed never had any.
func heldDevice(ga *v1alpha1.GPUReservation) bool {
	return ga.Status.Device != "" || len(ga.Status.Devices) > 0
}

// maxConflictRun is how many reconciles of one object may end in an update
// conflict in a row before the conflict is an error again.
const maxConflictRun = 10

// conflictRuns counts the conflicts in a row of each object.
var conflictRuns = struct {
	sync.Mutex
	n map[types.NamespacedName]int
}{n: map[types.NamespacedName]int{}}

// pureConflict tells that err is an update conflict and nothing else: every
// non-nil leaf of the error, through %w wraps and errors.Join trees, is a
// conflict. reconcileActive joins its error with the team, pool and rule
// errors, nil on the common path, so a join of one conflict is a conflict; a
// conflict joined with another failure keeps that failure visible.
func pureConflict(err error) bool {
	//nolint:errorlint // walks the wrap and join tree itself; errors.As would skip a join's other leaves
	switch e := err.(type) {
	case nil:
		return false
	case interface{ Unwrap() []error }:
		leaves := 0
		for _, l := range e.Unwrap() {
			if l == nil {
				continue
			}
			if !pureConflict(l) {
				return false
			}
			leaves++
		}
		return leaves > 0
	}
	if inner := errors.Unwrap(err); inner != nil {
		return pureConflict(inner)
	}
	return apierrors.IsConflict(err)
}

// quietConflict turns an update conflict into a short requeue: the object
// changed under the reconcile, which is no fault, and controller-runtime logs
// every returned error at ERROR. Each quiet one is counted
// (opengpuaas_reconcile_conflicts_total). The conflict of the maxConflictRun+1
// th reconcile of the object in a row is returned and not counted, so the
// workqueue's backoff and the ERROR line come back for a conflict that does
// not resolve. Any other outcome resets the run.
func quietConflict(key types.NamespacedName, res ctrl.Result, err error) (ctrl.Result, error) {
	conflictRuns.Lock()
	defer conflictRuns.Unlock()
	if !pureConflict(err) {
		delete(conflictRuns.n, key)
		return res, err
	}
	conflictRuns.n[key]++
	if conflictRuns.n[key] > maxConflictRun {
		return res, err
	}
	reconcileConflicts.Inc()
	return ctrl.Result{RequeueAfter: conflictRequeue}, nil
}

// applyExpiry flags an assignment whose duration has elapsed and records
// its deletion date (status.deleteAfter): the expiry plus --expiry-grace, at
// least the minimum notice after the date was first published, and never
// earlier than the date already published (nextDeleteAfter), so a lower
// grace or a shorter expiry moves no date earlier. The reconcile deletes the
// assignment once a later reconcile reads that date back and it has passed
// (deleteExpired). An expired assignment renewed to an expiry in the future
// loses the flag and the date: its Expired condition turns False (reason
// Renewed) and its phase is the one the reconcile computed from the claim
// (Reserved while the claim is still reserved for it).
func (r *GPUReservationReconciler) applyExpiry(ga *v1alpha1.GPUReservation, expired bool) {
	if ga.Status.Phase == v1alpha1.PhaseFailed {
		return
	}
	// The one place an active Lifetime's status gets its shape: no expiry,
	// no deletion date, never Expired (Reserved again from the grace).
	if reservation.LifetimeActive(ga) {
		ga.Status.ExpiresAt, ga.Status.DeleteAfter = nil, nil
		clearPodsStop(ga)
		if ga.Status.Phase == v1alpha1.PhaseExpired {
			ga.Status.Phase = v1alpha1.PhaseReserved
		}
		setCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionFalse, v1alpha1.ReasonNoExpiry, noExpiryMessage)
		return
	}
	if !expired {
		ga.Status.DeleteAfter = nil
		clearPodsStop(ga)
		if meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionExpired) {
			setCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionFalse, v1alpha1.ReasonRenewed,
				fmt.Sprintf("the reservation was renewed, it now expires at %s", expiryText(ga)))
		}
		return
	}
	ga.Status.Phase = v1alpha1.PhaseExpired
	now := time.Now()
	at := r.nextDeleteAfter(ga, now)
	ga.Status.DeleteAfter = &metav1.Time{Time: at}
	text := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	msg := fmt.Sprintf("the reservation expired at %s; unless renewed, it will be deleted at %s", text(ga.Status.ExpiresAt.Time), text(at))
	// A reservation that never held a device never had pods on a claim.
	if !heldDevice(ga) {
		clearPodsStop(ga)
	} else {
		// Decision 65: the pods stop the expiry stop delay after the
		// expiry, at the latest at the deletion; the slice stays counted
		// until the deletion, since the reservation stays renewable.
		stop := r.nextPodsStopAt(ga, at, now)
		ga.Status.PodsStopAt = &metav1.Time{Time: stop}
		if stop.Before(at) {
			msg = fmt.Sprintf("the reservation expired at %s; unless renewed, the pods still using claim %s are stopped at %s "+
				"and it will be deleted at %s; its slice stays counted in the team's quota until then",
				text(ga.Status.ExpiresAt.Time), ClaimName(ga.Name), text(stop), text(at))
		} else {
			msg += fmt.Sprintf(", and the pods still using claim %s are stopped then; its slice stays counted in the team's quota until then", ClaimName(ga.Name))
		}
	}
	if setCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed, msg) {
		r.recorder.Event(ga, corev1.EventTypeNormal, eventExpired, msg)
	}
}

// clearPodsStop removes the stop date of an expiry and its warning: the
// assignment is renewed, never expires or never held a device.
func clearPodsStop(ga *v1alpha1.GPUReservation) {
	ga.Status.PodsStopAt = nil
	meta.RemoveStatusCondition(&ga.Status.Conditions, v1alpha1.ConditionPodsStopWarning)
}

// switchState is a switch an admitted assignment depends on, reported by
// one condition: the namespace's team access (TeamAccess), the pool's
// spec.enabled (PoolEnabled), the pool rules (PoolAccess, WithinQuota) and
// the level's maximum (DurationAllowed).
type switchState struct {
	condition           string
	onReason, offReason string
	onEvent, offEvent   string
	onMsg, offMsg       string
}

// applySwitch sets the condition of a switch: True with onMsg when on,
// False with offMsg otherwise. Turning a switch off stops nothing: the
// assignment keeps its phase, claim and consumers, and only the condition
// and an event say so. A Warning event marks the switch turned off, a
// Normal one the switch turned on again; none is emitted when the condition
// is first set to True.
func (r *GPUReservationReconciler) applySwitch(ga *v1alpha1.GPUReservation, s switchState, on bool) {
	// Copy the previous status: setCondition changes the condition in place.
	var prev metav1.ConditionStatus
	if c := meta.FindStatusCondition(ga.Status.Conditions, s.condition); c != nil {
		prev = c.Status
	}
	if on {
		setCondition(ga, s.condition, metav1.ConditionTrue, s.onReason, s.onMsg)
		if prev == metav1.ConditionFalse {
			r.recorder.Event(ga, corev1.EventTypeNormal, s.onEvent, s.onMsg)
		}
		return
	}
	setCondition(ga, s.condition, metav1.ConditionFalse, s.offReason, s.offMsg)
	if prev != metav1.ConditionFalse {
		r.recorder.Event(ga, corev1.EventTypeWarning, s.offEvent, s.offMsg)
	}
}

// expiryText is the expiry of an assignment as a condition message gives it.
func expiryText(ga *v1alpha1.GPUReservation) string {
	if ga.Status.ExpiresAt == nil {
		return "its expiry"
	}
	return ga.Status.ExpiresAt.UTC().Format(time.RFC3339)
}

// poolEnabled reads spec.enabled, spec.mode and spec.strictOrder of the
// pool's GPUPool from the cache, in one read; strict is true only on a
// WholeCard pool (decision 83). A missing GPUPool counts as switched on and
// Sliced: it is never a reason to refuse, except in a managed pool, where it
// counts as switched off (decision 116). So does a GPUPool kind the API
// server does not serve, as for admission, which fails open without GPUPool
// objects.
func (r *GPUReservationReconciler) poolEnabled(ctx context.Context, pool string) (on bool, mode v1alpha1.PoolMode, strict bool, err error) {
	var gp v1alpha1.GPUPool
	managed := slices.Contains(r.cfg.ManagedPools, pool)
	if err := r.client.Get(ctx, client.ObjectKey{Name: pool}, &gp); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			// A managed pool without its settings is closed.
			return !managed, v1alpha1.PoolModeSliced, false, nil
		}
		return false, "", false, fmt.Errorf("get GPUPool %s: %w", pool, err)
	}
	// An empty fallback prevents a class name from crossing the webhook
	// boundary: the notice then says unnamedPool.
	if r.reservationNotices != nil {
		r.reservationNoticePool = pools.Title(gp.Spec.DisplayName, "", gp.Status.Model, gp.Status.CardMemory)
		if r.reservationNoticePool == gp.Name {
			r.reservationNoticePool = ""
		}
	}
	if gp.Spec.IsWholeCard() {
		return gp.Spec.SwitchedOn(managed), v1alpha1.PoolModeWholeCard, gp.Spec.StrictOrder, nil
	}
	return gp.Spec.SwitchedOn(managed), v1alpha1.PoolModeSliced, false, nil
}

// poolOffMessage says that a pending assignment waits for its pool.
func poolOffMessage(pool string) string {
	return fmt.Sprintf(v1alpha1.PoolDisabledMessage+": the request waits until it is switched on again", pool)
}

// applyPoolState sets the PoolEnabled condition of an admitted assignment
// from the pool's switch, of a managed pool from its gate (applySwitch). An assignment that waits for the
// pool (no claim yet) is told it waits, as is one whose claim has no GPU yet;
// a reserved one that it keeps running; a refused one that it holds none.
// pending is the expiry of a renewal held back; the condition says
// so while the pool is off. While the GPUPool cannot be read (readErr), the
// condition is Unknown (PoolUnreadable) and the renewal is held.
func (r *GPUReservationReconciler) applyPoolState(ga *v1alpha1.GPUReservation, on bool, gate poolGate, readErr error, pending *time.Time) {
	held := ""
	if pending != nil {
		held = fmt.Sprintf(" (spec.duration asks for an expiry at %s, applied %s)", pending.UTC().Format(time.RFC3339), gate.again())
	}
	if readErr != nil {
		msg := fmt.Sprintf("whether pool %s is switched on is not known: %v", ga.Spec.Pool, readErr)
		if pending != nil {
			msg += "; renewal pending: pool unreadable" + held
		}
		setCondition(ga, v1alpha1.ConditionPoolEnabled, metav1.ConditionUnknown, v1alpha1.ReasonPoolUnreadable, msg)
		return
	}
	off := gate.says(ga.Spec.Pool) + ": "
	switch {
	case ga.Status.Phase == v1alpha1.PhaseFailed:
		off += "this request was refused and holds no GPU"
	case reservedReason(ga) == gate.reason():
		off = gate.waits(ga.Spec.Pool)
	case !isReserved(ga):
		off += "this request waits for its GPU; new reservations wait"
	case reservation.LifetimeActive(ga):
		off += "this reservation has no end date and keeps running; new reservations wait"
	default:
		off += fmt.Sprintf("this reservation keeps running until it expires at %s; it cannot be renewed and new reservations wait", expiryText(ga))
	}
	if pending != nil {
		off += "; renewal pending: " + gate.pending() + held
	}
	r.applySwitch(ga, switchState{
		condition: v1alpha1.ConditionPoolEnabled,
		onReason:  v1alpha1.ReasonPoolEnabled, offReason: gate.reason(),
		onEvent: eventPoolEnabled, offEvent: gate.event(),
		onMsg:  fmt.Sprintf("pool %s is enabled", ga.Spec.Pool),
		offMsg: off,
	}, on)
}

// removeAllocationPod deletes the allocation pod if it exists and is
// controlled by the assignment, and returns its UID ("" when there is none or
// it is not ours). It falls back to an uncached read, so a pod that lost its
// label is still found and deleted (deleteAllocationPod says which); only a labelled one (isAllocationPod) has
// its UID returned, which leaves its claim entry out of the consumers: a
// tenant may name a pod so and write its owner reference (F9).
func (r *GPUReservationReconciler) removeAllocationPod(ctx context.Context, ga *v1alpha1.GPUReservation) (types.UID, error) {
	key := client.ObjectKey{Namespace: ga.Namespace, Name: AllocationPodName(ga.Name)}
	var pod corev1.Pod
	err := r.client.Get(ctx, key, &pod)
	if apierrors.IsNotFound(err) {
		err = r.apiReader.Get(ctx, key, &pod)
	}
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get allocation pod: %w", err)
	}
	if !isAllocationPod(&pod, ga) {
		// Not the allocation pod: whatever becomes of its delete, it never
		// holds back the reconcile or the release (a tenant may make such a
		// pod; if it uses the claim, stopConsumers stops it).
		if err := r.deleteAllocationPod(ctx, ga, &pod); err != nil {
			logf.FromContext(ctx).Error(err, "could not delete a pod named as the allocation pod that is not labelled as one; going on",
				"pod", pod.Name, "namespace", pod.Namespace, "assignment", ga.Name)
			r.recorder.Eventf(ga, corev1.EventTypeWarning, eventNameConflict,
				"pod %s has the allocation pod's name but not its label, and could not be deleted: %s", pod.Name, apiMessage(err))
		}
		return "", nil
	}
	return pod.UID, r.deleteAllocationPod(ctx, ga, &pod)
}

// selfBoundedPod reports whether pod, controlled by the assignment, has the
// bounds buildAllocationPod gives the allocation pod: a deadline of at most
// allocationPodDeadline and a grace period of at most one second (the
// grace period is immutable once the pod exists, the deadline can only be
// shortened), and uses the assignment's claim, as the allocation pod does and
// as controller-restrictions-pods requires of a pod without the label. That
// is how an allocation pod whose label was removed (only a fixed Kubernetes
// identity can) is still recognised for deletion. A tenant may copy the
// shape, but such a pod ends by itself within minutes, so deleting it holds
// nothing; a pod without those bounds is never deleted here with its own
// grace period (it is a consumer, stopped with the stop grace period).
func selfBoundedPod(pod *corev1.Pod, ga *v1alpha1.GPUReservation) bool {
	claim := ga.Status.ClaimName
	if claim == "" {
		claim = ClaimName(ga.Name)
	}
	return metav1.IsControlledBy(pod, ga) && podUsesClaim(pod, claim) &&
		ptr.Deref(pod.Spec.ActiveDeadlineSeconds, allocationPodDeadline+1) <= allocationPodDeadline &&
		ptr.Deref(pod.Spec.TerminationGracePeriodSeconds, corev1.DefaultTerminationGracePeriodSeconds) <= 1
}

// deleteAllocationPod deletes pod only when it is the assignment's
// allocation pod (isAllocationPod), or one that lost its label (selfBoundedPod).
func (r *GPUReservationReconciler) deleteAllocationPod(ctx context.Context, ga *v1alpha1.GPUReservation, pod *corev1.Pod) error {
	if !isAllocationPod(pod, ga) && !selfBoundedPod(pod, ga) {
		logf.FromContext(ctx).Info("not deleting a pod that is not this assignment's allocation pod", "pod", pod.Name, "namespace", pod.Namespace)
		return nil
	}
	if !pod.DeletionTimestamp.IsZero() {
		return nil
	}
	// The pod has no dependents, so background deletion is enough. Its UID is
	// a precondition so a pod recreated under the same name is not deleted.
	err := r.client.Delete(ctx, pod,
		client.PropagationPolicy(metav1.DeletePropagationBackground),
		client.Preconditions{UID: &pod.UID})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete allocation pod %s: %w", pod.Name, err)
	}
	logf.FromContext(ctx).Info("deleted allocation pod", "pod", pod.Name, "namespace", pod.Namespace)
	return nil
}

// removeReservation removes the assignment's entry from the claim's
// reservedFor, together with the allocation when no entry remains.
func (r *GPUReservationReconciler) removeReservation(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim) error {
	if reservationIndex(claim.Status.ReservedFor, ga.UID) < 0 {
		return nil
	}
	var fresh resourcev1.ResourceClaim
	if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(claim), &fresh); err != nil {
		return client.IgnoreNotFound(fmt.Errorf("get claim %s: %w", claim.Name, err))
	}
	idx := reservationIndex(fresh.Status.ReservedFor, ga.UID)
	if idx < 0 {
		return nil
	}
	data, err := releasePatch(&fresh, idx)
	if err != nil {
		return err
	}
	if err := r.client.Status().Patch(ctx, &fresh, client.RawPatch(types.JSONPatchType, data)); err != nil {
		return fmt.Errorf("remove reservation from claim %s: %w", claim.Name, err)
	}
	logf.FromContext(ctx).Info("removed reservation", "claim", claim.Name, "namespace", claim.Namespace,
		"deallocated", len(fresh.Status.ReservedFor) == 1)
	return nil
}

// release runs for a deleted assignment. done reports that the finalizer was
// removed and the status must not be written any more.
func (r *GPUReservationReconciler) release(ctx context.Context, ga *v1alpha1.GPUReservation) (res ctrl.Result, done bool, err error) {
	log := logf.FromContext(ctx)
	// A reclaim counts however the release goes on, pods or not (decision 46).
	r.markReclaimed(ctx, ga)
	allocUID, err := r.removeAllocationPod(ctx, ga)
	if err != nil {
		return ctrl.Result{}, false, err
	}

	claimName := ga.Status.ClaimName
	if claimName == "" {
		claimName = ClaimName(ga.Name)
	}
	key := client.ObjectKey{Namespace: ga.Namespace, Name: claimName}
	var claim resourcev1.ResourceClaim
	err = r.client.Get(ctx, key, &claim)
	if apierrors.IsNotFound(err) || err == nil && !r.cfg.offersPool(claimClass(&claim)) {
		// Make sure before letting the assignment go: a claim that lost its
		// label is not in the cache but may still carry our reservation. And
		// the copy of a claim whose pool is no longer listed says neither who
		// uses it nor what it holds (trimClaim).
		err = r.apiReader.Get(ctx, key, &claim)
	}
	switch {
	case err == nil && metav1.IsControlledBy(&claim, ga) && hasOurMark(ga, &claim):
		return r.releaseClaim(ctx, ga, &claim, allocUID)
	case err == nil && reservationIndex(claim.Status.ReservedFor, ga.UID) >= 0:
		// Decision 54 (audit C-1): the claim lost its owner reference (a
		// delete with orphan propagation, which gpureservation-policy refuses
		// to all but cluster administrators) and still holds this
		// reservation, which the controller may no longer remove. Letting
		// the reservation go would leave the GPU held with no expiry, billing
		// or quota: it stays, and says so.
		msg := fmt.Sprintf("claim %s lost its owner reference but still holds this reservation; "+
			"a cluster administrator must release the claim, then remove the finalizer %s", claimName, Finalizer)
		if setCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimOrphaned, msg) {
			r.recorder.Event(ga, corev1.EventTypeWarning, v1alpha1.ReasonClaimOrphaned, msg)
			r.count(func() { claimsOrphaned.WithLabelValues(ga.Spec.Pool).Inc() })
		}
		return ctrl.Result{RequeueAfter: inUseRequeue}, false, nil
	case err == nil:
		log.Info("claim is not ours, leaving it", "claim", claimName) // a tenant's goes with its owner
	case !apierrors.IsNotFound(err):
		return ctrl.Result{}, false, fmt.Errorf("get claim %s: %w", claimName, err)
	}

	// The claim is gone: nothing is held any more. A hold still shown as
	// Reserved (the claim went without the release) ends at a stored time
	// too: published first, closed by the next reconcile.
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil && c.Status == metav1.ConditionTrue {
		if wait := r.billBeforeRelease(ctx, ga); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, false, nil
		}
		r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion,
			fmt.Sprintf("claim %s is gone", claimName))
		return ctrl.Result{RequeueAfter: publishedRequeue}, false, nil
	}
	// The billing record is closed first; until it is stored the finalizer
	// stays (the GPU is already released).
	if err := r.endBilling(ctx, ga); err != nil {
		billingUpdateErrors.Inc()
		return ctrl.Result{}, false, err
	}
	before := ga.DeepCopy()
	controllerutil.RemoveFinalizer(ga, Finalizer)
	if err := r.client.Patch(ctx, ga, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, false, fmt.Errorf("remove finalizer: %w", err)
	}
	r.forgetWarned(ga.UID)
	r.recorder.Eventf(ga, corev1.EventTypeNormal, eventReleased, "claim %s released", claimName)
	log.Info("assignment released",
		"assignment", ga.Name, "namespace", ga.Namespace, "phase", "Released",
		"claim", claimName, "device", ga.Status.Device, "requester", ga.Spec.Requester)
	return ctrl.Result{}, true, nil
}

// forgetWarned drops the once-only warning keys of a finalized reservation
// (they hold its UID after a slash), so the map does not grow for ever.
func (r *GPUReservationReconciler) forgetWarned(uid types.UID) {
	r.warned.Range(func(k, _ any) bool {
		if key, ok := k.(string); ok && strings.Contains(key, "/"+string(uid)) {
			r.warned.Delete(k)
		}
		return true
	})
}

// releaseClaim removes the reservation and deletes the claim, unless user pods
// still use it.
func (r *GPUReservationReconciler) releaseClaim(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim, allocUID types.UID) (ctrl.Result, bool, error) {
	ga.Status.Phase = v1alpha1.PhaseReleasing
	// Only pods that exist count (decision 46): the entries of pods that are
	// gone, the allocation pod's included, are pruned here, since the
	// resourceclaim controller may never do it while the reservation's own
	// entry is there.
	r.pruneStaleConsumers(ctx, ga, claim)
	consumers := Consumers(claim.Status.ReservedFor, allocUID)
	if claim.Status.Allocation != nil {
		ga.Status.Consumers = consumers
	}
	if len(consumers) > 0 {
		// Pods took the claim after the end of the hold was published: the
		// hold goes on, and is billed again until the release.
		if hasStoredRelease(ga) {
			r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonClaimInUse,
				fmt.Sprintf("claim %s is used again by pods %s", claim.Name, strings.Join(consumers, ", ")))
		}
		// The stop date (status.deleteAfter, published as podsStopAt) is
		// the release delay from when the release started waiting, or an
		// earlier date already published (an expiry's stop date, the
		// deletion date of an expired assignment, Reclaim now), read back
		// from the API server: past it the pods are stopped, before it the
		// release waits for them. The release reads no spec, so later spec
		// changes do not move it, and a stored date moves only earlier, until
		// the release has published its own.
		now := time.Now()
		if r.reclaimNow(ctx, ga, claim.Name, consumers, now) {
			return ctrl.Result{RequeueAfter: publishedRequeue}, false, nil
		}
		stored := ga.Status.DeleteAfter
		if stored != nil && !now.Before(stored.Time) {
			ga.Status.PodsStopAt = stored.DeepCopy()
			return r.stopConsumers(ctx, ga, claim, allocUID, consumers, stored.Time)
		}
		// A date the release published itself (ClaimInUse with podsStopAt)
		// never moves: a delay lowered later does not pull it in. Before
		// that, the release takes the sooner of its delay and a date
		// already published (an expiry's, or one stored before decision 65,
		// which has no podsStopAt).
		at := ReleaseStopAt(ga, r.releaseStopDelay(), now)
		if stored == nil || (!releaseDatePublished(ga) && at.Before(stored.Time)) {
			ga.Status.DeleteAfter = &metav1.Time{Time: at}
		} else {
			at = stored.Time
		}
		ga.Status.PodsStopAt = &metav1.Time{Time: at}
		msg := fmt.Sprintf("claim %s is still used by pods %s; unless they stop first, the controller stops them at %s; "+
			"the slice stays counted in the team's quota until then",
			claim.Name, strings.Join(consumers, ", "), at.UTC().Format(time.RFC3339))
		if setCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse, msg) {
			r.recorder.Event(ga, corev1.EventTypeWarning, eventClaimInUse, msg)
		}
		wait := inUseRequeue
		if d := at.Sub(now); d < wait {
			// A date published by this reconcile is acted on by the next.
			wait = max(d, publishedRequeue)
		}
		if w := r.warnBeforeStop(ga, r.releaseStopDelay(), now); w > 0 && w < wait {
			wait = w
		}
		return ctrl.Result{RequeueAfter: wait}, false, nil
	}

	// Publish then act: the end of the hold is stored before the claim is
	// released, so a crash in between loses no end time (the billing record
	// closes at it). The next reconcile reads it stored and releases.
	ga.Status.Consumers, ga.Status.PodsStopAt = nil, nil
	if !hasStoredRelease(ga) {
		// The record is opened first if it never was (the store failed
		// during the whole hold): once the end is published, the stored
		// start is gone. The wait is bounded (billingGrace).
		if wait := r.billBeforeRelease(ctx, ga); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, false, nil
		}
		r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion,
			fmt.Sprintf("claim %s is being released", claim.Name))
		return ctrl.Result{RequeueAfter: publishedRequeue}, false, nil
	}
	if err := r.removeReservation(ctx, ga, claim); err != nil {
		return ctrl.Result{}, false, err
	}
	if claim.DeletionTimestamp.IsZero() {
		err := r.client.Delete(ctx, claim,
			client.PropagationPolicy(metav1.DeletePropagationBackground),
			client.Preconditions{UID: &claim.UID})
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, false, fmt.Errorf("delete claim %s: %w", claim.Name, err)
		}
		logf.FromContext(ctx).Info("deleted claim", "claim", claim.Name, "namespace", claim.Namespace)
	}
	setCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion,
		fmt.Sprintf("reservation removed, waiting for claim %s to be deleted", claim.Name))
	// The claim's deletion event requeues the assignment; the timer is a fallback.
	return ctrl.Result{RequeueAfter: shortRequeue}, false, nil
}

// releaseDatePublished tells whether the release published its stop date
// (decision 65): condition Released False ClaimInUse, written with
// status.podsStopAt.
func releaseDatePublished(ga *v1alpha1.GPUReservation) bool {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReleased)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonClaimInUse && ga.Status.PodsStopAt != nil
}

// hasStoredRelease tells whether the reservation, as read, holds condition
// Reserved False/WaitingForClaimDeletion: the published end of its hold.
func hasStoredRelease(ga *v1alpha1.GPUReservation) bool {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonWaitingForClaimDeletion
}

// requeue keeps the earliest positive delay.
type requeue struct{ after time.Duration }

func newRequeue() *requeue { return &requeue{} }

func (q *requeue) at(d time.Duration) {
	if d > 0 && (q.after == 0 || d < q.after) {
		q.after = d
	}
}

func (q *requeue) result() ctrl.Result { return ctrl.Result{RequeueAfter: q.after} }

// apiMessage returns the API server's message of an error.
func apiMessage(err error) string {
	var status apierrors.APIStatus
	if errors.As(err, &status) && status.Status().Message != "" {
		return status.Status().Message
	}
	return err.Error()
}
