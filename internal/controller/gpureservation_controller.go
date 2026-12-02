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
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/placement"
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
	// missingClassRequeue is used while the requested DeviceClass is missing.
	missingClassRequeue = 30 * time.Second
	// podRejectedRequeue is used while the API server refuses the allocation
	// pod, for example because of a quota.
	podRejectedRequeue = 30 * time.Second
	// conflictRequeue is used when the status write lost to a newer version.
	conflictRequeue = 200 * time.Millisecond
	// quotaRequeue is used while the namespace's GPU quota is used up; a change
	// of the quota normally requeues the assignment first.
	quotaRequeue = 30 * time.Second
	// noCapacityRequeue is used while no device of the requested size is
	// free; a change of the pool's slices or the release of a claim normally
	// requeues the assignment first.
	noCapacityRequeue = 30 * time.Second
	// markingTooLargeRequeue is when an assignment held back by a marking too
	// large for one selector looks again; the ConfigMap is not watched.
	markingTooLargeRequeue = 60 * time.Second
	// maxConcurrentReconciles is how many assignments are reconciled at once.
	maxConcurrentReconciles = 2
)

// Event reasons.
const (
	eventRejected       = "Rejected"
	eventReserved       = "Reserved"
	eventExpired        = "Expired"
	eventUnschedulable  = "Unschedulable"
	eventReleased       = "Released"
	eventClaimInUse     = "ClaimInUse"
	eventAllocationLost = "AllocationLost"
	eventNameConflict   = "NameConflict"
	eventClaimDeleted   = "ClaimDeleted"
	eventPodRejected    = "PodRejected"
	eventQuotaExceeded  = "QuotaExceeded"
	eventNoCapacity     = "NoCapacity"
	eventPoolDisabled   = "PoolDisabled"
	eventPoolEnabled    = "PoolEnabled"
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
	recorder  record.EventRecorder
	cfg       Config
	// events is set on the per-reconcile copy of the reconciler; recorder
	// then writes to it.
	events *eventBuffer
	// warned remembers the missing device attributes already logged.
	warned *sync.Map
	// queues is the per-pool gate of --serialize-per-pool.
	queues *poolQueues
	// position is --position-preference, resolved by Config.Validate; a
	// pointer so the per-reconcile copies share it (setPositionPreference).
	position *atomic.Bool
	// grace is --expiry-grace in nanoseconds, resolved by Config.Validate;
	// a pointer so the per-reconcile copies share it (setExpiryGrace).
	grace *atomic.Int64
	// teamPublisher publishes the GPUTeam statuses and holds the team keys.
	teamPublisher *TeamPublisher
}

// NewGPUReservationReconciler builds the reconciler from the manager.
func NewGPUReservationReconciler(mgr ctrl.Manager, cfg Config) (*GPUReservationReconciler, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid controller configuration: %w", err)
	}
	position := &atomic.Bool{}
	position.Store(cfg.PositionPreferenceOn())
	initTimeToReserved(cfg.Pools)
	initExpiryMetrics(cfg.Pools)
	grace := &atomic.Int64{}
	grace.Store(int64(*cfg.ExpiryGrace))
	return &GPUReservationReconciler{
		position:  position,
		grace:     grace,
		client:    mgr.GetClient(),
		apiReader: mgr.GetAPIReader(),
		// The new events API recorder (GetEventRecorder) writes events.k8s.io
		// events; the controller's RBAC grants core events, which this one writes.
		//lint:ignore SA1019 core events are what the ClusterRole grants.
		recorder: mgr.GetEventRecorderFor(ControllerName),
		cfg:      cfg,
		warned:   &sync.Map{},
		queues:   newPoolQueues(cfg.SerializePerPool, cfg.SerializeTimeout),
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
	r.teamPublisher = tp
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &v1alpha1.GPUTeam{}, gpuTeamTeamField, func(o client.Object) []string {
		if gt, ok := o.(*v1alpha1.GPUTeam); ok {
			return []string{gt.Spec.Team}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("index GPUTeams by team: %w", err)
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &v1alpha1.GPUReservation{}, gpuReservationTeamField, func(o client.Object) []string {
		if ga, ok := o.(*v1alpha1.GPUReservation); ok && ga.Status.Team != "" {
			return []string{ga.Status.Team}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("index GPUReservations by team: %w", err)
	}
	err := ctrl.NewControllerManagedBy(mgr).
		Named(ControllerName).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: reconcileRateLimiter()}).
		For(&v1alpha1.GPUReservation{}).
		Owns(&resourcev1.ResourceClaim{}).
		Owns(&corev1.Pod{}).
		Watches(&corev1.Namespace{},
			handler.EnqueueRequestsFromMapFunc(r.assignmentsInNamespace),
			builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Watches(&corev1.ResourceQuota{},
			handler.EnqueueRequestsFromMapFunc(r.waitingAssignmentsInNamespace),
			builder.WithPredicates(deviceQuotaPredicate(poolQuotaResources(r.cfg.Pools)...))).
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
		Watches(&resourcev1.ResourceClaim{},
			handler.EnqueueRequestsFromMapFunc(r.queuedForClaim),
			builder.WithPredicates(claimReservationChangedPredicate())).
		// An administrator switching a pool off or on (spec.enabled), or a
		// GPUPool created or deleted, re-evaluates the pool's assignments.
		Watches(&v1alpha1.GPUPool{},
			handler.EnqueueRequestsFromMapFunc(r.assignmentsOfPool),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// A team switched off or on (spec.enabled), or a GPUTeam created or
		// deleted, re-evaluates the assignments admitted in the team.
		Watches(&v1alpha1.GPUTeam{},
			handler.EnqueueRequestsFromMapFunc(r.assignmentsOfTeam),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WatchesRawSource(source.Channel(tp.keysChanged, handler.EnqueueRequestsFromMapFunc(r.allAssignments))).
		Complete(r)
	if err != nil {
		return fmt.Errorf("set up %s: %w", ControllerName, err)
	}
	// The assignment and quota gauges, read from the cache at scrape time.
	stateMetrics.setSource(&stateSource{reader: mgr.GetCache(), pools: r.cfg.Pools, keys: tp.Keys, elected: mgr.Elected()})
	// Once at start: warn about DeviceClasses that reach the pools' devices.
	if err := mgr.Add(manager.RunnableFunc(r.warnBypassingClasses)); err != nil {
		return fmt.Errorf("add the device class check: %w", err)
	}
	// The GPUPool of each pool, whose status sizes gpureservation-pool-policy
	// reads to refuse an unknown size at admission, and the pool metrics,
	// refreshed on the same triggers.
	p := NewSizesPublisher(mgr.GetCache(), r.apiReader, r.client, r.cfg.PolicyParams, r.cfg)
	p.newPoolsDefault = tp.NewPoolsDefault
	if err := mgr.Add(p); err != nil {
		return fmt.Errorf("add the sizes publisher: %w", err)
	}
	if err := mgr.Add(tp); err != nil {
		return fmt.Errorf("add the team publisher: %w", err)
	}
	return nil
}

// assignmentsInNamespace maps a namespace, or an object in a namespace such as
// a ResourceQuota, to the assignments in it, so that a change of a namespace's team
// label, or of its quota, re-evaluates them.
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

// waitingAssignmentsInNamespace maps a quota to the assignments of its
// namespace that its change can affect: those held back by the quota and
// those that have not got as far as a claim.
func (r *GPUReservationReconciler) waitingAssignmentsInNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	if obj.GetNamespace() == "" {
		return nil
	}
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "list assignments of namespace", "namespace", obj.GetNamespace())
		return nil
	}
	var reqs []reconcile.Request
	for _, ga := range list.Items {
		c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
		if ga.Status.ClaimName == "" || (c != nil && (c.Reason == v1alpha1.ReasonQuotaExceeded || c.Reason == v1alpha1.ReasonNoPoolAccess)) {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ga.Namespace, Name: ga.Name}})
		}
	}
	return reqs
}

