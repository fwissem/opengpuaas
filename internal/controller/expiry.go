package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// Deletion after expiry (docs/architecture.md, section 5, "Duration, expiry
// and renewal"). An assignment is flagged Expired at its expiry and keeps
// running, renewable, until its deletion date (status.deleteAfter). At that
// date the controller deletes the assignment; the release that follows stops
// the pods that still use its claim, then releases the claim as for any
// other deletion. An assignment deleted by its user while pods still use its
// claim gets a stop date the same way when its release starts waiting.
//
// The published date is authoritative. It is computed once, then may only
// move later (NextDeleteAfter), and the controller acts on it only once a
// reconcile has read it back from the API server: a date is never acted on
// in the reconcile that set or moved it. So a rollout, a lower
// --expiry-grace, a lower namespace or cluster maximum duration, or any later
// spec change never makes the controller delete an assignment or stop a pod
// before the date users have been shown, and a date is never closer to its
// first publication than the minimum notice (MinNotice).

// Event reasons of the deletion after expiry.
const (
	// eventDeletedAfterExpiry: the controller deleted an assignment whose
	// deletion date had passed.
	eventDeletedAfterExpiry = "DeletedAfterExpiry"
	// eventDeletedAfterIdleRelease: the same for one released for inactivity.
	eventDeletedAfterIdleRelease = "DeletedAfterIdleRelease"
	// eventPodStopped: the controller deleted a pod that still used the
	// claim of a deleted assignment past its stop date. Recorded on the
	// assignment and on the pod.
	eventPodStopped = "PodStopped"
	// eventPodStopFailed: reading or deleting a pod failed; the release
	// retries at its paced interval.
	eventPodStopFailed = "PodStopFailed"
	// eventForcedStop: a pod was stopped with the stop grace period, shorter
	// than its own (F4). Warning, on the assignment and on the pod.
	eventForcedStop = "ForcedStop"
	// eventPodsStopSoon: the pods still using the claim are stopped at
	// status.podsStopAt, within the warning lead (decision 65). Warning,
	// once (condition PodsStopWarning).
	eventPodsStopSoon = "PodsStopSoon"
)

const (
	// minStopRequeue and maxStopRequeue bound the requeue while stopped pods
	// terminate; each reconcile prunes the entries of the pods that are gone
	// (decision 46).
	minStopRequeue = 5 * time.Second
	maxStopRequeue = time.Minute
	// publishedRequeue is the requeue after publishing a date that has
	// already passed (grace 0): the next reconcile reads it back and acts.
	publishedRequeue = time.Second
)

// DeleteAfter is expiresAt plus the grace, to the second as the API stores
// times: the earliest deletion date of an assignment that expires then.
func DeleteAfter(expiresAt time.Time, grace time.Duration) time.Time {
	return expiresAt.Add(grace).Truncate(time.Second)
}

// MinNotice is the shortest time between the first publication of a
// deletion or stop date and the date itself: the grace. A grace of zero
// (tests, development clusters) has no notice: the date may be published
// already passed, and is acted on in the next reconcile, never in the one
// that published it.
func MinNotice(grace time.Duration) time.Duration {
	return max(grace, 0)
}

// ceilSecond rounds t up to the second.
func ceilSecond(t time.Time) time.Time {
	s := t.Truncate(time.Second)
	if s.Before(t) {
		return s.Add(time.Second)
	}
	return s
}

// NextDeleteAfter is the date to publish: the latest of the previously
// published date prev, expiresAt plus the grace, and the first publication
// plus the minimum notice. publishedAt is when prev was first published
// (zero when unknown); without prev the date is first published now. The
// result is never earlier than prev.
func NextDeleteAfter(prev *metav1.Time, publishedAt, expiresAt time.Time, grace time.Duration, now time.Time) time.Time {
	at := DeleteAfter(expiresAt, grace)
	first := now
	if prev != nil {
		first = publishedAt
		if p := prev.Truncate(time.Second); p.After(at) {
			at = p
		}
	}
	if !first.IsZero() {
		if n := ceilSecond(first.Add(MinNotice(grace))); n.After(at) {
			at = n
		}
	}
	return at
}

