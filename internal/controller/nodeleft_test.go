package controller

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// leftWorld is a running reservation of two hours, asked to last six while its
// node is out of the pool, in a level that allows a day.
type leftWorld struct {
	r       *GPUReservationReconciler
	rec     *record.FakeRecorder
	ga      *v1alpha1.GPUReservation
	maximum time.Duration
	created time.Time
	poolErr error // the pool's settings cannot be read
}

func newLeftWorld() *leftWorld {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rec := record.NewFakeRecorder(16)
	return &leftWorld{r: &GPUReservationReconciler{recorder: rec, warned: &sync.Map{}}, rec: rec, maximum: 24 * time.Hour, created: created,
		ga: &v1alpha1.GPUReservation{
			ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", UID: "u1", CreationTimestamp: metav1.NewTime(created), Generation: 2},
			Spec:       v1alpha1.GPUReservationSpec{Pool: "p", Duration: &metav1.Duration{Duration: 6 * time.Hour}},
			Status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved, Device: "d", ExpiresAt: &metav1.Time{Time: created.Add(2 * time.Hour)},
				Conditions: []metav1.Condition{{Type: v1alpha1.ConditionDurationAllowed, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonWithinMaximum, ObservedGeneration: 1}}},
		}}
}

// look is what a reconcile does with the duration; hold is why the pool makes
// nothing longer, and others tells that team, pool and card allow it.
func (w *leftWorld) look(hold string, others bool) (events []string) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{testLevelLabel: "gold"}}}
	s := Settings{Keys: teams.Keys{Level: testLevelLabel}, Levels: teams.Levels{"gold"},
		Reservation: reservation.Settings{Timed: map[string]reservation.Timed{"gold": {Maximum: w.maximum}}}}
	orig := w.ga.DeepCopy()
	pending := w.r.applyDuration(w.ga, w.maximum, others && hold == "", nil)
	w.r.tellHeldRenewal(w.ga, pending, others, hold)
	if !w.r.applyNodeLeft(orig, w.ga, ns, pending, hold, w.poolErr) {
		w.r.applyDurationAllowed(w.ga, ns, s, pending)
	}
	return recorded(w.rec)
}

func (w *leftWorld) check(t *testing.T, what string, status metav1.ConditionStatus, reason string, hours int) {
	t.Helper()
	c := meta.FindStatusCondition(w.ga.Status.Conditions, v1alpha1.ConditionDurationAllowed)
	if c == nil || c.Status != status || c.Reason != reason {
		t.Errorf("%s: DurationAllowed %+v, want %s, %s", what, c, status, reason)
	}
	if want := w.created.Add(time.Duration(hours) * time.Hour); !w.ga.Status.ExpiresAt.Time.Equal(want) {
		t.Errorf("%s: expires at %s, want %s", what, w.ga.Status.ExpiresAt, want)
	}
}

// TestLongerOnANodeThatLeft (decision 117): more time on a node that left its
// pool is stored and not granted: the condition says so and the end does not
// move. It is granted by itself, once, when the node is back.
func TestLongerOnANodeThatLeft(t *testing.T) {
	t.Run("the node comes back", func(t *testing.T) {
		w := newLeftWorld()
		if ev := w.look(nodeLeftHold, true); len(ev) != 1 || !strings.Contains(ev[0], eventRenewalHeld) {
			t.Errorf("events %q, want the renewal told as held, once", ev)
		}
		w.check(t, "held", metav1.ConditionFalse, v1alpha1.ReasonNodeLeftPool, 2)
		c := meta.FindStatusCondition(w.ga.Status.Conditions, v1alpha1.ConditionDurationAllowed)
		if c.ObservedGeneration != 1 || c.Message != "Stored, not granted: the GPU is on a node that is no longer in the pool. The end date stays 2026-01-01T02:00:00Z." {
			t.Errorf("settled at %d, %q", c.ObservedGeneration, c.Message)
		}
		// The status is stored: its generation moves, what is settled does not.
		w.ga.Status.ObservedGeneration = 2
		for _, hold := range []string{nodeLeftHold, poolUncheckedHold, poolReviewHold} {
			for _, e := range w.look(hold, true) {
				if !strings.Contains(e, eventRenewalHeld) {
					t.Errorf("held by %q: event %q", hold, e)
				}
			}
			w.check(t, "held by "+hold, metav1.ConditionFalse, v1alpha1.ReasonNodeLeftPool, 2)
		}
		w.poolErr = errors.New("no answer")
		w.look("", false)
		w.check(t, "the pool's settings cannot be read", metav1.ConditionFalse, v1alpha1.ReasonNodeLeftPool, 2)
		w.poolErr = nil
		ev := strings.Join(w.look("", true), "\n")
		w.check(t, "back", metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum, 6)
		if strings.Count(ev, eventStoredTimeGranted) != 1 || !strings.Contains(ev, "the GPU's node is in the pool again: the stored time is granted, it now ends at 2026-01-01T06:00:00Z") ||
			strings.Contains(ev, "within the maximum") {
			t.Errorf("events %q", ev)
		}
		if ev := w.look("", true); len(ev) != 0 {
			t.Errorf("events %q at the next look, want none", ev)
		}
		w.check(t, "granted once", metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum, 6)
	})

	t.Run("back with a lowered maximum", func(t *testing.T) {
		w := newLeftWorld()
		w.look(nodeLeftHold, true)
		w.maximum = 4 * time.Hour
		w.look("", true)
		w.check(t, "back", metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum, 4)
	})

	t.Run("back while the team is switched off", func(t *testing.T) {
		w := newLeftWorld()
		w.look(nodeLeftHold, true)
		if ev := w.look("", false); len(ev) != 0 {
			t.Errorf("events %q, want none: nothing is granted", ev)
		}
		w.check(t, "back, held by the team", metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum, 2)
		w.look("", true)
		w.check(t, "the team is on again", metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum, 6)
	})

	t.Run("withdrawn", func(t *testing.T) {
		w := newLeftWorld()
		w.look(nodeLeftHold, true)
		w.ga.Spec.Duration.Duration, w.ga.Generation = 2*time.Hour, 3
		if ev := w.look("", true); len(ev) != 0 {
			t.Errorf("events %q, want none", ev)
		}
		w.check(t, "withdrawn", metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum, 2)
	})

	t.Run("withdrawn, the maximum lowered below its end", func(t *testing.T) {
		w := newLeftWorld()
		w.look(nodeLeftHold, true)
		w.ga.Spec.Duration.Duration, w.ga.Generation, w.maximum = 2*time.Hour, 3, time.Hour
		if ev := w.look("", true); len(ev) != 1 || !strings.Contains(ev[0], v1alpha1.ReasonMaximumLowered) {
			t.Errorf("events %q, want the lowered maximum told", ev)
		}
		w.check(t, "withdrawn", metav1.ConditionFalse, v1alpha1.ReasonMaximumLowered, 2)
	})

	t.Run("held for another reason only", func(t *testing.T) {
		w := newLeftWorld()
		w.look(poolReviewHold, true)
		w.check(t, "review", metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum, 2)
	})
}
