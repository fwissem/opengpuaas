package controller

import (
	"bytes"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/notify"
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

// TestStrayEndWithoutADate: an end stored on a reservation that has no end
// date, in a namespace without a level, is taken back; the look does not fail on
// it, whoever's end it says it is.
func TestStrayEndWithoutADate(t *testing.T) {
	for _, reason := range []string{"IdleReleased", v1alpha1.ReasonDurationElapsed} {
		for _, held := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, held %t", reason, held), func(t *testing.T) {
				n := running(t, 10*time.Minute, held)
				n.withoutLevel()
				ga := n.asStored(t)
				strays["a whole release"](ga, time.Now().Add(-time.Hour).Truncate(time.Second))
				meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired).Reason = reason
				ga.Status.ExpiresAt = nil
				n.put(ga)
				for range 2 {
					ga = n.reconciled(t)
					noRelease(t, ga)
					c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired)
					if c == nil || c.Status != metav1.ConditionFalse || ga.Status.Phase == v1alpha1.PhaseExpired || ga.Status.DeleteAfter != nil || ga.Status.PodsStopAt != nil {
						t.Errorf("%s, Expired %+v, deleteAfter %v; want the end taken back", describe(ga), c, ga.Status.DeleteAfter)
					}
					if reason == "IdleReleased" && c != nil && strings.Contains(c.Message, "renewed") {
						t.Errorf("%q: nobody renewed it", c.Message)
					}
				}
			})
		}
	}
}

// TestReleaseWithStoredDates: somebody releases a reservation whose pod runs. A
// stored release for inactivity changes nothing: the pod has the whole release
// delay. The stop date of a real end, of Reclaim now and of the release itself
// hold.
func TestReleaseWithStoredDates(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	past, soon := now.Add(-time.Hour), now.Add(5*time.Minute)
	mark, err := ReclaimValue(now, "test")
	if err != nil {
		t.Fatal(err)
	}
	waits := func(ga *v1alpha1.GPUReservation, at time.Time) {
		ga.Status.DeleteAfter, ga.Status.PodsStopAt = statusTime(at), statusTime(at)
		setCondition(ga, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse, "waiting")
	}
	for name, c := range map[string]struct {
		stored func(ga *v1alpha1.GPUReservation)
		want   time.Time // zero: the release delay from now
	}{
		"nothing stored":    {stored: func(*v1alpha1.GPUReservation) {}},
		"an idle release":   {stored: func(ga *v1alpha1.GPUReservation) { strays["a whole release"](ga, past) }},
		"the release's own": {stored: func(ga *v1alpha1.GPUReservation) { waits(ga, soon) }, want: soon},
		"an idle release, the release's own": {stored: func(ga *v1alpha1.GPUReservation) {
			strays["a whole release"](ga, past)
			waits(ga, soon)
		}, want: soon},
		"a real end": {stored: func(ga *v1alpha1.GPUReservation) {
			strays["a whole release"](ga, past)
			meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired).Reason = v1alpha1.ReasonDurationElapsed
			ga.Status.ExpiresAt, ga.Status.PodsStopAt, ga.Status.DeleteAfter = statusTime(past), statusTime(soon), statusTime(now.Add(time.Hour))
		}, want: soon},
		"Reclaim now": {stored: func(ga *v1alpha1.GPUReservation) {
			ga.Annotations = map[string]string{v1alpha1.AnnotationReclaim: mark}
		}, want: now},
		"Reclaim now, an idle release": {stored: func(ga *v1alpha1.GPUReservation) {
			strays["a whole release"](ga, past)
			ga.Annotations = map[string]string{v1alpha1.AnnotationReclaim: mark}
		}, want: now},
	} {
		t.Run(name, func(t *testing.T) {
			n := running(t, 10*time.Minute, true)
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: n.ga.Namespace, Name: "user", UID: "user-uid"},
				Spec:   corev1.PodSpec{NodeName: "a", ResourceClaims: []corev1.PodResourceClaim{{Name: "g", ResourceClaimName: &n.claim.Name}}},
				Status: corev1.PodStatus{Phase: corev1.PodRunning}}
			claim := n.stored(t)
			claim.Status.ReservedFor = append(claim.Status.ReservedFor, resourcev1.ResourceClaimConsumerReference{Resource: "pods", Name: pod.Name, UID: pod.UID})
			ga := n.asStored(t)
			ga.DeletionTimestamp = statusTime(now)
			c.stored(ga)
			n.put(pod, claim, ga)
			ga = n.reconciled(t)
			var p corev1.Pod
			if err := n.slotWorld.Get(t.Context(), client.ObjectKeyFromObject(pod), &p); err != nil || !p.DeletionTimestamp.IsZero() {
				t.Errorf("its pod: %v, deletion %v; want it running", err, p.DeletionTimestamp)
			}
			lo, hi := c.want, c.want.Add(5*time.Second)
			if c.want.IsZero() {
				lo, hi = now.Add(DefaultReleaseStopDelay), now.Add(DefaultReleaseStopDelay+time.Minute)
			}
			if at := ga.Status.PodsStopAt; at == nil || at.Time.Before(lo) || at.After(hi) {
				t.Errorf("its pods stop at %v, want between %s and %s", at, lo, hi)
			}
		})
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