// ExpiryStopAt is the stop date to publish for the pods of an expired
// reservation (status.podsStopAt, decision 65): NextDeleteAfter with the
// expiry stop delay in place of the grace (never earlier than prev, at
// least the delay after its first publication), and never later than the
// deletion date deleteAfter, when the deletion stops them anyway.
func ExpiryStopAt(prev *metav1.Time, publishedAt, expiresAt time.Time, delay time.Duration, deleteAfter, now time.Time) time.Time {
	at := NextDeleteAfter(prev, publishedAt, expiresAt, delay, now)
	if d := deleteAfter.Truncate(time.Second); d.Before(at) {
		return d
	}
	return at
}

// ReleaseStopAt is the stop date a release publishes for the pods still
// using the claim (decision 65): the release delay from now, rounded up to
// the second, unless a stop date or a deletion date already published
// comes sooner (an expired reservation's, one deleted at its deletion
// date, a Reclaim now).
func ReleaseStopAt(ga *v1alpha1.GPUReservation, delay time.Duration, now time.Time) time.Time {
	at := ceilSecond(now.Add(max(delay, 0)))
	for _, p := range []*metav1.Time{ga.Status.PodsStopAt, ga.Status.DeleteAfter} {
		if p != nil && p.Before(&metav1.Time{Time: at}) {
			at = p.Truncate(time.Second)
		}
	}
	return at
}

// StopWarningLead is how long before a stop date the users are warned:
// half the stop delay, at most a day, as before an idle release. No delay,
// no warning.
func StopWarningLead(delay time.Duration) time.Duration {
	return min(usage.MaxReleaseLead, max(delay, 0)/2)
}

// releaseStopDelay and expiryStopDelay return --release-stop-delay and
// --expiry-stop-delay; a reconciler built without
// NewGPUReservationReconciler (unit tests) has the defaults.
func (r *GPUReservationReconciler) releaseStopDelay() time.Duration {
	if r.releaseDelay == nil {
		return DefaultReleaseStopDelay
	}
	return time.Duration(r.releaseDelay.Load())
}

func (r *GPUReservationReconciler) expiryStopDelay() time.Duration {
	if r.expiryDelay == nil {
		return DefaultExpiryStopDelay
	}
	return time.Duration(r.expiryDelay.Load())
}

// setStopDelays changes both stop delays at run time (tests).
func (r *GPUReservationReconciler) setStopDelays(release, expiry time.Duration) {
	if r.releaseDelay == nil {
		r.releaseDelay, r.expiryDelay = &atomic.Int64{}, &atomic.Int64{}
	}
	r.releaseDelay.Store(int64(release))
	r.expiryDelay.Store(int64(expiry))
}

// expiryGrace returns --expiry-grace. A reconciler built without
// NewGPUReservationReconciler (unit tests) has the default.
func (r *GPUReservationReconciler) expiryGrace() time.Duration {
	if r.grace == nil {
		return DefaultExpiryGrace
	}
	return time.Duration(r.grace.Load())
}

// setExpiryGrace changes --expiry-grace at run time. The suite uses it to
// test deletions without waiting three days.
func (r *GPUReservationReconciler) setExpiryGrace(d time.Duration) {
	r.grace.Store(int64(d))
}

// nextDeleteAfter is the deletion date of an expired assignment
// (NextDeleteAfter). Its previous date was first published when its Expired
// condition turned true, in the same status write. A reservation released
// for inactivity is deleted at its release date, with no grace added: the
// warning before it was the notice (O1); a date already published later
// stays, and with status.usage cleared (the source switched off) the stored
// date alone stands: never the expiry plus the grace.
func (r *GPUReservationReconciler) nextDeleteAfter(ga *v1alpha1.GPUReservation, now time.Time) time.Time {
	if isIdleReleased(ga) {
		var at time.Time
		if u := ga.Status.Usage; u != nil && u.ReleaseAt != nil {
			at = u.ReleaseAt.Truncate(time.Second)
		}
		if p := ga.Status.DeleteAfter; p != nil && p.After(at) {
			at = p.Truncate(time.Second)
		}
		if at.IsZero() {
			at = ceilSecond(now) // neither date is known: the release happened, act on it
		}
		return at
	}
	var publishedAt time.Time
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired); c != nil && c.Status == metav1.ConditionTrue {
		// As the API stores it, so the date read back does not move.
		publishedAt = c.LastTransitionTime.Truncate(time.Second)
	}
	return NextDeleteAfter(ga.Status.DeleteAfter, publishedAt, ga.Status.ExpiresAt.Time, r.expiryGrace(), now)
}

