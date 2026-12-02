package controller

import (
	"context"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// fakeSource is an activity source the test drives.
type fakeSource struct {
	mu       sync.Mutex
	readings map[usage.Device]usage.Reading
	err      error
	windows  []time.Duration
}

func (s *fakeSource) Read(_ context.Context, window time.Duration) (map[usage.Device]usage.Reading, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.windows = append(s.windows, window)
	return maps.Clone(s.readings), s.err
}

func (s *fakeSource) set(readings map[usage.Device]usage.Reading, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readings, s.err = readings, err
}

func (s *fakeSource) lastWindow() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.windows[len(s.windows)-1]
}

// fakeClock is the poller's clock, moved by the test.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// attachUsage gives the suite's reconciler a poller on the fake source and
// clock, as --activity-source=simulated would, with the simulated driver's
// identity attributes. The test polls by hand; the poller is removed when
// the test ends, so the other tests run as with --activity-source=none.
func attachUsage(t *testing.T, src usage.Source, clock *fakeClock) *usagePoller {
	t.Helper()
	p := newUsagePoller(testReconciler.client, src,
		usage.Attributes{UUID: []string{testCardAttribute}, Instance: testPositionAttribute},
		time.Minute, testReconciler.idleThreshold, testReconciler.usageChanged)
	p.now = clock.Now
	testReconciler.usage.Store(p)
	t.Cleanup(func() { testReconciler.usage.Store(nil) })
	return p
}

func pollOnce(t *testing.T, p *usagePoller) error {
	t.Helper()
	return p.poll(testCtx(t))
}

// gaugeValue is the value of an unlabelled gauge of the controller's
// registry; false when it has no series.
func gaugeValue(t *testing.T, name string) (float64, bool) {
	t.Helper()
	f := gather(t)[name]
	if f == nil || len(f.GetMetric()) == 0 {
		return 0, false
	}
	return f.GetMetric()[0].GetGauge().GetValue(), true
}

// TestIdleThresholdSetting: the publisher reads idleThreshold live with the
// team label keys. Absent means 4h; an invalid value keeps the last valid
// one, and leaves the keys alone.
func TestIdleThresholdSetting(t *testing.T) {
	ctx := testCtx(t)
	key := types.NamespacedName{Namespace: policyParamsKey.Namespace, Name: "idle-" + randomSuffix(t)}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Data:       map[string]string{teams.ParamTeamLabel: testTeamKey},
	}
	if err := adminClient.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), cm) })
	p := NewTeamPublisher(nil, adminClient, key)
	p.reader = adminClient
	if got := p.Settings().IdleThreshold; got != usage.DefaultThreshold {
		t.Errorf("before any read: %s, want the default", got)
	}
	for _, c := range []struct {
		name  string
		value *string
		want  time.Duration
	}{
		{"absent is 4h", nil, 4 * time.Hour},
		{"30m", ptrTo("30m"), 30 * time.Minute},
		{"too short keeps the last valid value", ptrTo("30s"), 30 * time.Minute},
		{"not a duration keeps the last valid value", ptrTo("soon"), 30 * time.Minute},
		{"720h", ptrTo("720h"), 720 * time.Hour},
		{"empty means absent", ptrTo(""), 4 * time.Hour},
	} {
		if c.value == nil {
			delete(cm.Data, usage.ParamIdleThreshold)
		} else {
			cm.Data[usage.ParamIdleThreshold] = *c.value
		}
		if err := adminClient.Update(ctx, cm); err != nil {
			t.Fatal(err)
		}
		if !p.readSettings(ctx) {
			t.Fatalf("%s: the keys were not read", c.name)
		}
		if got := p.Settings().IdleThreshold; got != c.want {
			t.Errorf("%s: idle threshold %s, want %s", c.name, got, c.want)
		}
		if k, ok := p.Keys(); !ok || k.Team != testTeamKey {
			t.Errorf("%s: keys %+v %v, want the valid ones kept", c.name, k, ok)
		}
	}
}

func ptrTo[T any](v T) *T { return &v }

