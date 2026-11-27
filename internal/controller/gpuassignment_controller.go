package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

const (
	// reconcileTimeout bounds every API call made by one reconcile.
	reconcileTimeout = 30 * time.Second
	// mapTimeout bounds the list made when a namespace changes.
	mapTimeout = 10 * time.Second
	// shortRequeue is used while waiting for something the controller is not
	// notified about reliably, for example a test patch losing a race.
	shortRequeue = 2 * time.Second
	// inUseRequeue is used while pods still use the claim of a deleted assignment.
	inUseRequeue = 10 * time.Second
	// missingClassRequeue is used while the requested DeviceClass is missing.
	missingClassRequeue = 30 * time.Second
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
)

// GPUAssignmentReconciler turns a GPUAssignment into a ResourceClaim that is
// allocated and reserved for the assignment as long as it exists.
type GPUAssignmentReconciler struct {
	client    client.Client
	apiReader client.Reader
	recorder  record.EventRecorder
	cfg       Config
}

// NewGPUAssignmentReconciler builds the reconciler from the manager.
func NewGPUAssignmentReconciler(mgr ctrl.Manager, cfg Config) (*GPUAssignmentReconciler, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid controller configuration: %w", err)
	}
	return &GPUAssignmentReconciler{
		client:    mgr.GetClient(),
		apiReader: mgr.GetAPIReader(),
		// The new events API recorder (GetEventRecorder) writes events.k8s.io
		// events; the controller's RBAC grants core events, which this one writes.
		//lint:ignore SA1019 core events are what the ClusterRole grants.
		recorder: mgr.GetEventRecorderFor(ControllerName),
		cfg:      cfg,
	}, nil
}

// SetupWithManager registers the reconciler and its watches.
func (r *GPUAssignmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	err := ctrl.NewControllerManagedBy(mgr).
		Named(ControllerName).
		For(&v1alpha1.GPUAssignment{}).
		Owns(&resourcev1.ResourceClaim{}).
		Owns(&corev1.Pod{}).
		Watches(&corev1.Namespace{},
			handler.EnqueueRequestsFromMapFunc(r.assignmentsInNamespace),
			builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Complete(r)
	if err != nil {
		return fmt.Errorf("set up %s: %w", ControllerName, err)
	}
	return nil
}

// assignmentsInNamespace maps a namespace to the assignments in it, so that
// opting a namespace in or out re-evaluates them.
func (r *GPUAssignmentReconciler) assignmentsInNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	var list v1alpha1.GPUAssignmentList
	if err := r.client.List(ctx, &list, client.InNamespace(obj.GetName())); err != nil {
		logf.FromContext(ctx).Error(err, "list assignments of namespace", "namespace", obj.GetName())
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for _, ga := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ga.Namespace, Name: ga.Name}})
	}
	return reqs
}

// Reconcile drives one assignment towards its desired state.
func (r *GPUAssignmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, reconcileTimeout)
	defer cancel()

	var ga v1alpha1.GPUAssignment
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

	rejection, err := r.admit(ctx, &ga)
	if err != nil {
		return ctrl.Result{}, err
	}
	if rejection != "" {
		orig := ga.DeepCopy()
		r.reject(&ga, rejection)
		return r.finish(ctx, orig, &ga, ctrl.Result{}, nil)
	}

	if !controllerutil.ContainsFinalizer(&ga, Finalizer) {
		before := ga.DeepCopy()
		controllerutil.AddFinalizer(&ga, Finalizer)
		if err := r.client.Patch(ctx, &ga, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, fmt.Errorf("add finalizer: %w", err)
		}
	}

	orig := ga.DeepCopy()
	res, err := r.reconcileActive(ctx, &ga)
	return r.finish(ctx, orig, &ga, res, err)
}