// nextPodsStopAt is the stop date of the pods of an expired assignment
// (ExpiryStopAt) whose deletion date is deleteAfter. Its previous date was
// first published with the deletion date, when its Expired condition
// turned true.
func (r *GPUReservationReconciler) nextPodsStopAt(ga *v1alpha1.GPUReservation, deleteAfter, now time.Time) time.Time {
	var publishedAt time.Time
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired); c != nil && c.Status == metav1.ConditionTrue {
		publishedAt = c.LastTransitionTime.Truncate(time.Second)
	}
	return ExpiryStopAt(ga.Status.PodsStopAt, publishedAt, ga.Status.ExpiresAt.Time, r.expiryStopDelay(), deleteAfter, now)
}

// expiryStopDue reports whether the pods of an assignment that is not
// being deleted are stopped at now: it is expired and its stop date has
// passed before its deletion date (at the deletion date, the release that
// follows the deletion stops them).
func expiryStopDue(ga *v1alpha1.GPUReservation, now time.Time) bool {
	at := ga.Status.PodsStopAt
	return ga.Status.Phase == v1alpha1.PhaseExpired && at != nil && !now.Before(at.Time) &&
		(ga.Status.DeleteAfter == nil || at.Before(ga.Status.DeleteAfter))
}

// expiryStop stops, past the stop date of an expired assignment that is not
// deleted yet, the pods that still use its claim (decision 65), and warns
// the users a lead before it (warnBeforeStop). The claim stays: the
// assignment is renewable until its deletion date, and a pod that takes
// the claim after the stop date is stopped in turn. stored is the stop date
// as this reconcile read it: a date this reconcile set or moved is acted on
// only once read back. It returns when to look again (zero: no date).
func (r *GPUReservationReconciler) expiryStop(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim,
	stored *metav1.Time, now time.Time) time.Duration {
	at := ga.Status.PodsStopAt
	if at == nil || ga.Status.Phase != v1alpha1.PhaseExpired {
		return 0
	}
	wait := r.warnBeforeStop(ga, min(r.expiryStopDelay(), r.expiryGrace()), now)
	if d := at.Sub(now); d > 0 {
		timer := newRequeue()
		timer.at(d)
		timer.at(wait)
		timer.at(recordExpiryNotice(&ga.Status, r.teamPublisher.Settings(), now))
		return timer.after
	}
	if !stored.Equal(at) {
		return publishedRequeue
	}
	if claim == nil || len(ga.Status.Consumers) == 0 || !expiryStopDue(ga, now) {
		return 0
	}
	// As deleteExpired's preconditions: only the version this reconcile
	// read, checked against the API server, so a renewal written since wins.
	var fresh v1alpha1.GPUReservation
	if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(ga), &fresh); err != nil {
		logf.FromContext(ctx).V(1).Info("read the assignment before the expiry stop failed; trying again",
			"assignment", ga.Name, "namespace", ga.Namespace, "error", err.Error())
		return conflictRequeue
	}
	if fresh.UID != ga.UID || fresh.ResourceVersion != ga.ResourceVersion {
		return conflictRequeue
	}
	recordExpiryNotice(&ga.Status, r.teamPublisher.Settings(), now)
	res, _, _ := r.stopConsumers(ctx, ga, claim, "", ga.Status.Consumers, at.Time)
	return res.RequeueAfter
}

// warnBeforeStop warns, once, a lead before status.podsStopAt
// (StopWarningLead of delay), that the pods still using the claim are
// stopped then: condition PodsStopWarning True and a Warning event when it
// turns so. Only while pods use the claim, and only before the date. It
// returns how long until the warning is due, zero when there is none to
// wait for.
func (r *GPUReservationReconciler) warnBeforeStop(ga *v1alpha1.GPUReservation, delay time.Duration, now time.Time) time.Duration {
	at := ga.Status.PodsStopAt
	lead := StopWarningLead(delay)
	if at == nil || lead <= 0 || len(ga.Status.Consumers) == 0 || !now.Before(at.Time) {
		return 0
	}
	if wait := at.Add(-lead).Sub(now); wait > 0 {
		return wait
	}
	msg := fmt.Sprintf("the pods still using claim %s are stopped at %s unless they stop first", ClaimName(ga.Name), at.UTC().Format(time.RFC3339))
	if ga.DeletionTimestamp.IsZero() && ga.Status.DeleteAfter != nil {
		// A renewal cancels the stop and the deletion.
		msg = "unless renewed, " + msg + fmt.Sprintf("; the reservation stays, counted in the team's quota until its deletion at %s",
			ga.Status.DeleteAfter.UTC().Format(time.RFC3339))
	} else {
		msg += "; the slice stays counted in the team's quota until then"
	}
	warned := meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionPodsStopWarning)
	setCondition(ga, v1alpha1.ConditionPodsStopWarning, metav1.ConditionTrue, v1alpha1.ReasonStopSoon, msg)
	if !warned {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventPodsStopSoon, msg)
	}
	return 0
}

