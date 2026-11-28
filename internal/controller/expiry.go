package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// Deletion after expiry (docs/architecture.md, section 5, "Duration, expiry
// and renewal"). An assignment is flagged Expired at its expiry and keeps
// running, renewable, until its deletion date, the expiry plus
// --expiry-grace (status.deleteAfter). At that date the controller deletes
// the assignment; the release that follows stops the pods that still use
// its claim, then releases the claim as for any other deletion.

// Event reasons of the deletion after expiry.
const (
	// eventDeletedAfterExpiry: the controller deleted an assignment whose
	// deletion date had passed.
	eventDeletedAfterExpiry = "DeletedAfterExpiry"
	// eventPodStopped: the controller deleted a pod that still used the
	// claim of an assignment past its deletion date. Recorded on the
	// assignment and on the pod.
	eventPodStopped = "PodStopped"
)

const (
	// minStopRequeue and maxStopRequeue bound the requeue while stopped pods
	// terminate; the claim's reservedFor changes requeue the assignment
	// first, as the resourceclaim controller drops each pod's entry.
	minStopRequeue = 5 * time.Second
	maxStopRequeue = time.Minute
)

// DeleteAfter is the deletion date of an assignment that expires at
// expiresAt, to the second as the API stores times.
func DeleteAfter(expiresAt time.Time, grace time.Duration) time.Time {
	return expiresAt.Add(grace).Truncate(time.Second)
}

// expiryGrace returns --expiry-grace. A reconciler built without
// NewGPUAssignmentReconciler (unit tests) has the default.
func (r *GPUAssignmentReconciler) expiryGrace() time.Duration {
	if r.grace == nil {
		return DefaultExpiryGrace
	}
	return time.Duration(r.grace.Load())
}

// setExpiryGrace changes --expiry-grace at run time. The suite uses it to
// test deletions without waiting three days.
func (r *GPUAssignmentReconciler) setExpiryGrace(d time.Duration) {
	r.grace.Store(int64(d))
}

// deletionDate returns the assignment's deletion date and whether it has
// passed at now. An assignment without an expiry has none.
func (r *GPUAssignmentReconciler) deletionDate(ga *v1alpha1.GPUAssignment, now time.Time) (time.Time, bool) {
	if ga.Status.ExpiresAt == nil {
		return time.Time{}, false
	}
	at := DeleteAfter(ga.Status.ExpiresAt.Time, r.expiryGrace())
	return at, !now.Before(at)
}

// dueForDeletion reports whether the controller deletes the assignment now:
// it is flagged Expired and its deletion date has passed.
func (r *GPUAssignmentReconciler) dueForDeletion(ga *v1alpha1.GPUAssignment, now time.Time) bool {
	if ga.Status.Phase != v1alpha1.PhaseExpired || !meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionExpired) {
		return false
	}
	_, due := r.deletionDate(ga, now)
	return due
}

// deleteExpired deletes an assignment whose deletion date has passed, once
// its Expired status is stored. The preconditions are the object and the
// version this reconcile wrote or read: a renewal made in between changes
// the version, the delete fails, and the next reconcile looks again.
func (r *GPUAssignmentReconciler) deleteExpired(ctx context.Context, ga *v1alpha1.GPUAssignment) (ctrl.Result, error) {
	uid, rv := ga.UID, ga.ResourceVersion
	err := r.client.Delete(ctx, ga, client.Preconditions{UID: &uid, ResourceVersion: &rv})
	switch {
	case apierrors.IsNotFound(err):
		return ctrl.Result{}, nil
	case apierrors.IsConflict(err):
		return ctrl.Result{RequeueAfter: conflictRequeue}, nil
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("delete expired assignment: %w", err)
	}
	at, _ := r.deletionDate(ga, time.Now())
	r.actionEvent(ga, corev1.EventTypeNormal, eventDeletedAfterExpiry,
		"the assignment expired at %s and was deleted at its deletion date %s; the pods that still use claim %s are stopped, then the claim is released",
		ga.Status.ExpiresAt.UTC().Format(time.RFC3339), at.UTC().Format(time.RFC3339), ga.Status.ClaimName)
	expiryDeleted.WithLabelValues(ga.Spec.Pool).Inc()
	logf.FromContext(ctx).Info("deleted expired assignment", "assignment", ga.Name, "namespace", ga.Namespace,
		"expiresAt", ga.Status.ExpiresAt.UTC().Format(time.RFC3339), "deleteAfter", at.UTC().Format(time.RFC3339))
	return ctrl.Result{}, nil
}

// actionEvent records an event of an action already taken: it is emitted
// even when the status write of the reconcile fails (eventBuffer.actionf).
func (r *GPUAssignmentReconciler) actionEvent(obj runtime.Object, eventType, reason, format string, args ...any) {
	if r.events == nil {
		r.recorder.Eventf(obj, eventType, reason, format, args...)
		return
	}
	r.events.actionf(obj, eventType, reason, format, args...)
}

// podConsumers returns the pod entries of reservedFor, leaving out the
// allocation pod's (by UID). reservedFor is the Kubernetes record of who
// uses a claim: only a pod listed there holds the device. A pod that
// references the claim but is not listed has not started with it and never
// will once the claim is gone.
func podConsumers(reservedFor []resourcev1.ResourceClaimConsumerReference, allocationPodUID types.UID) []resourcev1.ResourceClaimConsumerReference {
	var refs []resourcev1.ResourceClaimConsumerReference
	for _, ref := range reservedFor {
		if ref.APIGroup != "" || ref.Resource != "pods" {
			continue
		}
		if allocationPodUID != "" && ref.UID == allocationPodUID {
			continue
		}
		refs = append(refs, ref)
	}
	return refs
}