// TestUsage runs a reservation through the usage flow with a fake source:
// with no source nothing is written; then the figures and the hint appear,
// a poll with nothing new writes nothing, the Idle condition turns True
// after the threshold and False on activity, a restarted poller keeps the
// idle clock from the status, and a failing source makes it Unknown.
func TestUsage(t *testing.T) {
	// A whole card of pool b (sizes 40Gi and 80Gi), so the hint has a
	// smaller size to name; released at the end for the next tests.
	requirePoolBFree(t)
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "usage", time.Hour, onPool(testPoolB, "80Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	pod := waitForPod(t, ga)
	allocateDevice(t, ga, pod, testDriverB, testSlicePool, "gpu-0-full")
	waitForPodGone(t, ga)
	removeEntry(t, ga, pod.UID)
	got := waitForAssignment(t, ga, "phase Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && len(g.Status.Consumers) == 0
	})

	// --activity-source=none: no usage, no Idle condition.
	if got.Status.Usage != nil || meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionIdle) != nil {
		t.Fatalf("without a source: usage %+v, conditions %s; want neither", got.Status.Usage, describe(got))
	}

	src := &fakeSource{}
	clock := &fakeClock{now: time.Now()}
	p := attachUsage(t, src, clock)
	// The full device carries no partition: a whole card.
	card := usage.Device{UUID: testCardB}
	active := func(pct float64) {
		src.set(map[usage.Device]usage.Reading{card: {PeakPercent: pct, AvgPercent: pct, PeakMemory: 9 << 30}}, nil)
	}

	active(35)
	if err := pollOnce(t, p); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if v, ok := gaugeValue(t, metricActivitySourceUp); !ok || v != 1 {
		t.Errorf("%s = %v (%v) after a good read, want 1", metricActivitySourceUp, v, ok)
	}
	got = waitForAssignment(t, ga, "usage with peak, average, memory and the hint", func(g *v1alpha1.GPUReservation) bool {
		u := g.Status.Usage
		return u != nil && u.PeakGPUPercent != nil && *u.PeakGPUPercent == 35 &&
			u.AverageGPUPercent != nil && *u.AverageGPUPercent == 35 &&
			u.PeakMemory != nil && u.PeakMemory.Cmp(resource.MustParse("9Gi")) == 0 &&
			u.SuggestedSize != nil && u.SuggestedSize.Cmp(resource.MustParse("40Gi")) == 0 &&
			u.LastActivity != nil && u.SampledAt != nil &&
			hasCondition(g, v1alpha1.ConditionIdle, metav1.ConditionFalse, v1alpha1.ReasonActive)
	})

	// Nothing new, sampled a minute ago: no status write.
	clock.add(time.Minute)
	if err := pollOnce(t, p); err != nil {
		t.Fatalf("poll: %v", err)
	}
	rv := got.ResourceVersion
	consistently(t, 2*time.Second, "no status write for a poll that changes nothing", func(ctx context.Context) string {
		cur, err := getAssignment(ctx, ga)
		if err != nil {
			return err.Error()
		}
		if cur.ResourceVersion != rv {
			return "resourceVersion moved from " + rv + " to " + cur.ResourceVersion + ": " + describe(cur)
		}
		return ""
	})

	// No activity for longer than the threshold (4h): idle.
	active(0)
	clock.add(5 * time.Hour)
	if err := pollOnce(t, p); err != nil {
		t.Fatalf("poll: %v", err)
	}
	waitForAssignment(t, ga, "Idle True", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionIdle, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) &&
			g.Status.Usage != nil && g.Status.Usage.IdleSince != nil
	})

	// Activity clears it.
	active(50)
	clock.add(time.Minute)
	if err := pollOnce(t, p); err != nil {
		t.Fatalf("poll: %v", err)
	}
	got = waitForAssignment(t, ga, "Idle False on activity", func(g *v1alpha1.GPUReservation) bool {
		u := g.Status.Usage
		return hasCondition(g, v1alpha1.ConditionIdle, metav1.ConditionFalse, v1alpha1.ReasonActive) &&
			u != nil && u.IdleSince == nil && u.PeakGPUPercent != nil && *u.PeakGPUPercent == 50
	})
	lastActivity := got.Status.Usage.LastActivity.Time

	// A restart (a new poller, as after a leader change) an hour later: the
	// first window covers the hour since the last sample, so the idle clock
	// runs from the last activity instead of restarting.
	active(0)
	clock.add(time.Hour)
	p = attachUsage(t, src, clock)
	if err := pollOnce(t, p); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if w := src.lastWindow(); w < time.Hour-time.Second || w > time.Hour+time.Second {
		t.Errorf("first window after the restart = %s, want the hour since the last sample", w)
	}
	waitForAssignment(t, ga, "idle clock kept from the status", func(g *v1alpha1.GPUReservation) bool {
		u := g.Status.Usage
		return u != nil && u.IdleSince != nil && u.IdleSince.Time.Equal(lastActivity) &&
			hasCondition(g, v1alpha1.ConditionIdle, metav1.ConditionFalse, v1alpha1.ReasonActive)
	})

	// The source fails: unknown, never idle.
	src.set(nil, context.DeadlineExceeded)
	clock.add(time.Minute)
	_ = pollOnce(t, p)
	if v, ok := gaugeValue(t, metricActivitySourceUp); !ok || v != 0 {
		t.Errorf("%s = %v (%v) after a failed read, want 0", metricActivitySourceUp, v, ok)
	}
	waitForAssignment(t, ga, "Idle Unknown with unknownSince", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionIdle, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable) &&
			g.Status.Usage != nil && g.Status.Usage.UnknownSince != nil
	})
}