// publishedDate returns the stored date of the assignment as this reconcile
// read it (orig) when this reconcile leaves it unchanged (ga), and whether
// it has passed at now. A date this reconcile set or moved, or none, is not
// returned: it is acted on only once read back.
func publishedDate(orig, ga *v1alpha1.GPUReservation, now time.Time) (time.Time, bool) {
	stored, cur := orig.Status.DeleteAfter, ga.Status.DeleteAfter
	if stored == nil || cur == nil || !stored.Equal(cur) {
		return time.Time{}, false
	}
	return stored.Time, !now.Before(stored.Time)
}

// dueForDeletion reports whether the controller deletes the assignment now:
// it is flagged Expired and the deletion date it had when this reconcile
// read it, unchanged by this reconcile, has passed.
func dueForDeletion(orig, ga *v1alpha1.GPUReservation, now time.Time) bool {
	if ga.Status.Phase != v1alpha1.PhaseExpired || !meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionExpired) {
		return false
	}
	_, due := publishedDate(orig, ga, now)
	return due
}

// deletionRequeue is when to look again at an expired assignment for its
// deletion date: at the date, or shortly when this reconcile published a
// date that has already passed. Zero when there is none to wait for.
func deletionRequeue(orig, ga *v1alpha1.GPUReservation, now time.Time) time.Duration {
	if ga.Status.DeleteAfter == nil || ga.Status.Phase != v1alpha1.PhaseExpired {
		return 0
	}
	if d := ga.Status.DeleteAfter.Sub(now); d > 0 {
		return d
	}
	if _, due := publishedDate(orig, ga, now); !due {
		return publishedRequeue
	}
	return 0
}

// deleteExpired deletes an assignment whose deletion date has passed, once
// its Expired status is stored. The preconditions are the object and the
// version this reconcile wrote or read: a renewal made in between changes
// the version, the delete fails, and the next reconcile looks again.
// controller-restrictions-assignments admits the delete only for an
// assignment stored as Expired with a deletion date.
func (r *GPUReservationReconciler) deleteExpired(ctx context.Context, ga *v1alpha1.GPUReservation) (ctrl.Result, error) {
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
	at := ga.Status.DeleteAfter.UTC().Format(time.RFC3339)
	if isIdleReleased(ga) {
		r.actionEvent(ga, corev1.EventTypeNormal, eventDeletedAfterIdleRelease,
			"the reservation was released for inactivity at %s and deleted; the pods that still use claim %s are stopped, then the claim is released",
			at, ga.Status.ClaimName)
		idleReleased.WithLabelValues(ga.Spec.Pool).Inc()
		logf.FromContext(ctx).Info("deleted a reservation released for inactivity", "assignment", ga.Name, "namespace", ga.Namespace,
			"deleteAfter", at)
		return ctrl.Result{}, nil
	}
	if heldDevice(ga) {
		r.actionEvent(ga, corev1.EventTypeNormal, eventDeletedAfterExpiry,
			"the reservation expired at %s and was deleted at its deletion date %s; the pods that still use claim %s are stopped, then the claim is released",
			expiryText(ga), at, ga.Status.ClaimName)
	} else {
		r.actionEvent(ga, corev1.EventTypeNormal, eventDeletedAfterExpiry,
			"the reservation expired at %s and was deleted at its deletion date %s", expiryText(ga), at)
	}
	expiryDeleted.WithLabelValues(ga.Spec.Pool).Inc()
	logf.FromContext(ctx).Info("deleted expired assignment", "assignment", ga.Name, "namespace", ga.Namespace,
		"expiresAt", expiryText(ga), "deleteAfter", at)
	return ctrl.Result{}, nil
}