// finish writes the status if it changed and logs phase changes.
func (r *GPUAssignmentReconciler) finish(ctx context.Context, orig, ga *v1alpha1.GPUAssignment, res ctrl.Result, err error) (ctrl.Result, error) {
	ga.Status.ObservedGeneration = ga.Generation
	if equality.Semantic.DeepEqual(orig.Status, ga.Status) {
		return res, err
	}
	if perr := r.client.Status().Patch(ctx, ga, client.MergeFrom(orig)); perr != nil {
		return ctrl.Result{}, errors.Join(err, fmt.Errorf("patch status: %w", perr))
	}
	if orig.Status.Phase != ga.Status.Phase {
		logStateChange(ctx, ga)
	}
	return res, err
}

func logStateChange(ctx context.Context, ga *v1alpha1.GPUAssignment) {
	logf.FromContext(ctx).Info("assignment state changed",
		"assignment", ga.Name,
		"namespace", ga.Namespace,
		"phase", ga.Status.Phase,
		"claim", ga.Status.ClaimName,
		"device", ga.Status.Device,
		"requester", ga.Spec.Requester,
	)
}

// admit returns a non-empty message when the controller refuses the assignment.
func (r *GPUAssignmentReconciler) admit(ctx context.Context, ga *v1alpha1.GPUAssignment) (string, error) {
	var ns corev1.Namespace
	if err := r.client.Get(ctx, client.ObjectKey{Name: ga.Namespace}, &ns); err != nil {
		return "", fmt.Errorf("get namespace %s: %w", ga.Namespace, err)
	}
	if ns.Labels[r.cfg.OptInLabel] != "true" {
		return fmt.Sprintf("namespace %s is not opted in: it needs the label %s=true", ga.Namespace, r.cfg.OptInLabel), nil
	}
	if err := ValidateDuration(ga.Spec.Duration.Duration, r.cfg.MaxDuration); err != nil {
		return err.Error(), nil
	}
	return "", nil
}

func (r *GPUAssignmentReconciler) reject(ga *v1alpha1.GPUAssignment, msg string) {
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != v1alpha1.ReasonRejected || prev.Message != msg {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventRejected, msg)
	}
	ga.Status.Phase = v1alpha1.PhaseFailed
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonRejected, msg)
}

func setCondition(ga *v1alpha1.GPUAssignment, condType string, status metav1.ConditionStatus, reason, msg string) bool {
	return meta.SetStatusCondition(&ga.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: ga.Generation,
	})
}

// reconcileActive handles an admitted assignment that is not being deleted.
// It updates ga.Status in memory; the caller writes it.
func (r *GPUAssignmentReconciler) reconcileActive(ctx context.Context, ga *v1alpha1.GPUAssignment) (ctrl.Result, error) {
	st := &ga.Status
	now := time.Now()
	st.ClaimName = ClaimName(ga.Name)
	if st.ExpiresAt == nil {
		// Set once. Renewal (milestone 2) will move it.
		at := metav1.NewTime(ExpiresAt(ga.CreationTimestamp.Time, ga.Spec.Duration.Duration))
		st.ExpiresAt = &at
	}
	expired := !now.Before(st.ExpiresAt.Time)
	timer := newRequeue()
	if !expired {
		timer.at(st.ExpiresAt.Sub(now))
	}

	claim, retry, err := r.ensureClaim(ctx, ga, expired)
	if claim == nil || err != nil {
		r.applyExpiry(ga, expired)
		timer.at(retry)
		return timer.result(), err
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

// ensureClaim returns the assignment's claim, creating it when missing. A nil
// claim with a nil error means the status says why and retry says when to
// look again (zero: on the next event).
func (r *GPUAssignmentReconciler) ensureClaim(ctx context.Context, ga *v1alpha1.GPUAssignment, expired bool) (*resourcev1.ResourceClaim, time.Duration, error) {
	key := client.ObjectKey{Namespace: ga.Namespace, Name: ga.Status.ClaimName}
	var claim resourcev1.ResourceClaim
	err := r.client.Get(ctx, key, &claim)
	switch {
	case err == nil:
		if !metav1.IsControlledBy(&claim, ga) {
			msg := fmt.Sprintf("claim %s exists and is not controlled by this assignment", claim.Name)
			r.conflict(ga, msg)
			return nil, 0, nil
		}
		return &claim, 0, nil
	case !apierrors.IsNotFound(err):
		return nil, 0, fmt.Errorf("get claim %s: %w", key.Name, err)
	}

	if expired {
		// Do not take a device for an assignment that has already ended.
		r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, "the assignment expired before a claim was created")
		return nil, 0, nil
	}

	className := ga.Spec.DeviceClassName
	if className == "" {
		className = r.cfg.DeviceClass
	}
	var class resourcev1.DeviceClass
	if err := r.client.Get(ctx, client.ObjectKey{Name: className}, &class); err != nil {
		if apierrors.IsNotFound(err) {
			r.setPending(ga, v1alpha1.ReasonDeviceClassNotFound, fmt.Sprintf("device class %s does not exist", className))
			return nil, missingClassRequeue, nil
		}
		return nil, 0, fmt.Errorf("get device class %s: %w", className, err)
	}

	newClaim := buildClaim(ga, className, DriverName(&class))
	if err := controllerutil.SetControllerReference(ga, newClaim, r.client.Scheme()); err != nil {
		return nil, 0, fmt.Errorf("set owner of claim %s: %w", newClaim.Name, err)
	}
	if err := r.client.Create(ctx, newClaim); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// The cache has not seen it yet, or someone else's object holds the
			// name; the next reconcile tells which.
			return nil, shortRequeue, nil
		}
		return nil, 0, fmt.Errorf("create claim %s: %w", newClaim.Name, err)
	}
	logf.FromContext(ctx).Info("created claim", "claim", newClaim.Name, "namespace", newClaim.Namespace, "deviceClass", className)
	r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, fmt.Sprintf("claim %s created, waiting for a device", newClaim.Name))
	return newClaim, 0, nil
}

