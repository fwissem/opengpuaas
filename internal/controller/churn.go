package controller

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"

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

// creationWindowNow is the window of the limit: an hour, shorter in tests.
func (r *GPUReservationReconciler) creationWindowNow() time.Duration {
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
		return "" // shortcut: unit tests build reconcilers without a log; NewGPUReservationReconciler always sets one
	}
	limit := r.teamPublisher.Settings().CreationsPerHour
	refuse, count, retryAt := r.creations.Check(ga.Namespace, ga.UID, ga.CreationTimestamp.Time, limit, r.creationWindowNow())
	if !refuse {
		return ""
	}
	return fmt.Sprintf("namespace %s created %d reservations in the last hour; the limit set by the administrator is %d per hour; "+
		"try again after %s UTC", ga.Namespace, count, limit, retryAt.UTC().Format("15:04"))
}

// seedCreations counts, at a start, the creations of the reservations that
// held a GPU within the window, from the billing ledger: deleted before the
// restart, the informer no longer lists them. Until then the log lacks them
// (fail open on that part only).
func (r *GPUReservationReconciler) seedCreations(l *billing.Ledger, now time.Time) {
	if r.creations == nil {
		return
	}
	for _, rec := range l.StartedAfter(now.Add(-r.creationWindowNow())) {
		r.creations.Observe(rec.Namespace, rec.UID, rec.Intervals[0].Start)
	}
}
