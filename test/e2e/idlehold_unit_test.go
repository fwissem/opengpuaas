//go:build !e2e

package e2e

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func idleHeld(sampled time.Time) (*v1alpha1.GPUReservation, *resourcev1.ResourceClaim, *corev1.Pod) {
	at := metav1.NewTime(sampled)
	g := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "r", UID: "r-uid"}}
	g.Status.Phase, g.Status.ClaimName, g.Status.Device = v1alpha1.PhaseReserved, "claim", "gpu-0"
	g.Status.Usage = &v1alpha1.GPUReservationUsage{SampledAt: &at}
	g.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonNoActivity}}
	claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", UID: "claim-uid"}}
	claim.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
		Results: []resourcev1.DeviceRequestAllocationResult{{Driver: "d", Pool: "p", Device: "gpu-0"}}}}
	claim.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{{Resource: "pods", Name: "user", UID: "pod-uid"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "user", UID: "pod-uid"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	return g, claim, pod
}

// TestIdleNeedsALaterReading: a controller that stopped reading after one early
// figure leaves the flag on and the reservation Reserved, which proves nothing.
func TestIdleNeedsALaterReading(t *testing.T) {
	deadline := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		sampled time.Time
		change  func(g *v1alpha1.GPUReservation)
		want    bool
	}{
		{"a later reading", deadline.Add(time.Second), nil, true},
		{"one early reading, then none", deadline.Add(-2 * time.Minute), nil, false},
		{"a reading at the deadline", deadline, nil, false},
		{"no reading", deadline.Add(time.Second), func(g *v1alpha1.GPUReservation) { g.Status.Usage = nil }, false},
		{"unknown", deadline.Add(time.Second), func(g *v1alpha1.GPUReservation) { g.Status.Conditions[0].Status = metav1.ConditionUnknown }, false},
	} {
		g, _, _ := idleHeld(tc.sampled)
		if tc.change != nil {
			tc.change(g)
		}
		if err := idleAfter(g, deadline); (err == nil) != tc.want {
			t.Errorf("%s: %v, want it to count: %t", tc.name, err, tc.want)
		}
	}
}

// TestUnreleasedAndHolding: each sign of a release, and each thing lost or
// replaced, is an error or another answer.
func TestUnreleasedAndHolding(t *testing.T) {
	at := metav1.Now()
	g, claim, pod := idleHeld(at.Time)
	want, err := holding(g, claim, pod)
	if err != nil || unreleased(g) != nil {
		t.Fatalf("held: %v, %v", err, unreleased(g))
	}
	for name, change := range map[string]func(g *v1alpha1.GPUReservation){
		"expired":             func(g *v1alpha1.GPUReservation) { g.Status.Phase = v1alpha1.PhaseExpired },
		"being deleted":       func(g *v1alpha1.GPUReservation) { g.DeletionTimestamp = &at },
		"a deletion date":     func(g *v1alpha1.GPUReservation) { g.Status.DeleteAfter = &at },
		"a stop date":         func(g *v1alpha1.GPUReservation) { g.Status.PodsStopAt = &at },
		"the bill stopped":    func(g *v1alpha1.GPUReservation) { g.Status.BillingPausedAt = &at },
		"a release date":      func(g *v1alpha1.GPUReservation) { g.Status.Usage.ReleaseAt = &at },
		"a release scheduled": func(g *v1alpha1.GPUReservation) { g.Status.Conditions[0].Type = v1alpha1.ConditionIdleReleaseScheduled },
		"the end told":        func(g *v1alpha1.GPUReservation) { g.Status.Conditions[0].Type = v1alpha1.ConditionExpired },
	} {
		g, _, _ := idleHeld(at.Time)
		if change(g); unreleased(g) == nil {
			t.Errorf("%s: taken for unreleased", name)
		}
	}
	for name, change := range map[string]func(g *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, p *corev1.Pod){
		"another claim in the status": func(g *v1alpha1.GPUReservation, _ *resourcev1.ResourceClaim, _ *corev1.Pod) {
			g.Status.ClaimName = "other"
		},
		"no allocation": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.Status.Allocation = nil
		},
		"an empty allocation": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.Status.Allocation.Devices.Results = nil
		},
		"two devices": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.Status.Allocation.Devices.Results = append(c.Status.Allocation.Devices.Results, c.Status.Allocation.Devices.Results[0])
		},
		"the claim being deleted": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.DeletionTimestamp = &at
		},
		"another device": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.Status.Allocation.Devices.Results[0].Device = "gpu-1"
		},
		"another pool": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.Status.Allocation.Devices.Results[0].Pool = "q"
		},
		"another driver": func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) {
			c.Status.Allocation.Devices.Results[0].Driver = "e"
		},
		"a new claim":        func(_ *v1alpha1.GPUReservation, c *resourcev1.ResourceClaim, _ *corev1.Pod) { c.UID = "new" },
		"a new reservation":  func(g *v1alpha1.GPUReservation, _ *resourcev1.ResourceClaim, _ *corev1.Pod) { g.UID = "new" },
		"a new end":          func(g *v1alpha1.GPUReservation, _ *resourcev1.ResourceClaim, _ *corev1.Pod) { g.Status.ExpiresAt = &at },
		"the pod made again": func(_ *v1alpha1.GPUReservation, _ *resourcev1.ResourceClaim, p *corev1.Pod) { p.UID = "new" },
		"the pod ended": func(_ *v1alpha1.GPUReservation, _ *resourcev1.ResourceClaim, p *corev1.Pod) {
			p.Status.Phase = corev1.PodFailed
		},
		"the pod being stopped": func(_ *v1alpha1.GPUReservation, _ *resourcev1.ResourceClaim, p *corev1.Pod) {
			p.DeletionTimestamp = &at
		},
	} {
		g, c, p := idleHeld(at.Time)
		change(g, c, p)
		if got, err := holding(g, c, p); err == nil && got == want {
			t.Errorf("%s: taken for the same hold", name)
		}
	}
}

