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
// named by the portal's AdminReclaimed event, never read from it.

// eventReclaimed: the controller moved the stop date of a reclaimed
// reservation to now (Warning, on the reservation).
const eventReclaimed = "Reclaimed"

// MaxReclaimReason bounds the reason of a reclaim, in characters.
const MaxReclaimReason = 200

// Reclaim is the value of the annotation: when and why.
type Reclaim struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

// CheckReclaimReason accepts one line of 1 to MaxReclaimReason characters
// that is not blank and has no control character.
func CheckReclaimReason(reason string) error {
	switch n := utf8.RuneCountInString(reason); {
	case strings.TrimSpace(reason) == "":
		return errors.New("the reason is empty")
	case !utf8.ValidString(reason):
		return errors.New("the reason is not valid text")
	case n > MaxReclaimReason:
		return fmt.Errorf("the reason is longer than %d characters", MaxReclaimReason)
	case strings.IndexFunc(reason, unicode.IsControl) >= 0:
		return errors.New("the reason is not one line")
	}
	return nil
}

// ParseReclaim reads an annotation value strictly: one JSON object with a
// time and a valid reason, and nothing else.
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

// reclaimOf returns the reclaim of ga; ok is false without one, or with a
// value that does not parse (err).
func reclaimOf(ga *v1alpha1.GPUReservation) (rc Reclaim, ok bool, err error) {
	value, found := ga.Annotations[v1alpha1.AnnotationReclaim]
	if !found {
		return Reclaim{}, false, nil
	}
	rc, err = ParseReclaim(value)
	return rc, err == nil, err
}

// reclaimNow moves the stop date of a deleted, reclaimed reservation whose
// claim pods use to now, when it is later, and reports whether it did: the
// date is stored by this reconcile and acted on by the next. A date already
// passed is left (the release acts on it), so the condition, the event and
// the metric come once. A malformed annotation is ignored: the usual stop
// date applies.
func (r *GPUReservationReconciler) reclaimNow(ctx context.Context, ga *v1alpha1.GPUReservation, claimName string, consumers []string, now time.Time) bool {
	if ga.DeletionTimestamp.IsZero() {
		return false
	}
	rc, ok, err := reclaimOf(ga)
	if err != nil {
		// Logged once per release, not at every poll of the wait.
		if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReleased); c == nil ||
			(c.Reason != v1alpha1.ReasonClaimInUse && c.Reason != v1alpha1.ReasonStoppingPods) {
			logf.FromContext(ctx).Info("ignoring an unreadable reclaim annotation: the pods are stopped at the usual stop date",
				"reservation", ga.Name, "namespace", ga.Namespace, "error", err.Error())
		}
		return false
	}
	at := now.Truncate(time.Second)
	if !ok || (ga.Status.DeleteAfter != nil && !ga.Status.DeleteAfter.After(at)) {
		return false
	}
	ga.Status.DeleteAfter = &metav1.Time{Time: at}
	msg := fmt.Sprintf("reclaimed by an administrator: %s; the controller stops pods %s, which use claim %s, now",
		rc.Reason, strings.Join(consumers, ", "), claimName)
	setCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonReclaimed, msg)
	r.recorder.Event(ga, corev1.EventTypeWarning, eventReclaimed, msg)
	pool := ga.Spec.Pool
	r.count(func() { reclaims.WithLabelValues(pool).Inc() })
	logf.FromContext(ctx).Info("reservation reclaimed: stopping its pods now", "reservation", ga.Name, "namespace", ga.Namespace,
		"claim", claimName, "pods", consumers, "reason", rc.Reason)
	return true
}