// assignmentsForSlice maps a ResourceSlice change to the assignments of a
// pool that uses the slice's driver and that the change can affect: reserved
// assignments whose model is not known yet (the slice describing their device
// may just have appeared), and assignments held back because the pool does
// not offer their size (UnknownSize) or has none free (NoCapacity). An
// assignment whose pool's DeviceClass cannot be read is requeued anyway.
func (r *GPUReservationReconciler) assignmentsForSlice(ctx context.Context, obj client.Object) []reconcile.Request {
	slice, ok := obj.(*resourcev1.ResourceSlice)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list); err != nil {
		logf.FromContext(ctx).Error(err, "list assignments")
		return nil
	}
	drivers := map[string]string{}
	var reqs []reconcile.Request
	for _, ga := range list.Items {
		withoutModel := ga.Status.Phase == v1alpha1.PhaseReserved && ga.Status.Model == ""
		if !withoutModel && !waitsForPool(&ga, v1alpha1.ReasonUnknownSize, v1alpha1.ReasonNoCapacity) {
			continue
		}
		driver, known := drivers[ga.Spec.Pool]
		if !known {
			var class resourcev1.DeviceClass
			if err := r.client.Get(ctx, client.ObjectKey{Name: ga.Spec.Pool}, &class); err == nil {
				driver = DriverName(&class)
			}
			drivers[ga.Spec.Pool] = driver
		}
		if driver == "" || driver == slice.Spec.Driver {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ga.Namespace, Name: ga.Name}})
		}
	}
	return reqs
}

// assignmentsOfPool maps a GPUPool to the assignments of its pool.
func (r *GPUReservationReconciler) assignmentsOfPool(ctx context.Context, obj client.Object) []reconcile.Request {
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list); err != nil {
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
// claims to the assignments waiting with NoCapacity on the claim's pool (its
// device class).
func (r *GPUReservationReconciler) noCapacityAssignmentsForClaim(ctx context.Context, obj client.Object) []reconcile.Request {
	claim, ok := obj.(*resourcev1.ResourceClaim)
	if !ok {
		return nil
	}
	pool := claimClass(claim)
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list); err != nil {
		logf.FromContext(ctx).Error(err, "list assignments")
		return nil
	}
	var reqs []reconcile.Request
	for _, ga := range list.Items {
		if (pool == "" || ga.Spec.Pool == pool) && waitsForPool(&ga, v1alpha1.ReasonNoCapacity) {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ga.Namespace, Name: ga.Name}})
		}
	}
	return reqs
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

// sliceDevicesChangedPredicate passes the creation and deletion of a
// ResourceSlice, and an update only when what the status or the pool's
// inventory is read from changed: the driver, the pool and its generation,
// the shared counters, or the names, attributes, capacities and counter
// consumption of the devices. A republish that changes nothing else, such as
// a health or taint update, requeues nothing.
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
			!equality.Semantic.DeepEqual(od.ConsumesCounters, nd.ConsumesCounters) {
			return true
		}
	}
	return false
}

// poolQuotaResources returns the quota resource names of the pools.
func poolQuotaResources(pools []string) []corev1.ResourceName {
	names := make([]corev1.ResourceName, 0, len(pools))
	for _, p := range pools {
		names = append(names, quotaResource(p))
	}
	return names
}

// deviceQuotaPredicate passes the quota events that can change whether a
// device may be requested: a quota that names one of the resources appearing
// or going away, and a change of such a resource's hard limit or usage.
func deviceQuotaPredicate(resourceNames ...corev1.ResourceName) predicate.Predicate {
	names := func(o client.Object) bool {
		q, ok := o.(*corev1.ResourceQuota)
		if !ok {
			return false
		}
		for _, name := range resourceNames {
			_, inSpec := q.Spec.Hard[name]
			_, inStatus := q.Status.Hard[name]
			if inSpec || inStatus {
				return true
			}
		}
		return false
	}
	same := func(a, b corev1.ResourceList) bool {
		for _, name := range resourceNames {
			av, aok := a[name]
			bv, bok := b[name]
			if aok != bok || av.Cmp(bv) != 0 {
				return false
			}
		}
		return true
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return names(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return names(e.Object) },
		GenericFunc: func(e event.GenericEvent) bool { return names(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ook := e.ObjectOld.(*corev1.ResourceQuota)
			n, nok := e.ObjectNew.(*corev1.ResourceQuota)
			if !ook || !nok {
				return false
			}
			return !same(o.Status.Hard, n.Status.Hard) || !same(o.Status.Used, n.Status.Used)
		},
	}
}

// Reconcile drives one assignment towards its desired state. The events it
// wants to record are emitted once its status is written.
func (r *GPUReservationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	buf := &eventBuffer{target: r.recorder}
	rr := *r
	rr.recorder, rr.events = buf, buf
	res, err := rr.reconcile(ctx, req)
	buf.flush(err)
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

	if !ga.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(&ga, Finalizer) {
			return ctrl.Result{}, nil
		}
		orig := ga.DeepCopy()
		res, done, err := r.release(ctx, &ga)
		if done {
			return res, err
		}
		return r.finish(ctx, orig, &ga, res, err)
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
	// condition reports.
	if !controllerutil.ContainsFinalizer(&ga, Finalizer) {
		reason, rejection, err := r.admit(ctx, &ga)
		if err != nil {
			return ctrl.Result{}, err
		}
		if rejection != "" {
			orig := ga.DeepCopy()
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
			}
			return r.finish(ctx, orig, &ga, ctrl.Result{}, nil)
		}
		before := ga.DeepCopy()
		controllerutil.AddFinalizer(&ga, Finalizer)
		// The optimistic lock makes a concurrent change fail the patch; the
		// error retries the reconcile with the workqueue's backoff.
		if err := r.client.Patch(ctx, &ga, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, fmt.Errorf("add finalizer: %w", err)
		}
	}

	orig := ga.DeepCopy()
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
	poolOn, poolErr := r.poolEnabled(ctx, ga.Spec.Pool)
	pending := r.applyDuration(ctx, &ga, ns, poolErr == nil && poolOn && team.renewable())
	res, err := r.reconcileActive(ctx, &ga, team, poolOn, poolErr)
	if ns != nil {
		r.applyTeamState(&ga, team, pending)
		err = errors.Join(err, team.err)
	} else {
		err = errors.Join(err, nsErr)
	}
	r.applyPoolState(&ga, poolOn, poolErr, pending)
	err = errors.Join(err, poolErr)
	res, err = r.finish(ctx, orig, &ga, res, err)
	if err != nil || r.events.dropped {
		return res, err
	}
	// Past its deletion date, as published before this reconcile, an
	// expired assignment is deleted once its status is stored; the release
	// then stops the pods that use its claim. A date this reconcile set or
	// moved is acted on only once read back.
	now := time.Now()
	if dueForDeletion(orig, &ga, now) {
		return r.deleteExpired(ctx, &ga)
	}
	if d := deletionRequeue(orig, &ga, now); d > 0 && (res.RequeueAfter == 0 || d < res.RequeueAfter) {
		res.RequeueAfter = d
	}
	return res, err
}