// oldRelease is the course of the product that released for inactivity: a copy of
// the rules of its Figures.Decide and releaseForInactivity (commit b1875e07) for a
// reservation that is idle since since, looked at by the controller every interval.
type oldRelease struct {
	threshold, delay time.Duration
	since, ends      time.Time // ends: the normal end, zero for none
	lifetime         string    // "", asked or approved; it kept only an approved one
	on               bool
	at, published    time.Time
}

// poll is one reading at now, and the reservation as it then was.
func (o *oldRelease) poll(g *v1alpha1.GPUReservation, now time.Time) {
	t := metav1.NewTime(now)
	g.Status.Usage = &v1alpha1.GPUReservationUsage{SampledAt: &t}
	if g.Status.Phase == v1alpha1.PhaseExpired || !o.on || o.lifetime == "approved" || now.Sub(o.since) < o.threshold {
		return
	}
	delay := max(o.delay, o.threshold)
	lead := min(24*time.Hour, delay/2)
	if o.at.IsZero() && now.Before(o.since.Add(delay-lead)) {
		return
	}
	first, at := now, o.since.Add(delay)
	if !o.at.IsZero() {
		first = o.published
		if o.at.After(at) {
			at = o.at
		}
	}
	if least := first.Add(lead); least.After(at) {
		at = least
	}
	if !o.ends.IsZero() && !o.ends.After(at) {
		return // it ends before
	}
	stands := at.Equal(o.at) && !now.Before(at)
	o.at, o.published = at, first
	date := metav1.NewTime(at)
	g.Status.Usage.ReleaseAt = &date
	if stands {
		g.Status.Phase, g.Status.DeleteAfter = v1alpha1.PhaseExpired, &date
	}
}

// TestIdleLifeRed runs the steps of TestIdleFlag on a test clock against the product
// that released. The setting set to On (step 3) and a Lifetime that waits for its
// approval (step 4) are red there, and also for who looks only when the time of the
// step is over, so the release lies inside it. What the product kept by its own rules is green:
// an approved Lifetime, the release Off, and a reservation that ends before the
// date, which is why TestIdleFlag has its end far behind. So is the product that
// releases nothing.
func TestIdleLifeRed(t *testing.T) {
	simulated, onCard := usageRuns(t)
	start := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, run := range []struct {
		name     string
		set      usageSettings
		interval time.Duration
	}{{"simulated", simulated, 10 * time.Second}, {"real", onCard, time.Minute}} {
		for _, tt := range []struct {
			name string
			old  oldRelease
			red  bool
		}{
			{"3, set to On", oldRelease{on: true, ends: start.Add(idleLifeEnd - time.Hour)}, true},
			{"4, a Lifetime not approved", oldRelease{on: true, lifetime: "asked", ends: start.Add(idleLifeEnd - time.Hour)}, true},
			{"6, an approved Lifetime", oldRelease{on: true, lifetime: "approved"}, false},
			{"2, Off", oldRelease{ends: start.Add(idleLifeEnd)}, false},
			{"an end before the date", oldRelease{on: true, ends: start.Add(run.set.delay / 2)}, false},
		} {
			for _, late := range []bool{false, true} {
				o := tt.old
				o.threshold, o.delay, o.since = run.set.threshold, run.set.delay, start.Add(-20*time.Minute)
				if got := oldCourse(t, &o, run.set, run.interval, start, late); (got != nil) != tt.red {
					t.Errorf("%s, step %s, looked at only when the time is over %v: %v, want it red %v", run.name, tt.name, late, got, tt.red)
				}
			}
		}
	}
}

// oldCourse is what the watch of one step says of o: nil when it ends without an
// error. The first reading comes a moment after the step began.
func oldCourse(t *testing.T, o *oldRelease, set usageSettings, interval time.Duration, start time.Time, late bool) error {
	t.Helper()
	w := idleWatch{until: start.Add(set.delay + set.slack), apart: set.apart}
	g, _, _ := idleHeld(start)
	for now := start.Add(interval - time.Second); now.Before(start.Add(time.Hour)); now = now.Add(interval) {
		if o.poll(g, now); late && !now.After(w.until) {
			continue
		}
		if over, err := w.look(g, nil, ""); err != nil || over {
			return err
		}
	}
	t.Errorf("the watch never ended: %+v", w)
	return nil
}

