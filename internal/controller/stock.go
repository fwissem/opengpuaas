package controller

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The stock of reservations (F3). The churn limit bounds how fast a
// namespace creates reservations, not how many it keeps: a namespace may
// hold at most reservationsPerNamespace of them (the one over is refused for
// good, OverStock), and a reservation refused for good at admission is
// deleted refusedReservationTTL after its refusal. Neither touches a
// reservation that was admitted.

// eventDeletedAfterRefusal is the reason of the Normal event of a
// reservation refused for good and deleted after refusedReservationTTL.
const eventDeletedAfterRefusal = "DeletedAfterRefusal"

// finalRefusals are the refusals of admission that are final: the
// controller never admits such a reservation later, and deletes it after
// refusedReservationTTL.
var finalRefusals = []string{v1alpha1.ReasonOverCreationLimit, v1alpha1.ReasonOverStock}

// refusedForGood tells, from the status only the controller writes, that the
// reservation was refused for good at admission and never had a claim.
func refusedForGood(ga *v1alpha1.GPUReservation) bool {
	return ga.Status.Phase == v1alpha1.PhaseFailed && slices.Contains(finalRefusals, reservedReason(ga)) &&
		ga.Status.ClaimName == ""
}

// overStock returns the refusal of a reservation whose namespace already
// holds the limit, "" when it passes. A stock refusal already stored is
// returned as it is: it is final, as a churn refusal. The count is read from
// the cache, without copying the reservations.
func (r *GPUReservationReconciler) overStock(ctx context.Context, ga *v1alpha1.GPUReservation) (string, error) {
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil &&
		c.Reason == v1alpha1.ReasonOverStock {
		return c.Message, nil
	}
	limit := r.teamPublisher.Settings().ReservationsPerNamespace
	if limit == 0 {
		return "", nil
	}
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list, client.InNamespace(ga.Namespace), client.UnsafeDisableDeepCopy); err != nil {
		return "", fmt.Errorf("list the reservations of namespace %s: %w", ga.Namespace, err)
	}
	if n := stockBefore(ga, list.Items); n >= limit {
		return fmt.Sprintf("namespace %s holds %d GPU reservations, the most the administrator allows (%d); "+
			"delete the ones it no longer needs, then create this one again", ga.Namespace, n, limit), nil
	}
	return "", nil
}

// stockBefore counts the reservations of items, other than ga, created
// before it (by name within one second): every one still stored counts, one
// being deleted included (a finalizer may hold it), except one refused for
// good and not deleted yet, which goes by itself at its date. Reservations
// created in the same second may still pass the cap by up to the churn
// limit.
func stockBefore(ga *v1alpha1.GPUReservation, items []v1alpha1.GPUReservation) int {
	n := 0
	for i := range items {
		o := &items[i]
		if o.UID == ga.UID || o.DeletionTimestamp.IsZero() && refusedForGood(o) {
			continue
		}
		if o.CreationTimestamp.Before(&ga.CreationTimestamp) ||
			o.CreationTimestamp.Equal(&ga.CreationTimestamp) && o.Name < ga.Name {
			n++
		}
	}
	return n
}

// refusedReservationTTL is how long after its refusal a reservation refused
// for good is deleted.
func (r *GPUReservationReconciler) refusedReservationTTL() time.Duration {
	return cmp.Or(r.teamPublisher.Settings().RefusedTTL, reservation.DefaultRefusedReservationTTL)
}

// scheduleRefusedDeletion publishes, on a reservation refused for good, the
// date it is deleted (status.deleteAfter), once: the date users see is the
// date it goes, as for an expired reservation.
func (r *GPUReservationReconciler) scheduleRefusedDeletion(ga *v1alpha1.GPUReservation, now time.Time) {
	if refusedForGood(ga) && ga.Status.DeleteAfter == nil {
		ga.Status.DeleteAfter = &metav1.Time{Time: now.Add(r.refusedReservationTTL()).Truncate(time.Second)}
	}
}

// deleteRefused deletes a reservation refused for good once the deletion
// date it had when this reconcile read it has passed, or returns when to
// look again. The preconditions are the object and the version this
// reconcile wrote or read. controller-restrictions-assignments admits the
// delete only for a reservation stored as refused for good, with no claim
// and a deletion date. It never held a GPU, so it leaves no billing record.
func (r *GPUReservationReconciler) deleteRefused(ctx context.Context, orig, ga *v1alpha1.GPUReservation, res ctrl.Result) (ctrl.Result, error) {
	if !refusedForGood(ga) || ga.Status.DeleteAfter == nil {
		return res, nil
	}
	now := time.Now()
	if _, due := publishedDate(orig, ga, now); !due {
		wait := publishedRequeue
		if d := ga.Status.DeleteAfter.Sub(now); d > 0 {
			wait = d
		}
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	uid, rv := ga.UID, ga.ResourceVersion
	err := r.client.Delete(ctx, ga, client.Preconditions{UID: &uid, ResourceVersion: &rv})
	switch {
	case apierrors.IsNotFound(err):
		return ctrl.Result{}, nil
	case apierrors.IsConflict(err):
		return ctrl.Result{RequeueAfter: conflictRequeue}, nil
	case apierrors.IsForbidden(err):
		// An older controller-restrictions-assignments, without the rule for
		// refusals: park it rather than retry for ever.
		r.warnOnce(ctx, "refused-delete-forbidden", "the admission policies refuse the deletion of reservations refused for good; "+
			"they stay until controller-restrictions-assignments is updated", "error", err.Error())
		return ctrl.Result{RequeueAfter: r.refusedReservationTTL()}, nil
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("delete a reservation refused for good: %w", err)
	}
	reason := reservedReason(ga)
	if len(ga.Finalizers) > 0 {
		// Not gone: a finalizer holds it (one that only the controller or a
		// cluster administrator adds, gpureservation-policy rule e3, or one
		// set before that rule). It still counts in the stock.
		logf.FromContext(ctx).Info("a reservation refused for good is held by finalizers after its deletion",
			"assignment", ga.Name, "namespace", ga.Namespace, "finalizers", ga.Finalizers)
		return ctrl.Result{}, nil
	}
	r.actionEvent(ga, corev1.EventTypeNormal, eventDeletedAfterRefusal,
		"the reservation was refused (%s) and was deleted at its deletion date %s; it held no GPU", reason,
		ga.Status.DeleteAfter.UTC().Format(time.RFC3339))
	refusedDeleted.WithLabelValues(reason).Inc()
	logf.FromContext(ctx).Info("deleted a reservation refused for good", "assignment", ga.Name, "namespace", ga.Namespace,
		"reason", reason)
	return ctrl.Result{}, nil
}