// finish writes the status if it changed and logs phase changes.
func (r *GPUReservationReconciler) finish(ctx context.Context, orig, ga *v1alpha1.GPUReservation, res ctrl.Result, err error) (ctrl.Result, error) {
	ga.Status.ObservedGeneration = ga.Generation
	if equality.Semantic.DeepEqual(orig.Status, ga.Status) {
		r.events.committed = true
		return res, err
	}
	// The optimistic lock makes a reconcile that started from a stale cache
	// fail instead of writing, and repeating, what another one has written.
	if perr := r.client.Status().Patch(ctx, ga, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); perr != nil {
		r.events.dropped = true
		if apierrors.IsConflict(perr) && err == nil {
			return ctrl.Result{RequeueAfter: conflictRequeue}, nil
		}
		return ctrl.Result{}, errors.Join(err, fmt.Errorf("patch status: %w", perr))
	}
	r.events.committed = true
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
// cannot decide yet: the team label key cannot be read, so the assignment
// waits (Pending) instead of being refused.
func (r *GPUReservationReconciler) admit(ctx context.Context, ga *v1alpha1.GPUReservation) (string, string, error) {
	var ns corev1.Namespace
	if err := r.client.Get(ctx, client.ObjectKey{Name: ga.Namespace}, &ns); err != nil {
		return "", "", fmt.Errorf("get namespace %s: %w", ga.Namespace, err)
	}
	keys, known := r.teamPublisher.Keys()
	if !known {
		return v1alpha1.ReasonSettingsUnreadable, settingsUnreadableMessage, nil
	}
	if keys.TeamOf(ns.Labels) == "" {
		return v1alpha1.ReasonNoTeamLabel, fmt.Sprintf("namespace %s has no team: ask a cluster administrator to set the label %s", ga.Namespace, keys.Team), nil
	}
	if err := ValidateDuration(ga.Spec.Duration.Duration, r.cfg.MaxDuration); err != nil {
		return v1alpha1.ReasonRejected, err.Error(), nil //nolint:nilerr // the validation error is the rejection reason shown to the user, not a failure of this call
	}
	if !r.cfg.offersPool(ga.Spec.Pool) {
		return v1alpha1.ReasonUnknownPool, unknownPoolMessage(ga.Spec.Pool, r.cfg.Pools), nil
	}
	return "", "", nil
}

// unknownPoolMessage says that pool is not offered and lists the pools that are.
func unknownPoolMessage(pool string, pools []string) string {
	return fmt.Sprintf("pool %s is not offered; pools: %s", pool, strings.Join(pools, ", "))
}

func (r *GPUReservationReconciler) reject(ga *v1alpha1.GPUReservation, reason, msg string) {
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != reason || prev.Message != msg {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventRejected, msg)
	}
	if prev == nil || prev.Reason != reason {
		r.count(func() { countRejection(reason) })
	}
	ga.Status.Phase = v1alpha1.PhaseFailed
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, reason, msg)
}

func setCondition(ga *v1alpha1.GPUReservation, condType string, status metav1.ConditionStatus, reason, msg string) bool {
	return meta.SetStatusCondition(&ga.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: ga.Generation,
	})
}

// reconcileActive handles an admitted assignment that is not being deleted.
// It updates ga.Status in memory; the caller writes it. team, poolOn and
// poolErr are the team access and the pool's switch as the reconcile read
// them, once.
func (r *GPUReservationReconciler) reconcileActive(ctx context.Context, ga *v1alpha1.GPUReservation, team teamAccessState, poolOn bool, poolErr error) (ctrl.Result, error) {
	st := &ga.Status
	now := time.Now()
	st.ClaimName = ClaimName(ga.Name)
	expired := !now.Before(st.ExpiresAt.Time)
	timer := newRequeue()
	if !expired {
		timer.at(st.ExpiresAt.Sub(now))
	}

	claim, created, retry, err := r.ensureClaim(ctx, ga, expired, team, poolOn, poolErr)
	if claim == nil || err != nil {
		r.applyExpiry(ga, expired)
		timer.at(retry)
		return timer.result(), err
	}
	if !created && claim.DeletionTimestamp.IsZero() && reservationIndex(claim.Status.ReservedFor, ga.UID) < 0 {
		// A claim found by name is reserved or allocated only if it is the
		// claim the assignment asks for.
		ok, retry, err := r.verifyClaim(ctx, ga, claim)
		if !ok || err != nil {
			r.applyExpiry(ga, expired)
			timer.at(retry)
			return timer.result(), err
		}
	}

	switch {
	case !claim.DeletionTimestamp.IsZero():
		// Someone deleted the claim. Drop our entry so it can go; it is
		// recreated once it is gone.
		if reservationIndex(claim.Status.ReservedFor, ga.UID) >= 0 {
			r.recorder.Eventf(ga, corev1.EventTypeWarning, eventClaimDeleted, "claim %s is being deleted, it will be recreated", claim.Name)
		}
		if err := r.removeReservation(ctx, ga, claim); err != nil {
			return ctrl.Result{}, err
		}
		r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, fmt.Sprintf("claim %s is being deleted, it will be recreated", claim.Name))
		timer.at(shortRequeue)

	case claim.Status.Allocation == nil:
		if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionReserved); c != nil && c.Status == metav1.ConditionTrue {
			r.recorder.Eventf(ga, corev1.EventTypeWarning, eventAllocationLost, "claim %s lost its allocation, allocating again", claim.Name)
		}
		wait, err := r.allocate(ctx, ga, claim, now, expired)
		if err != nil {
			r.applyExpiry(ga, expired)
			return ctrl.Result{}, err
		}
		timer.at(wait)

	default:
		if err := r.reserve(ctx, ga, claim); err != nil {
			return ctrl.Result{}, err
		}
	}

	r.applyExpiry(ga, expired)
	return timer.result(), nil
}