// sentNotices keeps the webhook notices a controller queues.
type sentNotices []notify.Event

func (s *sentNotices) Enqueue(e notify.Event) { *s = append(*s, e) }

// idleSteps looks at a reservation with the figures of one step after another,
// each with a new poller, as after a start of the controller.
type idleSteps struct {
	*nodesWorld
	sent    *sentNotices
	webhook bool
}

func newIdleSteps(t *testing.T, ago time.Duration, webhook bool) *idleSteps {
	t.Helper()
	n := &idleSteps{nodesWorld: running(t, ago, true), sent: &sentNotices{}}
	n.reservationNotices = n.sent
	if webhook {
		n.noticesOn()
	}
	return n
}

// noticesOn switches the webhook's idle notice on.
func (n *idleSteps) noticesOn() {
	s := n.teamPublisher.Settings()
	s.NotificationEvents, s.notificationPolicyUID = []string{"idle_warning"}, "policy"
	n.teamPublisher.settings.Store(&s)
	n.webhook = true
}

// look checks the flag after f, and how many warnings came of it: as many
// events as webhook notices, none of those with the notices off.
func (n *idleSteps) look(t *testing.T, name string, f usage.Figures, flagged metav1.ConditionStatus, warnings int) *v1alpha1.GPUReservation {
	t.Helper()
	n.measure(f)
	*n.sent = nil
	var ga *v1alpha1.GPUReservation
	for range 2 {
		ga = n.reconciled(t)
		if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdle); c == nil || c.Status != flagged {
			t.Errorf("%s: Idle %+v, want %s", name, c, flagged)
		}
	}
	said := slices.DeleteFunc(recorded(n.told(t)), func(e string) bool { return !strings.Contains(e, eventGPUIdle) })
	if len(said) != warnings {
		t.Errorf("%s: %q, want %d events", name, said, warnings)
	}
	for _, e := range said {
		if !strings.HasPrefix(e, "Warning GPUIdle no GPU use seen since ") || strings.Contains(e, "will be") || strings.Contains(e, "unless") {
			t.Errorf("%s: %q promises a release or names no time", name, e)
		}
	}
	if !n.webhook {
		warnings = 0
	}
	if len(*n.sent) != warnings {
		t.Errorf("%s: webhook notices %+v, want %d", name, *n.sent, warnings)
	}
	return ga
}

