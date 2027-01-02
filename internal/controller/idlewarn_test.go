package controller

import (
	"bytes"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// measure gives the controller an activity source that has read f.
func (n *nodesWorld) measure(f usage.Figures) {
	p := newUsagePoller(nil, nil, usage.Attributes{}, time.Minute, n.idleSettings, nil)
	p.figures[n.ga.UID] = f
	n.usage = &atomic.Pointer[usagePoller]{}
	n.usage.Store(p)
}

// strays are release values that a status may hold, whoever wrote them.
var strays = map[string]func(ga *v1alpha1.GPUReservation, past time.Time){
	"nothing stored": func(*v1alpha1.GPUReservation, time.Time) {},
	"a date": func(ga *v1alpha1.GPUReservation, past time.Time) {
		ga.Status.Usage = &v1alpha1.GPUReservationUsage{IdleSince: statusTime(past), SampledAt: statusTime(past), ReleaseAt: statusTime(past)}
	},
	"a condition": func(ga *v1alpha1.GPUReservation, _ time.Time) {
		setCondition(ga, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionTrue, "ReleaseScheduled", "stray")
	},
	"a whole release": func(ga *v1alpha1.GPUReservation, past time.Time) {
		ga.Status.Usage = &v1alpha1.GPUReservationUsage{IdleSince: statusTime(past), SampledAt: statusTime(past), ReleaseAt: statusTime(past)}
		setCondition(ga, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionTrue, "ReleaseScheduled", "stray")
		ga.Status.Phase, ga.Status.DeleteAfter, ga.Status.PodsStopAt = v1alpha1.PhaseExpired, statusTime(past), statusTime(past.Add(-time.Hour))
		setCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionTrue, "IdleReleased", "stray")
		meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired).LastTransitionTime = metav1.NewTime(past)
	},
}

// noRelease fails when a release for inactivity is stored.
func noRelease(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	if ga.Status.Usage != nil && ga.Status.Usage.ReleaseAt != nil || meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled) {
		t.Errorf("a release is still stored: usage %+v, conditions %+v", ga.Status.Usage, ga.Status.Conditions)
	}
}

// TestNothingIsReleasedForInactivity: no stored setting, date or condition
// ends a reservation because its GPU is unused, turn after turn, with the
// source up, down, back or absent, before its first figures, and in a
// controller that has just started. A stored release is withdrawn.
func TestNothingIsReleasedForInactivity(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	past := now.Add(-time.Hour)
	idle := usage.Figures{SampledAt: now, IdleSince: now.Add(-500 * time.Hour), LastActivity: now.Add(-500 * time.Hour)}
	down := idle
	down.UnknownSince = past.Add(-time.Hour)
	back := idle
	back.IdleSince = now.Add(-time.Minute)
	for name, f := range map[string]*usage.Figures{"idle": &idle, "source down": &down, "source back": &back, "no figures yet": {}, "no source": nil} {
		for left, stray := range strays {
			t.Run(name+", "+left, func(t *testing.T) {
				n := running(t, 10*time.Minute, true)
				before := n.asStored(t)
				_, since, _ := billedHold(before)
				ga := n.asStored(t)
				stray(ga, past)
				n.put(ga)
				if f != nil {
					n.measure(*f)
				}
				if name == "no figures yet" {
					clear(n.usage.Load().figures)
				}
				for range 3 {
					ga = n.reconciled(t) // fails when it is gone
					noRelease(t, ga)
					if ga.Status.Phase != v1alpha1.PhaseReserved || !isReserved(ga) || ga.Status.DeleteAfter != nil || ga.Status.PodsStopAt != nil ||
						!ga.DeletionTimestamp.IsZero() || !ga.Status.ExpiresAt.Equal(before.Status.ExpiresAt) {
						t.Errorf("%s, ends %s, deleteAfter %v; want it reserved until %s", describe(ga), ga.Status.ExpiresAt, ga.Status.DeleteAfter,
							before.Status.ExpiresAt)
					}
				}
				if c := n.stored(t); c == nil || c.UID != n.claim.UID && n.claim.UID != "" || c.Status.Allocation == nil {
					t.Error("its claim lost the GPU")
				}
				if held, start, _ := billedHold(ga); !held || !start.Equal(&since) || len(ga.Status.PendingCloses) != 0 {
					t.Errorf("billed %t since %s, ended holds %v; want one bill since %s", held, start, ga.Status.PendingCloses, since)
				}
				version := ga.ResourceVersion
				if again := n.reconciled(t); again.ResourceVersion != version {
					t.Error("written again with nothing left to clear")
				}
			})
		}
	}
}

