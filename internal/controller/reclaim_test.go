package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// Reclaim now (reclaim.go): the annotation, the stop date it moves, the
// event, the metric and the end reason.

// withReason is an annotation value with reason, its invisible characters
// escaped (strconv.Quote writes \uXXXX, which JSON reads).
func withReason(reason string) string {
	return `{"at":"2026-12-04T10:00:00Z","reason":` + strconv.Quote(reason) + `}`
}

func TestParseReclaim(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", MaxReclaimReason)
	for _, tc := range []struct {
		name, value string
		ok          bool
	}{
		{"valid", `{"at":"2026-12-04T10:00:00Z","reason":"card needed for an urgent job"}`, true},
		{"reason at the bound", `{"at":"2026-12-04T10:00:00Z","reason":"` + long + `"}`, true},
		{"reason over the bound", `{"at":"2026-12-04T10:00:00Z","reason":"` + long + `x"}`, false},
		{"no reason", `{"at":"2026-12-04T10:00:00Z"}`, false},
		{"blank reason", `{"at":"2026-12-04T10:00:00Z","reason":"   "}`, false},
		{"newline in the reason", `{"at":"2026-12-04T10:00:00Z","reason":"a\nb"}`, false},
		{"zero-width character", withReason("a" + string(rune(0x200b)) + "b"), false},
		{"bidi override", withReason("a" + string(rune(0x202e)) + "b"), false},
		{"line separator", withReason("a" + string(rune(0x2028)) + "b"), false},
		{"no time", `{"reason":"r"}`, false},
		{"bad time", `{"at":"yesterday","reason":"r"}`, false},
		{"unknown field", `{"at":"2026-12-04T10:00:00Z","reason":"r","by":"someone"}`, false},
		{"trailing data", `{"at":"2026-12-04T10:00:00Z","reason":"r"} {}`, false},
		{"not JSON", `now`, false},
		{"empty", ``, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rc, err := ParseReclaim(tc.value)
			if (err == nil) != tc.ok {
				t.Fatalf("ParseReclaim(%q) = %+v, %v; want ok %v", tc.value, rc, err, tc.ok)
			}
			if tc.ok && (rc.At.IsZero() || rc.Reason == "") {
				t.Errorf("ParseReclaim(%q) = %+v", tc.value, rc)
			}
		})
	}
	// ReclaimValue writes what ParseReclaim reads, and refuses a bad reason.
	at := time.Date(2026, 12, 4, 10, 0, 0, 500, time.UTC)
	v, err := ReclaimValue(at, "urgent job")
	if err != nil {
		t.Fatal(err)
	}
	if rc, err := ParseReclaim(v); err != nil || !rc.At.Equal(at.Truncate(time.Second)) || rc.Reason != "urgent job" {
		t.Errorf("round trip of %s: %+v, %v", v, rc, err)
	}
	if _, err := ReclaimValue(at, ""); err == nil {
		t.Error("ReclaimValue accepted an empty reason")
	}
}

// reclaimed is a deleted reservation of pool, used by pods, annotated with
// value ("" for none).
func reclaimed(pool, value string, now time.Time) *v1alpha1.GPUReservation {
	ga := expiredAssignment(now.Add(20 * 24 * time.Hour))
	ga.Spec.Pool = pool
	ga.DeletionTimestamp = &metav1.Time{Time: now}
	if value != "" {
		ga.Annotations = map[string]string{v1alpha1.AnnotationReclaim: value}
	}
	return ga
}

// releaseAsRelease runs what release does with a claim the assignment
// controls: the reclaim applied first (markReclaimed), then releaseClaim.
func releaseAsRelease(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim) (ctrl.Result, bool, error) {
	r.markReclaimed(context.Background(), ga)
	return r.releaseClaim(context.Background(), ga, claim, "")
}

func reclaimEvents(rec *record.FakeRecorder) int {
	n := 0
	for {
		select {
		case e := <-rec.Events:
			if strings.Contains(e, eventReclaimed+" ") {
				n++
			}
		default:
			return n
		}
	}
}