// TestIdleWarningOncePerPeriod: one warning when the flag turns on, by event
// and by webhook, without a date of a release; none again while the GPU stays
// unused, over an outage of the source that starts the idle clock again, or in
// a controller that starts; one more after it was used.
func TestIdleWarningOncePerPeriod(t *testing.T) {
	for _, webhook := range []bool{false, true} {
		t.Run("webhook "+strconv.FormatBool(webhook), func(t *testing.T) {
			n := newIdleSteps(t, 10*time.Minute, webhook)
			now := time.Now().Truncate(time.Second)
			unused := []usage.Reading{{}}
			at := func(minutes int) time.Time { return now.Add(time.Duration(minutes) * time.Minute) }
			used := at(-30 * 60)
			f := usage.Figures{SampledAt: at(-20 * 60), LastActivity: used, IdleSince: used}
			early := f
			early.IdleSince = at(-21 * 60)
			n.look(t, "below the threshold", early, metav1.ConditionFalse, 0)
			n.look(t, "flagged", f, metav1.ConditionTrue, 1)
			f = f.Fold(nil, false, time.Minute, at(-19*60), used)
			n.look(t, "source down", f, metav1.ConditionUnknown, 0)
			f = f.Fold(unused, true, time.Minute, at(-18*60), used)
			if !f.IdleSince.After(used) {
				t.Fatalf("idle since %s: the outage did not start the clock again", f.IdleSince)
			}
			n.look(t, "back, a first reading", f, metav1.ConditionFalse, 0)
			f = f.Fold(unused, true, 5*time.Hour, at(-13*60), used)
			n.look(t, "flagged again, never used between", f, metav1.ConditionTrue, 0)
			f.LastActivity, f.IdleSince, f.SampledAt = at(-6*60), time.Time{}, at(-6*60)
			n.look(t, "used", f, metav1.ConditionFalse, 0)
			f = f.Fold(unused, true, 5*time.Hour, at(-60), used)
			n.look(t, "unused again", f, metav1.ConditionTrue, 1)
			if got := n.asStored(t).Status.Notified; !webhook && slices.ContainsFunc(got, func(m string) bool { return strings.HasPrefix(m, "idle@") }) {
				t.Errorf("markers %v: a webhook notice with the notices off", got)
			}
		})
	}
}

// TestIdleFlagNeedsAReading: time that passes without a reading flags and tells
// nothing; a reading at the threshold does, and the flag stays as last known.
func TestIdleFlagNeedsAReading(t *testing.T) {
	n := newIdleSteps(t, 10*time.Minute, true)
	now := time.Now().Truncate(time.Second)
	at := func(h int) time.Time { return now.Add(time.Duration(-h) * time.Hour) }
	n.look(t, "3 h unused, then no reading for 10 h", usage.Figures{SampledAt: at(10), LastActivity: at(13), IdleSince: at(13)}, metav1.ConditionFalse, 0)
	n.look(t, "used", usage.Figures{SampledAt: at(9), LastActivity: at(9)}, metav1.ConditionFalse, 0)
	f := usage.Figures{SampledAt: at(6), LastActivity: at(9), IdleSince: at(9)}
	n.look(t, "3 h unused again", f, metav1.ConditionFalse, 0)
	f.SampledAt = at(5)
	n.look(t, "a reading after 4 h", f, metav1.ConditionTrue, 1)
	n.look(t, "no reading since", f, metav1.ConditionTrue, 0)
}

// TestIdleWarningWaitsForARenewal: flagged past its end a reservation is not
// told; renewed in its grace it is, once.
func TestIdleWarningWaitsForARenewal(t *testing.T) {
	n := newIdleSteps(t, 20*time.Hour, true)
	now := time.Now().Truncate(time.Second)
	f := usage.Figures{SampledAt: now, IdleSince: now.Add(-10 * time.Hour), LastActivity: now.Add(-10 * time.Hour)}
	if ga := n.look(t, "flagged in the grace", f, metav1.ConditionTrue, 0); ga.Status.Phase != v1alpha1.PhaseExpired {
		t.Fatalf("%s, want it expired", describe(ga))
	}
	n.longer(t, 40*time.Hour)
	if ga := n.look(t, "renewed", f, metav1.ConditionTrue, 1); ga.Status.Phase != v1alpha1.PhaseReserved {
		t.Fatalf("%s, want it reserved", describe(ga))
	}
	n.look(t, "renewed, the next look", f, metav1.ConditionTrue, 0)
}