func (r *GPUAssignmentReconciler) conflict(ga *v1alpha1.GPUAssignment, msg string) {
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if prev == nil || prev.Reason != v1alpha1.ReasonNameConflict || prev.Message != msg {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventNameConflict, msg)
	}
	ga.Status.Phase = v1alpha1.PhaseFailed
	ga.Status.Device = ""
	ga.Status.Consumers = nil
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNameConflict, msg)
}

func (r *GPUAssignmentReconciler) setPending(ga *v1alpha1.GPUAssignment, reason, msg string) {
	ga.Status.Phase = v1alpha1.PhasePending
	ga.Status.Device = ""
	ga.Status.Consumers = nil
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, reason, msg)
}

// allocate makes sure the allocation pod exists while the claim is not
// allocated, and reports a pod the scheduler cannot place. It returns when to
// check again.
func (r *GPUAssignmentReconciler) allocate(ctx context.Context, ga *v1alpha1.GPUAssignment, claim *resourcev1.ResourceClaim, now time.Time, expired bool) (time.Duration, error) {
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
		newPod := buildAllocationPod(ga, claim.Name, r.cfg.AllocationPodImage)
		if err := controllerutil.SetControllerReference(ga, newPod, r.client.Scheme()); err != nil {
			return 0, fmt.Errorf("set owner of pod %s: %w", newPod.Name, err)
		}
		if err := r.client.Create(ctx, newPod); err != nil {
			if apierrors.IsAlreadyExists(err) {
				r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, waiting)
				return shortRequeue, nil
			}
			return 0, fmt.Errorf("create allocation pod %s: %w", newPod.Name, err)
		}
		logf.FromContext(ctx).Info("created allocation pod", "pod", newPod.Name, "namespace", newPod.Namespace, "claim", claim.Name)
		r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, waiting)
		return 0, nil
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
		return shortRequeue, nil
	}
	return 0, nil
}

// reserve adds the assignment's entry to an allocated claim, removes the
// allocation pod and records the reserved state.
func (r *GPUAssignmentReconciler) reserve(ctx context.Context, ga *v1alpha1.GPUAssignment, claim *resourcev1.ResourceClaim) error {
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
	if err := r.removeAllocationPod(ctx, ga); err != nil {
		return err
	}

	st := &ga.Status
	results := claim.Status.Allocation.Devices.Results
	st.Device = ""
	if len(results) > 0 {
		st.Device = results[0].Device
	}
	st.Consumers = Consumers(claim.Status.ReservedFor, AllocationPodName(ga.Name))
	st.Phase = v1alpha1.PhaseReserved
	msg := fmt.Sprintf("claim %s is reserved, device %s", claim.Name, st.Device)
	if setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, msg) {
		r.recorder.Event(ga, corev1.EventTypeNormal, eventReserved, msg)
	}
	return nil
}