// TestReclaimStopDate: a reclaimed reservation's stop date is now, not its
// end date plus the grace; it is stored, acted on by the next reconcile, and
// the event and the metric come once. A date already passed is not moved; a
// malformed annotation is ignored (the usual date).
func TestReclaimStopDate(t *testing.T) {
	// The controller reads the clock itself, after the test did, and stores
	// whole seconds: a date is "now" when it is not after the clock of the
	// moment, never compared with a clock read before the call.
	isNow := func(at *metav1.Time) bool { return !at.After(time.Now()) }
	claim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "gpur-a", Namespace: "ns"},
		Status: resourcev1.ResourceClaimStatus{
			Allocation:  &resourcev1.AllocationResult{},
			ReservedFor: []resourcev1.ResourceClaimConsumerReference{podEntry("web", "w")},
		},
	}
	valid, err := ReclaimValue(time.Now(), "urgent job")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("reclaimed", func(t *testing.T) {
		r := newGraceReconciler(DefaultExpiryGrace)
		// The second reconcile reads a pod that is not the consumer: no API write.
		r.apiReader = stubReader{pod: corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web", UID: "another"}}}
		before := counterValue(t, reclaims, "reclaim-pool")
		now := time.Now()
		ga := reclaimed("reclaim-pool", valid, now)
		res, done, err := releaseAsRelease(r, ga, claim.DeepCopy())
		if err != nil || done {
			t.Fatalf("releaseClaim: done=%v err=%v", done, err)
		}
		if ga.Status.DeleteAfter == nil || !isNow(ga.Status.DeleteAfter) || now.Sub(ga.Status.DeleteAfter.Time) > time.Second {
			t.Fatalf("stop date %v, want now %s", ga.Status.DeleteAfter, now)
		}
		if res.RequeueAfter != publishedRequeue {
			t.Errorf("RequeueAfter = %s, want %s: the next reconcile acts on the date", res.RequeueAfter, publishedRequeue)
		}
		c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReleased)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.ReasonReclaimed ||
			!strings.Contains(c.Message, "Reclaimed now: urgent job") || !strings.Contains(c.Message, "web") {
			t.Errorf("Released condition %+v", c)
		}
		if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReclaimed); c == nil || c.Status != metav1.ConditionTrue ||
			c.Reason != v1alpha1.ReasonReclaimed || c.Message != "Reclaimed now: urgent job" {
			t.Errorf("Reclaimed condition %+v", c)
		}
		rec := r.recorder.(*record.FakeRecorder)
		if n := reclaimEvents(rec); n != 1 {
			t.Errorf("%d Reclaimed events, want 1", n)
		}
		if got := counterValue(t, reclaims, "reclaim-pool") - before; got != 1 {
			t.Errorf("reclaims counted %v, want 1", got)
		}
		// The next reconcile reads the date back and stops the pods; the date,
		// the event and the metric stay as they are.
		stored := *ga.Status.DeleteAfter
		time.Sleep(time.Second)
		if _, _, err := releaseAsRelease(r, ga, claim.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		if !ga.Status.DeleteAfter.Equal(&stored) || !hasCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonStoppingPods) {
			t.Errorf("second reconcile: date %v (stored %v), conditions %+v", ga.Status.DeleteAfter, stored, ga.Status.Conditions)
		}
		if n := reclaimEvents(rec); n != 0 {
			t.Errorf("%d more Reclaimed events, want 0", n)
		}
		if got := counterValue(t, reclaims, "reclaim-pool") - before; got != 1 {
			t.Errorf("reclaims counted %v after the second reconcile, want 1", got)
		}
	})

	t.Run("a later stored date moves to now", func(t *testing.T) {
		r := newGraceReconciler(DefaultExpiryGrace)
		now := time.Now()
		ga := reclaimed("reclaim-later", valid, now)
		later := metav1.NewTime(now.Add(DefaultExpiryGrace).Truncate(time.Second))
		ga.Status.DeleteAfter = &later
		if _, _, err := releaseAsRelease(r, ga, claim.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		if !isNow(ga.Status.DeleteAfter) {
			t.Errorf("stop date %s, want moved to now", ga.Status.DeleteAfter)
		}
	})

	// The reclaim is still applied (decision 46): the record ends Reclaimed.
	t.Run("a passed date is not moved", func(t *testing.T) {
		r := newGraceReconciler(DefaultExpiryGrace)
		r.apiReader = stubReader{pod: corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web", UID: "another"}}}
		now := time.Now()
		ga := reclaimed("reclaim-passed", valid, now)
		past := metav1.NewTime(now.Add(-time.Hour).Truncate(time.Second))
		ga.Status.DeleteAfter = &past
		if _, _, err := releaseAsRelease(r, ga, claim.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		if !ga.Status.DeleteAfter.Equal(&past) || reclaimEvents(r.recorder.(*record.FakeRecorder)) != 1 ||
			!meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReclaimed) {
			t.Errorf("stop date %s, want %s kept, with the reclaim applied once", ga.Status.DeleteAfter, past)
		}
	})

	t.Run("malformed annotation", func(t *testing.T) {
		r := newGraceReconciler(DefaultExpiryGrace)
		now := time.Now()
		ga := reclaimed("reclaim-malformed", `{"reason":"no time"}`, now)
		if _, _, err := releaseAsRelease(r, ga, claim.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		// The usual date: the release stop delay from now (decision 65).
		if ga.Status.DeleteAfter == nil || ga.Status.DeleteAfter.Sub(now) < DefaultReleaseStopDelay ||
			!hasCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse) {
			t.Errorf("stop date %v, conditions %+v: want the usual date and ClaimInUse", ga.Status.DeleteAfter, ga.Status.Conditions)
		}
		if n := reclaimEvents(r.recorder.(*record.FakeRecorder)); n != 0 {
			t.Errorf("%d Reclaimed events, want 0", n)
		}
	})

	// The mark counts only when written for this deletion: at most
	// reclaimWindow before it (a mark written later, on a reservation already
	// deleted, counts too), and never dated after the controller's clock plus
	// reclaimClockSkew (audit M1: a mark dated 2099 counted for any later
	// deletion).
	for _, tc := range []struct {
		name    string
		deleted time.Duration // the deletion, from now
		at      time.Duration // the mark, from the deletion
		moved   bool
	}{
		{"stale at", 0, -reclaimWindow - time.Minute, false},
		{"at within the window", 0, -reclaimWindow + time.Minute, true},
		{"at in the future", 0, time.Hour, false},
		{"at in 2099", 0, time.Until(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)), false},
		{"at within the clock skew", 0, reclaimClockSkew - time.Second, true},
		{"at past the clock skew", 0, reclaimClockSkew + time.Minute, false},
		{"marked 30 minutes after the deletion", -30 * time.Minute, 30 * time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGraceReconciler(DefaultExpiryGrace)
			now := time.Now()
			deleted := now.Add(tc.deleted)
			value, err := ReclaimValue(deleted.Add(tc.at), "urgent job")
			if err != nil {
				t.Fatal(err)
			}
			ga := reclaimed("reclaim-window", value, now)
			ga.DeletionTimestamp = &metav1.Time{Time: deleted}
			if _, _, err := releaseAsRelease(r, ga, claim.DeepCopy()); err != nil {
				t.Fatal(err)
			}
			moved := isNow(ga.Status.DeleteAfter)
			applied := meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReclaimed)
			if moved != tc.moved || applied != tc.moved || (reclaimEvents(r.recorder.(*record.FakeRecorder)) == 1) != tc.moved {
				t.Errorf("stop date %s (now %s), Reclaimed condition %v: want applied %v", ga.Status.DeleteAfter, now, applied, tc.moved)
			}
		})
	}

	t.Run("not deleted", func(t *testing.T) {
		r := newGraceReconciler(DefaultExpiryGrace)
		ga := reclaimed("reclaim-live", valid, time.Now())
		ga.DeletionTimestamp = nil
		if r.reclaimNow(context.Background(), ga, claim.Name, []string{"web"}, time.Now()) || ga.Status.DeleteAfter != nil {
			t.Errorf("a live reservation was reclaimed: %+v", ga.Status)
		}
	})
}