// TestQueuedIdleNotice: a queued idle notice stands over an outage, and no more
// once the GPU was used and is unused again, or past the reservation's end.
func TestQueuedIdleNotice(t *testing.T) {
	stands := func(ga *v1alpha1.GPUReservation, e notify.Event, want bool) {
		t.Helper()
		if got := reservationNoticeStands(ga, e, time.Now()); got != want {
			t.Errorf("%s: the notice of %s stands %t, want %t", describe(ga), e.From, got, want)
		}
	}
	n := newIdleSteps(t, 10*time.Minute, true)
	now := time.Now().Truncate(time.Second)
	f := usage.Figures{SampledAt: now.Add(-10 * time.Hour), IdleSince: now.Add(-20 * time.Hour), LastActivity: now.Add(-20 * time.Hour)}
	ga := n.look(t, "flagged", f, metav1.ConditionTrue, 1)
	first := (*n.sent)[0]
	stands(ga, first, true)
	down := f.Fold(nil, false, time.Minute, now.Add(-9*time.Hour), time.Time{})
	stands(n.look(t, "source down", down, metav1.ConditionUnknown, 0), first, true)
	f = usage.Figures{SampledAt: now, IdleSince: now.Add(-5 * time.Hour), LastActivity: now.Add(-5 * time.Hour)}
	ga = n.look(t, "used, and unused again", f, metav1.ConditionTrue, 1)
	second := (*n.sent)[0]
	stands(ga, first, false)
	stands(ga, second, true)
	n.longer(t, 5*time.Minute) // shorter: its end has passed
	if ga = n.look(t, "past its end", f, metav1.ConditionTrue, 0); ga.Status.Phase != v1alpha1.PhaseExpired {
		t.Fatalf("%s, want it expired", describe(ga))
	}
	stands(ga, second, false)
}

// TestIdleWarningOfTwoClocks: an idle time that by another node's clock began
// before the hold is told once, not at every look.
func TestIdleWarningOfTwoClocks(t *testing.T) {
	n := newIdleSteps(t, 10*time.Minute, true)
	now := time.Now().Truncate(time.Second)
	ga := n.asStored(t)
	meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved).LastTransitionTime = metav1.NewTime(now.Add(-5 * time.Hour))
	n.put(ga)
	n.look(t, "flagged", usage.Figures{SampledAt: now, IdleSince: now.Add(-5*time.Hour - 3*time.Second)}, metav1.ConditionTrue, 1)
}

// TestIdleUseNeverWritten: the GPU was used and is unused again before the
// controller could write either, so the flag was on all the time. That is a new
// period: one event, one webhook notice, the old notice withdrawn. New figures
// of the same period are none.
func TestIdleUseNeverWritten(t *testing.T) {
	n := newIdleSteps(t, 10*time.Minute, true)
	now := time.Now().Truncate(time.Second)
	at := func(h int) time.Time { return now.Add(time.Duration(-h) * time.Hour) }
	f := usage.Figures{SampledAt: at(20), LastActivity: at(30), IdleSince: at(30)}
	n.look(t, "flagged", f, metav1.ConditionTrue, 1)
	first := (*n.sent)[0]
	f.SampledAt, f.PeakMemory = at(15), 1<<30
	n.look(t, "new figures, the same period", f, metav1.ConditionTrue, 0)
	f.SampledAt, f.LastActivity, f.IdleSince = at(1), at(10), at(10)
	ga := n.look(t, "used and unused again, neither written", f, metav1.ConditionTrue, 1)
	if len(*n.sent) != 1 {
		t.Fatalf("webhook notices %+v, want one", *n.sent)
	}
	second := (*n.sent)[0]
	if reservationNoticeStands(ga, first, now) || !reservationNoticeStands(ga, second, now) {
		t.Error("want the old notice withdrawn and the new one kept")
	}
	n.look(t, "a controller that starts", f, metav1.ConditionTrue, 0)
}