// TestStateCollectorUsage checks the usage gauges computed from the cache:
// idle reservations by pool and team, unknown ones by pool, and those with
// a smaller suggested size by pool and reserved size.
func TestStateCollectorUsage(t *testing.T) {
	setPublishedSizes(stateTestPool, []resource.Quantity{resource.MustParse("20Gi"), resource.MustParse("80Gi")})
	t.Cleanup(func() { setPublishedSizes(stateTestPool, nil) })
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	withIdle := func(ga v1alpha1.GPUReservation, team string, status metav1.ConditionStatus, hint string) v1alpha1.GPUReservation {
		ga.Status.Team = team
		ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionIdle, Status: status, Reason: "x"}}
		if hint != "" {
			q := resource.MustParse(hint)
			ga.Status.Usage = &v1alpha1.GPUReservationUsage{SuggestedSize: &q}
		}
		return ga
	}
	a := stateTestPool
	reader := &listReader{
		namespaces: []corev1.Namespace{stateNamespace("team-x", true), stateNamespace("team-y", true)},
		assignments: []v1alpha1.GPUReservation{
			withIdle(stateAssignment("team-x", "idle-1", a, "80Gi", v1alpha1.PhaseReserved, now.Add(time.Hour)), "team-x", metav1.ConditionTrue, "20Gi"),
			withIdle(stateAssignment("team-x", "idle-2", a, "20Gi", v1alpha1.PhaseExpired, now), "team-x", metav1.ConditionTrue, ""),
			withIdle(stateAssignment("team-y", "active", a, "80Gi", v1alpha1.PhaseReserved, now.Add(time.Hour)), "team-y", metav1.ConditionFalse, "20Gi"),
			withIdle(stateAssignment("team-y", "unknown", a, "20Gi", v1alpha1.PhaseReserved, now.Add(time.Hour)), "team-y", metav1.ConditionUnknown, ""),
			// No source: no Idle condition, no series.
			stateAssignment("team-y", "unmeasured", a, "20Gi", v1alpha1.PhaseReserved, now.Add(time.Hour)),
		},
	}
	c := &stateCollector{now: func() time.Time { return now }}
	c.setSource(&stateSource{reader: reader, pools: []string{a}, keys: stateKeys})
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)
	check := func(name string, want []string) {
		t.Helper()
		slices.Sort(want)
		if got := series(t, reg, name); !slices.Equal(got, want) {
			t.Errorf("%s:\n got  %v\n want %v", name, got, want)
		}
	}
	check(metricReservationsIdle, []string{"pool=" + a + ",team=team-x=2", "pool=" + a + ",team=team-y=0"})
	check(metricReservationsUnknown, []string{"pool=" + a + "=1"})
	check(metricReservationsOversized, []string{"pool=" + a + ",size=80Gi=2"})
}