// podUsesClaim reports whether the pod references the claim by name in
// spec.resourceClaims, as every consumer of an assignment's claim must.
func podUsesClaim(pod *corev1.Pod, claimName string) bool {
	for _, rc := range pod.Spec.ResourceClaims {
		if rc.ResourceClaimName != nil && *rc.ResourceClaimName == claimName {
			return true
		}
	}
	return false
}

// ownerNote says, for a pod made by a controller, that it will be made
// again and that its replacement cannot start without the claim.
func ownerNote(pod *corev1.Pod) string {
	ref := metav1.GetControllerOf(pod)
	if ref == nil {
		return ""
	}
	return fmt.Sprintf("; it is controlled by %s %s, which is left alone and will create a replacement that cannot start without the claim", ref.Kind, ref.Name)
}

// stopConsumers runs on the release of an assignment past its deletion
// date while pods still use its claim. It keeps new pods off the claim,
// deletes each consumer once (gracefully: no grace period is given, so the
// pod's terminationGracePeriodSeconds applies), and requeues until the
// resourceclaim controller has dropped their entries; releaseClaim then
// goes on as for any release.
//
// A consumer is a pod entry of the claim's reservedFor whose pod has the
// entry's UID and references the claim by name. The delete carries the UID
// as a precondition, so a pod made again under the same name is never
// deleted on the strength of its predecessor's entry. Owners (ReplicaSets,
// Jobs, StatefulSets) are not touched: they make a replacement, which waits
// for a claim that is being deleted, then gone.
func (r *GPUAssignmentReconciler) stopConsumers(ctx context.Context, ga *v1alpha1.GPUAssignment, claim *resourcev1.ResourceClaim, allocUID types.UID, consumers []string, at time.Time) (ctrl.Result, bool, error) {
	log := logf.FromContext(ctx)
	now := time.Now()
	// The scheduler reserves a claim being deleted for no new pod, and the
	// delete-protection finalizer the scheduler adds at allocation keeps
	// the claim, allocated, until no pod uses it. Without that finalizer
	// the claim is not deleted before its pods are gone: a claim deleted
	// under running pods would free a device still in use.
	if claim.DeletionTimestamp.IsZero() && controllerutil.ContainsFinalizer(claim, resourcev1.Finalizer) {
		err := r.client.Delete(ctx, claim,
			client.PropagationPolicy(metav1.DeletePropagationBackground),
			client.Preconditions{UID: &claim.UID})
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, false, fmt.Errorf("delete claim %s: %w", claim.Name, err)
		}
		log.Info("deleted claim before stopping its pods", "claim", claim.Name, "namespace", claim.Namespace)
	}
	expiresAt := ga.Status.ExpiresAt.UTC().Format(time.RFC3339)
	date := at.UTC().Format(time.RFC3339)
	var errs []error
	for _, ref := range podConsumers(claim.Status.ReservedFor, allocUID) {
		var pod corev1.Pod
		if err := r.apiReader.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: ref.Name}, &pod); err != nil {
			if !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("get pod %s: %w", ref.Name, err))
			}
			// Gone: the resourceclaim controller drops its entry.
			continue
		}
		switch {
		case pod.UID != ref.UID:
			// Another pod under the name of a consumer that is gone.
			continue
		case metav1.IsControlledBy(&pod, ga):
			// The allocation pod: removeAllocationPod deletes it.
			continue
		case !podUsesClaim(&pod, claim.Name):
			log.Info("not stopping a pod listed in the claim's reservedFor that does not reference the claim", "pod", pod.Name, "namespace", pod.Namespace, "claim", claim.Name)
			continue
		case !pod.DeletionTimestamp.IsZero():
			// Stopping already, within its own grace period.
			continue
		}
		uid := pod.UID
		err := r.client.Delete(ctx, &pod, client.Preconditions{UID: &uid})
		switch {
		case apierrors.IsNotFound(err), apierrors.IsConflict(err):
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("stop pod %s: %w", pod.Name, err))
			continue
		}
		note := ownerNote(&pod)
		log.Info("stopped pod using an expired claim", "pod", pod.Name, "namespace", pod.Namespace, "claim", claim.Name,
			"assignment", ga.Name, "owner", strings.TrimPrefix(note, "; "))
		r.actionEvent(ga, corev1.EventTypeNormal, eventPodStopped,
			"stopped pod %s, which still used claim %s after the deletion date %s%s", pod.Name, claim.Name, date, note)
		r.actionEvent(&pod, corev1.EventTypeNormal, eventPodStopped,
			"stopped by the GPU portal: GPU assignment %s expired at %s and its deletion date %s has passed; this pod used its claim %s%s",
			ga.Name, expiresAt, date, claim.Name, note)
		expiryPodsStopped.WithLabelValues(ga.Spec.Pool).Inc()
	}
	setCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonStoppingPods,
		fmt.Sprintf("the deletion date %s has passed: stopping the pods that use claim %s (%s), each within its termination grace period",
			date, claim.Name, strings.Join(consumers, ", ")))
	return ctrl.Result{RequeueAfter: stopRequeue(ga, at, now)}, false, errors.Join(errs...)
}

// stopRequeue backs off while stopped pods terminate: a quarter of the time
// since the stop began (the later of the deletion date and the
// assignment's deletion), between minStopRequeue and maxStopRequeue.
func stopRequeue(ga *v1alpha1.GPUAssignment, at, now time.Time) time.Duration {
	start := at
	if ga.DeletionTimestamp != nil && ga.DeletionTimestamp.After(start) {
		start = ga.DeletionTimestamp.Time
	}
	return min(max(now.Sub(start)/4, minStopRequeue), maxStopRequeue)
}