// TestIdleUseWithinTheWritePeriod: a new unused period is written and told at
// once, though the stored figures are young and no peak changed. Other figures
// of a period that was told wait as before.
func TestIdleUseWithinTheWritePeriod(t *testing.T) {
	n := newIdleSteps(t, 10*time.Minute, true)
	s := n.teamPublisher.Settings()
	s.Idle.Threshold = time.Minute
	n.teamPublisher.settings.Store(&s)
	now := time.Now().Truncate(time.Second)
	at := func(seconds int) time.Time { return now.Add(time.Duration(-seconds) * time.Second) }
	f := usage.Figures{SampledAt: at(180), LastActivity: at(300), IdleSince: at(300)}
	n.look(t, "flagged", f, metav1.ConditionTrue, 1)
	first := (*n.sent)[0]
	f.SampledAt, f.IdleSince = at(100), at(170)
	ga := n.look(t, "the source was away, never used between", f, metav1.ConditionTrue, 0)
	if got := ga.Status.Usage.SampledAt.Time; !got.Equal(at(180)) {
		t.Errorf("sampledAt %s, want %s: figures of the same period wait", got, at(180))
	}
	f.SampledAt, f.LastActivity, f.IdleSince = at(30), at(120), at(120)
	ga = n.look(t, "used and unused again within the write period", f, metav1.ConditionTrue, 1)
	if reservationNoticeStands(ga, first, now) {
		t.Error("the notice of the old period still stands")
	}
	n.look(t, "a controller that starts", f, metav1.ConditionTrue, 0)
}

// TestIdleNoticesSwitchedOn: switching the webhook's notice on tells nothing of
// a period that was told by event, also after an outage; the next period is told
// by both.
func TestIdleNoticesSwitchedOn(t *testing.T) {
	n := newIdleSteps(t, 10*time.Minute, false)
	now := time.Now().Truncate(time.Second)
	at := func(h int) time.Time { return now.Add(time.Duration(-h) * time.Hour) }
	f := usage.Figures{SampledAt: at(20), LastActivity: at(30), IdleSince: at(30)}
	n.look(t, "flagged", f, metav1.ConditionTrue, 1)
	n.noticesOn()
	n.look(t, "the notice switched on", f, metav1.ConditionTrue, 0)
	n.look(t, "source down", f.Fold(nil, false, time.Minute, at(19), at(30)), metav1.ConditionUnknown, 0)
	f.SampledAt, f.IdleSince = at(12), at(18)
	n.look(t, "flagged again, never used between", f, metav1.ConditionTrue, 0)
	f.SampledAt, f.LastActivity, f.IdleSince = at(1), at(10), at(10)
	n.look(t, "used, and unused again", f, metav1.ConditionTrue, 1)
}

// TestNoIdleNoticeFromTheEndOn: at the end and after it nothing is told and no
// queued notice leaves, though the phase still says Reserved. An active Lifetime
// has no end, and a renewal moves it.
func TestNoIdleNoticeFromTheEndOn(t *testing.T) {
	n := newIdleSteps(t, 10*time.Minute, true)
	now := time.Now().Truncate(time.Second)
	f := usage.Figures{SampledAt: now, IdleSince: now.Add(-10 * time.Hour), LastActivity: now.Add(-10 * time.Hour)}
	told := n.look(t, "flagged", f, metav1.ConditionTrue, 1)
	queued := (*n.sent)[0]
	end := told.Status.ExpiresAt.Time
	later := metav1.NewTime(end.Add(time.Hour))
	for _, tc := range []struct {
		name string
		at   time.Time
		ends *metav1.Time
		want bool
	}{
		{"an instant before the end", end.Add(-time.Nanosecond), &metav1.Time{Time: end}, true},
		{"at the end", end, &metav1.Time{Time: end}, false},
		{"after the end", end.Add(time.Second), &metav1.Time{Time: end}, false},
		{"an active Lifetime", end.Add(time.Second), nil, true},
		{"renewed", end.Add(time.Second), &later, true},
	} {
		for _, flag := range []metav1.ConditionStatus{metav1.ConditionTrue, metav1.ConditionUnknown} {
			ga := told.DeepCopy()
			ga.Status.ExpiresAt = tc.ends
			meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdle).Status = flag
			if got := reservationNoticeStands(ga, queued, tc.at); got != tc.want {
				t.Errorf("%s, Idle %s: the queued notice stands %t, want %t", tc.name, flag, got, tc.want)
			}
			ga.Status.Notified = nil
			n.warnIdle(ga, tc.at)
			want := 0
			if tc.want && flag == metav1.ConditionTrue {
				want = 1
			}
			if said := recorded(n.told(t)); len(said) != want || len(ga.Status.Notified) != 2*want {
				t.Errorf("%s, Idle %s: told %q, markers %v; want %d event and as many notices", tc.name, flag, said, ga.Status.Notified, want)
			}
		}
	}
}