// TestIdleWatchReadsTheHistory: two readings are slots of different reads, after the
// time, without use; a slot without a reading is none.
func TestIdleWatchReadsTheHistory(t *testing.T) {
	until := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name string
		end  time.Duration // the start of the last slot, after until
		used []int32
		over bool
	}{
		{"90 seconds apart", 2 * time.Minute, []int32{0, 0, 0, 0}, true},
		{"one read filled both", 90 * time.Second, []int32{0, 0, 0}, false},
		{"before the time", 0, []int32{0, 0, 0, 0, 0, 0, 0}, false},
		{"no reading between", 2 * time.Minute, []int32{0, -1, -1, 0}, true},
		{"one reading, then none", 4 * time.Minute, []int32{0, 0, -1, -1, -1, -1, -1}, false},
		{"none", 2 * time.Minute, []int32{-1, -1, -1, -1}, false},
	} {
		g, _, _ := idleHeld(until)
		w := idleWatch{until: until, apart: time.Minute}
		fine := &v1alpha1.UsageSeries{StepSeconds: 30, End: metav1.NewTime(until.Add(tt.end)), UtilizationPercent: tt.used, MemoryMiB: make([]int32, len(tt.used))}
		if over, err := w.look(g, fine, ""); err != nil || over != tt.over {
			t.Errorf("%s: over %v, %v; want %v", tt.name, over, err, tt.over)
		}
	}
	g, _, _ := idleHeld(until)
	g.Status.Conditions[0].Status = metav1.ConditionUnknown
	if _, err := (&idleWatch{until: until}).look(g, nil, ""); err == nil {
		t.Error("a reservation of unknown use passes for an idle one")
	}
	for name, tt := range map[string]struct {
		release string
		ends    time.Duration // after until
		right   bool
	}{
		"as it was set":                 {"On", time.Hour, true},
		"the setting ignored or undone": {"Off", time.Hour, false},
		"an end within the step":        {"On", 0, false},
	} {
		g, _, _ := idleHeld(until)
		ends := metav1.NewTime(until.Add(tt.ends))
		g.Status.ExpiresAt = &ends
		w := idleWatch{until: until, release: "On"}
		if _, err := w.look(g, nil, tt.release); (err == nil) != tt.right {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestIdleWatchWantsItsLifetime: in each step the kind, the approval and both the status
// and the reason of the condition say the same; one alone that says another thing is red.
func TestIdleWatchWantsItsLifetime(t *testing.T) {
	until := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	const timed, lifetime = v1alpha1.KindTimed, v1alpha1.KindLifetime
	const waits, active, no, yes = v1alpha1.ReasonAwaitingApproval, v1alpha1.ReasonLifetimeActive, metav1.ConditionFalse, metav1.ConditionTrue
	approved, refused := &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "a"}, &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "a"}
	for _, tt := range []struct {
		name, step string
		kind       v1alpha1.ReservationKind
		approval   *v1alpha1.Approval
		status     metav1.ConditionStatus // "" for no condition
		reason     string
		right      bool
	}{
		{"none asked", "", timed, nil, "", "", true},
		{"none asked, by default", "", "", nil, "", "", true},
		{"asked meanwhile", "", lifetime, nil, "", "", false},
		{"approved without being asked", "", timed, approved, "", "", false},
		{"a condition that nobody asked for", "", timed, nil, no, waits, false},
		{"waits", waits, lifetime, nil, no, waits, true},
		{"waits, and the status is true", waits, lifetime, nil, yes, waits, false},
		{"waits, and the kind went back", waits, timed, nil, no, waits, false},
		{"waits, and was approved", waits, lifetime, approved, no, waits, false},
		{"waits, and was refused", waits, lifetime, refused, no, waits, false},
		{"waits, and is active", waits, lifetime, nil, yes, active, false},
		{"waits, without a condition", waits, lifetime, nil, "", "", false},
		{"active", active, lifetime, approved, yes, active, true},
		{"active, and the status is false", active, lifetime, approved, no, active, false},
		{"active, and the kind went back", active, timed, approved, yes, active, false},
		{"active, and the approval is gone", active, lifetime, nil, yes, active, false},
		{"active, and was refused", active, lifetime, refused, yes, active, false},
		{"active, and waits again", active, lifetime, approved, no, waits, false},
		{"a step that nobody knows", "another", lifetime, approved, yes, "another", false},
	} {
		g, _, _ := idleHeld(until)
		g.Spec.Kind, g.Spec.Approval = tt.kind, tt.approval
		if tt.status != "" {
			g.Status.Conditions = append(g.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionLifetime, Status: tt.status, Reason: tt.reason})
		}
		w := idleWatch{until: until, lifetime: tt.step}
		if _, err := w.look(g, nil, ""); (err == nil) != tt.right {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}