// ensureClaim returns the assignment's claim, creating it when missing, and
// whether this reconcile created it. A nil claim with a nil error means the
// status says why and retry says when to look again (zero: on the next event).
func (r *GPUReservationReconciler) ensureClaim(ctx context.Context, ga *v1alpha1.GPUReservation, expired bool, team teamAccessState, poolOn bool, poolErr error) (*resourcev1.ResourceClaim, bool, time.Duration, error) {
	key := client.ObjectKey{Namespace: ga.Namespace, Name: ga.Status.ClaimName}
	claim := &resourcev1.ResourceClaim{}
	err := r.client.Get(ctx, key, claim)
	created := false
	switch {
	case apierrors.IsNotFound(err):
		if expired {
			// Do not take a device for an assignment that has already ended.
			r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, "the assignment expired before a claim was created")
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
		if !poolOn {
			r.setPending(ga, v1alpha1.ReasonPoolDisabled, poolOffMessage(ga.Spec.Pool))
			return nil, false, 0, nil
		}
		want, class, retry, err := r.desiredClaim(ctx, ga)
		if want == nil || err != nil {
			return nil, false, retry, err
		}
		className := class.Name
		// Access comes first: a namespace without a quota for the pool is
		// told so, not that its size is unknown.
		if ok, err := r.hasPoolAccess(ctx, r.client, ga.Namespace, className); err != nil {
			return nil, false, 0, err
		} else if !ok {
			r.noPoolAccess(ga, className)
			return nil, false, 0, nil
		}
		// The pool's inventory, as the driver publishes it: a size the pool
		// does not offer is refused, whatever the quota says. Cards reserved
		// for whole-card use offer only their full size.
		opts := r.inventoryOptions()
		if opts.FullCardOnly, err = r.fullCardOnly(ctx, className); err != nil {
			return nil, false, 0, err
		}
		pool, err := inventory.Read(ctx, r.client, class, DriverName(class), opts)
		if err != nil {
			return nil, false, 0, fmt.Errorf("read the inventory of pool %s: %w", className, err)
		}
		recordPool(pool)
		if !pool.Offers(ga.Spec.Memory) {
			r.unknownSize(ga, pool)
			return nil, false, 0, nil
		}
		if q, err := r.exhaustedQuota(ctx, r.client, ga.Namespace, className); err != nil {
			return nil, false, 0, err
		} else if q != nil {
			r.quotaExceeded(ga, className, q)
			return nil, false, quotaRequeue, nil
		}
		if pool.FreeFor(ga.Spec.Memory) == 0 {
			r.noCapacity(ga, pool)
			return nil, false, noCapacityRequeue, nil
		}
		// One placement at a time per pool: wait while another claim of the
		// pool waits for the scheduler, then hold the pool's turn until the
		// claim is created.
		turn, wait, err := r.takeTurn(ctx, ga, className)
		if err != nil {
			return nil, false, 0, err
		} else if wait > 0 {
			return nil, false, wait, nil
		}
		defer turn.done()
		if turn.q != nil {
			// The previous claim of the pool may have been allocated since
			// the inventory was read: place against the current one.
			if pool, err = inventory.Read(ctx, r.client, class, DriverName(class), opts); err != nil {
				return nil, false, 0, fmt.Errorf("read the inventory of pool %s: %w", className, err)
			}
			recordPool(pool)
			if pool.FreeFor(ga.Spec.Memory) == 0 {
				r.noCapacity(ga, pool)
				return nil, false, noCapacityRequeue, nil
			}
		}
		if n, tooLarge := exclusionTooLarge(pool, ga.Spec.Memory, DriverName(class), r.cfg.CardAttribute); tooLarge {
			r.markingTooLarge(ga, className, n)
			return nil, false, markingTooLargeRequeue, nil
		}
		want, preferred := r.place(ctx, ga, class, pool, want)
		err = r.client.Create(ctx, want)
		switch {
		case err == nil:
			claim, created = want, true
			turn.claimCreated(ga)
			logf.FromContext(ctx).Info("created claim", "claim", want.Name, "namespace", want.Namespace,
				"deviceClass", className, "preferredCard", preferred)
			if preferred == "" {
				// Counted at once: the claim exists whatever happens to the status.
				countPlacement(className, placementNone)
			}
			r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, fmt.Sprintf("claim %s created, waiting for a device", want.Name))
		case apierrors.IsForbidden(err) && isQuotaRefusal(err):
			// Another consumer took the last device between our check and
			// the create, or the quota has not been computed yet. Read the
			// quotas from the API server: the cache may not know yet.
			q, qerr := r.exhaustedQuota(ctx, r.apiReader, ga.Namespace, className)
			if qerr != nil {
				return nil, false, 0, qerr
			}
			if q == nil && strings.Contains(err.Error(), "status unknown for quota") {
				q = &quotaUsage{pending: true}
			}
			r.quotaExceeded(ga, className, q)
			return nil, false, quotaRequeue, nil
		case apierrors.IsAlreadyExists(err):
			// The cache does not hold it: it is not labelled as ours, or the
			// cache lags. Ask the API server whose it is.
			if err := r.apiReader.Get(ctx, key, claim); err != nil {
				return nil, false, 0, fmt.Errorf("claim %s exists but cannot be read: %w", key.Name, err)
			}
		default:
			return nil, false, 0, fmt.Errorf("create claim %s: %w", want.Name, err)
		}
	case err != nil:
		return nil, false, 0, fmt.Errorf("get claim %s: %w", key.Name, err)
	}

	if !metav1.IsControlledBy(claim, ga) {
		r.conflict(ga, fmt.Sprintf("claim %s exists and is not controlled by this assignment", claim.Name))
		return nil, false, 0, nil
	}
	return claim, created, 0, nil
}

// quotaUsage describes why a quota holds back a claim: it has no device of
// the class left, or its usage is not computed yet (pending).
type quotaUsage struct {
	used, hard resource.Quantity
	pending    bool
}

// isQuotaRefusal reports whether the API server refused a create because of a
// quota: the limit is reached, or the quota's usage is not computed yet.
func isQuotaRefusal(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "exceeded quota:") || strings.Contains(msg, "status unknown for quota")
}

// quotaResource is the name under which a ResourceQuota counts the devices of
// a DeviceClass; the claim is charged when it is created.
func quotaResource(className string) corev1.ResourceName {
	return corev1.ResourceName(className + ".deviceclass.resource.k8s.io/devices")
}

// hasPoolAccess reports whether the namespace has a quota for the devices of
// the pool: a ResourceQuota without scopes whose spec or status hard limits
// name the pool's resource. Access is the quota; no quota, no access.
func (r *GPUReservationReconciler) hasPoolAccess(ctx context.Context, reader client.Reader, namespace, className string) (bool, error) {
	var quotas corev1.ResourceQuotaList
	if err := reader.List(ctx, &quotas, client.InNamespace(namespace)); err != nil {
		return false, fmt.Errorf("list resource quotas of namespace %s: %w", namespace, err)
	}
	name := quotaResource(className)
	for _, q := range quotas.Items {
		if len(q.Spec.Scopes) > 0 || q.Spec.ScopeSelector != nil {
			continue
		}
		_, inSpec := q.Spec.Hard[name]
		_, inStatus := q.Status.Hard[name]
		if inSpec || inStatus {
			return true, nil
		}
	}
	return false, nil
}

// noPoolAccess refuses an assignment whose namespace has no quota for its
// pool. It is a policy refusal an administrator fixes by creating the quota,
// which the quota watch picks up.
func (r *GPUReservationReconciler) noPoolAccess(ga *v1alpha1.GPUReservation, pool string) {
	r.reject(ga, v1alpha1.ReasonNoPoolAccess, fmt.Sprintf(
		"namespace %s has no GPU quota for pool %s; ask an administrator to grant access by creating a ResourceQuota with %s",
		ga.Namespace, pool, quotaResource(pool)))
	ga.Status.Device, ga.Status.ResourcePool, ga.Status.Model, ga.Status.Card, ga.Status.ReadableDevice = "", "", "", "", ""
	ga.Status.Consumers = nil
}

