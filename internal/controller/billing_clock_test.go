package controller

import (
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// sickHold is a reservation that holds slice gpu-0-p1 with the billing pause
// on, and its billing record. The controller's clock is the machine's, so a
// clock set back is a hold that started in its future.
type sickHold struct {
	t   *testing.T
	r   *GPUReservationReconciler
	ga  *v1alpha1.GPUReservation
	rec billing.Record
}

func newSickHold(t *testing.T, start time.Time) *sickHold {
	t.Helper()
	tp := NewTeamPublisher(nil, nil, types.NamespacedName{})
	tp.settings.Store(&Settings{Keys: teams.Keys{Team: teams.DefaultTeamKey, Level: teams.DefaultLevelKey}, PauseWhileCardUnhealthy: true})
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns", UID: "u"}}
	ga.Spec.Pool, ga.Status.Card = "pool-x", "GPU-0"
	h := &sickHold{t: t, ga: ga, rec: billing.Record{UID: "u", Pool: "pool-x", Memory: 1 << 30, Created: start},
		r: &GPUReservationReconciler{recorder: record.NewFakeRecorder(16), teamPublisher: tp, client: &poolView{get: pricedPool()}}}
	h.set(v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, start)
	return h
}

// set is a condition that turned at at.
func (h *sickHold) set(typ string, status metav1.ConditionStatus, reason string, at time.Time) {
	meta.RemoveStatusCondition(&h.ga.Status.Conditions, typ)
	h.ga.Status.Conditions = append(h.ga.Status.Conditions, metav1.Condition{Type: typ, Status: status, Reason: reason, LastTransitionTime: metav1.NewTime(at)})
}

// health is a reconcile that reads the card, sick or not.
func (h *sickHold) health(taint string) {
	claim := &resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
		Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Driver: "a", Pool: "n1", Device: "gpu-0-p1"}}},
	}}}
	h.r.applyCardHealth(h.ga, claim, healthSlices(taint, cardWhole), false)
}

// bill writes the record after the status, at the API server's time at.
func (h *sickHold) bill(at time.Time, end v1alpha1.UsageEndReason) {
	h.t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{teams.DefaultTeamKey: "red"}}}
	o, err := h.r.observe(h.t.Context(), h.ga, ns, at, h.rec.Team())
	if err != nil {
		h.t.Fatal(err)
	}
	o.Ending, o.EndReason = end != "", end
	if next, changed := billing.Next(h.rec, o); changed {
		h.rec = next
		h.rec.Version, h.rec.Written = "stored", at
	}
}

// hours are the hours charged and possible at most, over every month.
func (h *sickHold) hours(now time.Time) (charged, possible float64) {
	for m := billing.MonthOf(now.AddDate(0, -2, 0)); !m.Start().After(now); m = billing.MonthOf(m.End()) {
		for _, row := range billing.Rows([]billing.Record{h.rec}, m, now) {
			charged += float64(row.Seconds) / 3600
			possible += float64(row.Possible) / 3600
		}
	}
	return charged, possible
}

// TestPauseWithTheClockSetBack: the card turns unhealthy an hour after the
// start, the controller's clock 2 hours behind, so the fault is dated before
// the hold. The billing pauses all the same: once the clock is right and the
// GPU released, 9 sick hours are not charged, and the hour before is shown as
// missing. After a recovery only the hours since are charged.
func TestPauseWithTheClockSetBack(t *testing.T) {
	const hour = time.Hour
	start := time.Now().Add(2 * hour).UTC().Truncate(time.Second)
	for _, recovers := range []bool{false, true} {
		h := newSickHold(t, start)
		h.bill(start, "")
		h.health("memoryErrors")
		if endNotKept(newSickHold(t, start).ga, h.ga) {
			t.Error("a kept end is reported as lost")
		}
		h.bill(start.Add(hour), "")
		if held, _, paused := billedHold(h.ga); held || !paused {
			t.Fatalf("held %v, paused %v: want the billing paused", held, paused)
		}
		if iv := h.rec.Intervals[0]; iv.Open() || !iv.WrongEnd || iv.CloseReason != v1alpha1.UsageCloseCardUnhealthy {
			t.Fatalf("interval %+v, want it closed with a wrong end", iv)
		}
		h.health("memoryErrors") // still sick, the clock right again
		h.bill(start.Add(2*hour), "")
		want := 0.0
		if recovers {
			h.set(v1alpha1.ConditionCardHealthy, metav1.ConditionTrue, v1alpha1.ReasonCardRecovered, start.Add(6*hour))
			h.bill(start.Add(6*hour), "")
			want = 4
		}
		setCondition(h.ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion, "released")
		if recovers { // the release was at 10 hours, not on the machine's clock
			h.ga.Status.PendingCloses[len(h.ga.Status.PendingCloses)-1].End = metav1.NewTime(start.Add(10 * hour))
			h.set(v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion, start.Add(10*hour))
		}
		h.bill(start.Add(10*hour), "")
		h.bill(start.Add(11*hour), v1alpha1.UsageEndDeleted)
		if charged, possible := h.hours(start.Add(12 * hour)); charged != want || possible != 1 {
			t.Errorf("recovers %v: %.2f h charged, %.2f h possible, want %.0f and 1: %+v", recovers, charged, possible, want, h.rec.Intervals)
		}
	}
}