// TestStrayReleaseAndTheRealEnd: past its own end a reservation with a stray
// release expires as any other: the whole grace from now, its pods stopped at
// the normal stop date, its Lifetime request open.
func TestStrayReleaseAndTheRealEnd(t *testing.T) {
	n := running(t, 100*time.Hour, true) // the end and a grace from it have passed
	ga := n.asStored(t)
	strays["a whole release"](ga, time.Now().Add(-99*time.Hour).Truncate(time.Second))
	ga.Spec.Kind = v1alpha1.KindLifetime
	n.put(ga)
	start := time.Now().Truncate(time.Second)
	for range 2 {
		ga = n.reconciled(t)
		noRelease(t, ga)
		if ga.Status.Phase != v1alpha1.PhaseExpired || !hasCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed) ||
			ga.Status.DeleteAfter == nil || ga.Status.DeleteAfter.Time.Before(start.Add(DefaultExpiryGrace)) ||
			ga.Status.PodsStopAt == nil || !ga.Status.PodsStopAt.After(start) {
			t.Fatalf("%s, deleteAfter %v, pods stop at %v; want it expired with its whole grace", describe(ga), ga.Status.DeleteAfter, ga.Status.PodsStopAt)
		}
	}
	if lifetimeReason(ga) != v1alpha1.ReasonAwaitingApproval {
		t.Errorf("Lifetime request %s, want it open", lifetimeReason(ga))
	}
}

// TestWithdrawalConflict: a write that meets a newer version changes nothing;
// the next look withdraws.
func TestWithdrawalConflict(t *testing.T) {
	n := running(t, 10*time.Minute, true)
	ga := n.asStored(t)
	strays["a condition"](ga, time.Time{})
	n.put(ga)
	n.copy.catchUp(n.slotWorld.memCluster)
	n.put(n.asStored(t))
	res, err := n.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n.ga)})
	if err != nil || res.RequeueAfter == 0 || !meta.IsStatusConditionTrue(n.asStored(t).Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled) {
		t.Errorf("%+v, %v; want a new look and nothing written", res, err)
	}
	noRelease(t, n.reconciled(t))
}

// TestNoIdleWarningAfterTheEnd: past its end the deletion date counts, so an
// unused GPU is flagged without the warning.
func TestNoIdleWarningAfterTheEnd(t *testing.T) {
	n := running(t, 30*time.Hour, true)
	now := time.Now().Truncate(time.Second)
	n.measure(usage.Figures{SampledAt: now, IdleSince: now.Add(-20 * time.Hour), LastActivity: now.Add(-20 * time.Hour)})
	ga := n.reconciled(t)
	if said := strings.Join(recorded(n.told(t)), "\n"); ga.Status.Phase != v1alpha1.PhaseExpired || strings.Contains(said, eventGPUIdle) ||
		!meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionIdle) {
		t.Errorf("%s, told %q; want it expired and flagged, without the warning", describe(ga), said)
	}
}

