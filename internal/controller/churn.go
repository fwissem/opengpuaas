package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/churn"
)

// The churn limit (decision 32): a namespace may create at most
// reservationCreationsPerHour GPUReservations per rolling hour. The count is
// a function of creation times only, kept in memory (churn.Log).

// observeCreations feeds the creation log from the GPUReservation informer:
// every object added, and every one deleted (one created and deleted before
// any reconcile included, through its tombstone). Nothing removes an entry.
// Until the handler has seen the informer's initial list nothing is decided
// (creationsSynced).
func (r *GPUReservationReconciler) observeCreations(mgr ctrl.Manager) error {
	inf, err := mgr.GetCache().GetInformer(context.Background(), &v1alpha1.GPUReservation{})
	if err != nil {
		return fmt.Errorf("get the GPUReservation informer: %w", err)
	}
	observe := func(obj any) {
		if t, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
			obj = t.Obj
		}
		if ga, ok := obj.(*v1alpha1.GPUReservation); ok {
			r.creations.Observe(ga.Namespace, ga.UID, ga.CreationTimestamp.Time)
		}
	}
	reg, err := inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{AddFunc: observe, DeleteFunc: observe})
	if err != nil {
		return fmt.Errorf("watch GPUReservation creations: %w", err)
	}
	r.creationsSynced = reg.HasSynced
	return nil
}

// creationsReady tells whether the creation log has the informer's initial
// list; a reconciler without the handler (unit tests) is ready.
func (r *GPUReservationReconciler) creationsReady() bool {
	return r.creationsSynced == nil || r.creationsSynced()
}

// admissionRefusals are the Reserved reasons only admit sets with phase
// Failed (elsewhere UnknownPool and NoLevel are Pending reasons or counter
// labels only).
var admissionRefusals = []string{
	v1alpha1.ReasonNoTeamLabel, v1alpha1.ReasonNoLevel, v1alpha1.ReasonRejected,
	v1alpha1.ReasonUnknownPool, v1alpha1.ReasonOverCreationLimit, v1alpha1.ReasonOverStock,
}

// notAdmitted tells, from the status only the controller writes, that the
// reservation was never admitted: no phase yet, or a refusal of admission.
func notAdmitted(ga *v1alpha1.GPUReservation) bool {
	if ga.Status.Phase == "" {
		return true
	}
	return ga.Status.Phase == v1alpha1.PhaseFailed && slices.Contains(admissionRefusals, reservedReason(ga))
}

// holdsClaim tells whether the reservation's claim exists, is controlled by
// it and asks for a listed pool: then it was admitted and its first status
// write was lost (finalizer and claim, no phase); judging it again could
// leave a refused reservation holding a device. Only the controller may
// write a claim of a listed pool (gpu-claim-write-protection), so a user's
// own claim of that name does not count.
func (r *GPUReservationReconciler) holdsClaim(ctx context.Context, ga *v1alpha1.GPUReservation) (bool, error) {
	var claim resourcev1.ResourceClaim
	err := r.client.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}, &claim)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get the claim of %s/%s: %w", ga.Namespace, ga.Name, err)
	}
	if !metav1.IsControlledBy(&claim, ga) {
		return false, nil
	}
	for _, req := range claim.Spec.Devices.Requests {
		if req.Exactly != nil && slices.Contains(r.cfg.Pools, req.Exactly.DeviceClassName) {
			return true, nil
		}
		for _, sub := range req.FirstAvailable {
			if slices.Contains(r.cfg.Pools, sub.DeviceClassName) {
				return true, nil
			}
		}
	}
	return false, nil
}

// churnWindow is the window of the limit: an hour, shorter in tests.
func (r *GPUReservationReconciler) churnWindow() time.Duration {
	if r.creationWindow == nil {
		return churn.Window
	}
	return time.Duration(r.creationWindow.Load())
}

// overCreationLimit returns the refusal of a reservation over the churn
// limit, "" when it passes. A churn refusal already stored is returned as it
// is: it is final, so a later reconcile neither admits it nor rewrites its
// message. No API read: a fault elsewhere cannot fail it.
func (r *GPUReservationReconciler) overCreationLimit(ga *v1alpha1.GPUReservation) string {
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil &&
		c.Reason == v1alpha1.ReasonOverCreationLimit {
		return c.Message
	}
	if r.creations == nil {
		// shortcut: unit tests build reconcilers without a log;
		// NewGPUReservationReconciler always sets one.
		return ""
	}
	limit := r.teamPublisher.Settings().CreationsPerHour
	created := ga.CreationTimestamp.Time
	refuse, count, retryAt := r.creations.Check(ga.Namespace, ga.UID, created, limit, r.churnWindow())
	if !refuse {
		return ""
	}
	return fmt.Sprintf("namespace %s created %d reservations in the last hour; "+
		"the limit set by the administrator is %d per hour; try again after %s UTC",
		ga.Namespace, count, limit, retryAt.UTC().Format("2006-01-02 15:04"))
}

// seedCreations counts, at a start, the creations of the reservations that
// held a GPU within the window, from the billing ledger: deleted before the
// restart, the informer no longer lists them. Until then the log lacks them
// (fail open on that part only). It waits for the informer's initial list,
// so a still-listed reservation is logged at its creation time first (the
// log keeps the earlier time anyway); false: not seeded yet.
func (r *GPUReservationReconciler) seedCreations(l *billing.Ledger, now time.Time) bool {
	if r.creations == nil {
		return true
	}
	if !r.creationsReady() {
		return false
	}
	for _, rec := range l.StartedAfter(now.Add(-r.churnWindow())) {
		r.creations.Observe(rec.Namespace, rec.UID, rec.Intervals[0].Start)
	}
	return true
}