// exhaustedQuota returns the usage of a quota of the namespace that limits the
// devices of the class and has none left, or one whose usage is not computed
// yet, or nil. A used-up quota is preferred to a pending one. Quotas with
// scopes never charge claims and are skipped. It does not decide access: a
// namespace without a quota for the class never gets here (hasPoolAccess),
// and nil means no quota of the class is used up.
func (r *GPUReservationReconciler) exhaustedQuota(ctx context.Context, reader client.Reader, namespace, className string) (*quotaUsage, error) {
	var quotas corev1.ResourceQuotaList
	if err := reader.List(ctx, &quotas, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list resource quotas of namespace %s: %w", namespace, err)
	}
	name := quotaResource(className)
	var pending *quotaUsage
	for _, q := range quotas.Items {
		if len(q.Spec.Scopes) > 0 || q.Spec.ScopeSelector != nil {
			continue
		}
		hard, ok := q.Status.Hard[name]
		if !ok {
			continue
		}
		used, ok := q.Status.Used[name]
		if !ok {
			pending = &quotaUsage{pending: true}
			continue
		}
		if used.Cmp(hard) >= 0 {
			return &quotaUsage{used: used, hard: hard}, nil
		}
	}
	return pending, nil
}

// quotaExceeded reports a quota that holds the assignment back. q is nil when
// the quota refused the claim but no longer looks used up.
func (r *GPUReservationReconciler) quotaExceeded(ga *v1alpha1.GPUReservation, className string, q *quotaUsage) {
	var msg string
	switch {
	case q != nil && q.pending:
		msg = fmt.Sprintf("the GPU quota of namespace %s is being computed; the assignment waits", ga.Namespace)
	case q != nil:
		msg = fmt.Sprintf("the GPU quota of namespace %s is used up (%s of %s devices of class %s); the assignment waits until a device is released",
			ga.Namespace, q.used.String(), q.hard.String(), className)
	default:
		msg = fmt.Sprintf("the GPU quota of namespace %s is used up (devices of class %s); the assignment waits until a device is released", ga.Namespace, className)
	}
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != v1alpha1.ReasonQuotaExceeded {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventQuotaExceeded, msg)
		r.count(func() { countRejection(v1alpha1.ReasonQuotaExceeded) })
	}
	r.setPending(ga, v1alpha1.ReasonQuotaExceeded, msg)
}

// desiredClaim builds the claim the assignment asks for, with its owner
// reference, and returns it with the pool's DeviceClass, read for the driver
// name. A nil claim with a nil error means the status says why and retry
// says when to look again.
func (r *GPUReservationReconciler) desiredClaim(ctx context.Context, ga *v1alpha1.GPUReservation) (*resourcev1.ResourceClaim, *resourcev1.DeviceClass, time.Duration, error) {
	// The pool is the class. Admission checked that it is offered; check
	// again in case the controller was restarted with fewer pools.
	className := ga.Spec.Pool
	if !r.cfg.offersPool(className) {
		r.setPending(ga, v1alpha1.ReasonUnknownPool, unknownPoolMessage(className, r.cfg.Pools))
		return nil, nil, 0, nil
	}
	var class resourcev1.DeviceClass
	if err := r.client.Get(ctx, client.ObjectKey{Name: className}, &class); err != nil {
		if apierrors.IsNotFound(err) {
			r.setPending(ga, v1alpha1.ReasonDeviceClassNotFound, fmt.Sprintf("device class %s does not exist", className))
			return nil, nil, missingClassRequeue, nil
		}
		return nil, nil, 0, fmt.Errorf("get device class %s: %w", className, err)
	}
	want := buildClaim(ga, className, DriverName(&class), nil)
	if err := controllerutil.SetControllerReference(ga, want, r.client.Scheme()); err != nil {
		return nil, nil, 0, fmt.Errorf("set owner of claim %s: %w", want.Name, err)
	}
	return want, &class, 0, nil
}

// place applies the packing setting to the claim about to be created: with
// PackingLeastRemaining it returns the claim with the preferred card as its
// first alternative (buildClaim) and that card's attribute value, after one
// log line for the decision. It returns the exact claim and "" with
// PackingNone, or when no card can be preferred: none fits (the caller has
// checked that a device is free, so this is a race), or the chosen card's
// devices do not all carry the same card attribute, which the selector needs.
//
// With the position preference on (--position-preference), the claim also
// prefers, first, the device of the chosen card that leaves the most larger
// shapes available (placement.ChoosePosition), when one of its free devices
// of the size carries the position attribute.
//
// Cards reserved for whole-card use for which the size is not the full size
// are ruled out of the exact request and of "any" (buildClaimExcluding), in
// every mode. With none to rule out, the exact claim is want itself.
func (r *GPUReservationReconciler) place(ctx context.Context, ga *v1alpha1.GPUReservation, class *resourcev1.DeviceClass, pool *inventory.Pool, want *resourcev1.ResourceClaim) (*resourcev1.ResourceClaim, string) {
	excl := exclusionFor(pool, ga.Spec.Memory, r.cfg.CardAttribute)
	exact := want
	if excl != nil {
		exact = buildClaimExcluding(ga, class.Name, DriverName(class), nil, excl)
		exact.OwnerReferences = want.OwnerReferences
	}
	log := logf.FromContext(ctx).WithValues("assignment", ga.Name, "namespace", ga.Namespace, "pool", pool.Name, "size", ga.Spec.Memory.String())
	if excl != nil {
		log = log.WithValues("excludedCards", exclusionValues(excl))
	}
	if r.cfg.Packing == PackingNone {
		if excl != nil {
			log.Info("placement decision", "card", "", "reason", "packing none; any card but those reserved for whole-card use", "candidates", 0)
		}
		return exact, ""
	}
	choice, ok := placement.Choose(pool, ga.Spec.Memory)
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
		if pos, ok := placement.ChoosePosition(choice.Card, ga.Spec.Memory); ok {
			pref.Position = &positionPreference{Attribute: r.cfg.PositionAttribute, Value: pos.Value, Int: pos.Int}
			log = log.WithValues("position", pos.Value, "positionDevice", pos.Device, "positionReason", pos.Reason,
				"positionCandidates", pos.Candidates)
		} else {
			log = log.WithValues("position", "", "positionReason",
				fmt.Sprintf("no free device of the size on the card carries the position attribute %s; the card only", r.cfg.PositionAttribute))
		}
	}
	packed := buildClaimExcluding(ga, class.Name, DriverName(class), pref, excl)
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
		"size", ga.Spec.Memory.String(), "preferredCard", preferred, "card", ga.Status.Card, "device", res.Device,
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
	return inventory.Options{ProductAttribute: r.cfg.ProductAttribute, CardAttribute: r.cfg.CardAttribute, PositionAttribute: r.cfg.PositionAttribute}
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
	r.reject(ga, v1alpha1.ReasonUnknownSize, unknownSizeMessage(pool, ga.Spec.Memory))
	ga.Status.Device, ga.Status.ResourcePool, ga.Status.Model, ga.Status.Card, ga.Status.ReadableDevice = "", "", "", "", ""
	ga.Status.Consumers = nil
}

// noCapacityMessage says that no device of the size is free in the pool,
// and how many cards that could have taken it are reserved for whole-card
// use (their held-back devices are not counted as in use).
func noCapacityMessage(pool *inventory.Pool, size resource.Quantity) string {
	s, _ := pool.Size(size)
	reserved := ""
	switch {
	case s.HeldCards == 1:
		reserved = ", 1 card reserved for whole-card use"
	case s.HeldCards > 1:
		reserved = fmt.Sprintf(", %d cards reserved for whole-card use", s.HeldCards)
	}
	return fmt.Sprintf("no free %s device in pool %s (%d of %d in use%s); the assignment waits for a release",
		size.String(), pool.Name, s.Total-s.Free-s.Held, s.Total, reserved)
}

