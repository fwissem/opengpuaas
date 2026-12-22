package controller

import (
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The caller supplies the date of the timing event.
// Keep the clock explicit so these tests need neither a cluster nor sleeps.
func TestDueReservationNotice(t *testing.T) {
	stop := metav1.NewTime(time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC))
	const lead = 24 * time.Hour
	const expiryKey = "expiry_soon@2026-12-23T08:00:00Z"
	const stopKey = "stop_time@2026-12-23T08:00:00Z"
	both := []string{"expiry_soon", "stop_time"}
	expiry := []string{"expiry_soon"}
	atStop := []string{"stop_time"}

	for _, tc := range []struct {
		name    string
		offset  time.Duration
		enabled []string
		seen    []string
		want    string
	}{
		{"default off before stop", -lead, nil, nil, ""},
		{"default off at stop", 0, nil, nil, ""},
		{"too early", -lead - time.Second, both, nil, ""},
		{"lead boundary", -lead, both, nil, expiryKey},
		{"enabled inside window", -time.Minute, expiry, nil, expiryKey},
		{"stop only waits", -time.Second, atStop, nil, ""},
		{"last second before stop", -time.Second, both, nil, expiryKey},
		{"expiry window ends at stop", 0, expiry, nil, ""},
		{"stop boundary", 0, atStop, nil, stopKey},
		{"old stop marker does not silence renewal", 0, atStop, []string{"stop_time@2026-12-22T08:00:00Z"}, stopKey},
		{"past stop", time.Second, atStop, nil, stopKey},
		{"expiry marker does not silence stop", 0, both, []string{expiryKey}, stopKey},
		{"expiry already recorded", -time.Hour, both, []string{expiryKey}, ""},
		{"stop already recorded", time.Second, both, []string{expiryKey, stopKey}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := dueReservationNotice(stop.Add(tc.offset), &stop, lead, tc.enabled, tc.seen)
			if got != tc.want {
				t.Fatalf("marker = %q, want %q", got, tc.want)
			}
		})
	}
	if got := dueReservationNotice(stop.Time, nil, lead, both, nil); got != "" {
		t.Errorf("no stop scheduled, got marker %q", got)
	}
}

// A restarted controller sees only the stored markers. Renewal changes the
// cause, while representing the same instant in another zone does not.
func TestReservationNoticeRearm(t *testing.T) {
	const lead = 6 * time.Hour
	events := []string{"expiry_soon", "stop_time"}
	first := metav1.NewTime(time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC))
	next := metav1.NewTime(first.Add(48 * time.Hour))
	now := first.Add(-lead)
	key := dueReservationNotice(now, &first, lead, events, nil)
	if key != "expiry_soon@2026-12-23T08:00:00Z" {
		t.Fatalf("first marker = %q", key)
	}
	stored := []string{key}
	local := metav1.NewTime(first.In(time.FixedZone("UTC+1", 3600)))
	if got := dueReservationNotice(now.Add(time.Minute), &local, lead, events, slices.Clone(stored)); got != "" {
		t.Errorf("duplicate marker after restart: %q", got)
	}
	if got := dueReservationNotice(now, &next, lead, events, stored); got != "" {
		t.Errorf("renewal emitted before its new window: %q", got)
	}
	if got := dueReservationNotice(next.Add(-lead), &next, lead, events, stored); got != "expiry_soon@2026-12-25T08:00:00Z" {
		t.Errorf("renewed marker = %q", got)
	}
}

func TestReadReservationNoticeSettings(t *testing.T) {
	r := &paramsReader{data: map[string]string{teams.ParamTeamLabel: testTeamKey}}
	p := NewTeamPublisher(nil, nil, policyParamsKey)
	p.reader = r
	ctx := testCtx(t)
	for _, tc := range []struct {
		events, hours string
		want          []string
		lead          int
	}{
		{"", "", nil, 24},
		{"stop_time,expiry_soon", "48", []string{"expiry_soon", "stop_time"}, 48},
		{"", "", nil, 24},
		{"other", "0", nil, 24},
		{"stop_time,stop_time", "169", nil, 24},
	} {
		r.data["notificationEvents"], r.data["expiryNoticeHours"] = tc.events, tc.hours
		p.readSettings(ctx)
		s := p.Settings()
		if !slices.Equal(s.NotificationEvents, tc.want) || s.ExpiryNoticeHours != tc.lead {
			t.Errorf("events %q hours %q: got %v and %d", tc.events, tc.hours, s.NotificationEvents, s.ExpiryNoticeHours)
		}
	}
}