// actionEvent records an event of an action already taken: it is emitted
// even when the status write of the reconcile fails (eventBuffer.actionf).
func (r *GPUReservationReconciler) actionEvent(obj runtime.Object, eventType, reason, format string, args ...any) {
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

// isAllocationPod reports whether pod is the assignment's own allocation
// pod: controlled by it and labelled opengpuaas.io/role=allocation, a label
// allocation-pod-write-protection lets no one but the controller set or
// remove. An owner reference alone is not enough: whoever creates a pod
// writes its owner references (F9).
func isAllocationPod(pod *corev1.Pod, ga *v1alpha1.GPUReservation) bool {
	return pod.Labels[LabelRole] == RoleAllocation && metav1.IsControlledBy(pod, ga)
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

// ownerNote says, for a pod made by a controller, what becomes of its
// replacement: gpureservation-ended-claim refuses it while the reservation
// has ended, so the owner shows FailedCreate (decision 68). On a release
// (deleting) a replacement made anyway cannot start without the claim; at
// an expiry's stop date the claim stays, so one made anyway (the policy not
// installed) takes it and is stopped in turn, within a minute
// (stopConsumers' pace), until the reservation is renewed (decision 65).
func ownerNote(pod *corev1.Pod, deleting bool) string {
	ref := metav1.GetControllerOf(pod)
	if ref == nil {
		return ""
	}
	if !deleting {
		return fmt.Sprintf("; it is controlled by %s %s, which is left alone and shows FailedCreate while the reservation stays expired: "+
			"a replacement that takes the claim anyway is stopped too, within a minute; renew the reservation or scale it down", ref.Kind, ref.Name)
	}
	return fmt.Sprintf("; it is controlled by %s %s, which is left alone and shows FailedCreate while the reservation is released: "+
		"a replacement made anyway cannot start without the claim; create a new reservation or scale it down", ref.Kind, ref.Name)
}

// stopConsumers runs on the release of a deleted assignment whose stored
// stop date (status.deleteAfter) has passed while pods still use its claim.
// It keeps new pods off the claim where it can, deletes each consumer
// gracefully (the pod's terminationGracePeriodSeconds, capped by
// stopGracePeriod: a pod already stopping with a longer grace period is
// deleted again with the cap, announced by a ForcedStop event), and requeues until the
// pods are gone and releaseClaim has pruned their entries; releaseClaim then
// goes on as for any release. For an assignment that is not being deleted
// it does nothing, unless the assignment is expired and its own stop date
// has passed before its deletion date (expiryStopDue, decision 65): then it
// stops the pods and leaves the claim, which the assignment keeps until its
// deletion date, renewable; a pod made after that stop date is stopped at
// the paced re-check (stopRequeue), not as soon as it takes the claim.
//
// A consumer is a pod entry of the claim's reservedFor whose pod has the
// entry's UID and references the claim by name. The delete carries the UID
// as a precondition, so a pod made again under the same name is never
// deleted on the strength of its predecessor's entry. Owners (ReplicaSets,
// Jobs, StatefulSets) are not touched: gpureservation-ended-claim refuses
// their replacements while the reservation has ended (decision 68); one
// made anyway (the policy not installed) waits for a claim that is being
// deleted, then gone, or, past an expiry's stop date, is stopped in turn.
func (r *GPUReservationReconciler) stopConsumers(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim, allocUID types.UID, consumers []string, at time.Time) (ctrl.Result, bool, error) {
	log := logf.FromContext(ctx)
	now := time.Now()
	deleting := !ga.DeletionTimestamp.IsZero()
	if !deleting && !expiryStopDue(ga, now) {
		return ctrl.Result{}, false, nil
	}
	// The scheduler reserves a claim being deleted for no new pod, and the
	// delete-protection finalizer the scheduler adds at allocation keeps
	// the claim, allocated, until no pod uses it. Without that finalizer
	// the claim is not deleted before its pods are gone: a claim deleted
	// under running pods would free a device still in use. Then nothing
	// keeps a new pod off the claim: a replacement made by the owner of a
	// stopped pod may be reserved the claim and is stopped in turn.
	switch {
	case !deleting:
		// Expired, not deleted: the claim stays for a renewal.
	case !claim.DeletionTimestamp.IsZero():
	case controllerutil.ContainsFinalizer(claim, resourcev1.Finalizer):
		err := r.client.Delete(ctx, claim,
			client.PropagationPolicy(metav1.DeletePropagationBackground),
			client.Preconditions{UID: &claim.UID})
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, false, fmt.Errorf("delete claim %s: %w", claim.Name, err)
		}
		log.Info("deleted claim before stopping its pods", "claim", claim.Name, "namespace", claim.Namespace)
	default:
		log.Info("warning: the claim has no delete-protection finalizer, so it is not deleted before its pods stop and "+
			"new pods can still be reserved it; a replacement made by a stopped pod's owner may take it and is stopped in turn",
			"claim", claim.Name, "namespace", claim.Namespace, "finalizer", resourcev1.Finalizer, "assignment", ga.Name)
	}
	date := at.UTC().Format(time.RFC3339)
	// The longest grace period a stopped pod gets (F4), whatever its own. A
	// value below the minimum (none read) would be refused by
	// controller-restrictions-pods and stop nothing: the default applies.
	stopGrace := r.teamPublisher.Settings().StopGracePeriod
	if stopGrace < MinStopGracePeriod {
		stopGrace = DefaultStopGracePeriod
	}
	maxGrace := int64(stopGrace / time.Second)
	pace := stopRequeue(ga, at, now)
	wait := pace
	var errs []error
	var failed []string
	for _, ref := range podConsumers(claim.Status.ReservedFor, allocUID) {
		var pod corev1.Pod
		if err := r.apiReader.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: ref.Name}, &pod); err != nil {
			if !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("get pod %s: %w", ref.Name, err))
				failed = append(failed, ref.Name)
			}
			// Gone: the next reconcile prunes its entry (decision 46).
			continue
		}
		switch {
		case pod.UID != ref.UID:
			// Another pod under the name of a consumer that is gone.
			continue
		case isAllocationPod(&pod, ga):
			// The allocation pod: removeAllocationPod deletes it.
			continue
		case !podUsesClaim(&pod, claim.Name):
			log.Info("not stopping a pod listed in the claim's reservedFor that does not reference the claim", "pod", pod.Name, "namespace", pod.Namespace, "claim", claim.Name)
			continue
		case !pod.DeletionTimestamp.IsZero() && ptr.Deref(pod.DeletionGracePeriodSeconds, 0) <= maxGrace:
			// Stopping already, within the stop grace period.
			continue
		}
		// Past an expiry's stop date the claim stays, so an owner makes a
		// replacement that takes it at once. A pod made after the stop date
		// is stopped once it is as old as the re-check interval (5 s growing
		// to 1 min), not as soon as it appears: a Deployment is stopped about
		// once a minute, not once a second. Its stop is recorded on the pod
		// only; the assignment's first PodStopped said replacements are
		// stopped too, and a flood of them would starve the assignment's
		// other events in the recorder's spam filter.
		later := !deleting && pod.CreationTimestamp.After(at)
		if age := now.Sub(pod.CreationTimestamp.Time); later && age < pace {
			wait = min(wait, pace-age)
			continue
		}
		// A pod stopping already (its tenant deleted it) with a longer grace
		// period is deleted again with the cap, which the API server counts
		// from the start of its termination. A pod on no node or finished is
		// deleted at once whatever is asked (the policy's immediateAnyway):
		// no cap, no forced stop. That rule holds only for a first deletion:
		// a terminating pod is shortened only by a grace period given.
		terminating := !pod.DeletionTimestamp.IsZero()
		own := ptr.Deref(pod.Spec.TerminationGracePeriodSeconds, corev1.DefaultTerminationGracePeriodSeconds)
		if terminating {
			own = ptr.Deref(pod.DeletionGracePeriodSeconds, 0)
		}
		immediate := !terminating &&
			(pod.Spec.NodeName == "" || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed)
		uid := pod.UID
		opts := []client.DeleteOption{client.Preconditions{UID: &uid}}
		forced := !immediate && own > maxGrace
		if forced {
			opts = append(opts, client.GracePeriodSeconds(maxGrace))
		}
		err := r.client.Delete(ctx, &pod, opts...)
		switch {
		case apierrors.IsNotFound(err), apierrors.IsConflict(err):
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("stop pod %s: %w", pod.Name, err))
			failed = append(failed, pod.Name)
			continue
		}
		note := ownerNote(&pod, deleting)
		if !terminating {
			log.Info("stopped pod using the claim of an assignment past its stop date", "pod", pod.Name, "namespace", pod.Namespace, "claim", claim.Name,
				"assignment", ga.Name, "deleteAfter", date, "owner", strings.TrimPrefix(note, "; "))
			if !later {
				r.actionEvent(ga, corev1.EventTypeNormal, eventPodStopped,
					"stopped pod %s, which still used claim %s after the stop date %s%s", pod.Name, claim.Name, date, note)
			}
			r.actionEvent(&pod, corev1.EventTypeNormal, eventPodStopped,
				"stopped by the GPU portal: GPU reservation %s %s and its stop date %s has passed; this pod used its claim %s%s",
				ga.Name, endedNote(ga), date, claim.Name, note)
		}
		// Every deletion counts once, a capped re-deletion too; the forced
		// counter counts the capped ones among them.
		expiryPodsStopped.WithLabelValues(ga.Spec.Pool).Inc()
		if forced {
			log.Info("stopped pod with the stop grace period, shorter than its own", "pod", pod.Name, "namespace", pod.Namespace,
				"assignment", ga.Name, "gracePeriodSeconds", maxGrace, "ownGracePeriodSeconds", own)
			if !later {
				r.actionEvent(ga, corev1.EventTypeWarning, eventForcedStop,
					"stopped pod %s with at most %ds of grace, counted from when its termination began, instead of its own %ds: "+
						"stopGracePeriod bounds how long a pod keeps claim %s after the stop date %s",
					pod.Name, maxGrace, own, claim.Name, date)
			}
			r.actionEvent(&pod, corev1.EventTypeWarning, eventForcedStop,
				"stopped by the GPU portal with at most %ds of grace, counted from when this pod's termination began, instead of its own %ds: "+
					"GPU reservation %s %s and its stop date %s has passed",
				maxGrace, own, ga.Name, endedNote(ga), date)
			expiryPodsForceStopped.WithLabelValues(ga.Spec.Pool).Inc()
		}
	}
	if deleting {
		setCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonStoppingPods,
			fmt.Sprintf("the stop date %s has passed: stopping the pods that use claim %s (%s), each within its termination grace period, at most %ds",
				date, claim.Name, strings.Join(consumers, ", "), maxGrace))
	}
	// An error returned with the requeue would make controller-runtime drop
	// the requeue and back off to 1000 s: log the failures, keep the pacing.
	if err := errors.Join(errs...); err != nil {
		log.Error(err, "stop pods using the claim of a deleted assignment; trying again",
			"assignment", ga.Name, "namespace", ga.Namespace, "claim", claim.Name, "retryIn", wait.String())
		// Returning nil hides the failure from controller-runtime's error
		// metrics; the event keeps it visible, and the same text repeats into one counted event.
		r.recorder.Eventf(ga, corev1.EventTypeWarning, eventPodStopFailed,
			"cannot stop pods %s that use claim %s, trying again: %v", strings.Join(failed, ", "), claim.Name, err)
	}
	return ctrl.Result{RequeueAfter: wait}, false, nil
}

// endedNote says how the assignment ended, for the event on a stopped pod.
func endedNote(ga *v1alpha1.GPUReservation) string {
	if isIdleReleased(ga) {
		return "was released for inactivity"
	}
	if ga.DeletionTimestamp.IsZero() {
		// Stopped at an expiry's stop date (decision 65): not deleted yet.
		return "expired at " + expiryText(ga)
	}
	if ga.Status.ExpiresAt != nil && !ga.Status.ExpiresAt.After(ga.DeletionTimestamp.Time) {
		return "expired at " + ga.Status.ExpiresAt.UTC().Format(time.RFC3339) + " and was deleted"
	}
	return "was deleted"
}

// stopRequeue backs off while stopped pods terminate: a quarter of the time
// since the stop began (the later of the deletion date and the
// assignment's deletion), between minStopRequeue and maxStopRequeue.
func stopRequeue(ga *v1alpha1.GPUReservation, at, now time.Time) time.Duration {
	start := at
	if ga.DeletionTimestamp != nil && ga.DeletionTimestamp.After(start) {
		start = ga.DeletionTimestamp.Time
	}
	return min(max(now.Sub(start)/4, minStopRequeue), maxStopRequeue)
}