// noCapacity holds back an assignment whose size the pool offers but has no
// device of free. The release of a claim of the pool, a change of its slices
// or noCapacityRequeue re-evaluates it.
func (r *GPUReservationReconciler) noCapacity(ga *v1alpha1.GPUReservation, pool *inventory.Pool) {
	msg := noCapacityMessage(pool, ga.Spec.Memory)
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != v1alpha1.ReasonNoCapacity {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventNoCapacity, msg)
		r.count(func() { countRejection(v1alpha1.ReasonNoCapacity) })
	}
	r.setPending(ga, v1alpha1.ReasonNoCapacity, msg)
}

// markingTooLarge holds back an assignment whose claim selector would have to
// rule out more reserved cards than fit (exclusionTooLarge).
func (r *GPUReservationReconciler) markingTooLarge(ga *v1alpha1.GPUReservation, pool string, n int) {
	msg := fmt.Sprintf("the whole-card marking of pool %s names too many cards (%d) for one claim selector; reduce the list", pool, n)
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != v1alpha1.ReasonMarkingTooLarge {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventMarkingTooLarge, msg)
		r.count(func() { countRejection(v1alpha1.ReasonMarkingTooLarge) })
	}
	r.setPending(ga, v1alpha1.ReasonMarkingTooLarge, msg)
}

// verifyClaim checks that an existing claim, not yet reserved by the
// assignment, has the spec the controller would give it. On a mismatch the
// assignment fails with NameConflict and the claim is neither allocated nor
// reserved.
func (r *GPUReservationReconciler) verifyClaim(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim) (bool, time.Duration, error) {
	want, class, retry, err := r.desiredClaim(ctx, ga)
	if want == nil || err != nil {
		return false, retry, err
	}
	if diff := claimMismatch(claim, want, DriverName(class), r.cfg.CardAttribute); diff != "" {
		r.conflict(ga, fmt.Sprintf("claim %s does not match the assignment: %s", claim.Name, diff))
		return false, 0, nil
	}
	if claim.Status.Allocation != nil {
		// Allocated: whatever the marking says now, the device is taken.
		return true, 0, nil
	}
	// Not allocated yet: if the whole-card marking changed since the claim
	// was made so that it could now land on a reserved card, make it again.
	reserved, err := r.fullCardOnly(ctx, class.Name)
	if err != nil || len(reserved) == 0 {
		return err == nil, 0, err
	}
	opts := r.inventoryOptions()
	opts.FullCardOnly = reserved
	pool, err := inventory.Read(ctx, r.client, class, DriverName(class), opts)
	if err != nil {
		return false, 0, fmt.Errorf("read the inventory of pool %s: %w", class.Name, err)
	}
	excl := exclusionFor(pool, ga.Spec.Memory, r.cfg.CardAttribute)
	why := unsafeUnderMarking(claim, excl, CELSelector(DriverName(class), ga.Spec.Memory), DriverName(class), r.cfg.CardAttribute)
	if why == "" {
		return true, 0, nil
	}
	return false, shortRequeue, r.recreateClaim(ctx, ga, claim, why)
}

// recreateClaim deletes a claim that is not allocated, and the allocation
// pod waiting for it, so that the next reconcile makes the claim again under
// the same name. The claim's UID and resourceVersion are preconditions: a
// claim the scheduler allocated meanwhile is left alone and looked at again.
func (r *GPUReservationReconciler) recreateClaim(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim, why string) error {
	uid, rv := claim.UID, claim.ResourceVersion
	err := r.client.Delete(ctx, claim, client.Preconditions{UID: &uid, ResourceVersion: &rv})
	switch {
	case apierrors.IsConflict(err):
		return nil
	case err != nil && !apierrors.IsNotFound(err):
		return fmt.Errorf("delete claim %s to make it again: %w", claim.Name, err)
	}
	if _, err := r.removeAllocationPod(ctx, ga); err != nil {
		return err
	}
	msg := fmt.Sprintf("claim %s is made again: %s", claim.Name, why)
	logf.FromContext(ctx).Info("claim deleted to be made again under the whole-card marking", "claim", claim.Name,
		"namespace", claim.Namespace, "reason", why)
	r.recorder.Event(ga, corev1.EventTypeNormal, eventClaimRecreated, msg)
	r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, msg)
	return nil
}

func (r *GPUReservationReconciler) conflict(ga *v1alpha1.GPUReservation, msg string) {
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != v1alpha1.ReasonNameConflict || prev.Message != msg {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventNameConflict, msg)
	}
	ga.Status.Phase = v1alpha1.PhaseFailed
	ga.Status.Device, ga.Status.ResourcePool, ga.Status.Model, ga.Status.Card, ga.Status.ReadableDevice = "", "", "", "", ""
	ga.Status.Consumers = nil
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNameConflict, msg)
}

func (r *GPUReservationReconciler) setPending(ga *v1alpha1.GPUReservation, reason, msg string) {
	ga.Status.Phase = v1alpha1.PhasePending
	ga.Status.Device, ga.Status.ResourcePool, ga.Status.Model, ga.Status.Card, ga.Status.ReadableDevice = "", "", "", "", ""
	ga.Status.Consumers = nil
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, reason, msg)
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
			r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, "the assignment expired before a device was allocated")
			return 0, nil
		}
		newPod := buildAllocationPod(ga, claim.Name, r.cfg.AllocationPodImage, r.cfg.AllocationPodTolerationKeys)
		if err := controllerutil.SetControllerReference(ga, newPod, r.client.Scheme()); err != nil {
			return 0, fmt.Errorf("set owner of pod %s: %w", newPod.Name, err)
		}
		err := r.client.Create(ctx, newPod)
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
		r.conflict(ga, fmt.Sprintf("pod %s exists and is not controlled by this assignment", pod.Name))
		return 0, nil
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