func TestReservationNoticeWindowAndRetention(t *testing.T) {
	now := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)
	s := Settings{NotificationEvents: []string{"expiry_soon", "stop_time"}, ExpiryNoticeHours: 1}
	end := metav1.NewTime(now.Add(2 * time.Hour))
	st := v1alpha1.GPUReservationStatus{ExpiresAt: &end, Phase: v1alpha1.PhaseReserved}
	if d := recordExpiryNotice(&st, s, now); d != time.Hour || len(st.Notified) != 0 {
		t.Fatalf("want a timer only, got %v and %d markers", d, len(st.Notified))
	}
	for i := range 5 {
		at := metav1.NewTime(end.Add(time.Duration(i) * 24 * time.Hour))
		stop := metav1.NewTime(at.Add(24 * time.Hour))
		st.Phase, st.ExpiresAt, st.PodsStopAt = v1alpha1.PhaseReserved, &at, nil
		recordExpiryNotice(&st, s, at.Add(-time.Hour))
		recordExpiryNotice(&st, s, at.Time)
		st.Phase, st.PodsStopAt = v1alpha1.PhaseExpired, &stop
		recordStopNotice(&st, s, stop.Add(-time.Second))
		if len(st.Notified) != min(8, 2*i+1) {
			t.Fatalf("cycle %d: unexpected markers before pod stop %v", i, st.Notified)
		}
		recordStopNotice(&st, s, stop.Time)
		recordStopNotice(&st, s, stop.Time)
		if len(st.Notified) != min(8, 2*(i+1)) {
			t.Fatalf("cycle %d: unexpected marker count %d", i, len(st.Notified))
		}
	}
	if st.Notified[0] != "expiry_soon@2026-12-24T10:00:00Z" || st.Notified[7] != "stop_time@2026-12-28T10:00:00Z" {
		t.Error("did not preserve the eight newest timing markers")
	}
}

// A reserved assignment has not yet published a pod stop time. Its expiry
// warning is due before its actual end, independent of the later stop delay.
func TestReservationNoticeBeforeExpiry(t *testing.T) {
	end := metav1.NewTime(time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC))
	const key = "expiry_soon@2026-12-23T08:00:00Z"
	for _, hours := range []int{1, 24, 168} {
		lead := time.Duration(hours) * time.Hour
		s := Settings{NotificationEvents: []string{"expiry_soon", "stop_time"}, ExpiryNoticeHours: hours}
		st := v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved, ExpiresAt: &end}
		if wait := recordExpiryNotice(&st, s, end.Add(-lead-time.Second)); wait != time.Second || len(st.Notified) != 0 {
			t.Errorf("lead %d: before notice window, timer %v, markers %v", hours, wait, st.Notified)
		}
		if wait := recordExpiryNotice(&st, s, end.Add(-lead)); wait != 0 || !slices.Equal(st.Notified, []string{key}) {
			t.Errorf("lead %d: actual expiry warning, timer %v, markers %v", hours, wait, st.Notified)
		}
		if wait := recordExpiryNotice(&st, s, end.Add(-time.Minute)); wait != 0 || !slices.Equal(st.Notified, []string{key}) {
			t.Errorf("lead %d: duplicate on replay, timer %v, markers %v", hours, wait, st.Notified)
		}
		// A renewal changes the actual expiry and arms its own new window.
		renewed := metav1.NewTime(end.Add(lead + time.Hour))
		st.ExpiresAt = &renewed
		if wait := recordExpiryNotice(&st, s, end.Time); wait != time.Hour || !slices.Equal(st.Notified, []string{key}) {
			t.Errorf("lead %d: renewed timer %v, markers %v", hours, wait, st.Notified)
		}
		newKey := "expiry_soon@" + renewed.UTC().Format(time.RFC3339)
		if wait := recordExpiryNotice(&st, s, renewed.Add(-lead)); wait != 0 || !slices.Equal(st.Notified, []string{key, newKey}) {
			t.Errorf("lead %d: renewed warning %v, markers %v", hours, wait, st.Notified)
		}
	}
	for _, tc := range []struct {
		phase  v1alpha1.GPUReservationPhase
		end    *metav1.Time
		events []string
		now    time.Time
	}{
		{v1alpha1.PhasePending, &end, []string{"expiry_soon"}, end.Add(-time.Minute)},
		{v1alpha1.PhaseExpired, &end, []string{"expiry_soon"}, end.Time},
		{v1alpha1.PhaseReserved, nil, []string{"expiry_soon"}, end.Add(-time.Minute)},
		{v1alpha1.PhaseReserved, &end, []string{"stop_time"}, end.Add(-time.Minute)},
		{v1alpha1.PhaseReserved, &end, []string{"expiry_soon"}, end.Time},
	} {
		st := v1alpha1.GPUReservationStatus{Phase: tc.phase, ExpiresAt: tc.end}
		s := Settings{NotificationEvents: tc.events, ExpiryNoticeHours: 24}
		if wait := recordExpiryNotice(&st, s, tc.now); wait != 0 || len(st.Notified) != 0 {
			t.Errorf("ineligible reservation armed expiry notice: %v, %v", wait, st.Notified)
		}
	}
}
