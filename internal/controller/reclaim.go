package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// "Reclaim now" (docs/architecture.md, section 5, "Withdrawn access", point
// 5): an administrator's explicit, confirmed action, the one exception to
// "nothing running is ever stopped by a rule change". The portal (or oc
// annotate) writes v1alpha1.AnnotationReclaim on the reservation, then
// deletes it. On the release, the stop date becomes now: the pods that use
// the claim are stopped at once by stopConsumers, as at any stop date, and
// the release goes on as for any deletion. Two documented exceptions to the
// published-date rules of expiry.go: the date moves earlier, and closer than
// the grace. It is still acted on only by the reconcile after the one that
// stored it. The controller never writes the annotation; who reclaimed is
// named by the portal's AdminReclaimed event, never read from it. What the
// controller applied is recorded in the condition Reclaimed, which the end
// reason and the portal's notice follow: the annotation alone changes
// neither.

// eventReclaimed: the controller moved the stop date of a reclaimed
// reservation to now (Warning, on the reservation).
const eventReclaimed = "Reclaimed"

// MaxReclaimReason bounds the reason of a reclaim, in characters.
const MaxReclaimReason = 200

// reclaimWindow is how long before the deletion a mark may have been
// written and still count: a mark left on a live reservation (a delete that
// failed, oc annotate alone, a manifest applied again) does not stop the
// pods of a later deletion. A mark written after the deletion counts.
const reclaimWindow = 10 * time.Minute

// reclaimClockSkew is how far past the controller's clock a mark may be
// dated and still count: the portal dates it from its own node's clock, which
// NTP keeps within seconds of the controller's; 2 minutes is ample margin.
const reclaimClockSkew = 2 * time.Minute

// Reclaim is the value of the annotation: when and why.
type Reclaim struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

// InvisibleRune is a control or formatting character: the C0 and C1
// controls, zero width and direction marks, and the line and paragraph
// separators. Text a person reads elsewhere refuses them (the portal's forms,
// the reclaim reason).
func InvisibleRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == 0x2028 || r == 0x2029
}

// CheckReclaimReason accepts one line of 1 to MaxReclaimReason characters
// that is not blank and has no invisible character (InvisibleRune).
func CheckReclaimReason(reason string) error {
	switch n := utf8.RuneCountInString(reason); {
	case strings.TrimSpace(reason) == "":
		return errors.New("the reason is empty")
	case !utf8.ValidString(reason):
		return errors.New("the reason is not valid text")
	case n > MaxReclaimReason:
		return fmt.Errorf("the reason is longer than %d characters", MaxReclaimReason)
	case strings.ContainsFunc(reason, InvisibleRune):
		return errors.New("the reason has a control or invisible formatting character")
	}
	return nil
}

// ParseReclaim reads an annotation value strictly: one JSON object with a
// time and a valid reason, and nothing else. (encoding/json matches the keys
// without regard to case: "AT" reads as "at"; harmless.)
func ParseReclaim(value string) (Reclaim, error) {
	dec := json.NewDecoder(strings.NewReader(value))
	dec.DisallowUnknownFields()
	var rc Reclaim
	if err := dec.Decode(&rc); err != nil {
		return Reclaim{}, fmt.Errorf("reclaim annotation: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Reclaim{}, errors.New("reclaim annotation: data after the object")
	}
	if rc.At.IsZero() {
		return Reclaim{}, errors.New("reclaim annotation: no time")
	}
	if err := CheckReclaimReason(rc.Reason); err != nil {
		return Reclaim{}, fmt.Errorf("reclaim annotation: %w", err)
	}
	return rc, nil
}

// ReclaimValue is the annotation value of a reclaim at at, to the second,
// for reason.
func ReclaimValue(at time.Time, reason string) (string, error) {
	if err := CheckReclaimReason(reason); err != nil {
		return "", err
	}
	b, err := json.Marshal(Reclaim{At: at.UTC().Truncate(time.Second), Reason: reason})
	return string(b), err
}

// reclaimOf returns the reclaim of the deleted reservation ga at now; ok is
// false without one, or with one that does not count (err): a value that
// does not parse, one written more than reclaimWindow before the deletion,
// or one dated more than reclaimClockSkew after now (audit M1: a mark dated
// in the future would count for any later deletion). The bound is now, not
// the deletion: the portal marks a reservation already being deleted too.
func reclaimOf(ga *v1alpha1.GPUReservation, now time.Time) (rc Reclaim, ok bool, err error) {
	value, found := ga.Annotations[v1alpha1.AnnotationReclaim]
	if !found {
		return Reclaim{}, false, nil
	}
	if rc, err = ParseReclaim(value); err != nil {
		return Reclaim{}, false, err
	}
	if rc.At.Before(ga.DeletionTimestamp.Add(-reclaimWindow)) {
		return Reclaim{}, false, fmt.Errorf("reclaim annotation: written at %s, more than %s before the deletion at %s",
			rc.At.UTC().Format(time.RFC3339), reclaimWindow, ga.DeletionTimestamp.UTC().Format(time.RFC3339))
	}
	if rc.At.After(now.Add(reclaimClockSkew)) {
		return Reclaim{}, false, fmt.Errorf("reclaim annotation: dated %s, more than %s after now (%s)",
			rc.At.UTC().Format(time.RFC3339), reclaimClockSkew, now.UTC().Format(time.RFC3339))
	}
	return rc, true, nil
}

// reclaimApplied tells whether the controller applied a reclaim to ga.
func reclaimApplied(ga *v1alpha1.GPUReservation) bool {
	return meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReclaimed)
}

