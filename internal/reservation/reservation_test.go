package reservation

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func TestParseSettings(t *testing.T) {
	levels := []string{"default", "gold"}
	base := func() map[string]string {
		return map[string]string{
			"timedDefault.default": "72h", "timedMaximum.default": "720h",
			"timedDefault.gold": "24h", "timedMaximum.gold": "1440h",
			"timedDefault.removed": "not read",
		}
	}
	for _, tc := range []struct {
		name    string
		edit    func(map[string]string)
		want    map[string]Timed
		wantErr string // a key the error must name; empty: no error
	}{
		{"both levels", nil, map[string]Timed{
			"default": {Default: 72 * time.Hour, Maximum: 720 * time.Hour, Minimum: DefaultMinimumDuration},
			"gold":    {Default: 24 * time.Hour, Maximum: 1440 * time.Hour, Minimum: DefaultMinimumDuration},
		}, ""},
		{"a missing maximum leaves the level unconfigured", func(m map[string]string) { delete(m, "timedMaximum.gold") }, map[string]Timed{
			"default": {Default: 72 * time.Hour, Maximum: 720 * time.Hour, Minimum: DefaultMinimumDuration},
			"gold":    {Default: 24 * time.Hour, Minimum: DefaultMinimumDuration},
		}, ""},
		{"no keys at all", func(m map[string]string) { clear(m) }, map[string]Timed{
			"default": {Minimum: DefaultMinimumDuration}, "gold": {Minimum: DefaultMinimumDuration}}, ""},
		// Decision 66: the minimum duration, 10m when absent.
		{"a minimum of a second (the e2e suites)", func(m map[string]string) { m["minimumDuration"] = "1s" }, map[string]Timed{
			"default": {Default: 72 * time.Hour, Maximum: 720 * time.Hour, Minimum: time.Second},
			"gold":    {Default: 24 * time.Hour, Maximum: 1440 * time.Hour, Minimum: time.Second},
		}, ""},
		{"invalid minimum", func(m map[string]string) { m["minimumDuration"] = "ten minutes" }, nil, "minimumDuration"},
		{"zero minimum", func(m map[string]string) { m["minimumDuration"] = "0s" }, nil, "minimumDuration"},
		{"minimum above a day", func(m map[string]string) { m["minimumDuration"] = "25h" }, nil, "minimumDuration"},
		{"minimum below a second", func(m map[string]string) { m["minimumDuration"] = "500ms" }, nil, "minimumDuration"},
		// Only an explicit minimum is checked against the maxima; an absent
		// one is the shorter of 10m and the smallest maximum (review of #192).
		{"explicit minimum above a maximum", func(m map[string]string) {
			m["minimumDuration"], m["timedMaximum.default"], m["timedDefault.default"] = "10m", "5m", "5m"
		}, nil, "minimumDuration"},
		{"absent minimum takes a shorter maximum", func(m map[string]string) { m["timedMaximum.default"], m["timedDefault.default"] = "5m", "5m" }, map[string]Timed{
			"default": {Default: 5 * time.Minute, Maximum: 5 * time.Minute, Minimum: 5 * time.Minute},
			"gold":    {Default: 24 * time.Hour, Maximum: 1440 * time.Hour, Minimum: 5 * time.Minute},
		}, ""},
		{"invalid maximum", func(m map[string]string) { m["timedMaximum.gold"] = "a month" }, nil, "timedMaximum.gold"},
		{"zero default", func(m map[string]string) { m["timedDefault.default"] = "0s" }, nil, "timedDefault.default"},
		{"negative maximum", func(m map[string]string) { m["timedMaximum.default"] = "-1h" }, nil, "timedMaximum.default"},
		{"default above maximum", func(m map[string]string) { m["timedDefault.gold"] = "2000h" }, nil, "timedDefault.gold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := base()
			if tc.edit != nil {
				tc.edit(data)
			}
			got, err := ParseSettings(data, levels)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ParseSettings = %v, want an error naming %s", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSettings: %v", err)
			}
			if len(got.Timed) != len(tc.want) {
				t.Fatalf("ParseSettings = %v, want %v", got.Timed, tc.want)
			}
			for l, w := range tc.want {
				if got.Timed[l] != w {
					t.Errorf("%s = %+v, want %+v", l, got.Timed[l], w)
				}
			}
		})
	}
}