// TestSecondFaultWithTheClockSetBack: a fault dated before the recovery it
// follows ends the stretch that began there.
func TestSecondFaultWithTheClockSetBack(t *testing.T) {
	const hour = time.Hour
	start := time.Now().Add(-5 * hour).UTC().Truncate(time.Second)
	h := newSickHold(t, start)
	h.bill(start, "")
	paused, recovered := metav1.NewTime(start.Add(hour)), start.Add(7*hour)
	h.ga.Status.BillingPausedAt = &paused
	h.ga.Status.PendingCloses = []v1alpha1.PendingClose{{Start: metav1.NewTime(start), End: paused, Reason: string(v1alpha1.UsageCloseCardUnhealthy)}}
	h.set(v1alpha1.ConditionCardHealthy, metav1.ConditionTrue, v1alpha1.ReasonCardRecovered, recovered)
	h.bill(recovered, "")
	h.ga.Status.PendingCloses = nil
	h.health("memoryErrors")
	h.bill(recovered.Add(hour), "")
	h.bill(recovered.Add(9*hour), v1alpha1.UsageEndDeleted)
	if n := len(h.rec.Intervals); n != 2 || !h.rec.Intervals[1].WrongEnd {
		t.Fatalf("intervals %+v, want the second closed with a wrong end", h.rec.Intervals)
	}
	if charged, _ := h.hours(recovered.Add(20 * hour)); charged != 1 {
		t.Errorf("%.2f h charged, want the hour before the first fault", charged)
	}
}

// TestPauseKeepsRightHours: an unhealthy card known since before the hold
// pauses nothing, as before; and a card that recovered is billed again, also
// when the clock was ahead at the fault.
func TestPauseKeepsRightHours(t *testing.T) {
	const hour = time.Hour
	now := time.Now().UTC().Truncate(time.Second)
	h := newSickHold(t, now.Add(-hour))
	h.set(v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardMemoryErrors, now.Add(-3*hour))
	h.health("memoryErrors")
	if held, since, _ := billedHold(h.ga); !held || !since.Time.Equal(now.Add(-hour)) || h.ga.Status.BillingPausedAt != nil || len(h.ga.Status.PendingCloses) != 0 {
		t.Errorf("a fault of before the hold: held %v since %s, paused %v", held, since, h.ga.Status.BillingPausedAt)
	}

	h = newSickHold(t, now.Add(-3*hour))
	ahead := metav1.NewTime(now.Add(2 * hour))
	h.ga.Status.BillingPausedAt = &ahead
	h.set(v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardMemoryErrors, ahead.Time)
	h.health("")
	if held, _, paused := billedHold(h.ga); !held || !paused {
		t.Errorf("recovered: held %v, want it billed again", held)
	}
}

// TestFaultInTheFirstSecond: a fault that turns in the second of the start
// pauses the hold: after a wrong clock it can be hours later. A card that was
// unhealthy already, dated in that second, pauses nothing.
func TestFaultInTheFirstSecond(t *testing.T) {
	for _, turned := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			h := newSickHold(t, time.Now())
			if !turned {
				h.set(v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardMemoryErrors, time.Now())
			}
			h.health("memoryErrors")
			if held, _, paused := billedHold(h.ga); held == turned || paused != turned || len(h.ga.Status.PendingCloses) > 0 != turned {
				t.Errorf("turned %v: held %v, paused %v, status %+v", turned, held, paused, h.ga.Status)
			}
		})
	}
}

// TestDatePending: the time of the API server is stored only for an end the
// record could not take: with a record that is written nothing more is.
func TestDatePending(t *testing.T) {
	for _, down := range []bool{false, true} {
		p := newBilledPath(t, [3]time.Duration{})
		p.give(atStart, 0)
		p.api.noRecords = down
		p.lose(atEnd, time.Hour)
		if got := p.api.ga.Status.PendingCloses; len(got) != 1 || (got[0].StoredAt != nil) != down {
			t.Errorf("records down %v: %+v", down, got)
		}
		if p.api.ga.Status.HeldFrom != nil {
			t.Errorf("a clock that is right: heldFrom %s", p.api.ga.Status.HeldFrom)
		}
	}
}

// TestEndNotKept: a hold's end counts as lost only when it is not in the list.
func TestEndNotKept(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for name, start := range map[string]time.Time{"right dates": now.Add(-time.Hour), "the clock set back": now.Add(time.Hour)} {
		for _, full := range []bool{false, true} {
			h := newSickHold(t, start)
			if full {
				for i := range v1alpha1.MaxPendingCloses {
					at := metav1.NewTime(start.Add(-time.Duration(i+2) * time.Hour))
					h.ga.Status.PendingCloses = append(h.ga.Status.PendingCloses, v1alpha1.PendingClose{Start: at, End: at})
				}
			}
			orig := h.ga.DeepCopy()
			setCondition(h.ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation, "lost")
			if got := endNotKept(orig, h.ga); got != full {
				t.Errorf("%s, list full %v: reported lost %v", name, full, got)
			}
		}
	}
}