// markReclaimed applies the reclaim of a deleted reservation once: the
// condition Reclaimed ("Reclaimed now: <reason>"), the Warning event and the
// metric. It runs at the start of every release reconcile, so the reclaim
// counts however the release goes on: pods to stop, none, a stop date
// already passed, or a claim already gone (decision 46; before it, a
// reservation without live pods was released without the condition and
// its record ended Deleted). A mark that does not count (malformed, stale,
// or dated in the future) is ignored with a log line: the usual stop date
// applies.
func (r *GPUReservationReconciler) markReclaimed(ctx context.Context, ga *v1alpha1.GPUReservation) {
	if ga.DeletionTimestamp.IsZero() || reclaimApplied(ga) {
		return
	}
	rc, ok, err := reclaimOf(ga, time.Now())
	if err != nil {
		// Logged once per release, not at every poll of the wait.
		if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReleased); c == nil ||
			(c.Reason != v1alpha1.ReasonClaimInUse && c.Reason != v1alpha1.ReasonStoppingPods) {
			logf.FromContext(ctx).Info("ignoring a reclaim annotation that does not count: the pods are stopped at the usual stop date",
				"reservation", ga.Name, "namespace", ga.Namespace, "error", err.Error())
		}
		return
	}
	if !ok {
		return
	}
	note := "Reclaimed now: " + rc.Reason
	setCondition(ga, v1alpha1.ConditionReclaimed, metav1.ConditionTrue, v1alpha1.ReasonReclaimed, note)
	r.recorder.Event(ga, corev1.EventTypeWarning, eventReclaimed, note+"; the reservation is released now, and any pod that still uses its claim is stopped")
	pool := ga.Spec.Pool
	r.count(func() { reclaims.WithLabelValues(pool).Inc() })
	logf.FromContext(ctx).Info("reservation reclaimed", "reservation", ga.Name, "namespace", ga.Namespace, "reason", rc.Reason)
}

// reclaimNow moves the stop date of a deleted reservation the controller
// reclaimed (markReclaimed), whose claim live pods use, to now when it is
// later, and reports whether it did: the date is stored by this reconcile
// and acted on by the next. A date already passed is left: the release acts
// on it.
func (r *GPUReservationReconciler) reclaimNow(ctx context.Context, ga *v1alpha1.GPUReservation, claimName string, consumers []string, now time.Time) bool {
	if ga.DeletionTimestamp.IsZero() || !reclaimApplied(ga) {
		return false
	}
	at := now.Truncate(time.Second)
	if ga.Status.DeleteAfter != nil && !ga.Status.DeleteAfter.After(at) {
		return false
	}
	ga.Status.DeleteAfter = &metav1.Time{Time: at}
	ga.Status.PodsStopAt = &metav1.Time{Time: at}
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReclaimed)
	msg := fmt.Sprintf("%s; the controller stops pods %s, which use claim %s, now", c.Message, strings.Join(consumers, ", "), claimName)
	setCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonReclaimed, msg)
	logf.FromContext(ctx).Info("reservation reclaimed: stopping its pods now", "reservation", ga.Name, "namespace", ga.Namespace,
		"claim", claimName, "pods", consumers)
	return true
}