// TestEndReasonReclaimed: the end reason is Reclaimed only when the
// controller applied the reclaim (condition Reclaimed), also once expired;
// the annotation alone changes nothing.
func TestEndReasonReclaimed(t *testing.T) {
	t.Parallel()
	valid, err := ReclaimValue(time.Now(), "urgent job")
	if err != nil {
		t.Fatal(err)
	}
	ga := reclaimed("p", valid, time.Now())
	if got := endReason(ga); got != v1alpha1.UsageEndDeleted {
		t.Errorf("annotation alone: endReason = %q, want Deleted", got)
	}
	setCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed, "")
	if got := endReason(ga); got != v1alpha1.UsageEndExpired {
		t.Errorf("annotation alone, expired: endReason = %q, want Expired", got)
	}
	setCondition(ga, v1alpha1.ConditionReclaimed, metav1.ConditionTrue, v1alpha1.ReasonReclaimed, "Reclaimed now: urgent job")
	if got := endReason(ga); got != v1alpha1.UsageEndReclaimed {
		t.Errorf("applied, expired: endReason = %q, want Reclaimed", got)
	}
}

// Envtest: Reclaim now, with the controller acting as its ServiceAccount.

// TestReclaimStopsPodsAtOnce: a Reserved reservation whose claim a pod uses,
// annotated and deleted, has its pod stopped at once (the grace is three
// days), its claim and itself deleted, the Reclaimed event once, and its
// billing record ended Reclaimed. A pod of the namespace that does not use
// the claim is left alone.
func TestReclaimStopsPodsAtOnce(t *testing.T) { forEachStore(t, reclaimStopsPodsAtOnce) }