func TestAdmit(t *testing.T) {
	s := Settings{Timed: map[string]Timed{
		"default": {Default: 72 * time.Hour, Maximum: 720 * time.Hour, Minimum: 10 * time.Minute},
		"gold":    {Default: 24 * time.Hour},
		"silver":  {Maximum: 8 * time.Hour},
	}}
	d := func(x time.Duration) *time.Duration { return &x }
	for _, tc := range []struct {
		name  string
		level string
		d     *time.Duration
		want  string // empty: admitted
	}{
		{"within", "default", d(72 * time.Hour), ""},
		{"at the maximum", "default", d(720 * time.Hour), ""},
		// Decision 66 (C3-6): the minimum, named in the message.
		{"at the minimum", "default", d(10 * time.Minute), ""},
		{"below the minimum", "default", d(time.Millisecond),
			"spec.duration 1ms is below the minimum of 10m: request at least 10m"},
		{"no minimum configured", "silver", d(time.Second), ""},
		{"over the maximum", "default", d(800 * time.Hour),
			"spec.duration 800h exceeds the maximum of level default (720h; the default is 72h): request at most 720h in total"},
		{"no duration", "default", nil, "a reservation needs a positive spec.duration: level default proposes 72h, at most 720h"},
		{"zero duration", "default", d(0), "a reservation needs a positive spec.duration: level default proposes 72h, at most 720h"},
		{"level without a maximum", "gold", d(time.Hour), "the Timed durations of level gold are not configured: ask an administrator"},
		{"level not configured", "platinum", d(time.Hour), "the Timed durations of level platinum are not configured: ask an administrator"},
		{"no level", "", d(time.Hour), "the namespace has no GPU service level: ask an administrator to set it"},
		// A level without a default never shows "0s" (it reaches users).
		{"over the maximum, no default", "silver", d(9 * time.Hour),
			"spec.duration 9h exceeds the maximum of level silver (8h; the default is not set): request at most 8h in total"},
		{"no duration, no default", "silver", nil, "a reservation needs a positive spec.duration: level silver has no default, at most 8h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := s.Admit(tc.level, tc.d)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("Admit = %v, want admitted", err)
			case tc.want != "" && (err == nil || err.Error() != tc.want):
				t.Fatalf("Admit = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestNextExpiry is decision 20, as the parked 7a branch pinned it; longest
// is now the maximum of the namespace's level.
func TestNextExpiry(t *testing.T) {
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { x := created.Add(d); return &x }
	for _, tc := range []struct {
		name      string
		prev      *time.Time
		spec      time.Duration
		longest   time.Duration
		renewable bool
		want      time.Time
		change    Change
	}{
		{"first", nil, 4 * time.Hour, 8 * time.Hour, true, *at(4 * time.Hour), First},
		{"first above a longest lowered before it", nil, 4 * time.Hour, 2 * time.Hour, true, *at(2 * time.Hour), First},
		{"first with no longest known", nil, 4 * time.Hour, 0, false, *at(4 * time.Hour), First},
		{"equal", at(4 * time.Hour), 4 * time.Hour, 8 * time.Hour, true, *at(4 * time.Hour), None},
		{"a lower longest keeps prev", at(4 * time.Hour), 4 * time.Hour, 2 * time.Hour, true, *at(4 * time.Hour), None},
		{"a lower longest keeps prev, not renewable", at(4 * time.Hour), 4 * time.Hour, 2 * time.Hour, false, *at(4 * time.Hour), None},
		{"renewal", at(4 * time.Hour), 6 * time.Hour, 8 * time.Hour, true, *at(6 * time.Hour), Renewed},
		{"renewal capped at created+longest", at(4 * time.Hour), 10 * time.Hour, 8 * time.Hour, true, *at(8 * time.Hour), Renewed},
		{"renewal above a lowered longest: nothing moves", at(4 * time.Hour), 5 * time.Hour, 2 * time.Hour, true, *at(4 * time.Hour), Capped},
		{"renewal at the cap already", at(8 * time.Hour), 10 * time.Hour, 8 * time.Hour, true, *at(8 * time.Hour), Capped},
		{"not renewable", at(4 * time.Hour), 6 * time.Hour, 8 * time.Hour, false, *at(6 * time.Hour), Deferred},
		{"not renewable, capped", at(4 * time.Hour), 10 * time.Hour, 8 * time.Hour, false, *at(8 * time.Hour), Deferred},
		{"no longest known: held, not capped", at(4 * time.Hour), 6 * time.Hour, 0, false, *at(6 * time.Hour), Deferred},
		{"shortening applies", at(4 * time.Hour), 3 * time.Hour, 8 * time.Hour, false, *at(3 * time.Hour), Shortened},
		{"shortening above a lowered longest applies", at(4 * time.Hour), 3 * time.Hour, 2 * time.Hour, true, *at(3 * time.Hour), Shortened},
		{"to the second", at(4 * time.Hour), 4*time.Hour + 500*time.Millisecond, 8 * time.Hour, true, *at(4 * time.Hour), None},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, change := NextExpiry(created, tc.prev, tc.spec, tc.longest, tc.renewable)
			if !got.Equal(tc.want) || change != tc.change {
				t.Errorf("NextExpiry = %s, %v; want %s, %v", got.Sub(created), change, tc.want.Sub(created), tc.change)
			}
		})
	}
}

func TestFormat(t *testing.T) {
	for d, want := range map[time.Duration]string{
		8 * time.Hour: "8h", 90 * time.Minute: "1h30m", 90 * time.Second: "1m30s", 720 * time.Hour: "720h", 30 * time.Second: "30s",
	} {
		if got := Format(d); got != want {
			t.Errorf("Format(%s) = %q, want %q", d, got, want)
		}
	}
}

// TestEnd: when a reservation stops holding its device, as maintenance
// judges it (Part B): never for an active Lifetime; at its deletion date in
// the Expired grace; at its expiry; before the first expiry, at creation +
// spec.duration.
func TestEnd(t *testing.T) {
	created := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	expires := created.Add(72 * time.Hour)
	deleteAfter := expires.Add(time.Hour)
	approved := &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved}
	lifetimeOn := []metav1.Condition{{Type: v1alpha1.ConditionLifetime, Status: metav1.ConditionTrue}}
	tests := []struct {
		name        string
		ga          v1alpha1.GPUReservation
		want        time.Time
		wantEndless bool
	}{
		{"before the first expiry", v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Duration: &metav1.Duration{Duration: 24 * time.Hour}}},
			created.Add(24 * time.Hour), false},
		{"at its expiry", v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Duration: &metav1.Duration{Duration: time.Hour}},
			Status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved, ExpiresAt: &metav1.Time{Time: expires}}}, expires, false},
		{"in the Expired grace", v1alpha1.GPUReservation{Status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseExpired,
			ExpiresAt: &metav1.Time{Time: expires}, DeleteAfter: &metav1.Time{Time: deleteAfter}}}, deleteAfter, false},
		{"an active Lifetime", v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Kind: v1alpha1.KindLifetime, Approval: approved},
			Status: v1alpha1.GPUReservationStatus{Conditions: lifetimeOn}}, time.Time{}, true},
		{"no duration", v1alpha1.GPUReservation{}, time.Time{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.ga.CreationTimestamp = metav1.NewTime(created)
			end, endless := End(&tt.ga)
			if !end.Equal(tt.want) || endless != tt.wantEndless {
				t.Errorf("End = %v, %v; want %v, %v", end, endless, tt.want, tt.wantEndless)
			}
			if got, want := HoldsPast(&tt.ga, expires), endless || end.After(expires); got != want {
				t.Errorf("HoldsPast(expiry) = %v, want %v", got, want)
			}
		})
	}
	ga := tests[1].ga
	ga.CreationTimestamp = metav1.NewTime(created)
	if HoldsPast(&ga, expires) || !HoldsPast(&ga, expires.Add(-time.Second)) {
		t.Error("a reservation ending at the date does not hold past it; one ending a second later does")
	}
}