// applyExpiry flags an assignment whose duration has elapsed. Nothing is
// deleted at expiry in this release.
func (r *GPUAssignmentReconciler) applyExpiry(ga *v1alpha1.GPUAssignment, expired bool) {
	if !expired || ga.Status.Phase == v1alpha1.PhaseFailed {
		return
	}
	ga.Status.Phase = v1alpha1.PhaseExpired
	msg := fmt.Sprintf("the assignment expired at %s", ga.Status.ExpiresAt.UTC().Format(time.RFC3339))
	if setCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed, msg) {
		r.recorder.Event(ga, corev1.EventTypeNormal, eventExpired, msg)
	}
}

// removeAllocationPod deletes the allocation pod if it exists and is
// controlled by the assignment.
func (r *GPUAssignmentReconciler) removeAllocationPod(ctx context.Context, ga *v1alpha1.GPUAssignment) error {
	var pod corev1.Pod
	err := r.client.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: AllocationPodName(ga.Name)}, &pod)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get allocation pod: %w", err)
	}
	return r.deleteAllocationPod(ctx, ga, &pod)
}

// deleteAllocationPod deletes pod only when the assignment controls it.
func (r *GPUAssignmentReconciler) deleteAllocationPod(ctx context.Context, ga *v1alpha1.GPUAssignment, pod *corev1.Pod) error {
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
func (r *GPUAssignmentReconciler) removeReservation(ctx context.Context, ga *v1alpha1.GPUAssignment, claim *resourcev1.ResourceClaim) error {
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
func (r *GPUAssignmentReconciler) release(ctx context.Context, ga *v1alpha1.GPUAssignment) (res ctrl.Result, done bool, err error) {
	log := logf.FromContext(ctx)
	if err := r.removeAllocationPod(ctx, ga); err != nil {
		return ctrl.Result{}, false, err
	}

	claimName := ga.Status.ClaimName
	if claimName == "" {
		claimName = ClaimName(ga.Name)
	}
	var claim resourcev1.ResourceClaim
	err = r.client.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: claimName}, &claim)
	switch {
	case err == nil && metav1.IsControlledBy(&claim, ga):
		return r.releaseClaim(ctx, ga, &claim)
	case err == nil:
		log.Info("claim is not controlled by the assignment, leaving it", "claim", claimName)
	case !apierrors.IsNotFound(err):
		return ctrl.Result{}, false, fmt.Errorf("get claim %s: %w", claimName, err)
	}

	// The claim is gone: nothing is held any more.
	before := ga.DeepCopy()
	controllerutil.RemoveFinalizer(ga, Finalizer)
	if err := r.client.Patch(ctx, ga, client.MergeFrom(before)); err != nil {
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
func (r *GPUAssignmentReconciler) releaseClaim(ctx context.Context, ga *v1alpha1.GPUAssignment, claim *resourcev1.ResourceClaim) (ctrl.Result, bool, error) {
	ga.Status.Phase = v1alpha1.PhaseReleasing
	consumers := Consumers(claim.Status.ReservedFor, AllocationPodName(ga.Name))
	if claim.Status.Allocation != nil {
		ga.Status.Consumers = consumers
	}
	if len(consumers) > 0 {
		// Slice 1 never stops user pods; milestone 2 adds that after expiry.
		msg := fmt.Sprintf("claim %s is still used by pods %s", claim.Name, strings.Join(consumers, ", "))
		if setCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse, msg) {
			r.recorder.Event(ga, corev1.EventTypeWarning, eventClaimInUse, msg)
		}
		return ctrl.Result{RequeueAfter: inUseRequeue}, false, nil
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