// TestReleaseSettingsIgnored: the keys of the release change nothing and keep no
// other key from being read; On is logged once per change.
func TestReleaseSettingsIgnored(t *testing.T) {
	var logs bytes.Buffer
	ctx := logr.NewContext(t.Context(), logr.FromSlogHandler(slog.NewTextHandler(&logs, nil)))
	p := &TeamPublisher{measuresIdle: true}
	for _, release := range []string{"On", "On", "maybe", "Off", "On"} {
		got := p.parseIdle(ctx, map[string]string{usage.ParamIdleThreshold: "7h", usage.ParamIdleRelease: release, usage.ParamIdleReleaseDelay: "soon"})
		if got.Threshold != 7*time.Hour {
			t.Errorf("idleRelease %q: threshold %s, want 7h", release, got.Threshold)
		}
	}
	if n := strings.Count(logs.String(), "has no effect"); n != 2 {
		t.Errorf("logged %d times, want once per change to On:\n%s", n, &logs)
	}
}

// TestIdleWarningMarkerStays: a full list of notices drops another one first.
func TestIdleWarningMarkerStays(t *testing.T) {
	var st v1alpha1.GPUReservationStatus
	rememberReservationNotice(&st, warnedIdle+"2027-01-02T10:00:00Z")
	for i := range 20 {
		rememberReservationNotice(&st, "expiry_soon@"+strconv.Itoa(i))
	}
	if len(st.Notified) > 8 || !slices.ContainsFunc(st.Notified, func(m string) bool { return strings.HasPrefix(m, warnedIdle) }) {
		t.Errorf("markers %v; want at most 8 with the idle one", st.Notified)
	}
}

// TestIdleWarningOncePerPeriod: one Warning event when the flag turns on,
// without a date of a release; none again while the GPU stays unused, over an
// outage of the source that restarts the idle clock, or in a controller that
// starts; one more after it was used.
func TestIdleWarningOncePerPeriod(t *testing.T) {
	n := running(t, 10*time.Minute, true)
	now := time.Now().Truncate(time.Second)
	unused := []usage.Reading{{}}
	step := func(name string, f usage.Figures, flagged metav1.ConditionStatus, warnings int) {
		t.Helper()
		n.measure(f) // a new poller each time, as after a start
		for range 2 {
			if c := meta.FindStatusCondition(n.reconciled(t).Status.Conditions, v1alpha1.ConditionIdle); c == nil || c.Status != flagged {
				t.Errorf("%s: Idle %+v, want %s", name, c, flagged)
			}
		}
		said := slices.DeleteFunc(recorded(n.told(t)), func(e string) bool { return !strings.Contains(e, "GPUIdle") })
		if len(said) != warnings {
			t.Errorf("%s: %q, want %d warnings", name, said, warnings)
		}
		for _, e := range said {
			if !strings.HasPrefix(e, "Warning GPUIdle no GPU use seen since ") || strings.Contains(e, "will be") || strings.Contains(e, "unless") {
				t.Errorf("%s: %q promises a release or names no time", name, e)
			}
		}
	}
	used := now.Add(-20 * time.Hour)
	f := usage.Figures{SampledAt: now.Add(-11 * time.Hour), LastActivity: used, IdleSince: used}
	active := f
	active.IdleSince = now
	step("below the threshold", active, metav1.ConditionFalse, 0)
	step("flagged", f, metav1.ConditionTrue, 1)
	f = f.Fold(nil, false, time.Minute, now.Add(-10*time.Hour), used)
	step("source down", f, metav1.ConditionUnknown, 0)
	f = f.Fold(unused, true, time.Minute, now.Add(-9*time.Hour), used)
	if f.State(usage.DefaultThreshold, now.Add(-9*time.Hour)) != usage.StateActive {
		t.Error("flagged at the first reading after the outage")
	}
	step("flagged again, never used between", f, metav1.ConditionTrue, 0)
	f.LastActivity, f.IdleSince = now.Add(-6*time.Hour), time.Time{}
	step("used", f, metav1.ConditionFalse, 0)
	f.IdleSince = f.LastActivity
	step("unused again", f, metav1.ConditionTrue, 1)
	if got := n.asStored(t).Status.Notified; slices.ContainsFunc(got, func(m string) bool { return strings.HasPrefix(m, "idle@") }) {
		t.Errorf("markers %v: a webhook notice with the notices off", got)
	}
}
