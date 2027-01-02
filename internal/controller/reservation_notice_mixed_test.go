package controller

import (
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Waiting is cleared when the request leaves the list. JoinedWaitingListAt
// survives the intervening claim allocation and a controller restart.
func TestServedNoticeRequiresStoredWait(t *testing.T) {
	joined := metav1.NewTime(time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC))
	on := Settings{NotificationEvents: []string{"request_served"}}
	before := &v1alpha1.GPUReservation{}
	before.Status.Phase = v1alpha1.PhasePending
	before.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonWaitingForAllocation,
	}}
	reserve := func(orig *v1alpha1.GPUReservation, s Settings) *v1alpha1.GPUReservation {
		t.Helper()
		next := orig.DeepCopy()
		next.Status.Phase = v1alpha1.PhaseReserved
		next.Status.Device = "gpu-0"
		next.Status.Conditions[0].Status = metav1.ConditionTrue
		recordReservationTransitions(orig, next, s)
		return next
	}
	if len(reserve(before, on).Status.Notified) != 0 {
		t.Error("ordinary allocation with no capacity wait produced a served marker")
	}
	before.Status.JoinedWaitingListAt = &joined
	disabled := reserve(before, Settings{})
	if len(disabled.Status.Notified) != 0 || len(reserve(disabled, on).Status.Notified) != 0 {
		t.Error("disabled or retroactive served notice")
	}
	served := reserve(before.DeepCopy(), on)
	if !slices.Equal(served.Status.Notified, []string{"served"}) || len(before.Status.Notified) != 0 {
		t.Fatal("wanted one served marker on the new status only")
	}
	replaced := before.DeepCopy()
	replaced.Status.Notified = slices.Clone(served.Status.Notified)
	if !slices.Equal(reserve(replaced, on).Status.Notified, []string{"served"}) {
		t.Error("re-placement repeated the served marker")
	}
}

func TestIdleNoticeOncePerStretch(t *testing.T) {
	on := Settings{NotificationEvents: []string{"idle_warning"}}
	first := metav1.NewTime(time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC))
	local := metav1.NewTime(first.In(time.FixedZone("UTC+1", 3600)))
	second := metav1.NewTime(first.Add(2 * time.Hour))
	g := &v1alpha1.GPUReservation{}
	g.Status.Phase = v1alpha1.PhaseReserved
	g.Status.Device = "gpu-0"
	var used *metav1.Time
	step := func(state metav1.ConditionStatus, since *metav1.Time, settings Settings, want ...string) {
		t.Helper()
		next := g.DeepCopy()
		next.Status.Usage = &v1alpha1.GPUReservationUsage{IdleSince: since, LastActivity: used}
		next.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionIdle, Status: state}}
		recordReservationTransitions(g, next, settings)
		if !slices.Equal(next.Status.Notified, want) {
			t.Fatalf("idle %s: got %v, want %v", state, next.Status.Notified, want)
		}
		g = next
	}
	const one = "idle@2026-12-20T09:00:00Z"
	step(metav1.ConditionTrue, &first, Settings{})
	step(metav1.ConditionFalse, nil, on)
	step(metav1.ConditionTrue, nil, on)
	step(metav1.ConditionFalse, nil, on)
	step(metav1.ConditionTrue, &first, on, one)
	step(metav1.ConditionTrue, &first, on, one)
	step(metav1.ConditionUnknown, nil, on, one)
	step(metav1.ConditionTrue, &local, on, one)
	step(metav1.ConditionUnknown, nil, on, one)
	step(metav1.ConditionTrue, &second, on, one) // the outage started the clock again
	step(metav1.ConditionFalse, nil, on, one)
	used = &second
	step(metav1.ConditionTrue, &second, on, one, "idle@2026-12-20T11:00:00Z")
}

func TestMixedReservationNoticeRetention(t *testing.T) {
	const served = "served"
	const idle = "idle@2026-12-19T10:00:00Z"
	const expiry = "expiry_soon@2026-12-23T10:00:00Z"
	const stopped = "stop_time@2026-12-24T10:00:00Z"
	at := metav1.NewTime(time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC))
	stop := metav1.NewTime(at.Add(24 * time.Hour))
	s := Settings{NotificationEvents: []string{"expiry_soon", "stop_time"}, ExpiryNoticeHours: 1}
	// The latest idle cause stays protected even through a measurement gap.
	st := v1alpha1.GPUReservationStatus{
		Phase: v1alpha1.PhaseReserved, ExpiresAt: &at,
		Notified: []string{served, idle, "expiry_soon@2026-12-20T10:00:00Z", "stop_time@2026-12-20T10:00:00Z",
			"expiry_soon@2026-12-21T10:00:00Z", "stop_time@2026-12-21T10:00:00Z",
			"expiry_soon@2026-12-22T10:00:00Z", "stop_time@2026-12-22T10:00:00Z"},
	}
	want := []string{served, idle, "expiry_soon@2026-12-21T10:00:00Z", "stop_time@2026-12-21T10:00:00Z",
		"expiry_soon@2026-12-22T10:00:00Z", "stop_time@2026-12-22T10:00:00Z", expiry, stopped}
	recordExpiryNotice(&st, s, at.Add(-time.Hour))
	st.Phase, st.PodsStopAt = v1alpha1.PhaseExpired, &stop
	recordStopNotice(&st, s, stop.Time)
	if !slices.Equal(st.Notified, want) {
		t.Fatalf("oldest inactive markers must leave first, got %v", st.Notified)
	}
	for i := range 10 {
		since := metav1.NewTime(at.Add(time.Duration(i+1) * time.Hour))
		rememberReservationNotice(&st, "idle@"+since.UTC().Format(time.RFC3339))
		if len(st.Notified) != 8 || !slices.Contains(st.Notified, served) || !slices.Contains(st.Notified, expiry) ||
			!slices.Contains(st.Notified, stopped) || !slices.Contains(st.Notified, "idle@"+since.UTC().Format(time.RFC3339)) {
			t.Fatalf("cycle %d lost a protected cause: %v", i, st.Notified)
		}
	}
	unchanged := slices.Clone(st.Notified)
	recordStopNotice(&st, s, stop.Time)
	if !slices.Equal(st.Notified, unchanged) {
		t.Error("replay changed marker order or contents")
	}
}