func reclaimStopsPodsAtOnce(t *testing.T, store billing.Store) {
	ctx := testCtx(t)
	ns := newNamespace(t, true)
	ga := reserve(t, createAssignment(t, ns, "reclaimed", time.Hour))
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))
	user := createPod(t, consumerPod(ns, "user", ClaimName(ga.Name)))
	other := createPod(t, consumerPod(ns, "other", "not-the-claim"))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID))
	})
	value, err := ReclaimValue(time.Now(), "urgent job")
	if err != nil {
		t.Fatal(err)
	}
	patch := client.RawPatch("application/merge-patch+json",
		[]byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, v1alpha1.AnnotationReclaim, value)))
	if err := k8sClient.Patch(ctx, ga.DeepCopy(), patch); err != nil {
		t.Fatal(err)
	}
	deleted := time.Now()
	if err := k8sClient.Delete(ctx, ga.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	eventually(t, waitTimeout, "the consumer is terminating", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(user), &cur); err != nil {
			return false, err.Error()
		}
		return !cur.DeletionTimestamp.IsZero(), "not deleted"
	})
	if late := time.Since(deleted); late > inUseRequeue {
		t.Errorf("the pod was stopped %s after the delete, want at once", late)
	}
	if msg := podsUntouched(ctx, other); msg != "" {
		t.Errorf("a pod that does not use the claim: %s", msg)
	}
	kubelet := clientAs(t, nodeIdentity)
	if err := kubelet.Delete(ctx, user, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	// Nobody drops the pod's entry but the controller (decision 46).
	eventually(t, waitTimeout, "claim and reservation gone", func(ctx context.Context) (bool, string) {
		_, cerr := getClaim(ctx, ga)
		_, gerr := getAssignment(ctx, ga)
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, reservation: %v", cerr, gerr)
	})
	eventually(t, waitTimeout, "one Reclaimed event", func(ctx context.Context) (bool, string) {
		n, err := eventCount(ctx, ga, corev1.EventTypeWarning, eventReclaimed)
		return err == nil && n == 1, fmt.Sprintf("%d events, %v", n, err)
	})
	rec := waitForRecord(t, store, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
	if rec.EndReason != v1alpha1.UsageEndReclaimed {
		t.Errorf("end reason %q, want Reclaimed", rec.EndReason)
	}
}

// TestReclaimDeletedAndWaiting: a reservation already deleted, waiting with
// ClaimInUse for a stop date minutes out (the release stop delay, 15
// minutes, decision 65), then marked, has its pod stopped at once (the mark
// is later than the deletion: within the window).
func TestReclaimDeletedAndWaiting(t *testing.T) {
	ctx := testCtx(t)
	ns := newNamespace(t, true)
	ga := reserve(t, createAssignment(t, ns, "waiting", time.Hour))
	user := createPod(t, consumerPod(ns, "user", ClaimName(ga.Name)))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID))
	})
	if err := k8sClient.Delete(ctx, ga.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	waiting := waitForAssignment(t, ga, "ClaimInUse with a stop date minutes out", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.DeleteAfter != nil && time.Until(g.Status.DeleteAfter.Time) > 10*time.Minute &&
			hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse)
	})
	t.Logf("waiting with stop date %s", waiting.Status.DeleteAfter)
	value, err := ReclaimValue(time.Now(), "urgent job")
	if err != nil {
		t.Fatal(err)
	}
	patch := client.RawPatch("application/merge-patch+json",
		[]byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, v1alpha1.AnnotationReclaim, value)))
	if err := k8sClient.Patch(ctx, ga.DeepCopy(), patch); err != nil {
		t.Fatal(err)
	}
	eventually(t, waitTimeout, "the consumer is terminating", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(user), &cur); err != nil {
			return false, err.Error()
		}
		return !cur.DeletionTimestamp.IsZero(), "not deleted"
	})
	waitForAssignment(t, ga, "condition Reclaimed", func(g *v1alpha1.GPUReservation) bool {
		return meta.IsStatusConditionTrue(g.Status.Conditions, v1alpha1.ConditionReclaimed)
	})
	kubelet := clientAs(t, nodeIdentity)
	if err := kubelet.Delete(ctx, user, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	removeEntry(t, ga, user.UID)
	waitForAssignmentGone(t, ga)
}