// TestLifetimeRequestClosed (decision 77): a request stays open in the
// Expired grace and closes once released for inactivity or past the
// deletion date.
func TestLifetimeRequestClosed(t *testing.T) {
	now := time.Date(2026, time.December, 12, 12, 0, 0, 0, time.UTC)
	expired := func(deleteAfter time.Time, reason string) *v1alpha1.GPUReservation {
		return &v1alpha1.GPUReservation{Status: v1alpha1.GPUReservationStatus{
			Phase:       v1alpha1.PhaseExpired,
			DeleteAfter: &metav1.Time{Time: deleteAfter},
			Conditions:  []metav1.Condition{{Type: v1alpha1.ConditionExpired, Status: metav1.ConditionTrue, Reason: reason}},
		}}
	}
	tests := []struct {
		name string
		ga   *v1alpha1.GPUReservation
		want string
	}{
		{"reserved", &v1alpha1.GPUReservation{Status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved}}, ""},
		{"in the expired grace", expired(now.Add(time.Hour), v1alpha1.ReasonDurationElapsed), ""},
		{"at the deletion date", expired(now, v1alpha1.ReasonDurationElapsed), ClosedExpired},
		{"past the deletion date", expired(now.Add(-time.Hour), v1alpha1.ReasonDurationElapsed), ClosedExpired},
		{"released for inactivity", expired(now.Add(time.Hour), v1alpha1.ReasonIdleReleased), ClosedIdleReleased},
		{"released for inactivity, past the date", expired(now.Add(-time.Hour), v1alpha1.ReasonIdleReleased), ClosedIdleReleased},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := LifetimeRequestClosed(tt.ga, now); got != tt.want {
				t.Errorf("LifetimeRequestClosed = %q, want %q", got, tt.want)
			}
		})
	}
	if !IdleReleased(tests[4].ga) || IdleReleased(tests[1].ga) {
		t.Error("IdleReleased tells a release for inactivity from an expiry wrongly")
	}
}