// reserve adds the assignment's entry to an allocated claim, removes the
// allocation pod and records the reserved state.
func (r *GPUReservationReconciler) reserve(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim) error {
	if reservationIndex(claim.Status.ReservedFor, ga.UID) < 0 {
		// Read the claim from the API server, not the cache, so the patch's
		// test op does not fail on a stale copy.
		var fresh resourcev1.ResourceClaim
		if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(claim), &fresh); err != nil {
			return fmt.Errorf("get claim %s: %w", claim.Name, err)
		}
		if fresh.Status.Allocation == nil || !fresh.DeletionTimestamp.IsZero() {
			return fmt.Errorf("claim %s changed while reserving it, retrying", claim.Name)
		}
		if reservationIndex(fresh.Status.ReservedFor, ga.UID) < 0 {
			data, err := reservePatch(&fresh, reservationEntry(ga))
			if err != nil {
				return err
			}
			if err := r.client.Status().Patch(ctx, &fresh, client.RawPatch(types.JSONPatchType, data)); err != nil {
				return fmt.Errorf("add reservation to claim %s: %w", claim.Name, err)
			}
			logf.FromContext(ctx).Info("reserved claim", "claim", claim.Name, "namespace", claim.Namespace)
		}
		claim = &fresh
	}

	// The reservation is in place: the allocation pod is no longer needed.
	allocUID, err := r.removeAllocationPod(ctx, ga)
	if err != nil {
		return err
	}

	st := &ga.Status
	results := claim.Status.Allocation.Devices.Results
	prevDevice := st.Device
	st.Device, st.ResourcePool = "", ""
	if len(results) > 0 {
		st.Device, st.ResourcePool = results[0].Device, results[0].Pool
		var slices resourcev1.ResourceSliceList
		if err := r.client.List(ctx, &slices); err != nil {
			return fmt.Errorf("list resource slices: %w", err)
		}
		info, found := r.deviceInfo(ctx, slices.Items, results[0])
		// A device that left the slices keeps what was read while it was there.
		if found || st.Device != prevDevice {
			st.Model, st.Card = info.model, info.card
		}
		prevName := st.ReadableDevice
		if st.Device != prevDevice {
			prevName = "" // the name of another device
		}
		st.ReadableDevice = r.readableDevice(ctx, slices.Items, ga.Spec.Pool, st.Model, results[0], prevName)
	} else {
		st.Model, st.Card, st.ReadableDevice = "", "", ""
	}
	st.Consumers = Consumers(claim.Status.ReservedFor, allocUID)
	st.Phase = v1alpha1.PhaseReserved
	msg := fmt.Sprintf("claim %s is reserved, device %s", claim.Name, st.Device)
	prevReserved := meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionReserved)
	if setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, msg) {
		r.recorder.Event(ga, corev1.EventTypeNormal, eventReserved, msg)
	}
	if d, ok := reservedAfter(ga, prevReserved); ok {
		pool := ga.Spec.Pool
		r.count(func() { observeTimeToReserved(pool, d) })
	}
	// Once per allocation: when the assignment becomes reserved.
	if !prevReserved && len(results) > 0 {
		r.placementResult(ctx, ga, claim, results[0])
	}
	return nil
}

// MaxDurationAnnotation on a namespace replaces, for it, the maxDuration of
// the policy parameters, as gpureservation-policy reads it.
const MaxDurationAnnotation = "opengpuaas.io/max-duration"

// paramsMaxDurationKey is the policy parameters' default maximum duration.
const paramsMaxDurationKey = "maxDuration"

// namespaceMaxDuration is the namespace's own maximum duration, as admission
// reads it: the annotation MaxDurationAnnotation when present, else
// maxDuration of the policy parameters. Zero means none is known (no
// parameters, or a value that is not a positive duration, which admission
// refuses edits under).
func (r *GPUReservationReconciler) namespaceMaxDuration(ctx context.Context, ns *corev1.Namespace) (time.Duration, error) {
	limit, ok := ns.Annotations[MaxDurationAnnotation]
	if !ok {
		if r.cfg.PolicyParams.Name == "" {
			return 0, nil
		}
		var cm corev1.ConfigMap
		if err := r.apiReader.Get(ctx, r.cfg.PolicyParams, &cm); err != nil {
			if apierrors.IsNotFound(err) {
				return 0, nil
			}
			return 0, fmt.Errorf("read the policy parameters %s: %w", r.cfg.PolicyParams, err)
		}
		limit = cm.Data[paramsMaxDurationKey]
	}
	d, err := time.ParseDuration(strings.TrimSpace(limit))
	if err != nil || d <= 0 {
		return 0, nil //nolint:nilerr // an unparsable or non-positive limit means "no limit", by design
	}
	return d, nil
}

// applyDuration sets status.expiresAt from the creation time and
// spec.duration, bounded by the namespace's maximum (namespaceMaxDuration)
// and by --max-duration, on every reconcile: a change of spec.duration
// renews (later expiry) or shortens (earlier expiry) the assignment, with a
// Normal event Renewed or Shortened. The time is kept to the second, the
// precision the API stores, so an unchanged spec never moves it. The
// namespace's maximum is read only when the expiry bounded by --max-duration
// differs from the stored one.
//
// ns is the namespace as this reconcile read it, nil when the read failed:
// the expiry then changes only if it was not set. A renewal of an
// assignment that is not renewable (renewable false: TeamAccess not True, or
// the pool not known to be switched on) is not applied (admission refuses
// the edit first; this is the controller's own guard): it keeps running to
// the expiry it had, and the deferred expiry is returned so that the
// TeamAccess or PoolEnabled condition says the renewal is pending.
// Shortening always applies.
func (r *GPUReservationReconciler) applyDuration(ctx context.Context, ga *v1alpha1.GPUReservation, ns *corev1.Namespace, renewable bool) (pending *time.Time) {
	st := &ga.Status
	expiry := func(bound time.Duration) metav1.Time {
		return metav1.NewTime(ExpiresAt(ga.CreationTimestamp.Time, ga.Spec.Duration.Duration, bound).Truncate(time.Second))
	}
	want := expiry(r.cfg.MaxDuration)
	if st.ExpiresAt != nil && want.Time.Equal(st.ExpiresAt.Time.Truncate(time.Second)) {
		return nil
	}
	if ns != nil {
		nsMax, err := r.namespaceMaxDuration(ctx, ns)
		if err != nil {
			// The expiry stays as it is until the bound can be read.
			logf.FromContext(ctx).Error(err, "the namespace's maximum duration cannot be read; the expiry is not recomputed", "assignment", ga.Name, "namespace", ga.Namespace)
			if st.ExpiresAt != nil {
				return nil
			}
		} else if nsMax > 0 && nsMax < r.cfg.MaxDuration {
			want = expiry(nsMax)
		}
	}
	if st.ExpiresAt == nil {
		st.ExpiresAt = &want
		return nil
	}
	prev := st.ExpiresAt.Time
	if ns == nil || want.Time.Equal(prev.Truncate(time.Second)) {
		return nil
	}
	later := want.After(prev)
	if later && !renewable {
		t := want.UTC()
		return &t
	}
	st.ExpiresAt = &want
	reason, verb := v1alpha1.ReasonShortened, "shortened"
	if later {
		reason, verb = v1alpha1.ReasonRenewed, "renewed"
	}
	r.recorder.Eventf(ga, corev1.EventTypeNormal, reason, "the assignment was %s: duration %s, it now expires at %s instead of %s",
		verb, ga.Spec.Duration.Duration, want.UTC().Format(time.RFC3339), prev.UTC().Format(time.RFC3339))
	return nil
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
	if !expired {
		ga.Status.DeleteAfter = nil
		if meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionExpired) {
			setCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionFalse, v1alpha1.ReasonRenewed,
				fmt.Sprintf("the assignment was renewed, it now expires at %s", ga.Status.ExpiresAt.UTC().Format(time.RFC3339)))
		}
		return
	}
	ga.Status.Phase = v1alpha1.PhaseExpired
	at := r.nextDeleteAfter(ga, time.Now())
	ga.Status.DeleteAfter = &metav1.Time{Time: at}
	msg := fmt.Sprintf("the assignment expired at %s; unless renewed, it will be deleted at %s, and the pods still using claim %s are stopped then",
		ga.Status.ExpiresAt.UTC().Format(time.RFC3339), at.UTC().Format(time.RFC3339), ClaimName(ga.Name))
	if setCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed, msg) {
		r.recorder.Event(ga, corev1.EventTypeNormal, eventExpired, msg)
	}
}

// switchState is a switch an admitted assignment depends on, reported by
// one condition: the namespace's team access (TeamAccess), the pool's
// spec.enabled (PoolEnabled).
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

// poolEnabled reads spec.enabled of the pool's GPUPool from the cache. A
// missing GPUPool counts as switched on: it is never a reason to refuse. So
// does a GPUPool kind the API server does not serve, as for admission, which
// fails open without GPUPool objects.
func (r *GPUReservationReconciler) poolEnabled(ctx context.Context, pool string) (bool, error) {
	var gp v1alpha1.GPUPool
	if err := r.client.Get(ctx, client.ObjectKey{Name: pool}, &gp); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return true, nil
		}
		return false, fmt.Errorf("get GPUPool %s: %w", pool, err)
	}
	return gp.Spec.Enabled, nil
}

// poolOffMessage says that a pending assignment waits for its pool.
func poolOffMessage(pool string) string {
	return fmt.Sprintf(v1alpha1.PoolDisabledMessage+": the request waits until it is switched on again", pool)
}

// applyPoolState sets the PoolEnabled condition of an admitted assignment
// from the pool's switch (applySwitch). An assignment that waits for the
// pool (no claim yet) is told it waits; a reserved one that it keeps
// running. pending is the expiry of a renewal held back; the condition says
// so while the pool is off. While the GPUPool cannot be read (readErr), the
// condition is Unknown (PoolUnreadable) and the renewal is held.
func (r *GPUReservationReconciler) applyPoolState(ga *v1alpha1.GPUReservation, on bool, readErr error, pending *time.Time) {
	held := ""
	if pending != nil {
		held = fmt.Sprintf(" (spec.duration asks for an expiry at %s, applied once the pool is enabled again)", pending.Format(time.RFC3339))
	}
	if readErr != nil {
		msg := fmt.Sprintf("whether pool %s is switched on is not known: %v", ga.Spec.Pool, readErr)
		if pending != nil {
			msg += "; renewal pending: pool unreadable" + held
		}
		setCondition(ga, v1alpha1.ConditionPoolEnabled, metav1.ConditionUnknown, v1alpha1.ReasonPoolUnreadable, msg)
		return
	}
	off := fmt.Sprintf(v1alpha1.PoolDisabledMessage+": this assignment keeps running until it expires at %s; "+
		"it cannot be renewed and new assignments wait", ga.Spec.Pool, expiryText(ga))
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil && c.Reason == v1alpha1.ReasonPoolDisabled {
		off = poolOffMessage(ga.Spec.Pool)
	}
	if pending != nil {
		off += "; renewal pending: pool disabled" + held
	}
	r.applySwitch(ga, switchState{
		condition: v1alpha1.ConditionPoolEnabled,
		onReason:  v1alpha1.ReasonPoolEnabled, offReason: v1alpha1.ReasonPoolDisabled,
		onEvent: eventPoolEnabled, offEvent: eventPoolDisabled,
		onMsg:  fmt.Sprintf("pool %s is enabled", ga.Spec.Pool),
		offMsg: off,
	}, on)
}

// removeAllocationPod deletes the allocation pod if it exists and is
// controlled by the assignment, and returns its UID ("" when there is none or
// it is not ours). It falls back to an uncached read, so a pod that lost its
// label is still found.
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
	if !metav1.IsControlledBy(&pod, ga) {
		return "", r.deleteAllocationPod(ctx, ga, &pod)
	}
	return pod.UID, r.deleteAllocationPod(ctx, ga, &pod)
}

// deleteAllocationPod deletes pod only when the assignment controls it.
func (r *GPUReservationReconciler) deleteAllocationPod(ctx context.Context, ga *v1alpha1.GPUReservation, pod *corev1.Pod) error {
	if !metav1.IsControlledBy(pod, ga) {
		logf.FromContext(ctx).Info("not deleting a pod this assignment does not control", "pod", pod.Name, "namespace", pod.Namespace)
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
	if apierrors.IsNotFound(err) {
		// Make sure before letting the assignment go: a claim that lost its
		// label is not in the cache but may still carry our reservation.
		err = r.apiReader.Get(ctx, key, &claim)
	}
	switch {
	case err == nil && metav1.IsControlledBy(&claim, ga):
		return r.releaseClaim(ctx, ga, &claim, allocUID)
	case err == nil:
		log.Info("claim is not controlled by the assignment, leaving it", "claim", claimName)
	case !apierrors.IsNotFound(err):
		return ctrl.Result{}, false, fmt.Errorf("get claim %s: %w", claimName, err)
	}

	// The claim is gone: nothing is held any more.
	before := ga.DeepCopy()
	controllerutil.RemoveFinalizer(ga, Finalizer)
	if err := r.client.Patch(ctx, ga, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, false, fmt.Errorf("remove finalizer: %w", err)
	}
	r.recorder.Eventf(ga, corev1.EventTypeNormal, eventReleased, "claim %s released", claimName)
	log.Info("assignment released",
		"assignment", ga.Name, "namespace", ga.Namespace, "phase", "Released",
		"claim", claimName, "device", ga.Status.Device, "requester", ga.Spec.Requester)
	return ctrl.Result{}, true, nil
}

// releaseClaim removes the reservation and deletes the claim, unless user pods
// still use it.
func (r *GPUReservationReconciler) releaseClaim(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim, allocUID types.UID) (ctrl.Result, bool, error) {
	ga.Status.Phase = v1alpha1.PhaseReleasing
	// The entry of an allocation pod that is already gone counts as a consumer
	// until the resourceclaim controller drops it, which takes seconds.
	consumers := Consumers(claim.Status.ReservedFor, allocUID)
	if claim.Status.Allocation != nil {
		ga.Status.Consumers = consumers
	}
	if len(consumers) > 0 {
		// The stop date is the one stored when the release started waiting
		// (or the deletion date of an expired assignment), read back from
		// the API server: past it the pods are stopped, before it the
		// release waits for them. The release reads no spec, so later spec
		// changes do not move it.
		now := time.Now()
		stored := ga.Status.DeleteAfter
		if stored != nil && !now.Before(stored.Time) {
			return r.stopConsumers(ctx, ga, claim, allocUID, consumers, stored.Time)
		}
		at := r.releaseStopDate(ga, now)
		if stored != nil {
			at = stored.Time
		} else {
			ga.Status.DeleteAfter = &metav1.Time{Time: at}
		}
		msg := fmt.Sprintf("claim %s is still used by pods %s; unless they stop first, the controller stops them at %s",
			claim.Name, strings.Join(consumers, ", "), at.UTC().Format(time.RFC3339))
		if setCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse, msg) {
			r.recorder.Event(ga, corev1.EventTypeWarning, eventClaimInUse, msg)
		}
		wait := inUseRequeue
		if d := at.Sub(now); d < wait {
			// A date published by this reconcile is acted on by the next.
			wait = max(d, publishedRequeue)
		}
		return ctrl.Result{RequeueAfter: wait}, false, nil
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
	ga.Status.Consumers = nil
	setCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion,
		fmt.Sprintf("reservation removed, waiting for claim %s to be deleted", claim.Name))
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion,
		fmt.Sprintf("claim %s is being released", claim.Name))
	// The claim's deletion event requeues the assignment; the timer is a fallback.
	return ctrl.Result{RequeueAfter: shortRequeue}, false, nil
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