// TestLifetimeActive: only kind Lifetime, approved, with the condition
// Lifetime True is an active Lifetime; every other combination is Timed.
func TestLifetimeActive(t *testing.T) {
	approved := &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
	refused := &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "admin", Reason: "no"}
	for _, kind := range []v1alpha1.ReservationKind{"", v1alpha1.KindTimed, v1alpha1.KindLifetime} {
		for _, approval := range []*v1alpha1.Approval{nil, approved, refused} {
			for _, cond := range []metav1.ConditionStatus{"", metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionUnknown} {
				ga := &v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Kind: kind, Approval: approval}}
				if cond != "" {
					ga.Status.Conditions = []metav1.Condition{
						{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue},
						{Type: v1alpha1.ConditionLifetime, Status: cond},
					}
				}
				want := kind == v1alpha1.KindLifetime && approval == approved && cond == metav1.ConditionTrue
				if got := LifetimeActive(ga); got != want {
					t.Errorf("kind %q, approval %v, condition %q: LifetimeActive = %v, want %v", kind, approval, cond, got, want)
				}
			}
		}
	}
	// Another condition True is not the Lifetime condition.
	other := &v1alpha1.GPUReservation{
		Spec:   v1alpha1.GPUReservationSpec{Kind: v1alpha1.KindLifetime, Approval: approved},
		Status: v1alpha1.GPUReservationStatus{Conditions: []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue}}},
	}
	if LifetimeActive(other) {
		t.Error("an approved Lifetime without the Lifetime condition is active")
	}
	if LifetimeActive(nil) {
		t.Error("nil is active")
	}
}
