package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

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
		time.Minute, testReconciler.idleSettings, testReconciler.usageChanged)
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
	if got := p.Settings().Idle.Threshold; got != usage.DefaultThreshold {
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
		if got := p.Settings().Idle.Threshold; got != c.want {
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

	// A restart 8 h later: the first window is capped at 6 h, so the 2 h
	// before it are not covered and the idle clock restarts at its start.
	clock.add(8 * time.Hour)
	p = attachUsage(t, src, clock)
	if err := pollOnce(t, p); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if w := src.lastWindow(); w != usageBackfillCap {
		t.Errorf("first window after 8 h = %s, want the cap %s", w, usageBackfillCap)
	}
	restarted := clock.Now().Add(-usageBackfillCap).UTC().Truncate(time.Second)
	waitForAssignment(t, ga, "idle clock restarted at the capped window's start", func(g *v1alpha1.GPUReservation) bool {
		u := g.Status.Usage
		return u != nil && u.IdleSince != nil && u.IdleSince.Time.Equal(restarted)
	})

	// The source fails: unknown, never idle.
	src.set(nil, context.DeadlineExceeded)
	clock.add(time.Minute)
	_ = pollOnce(t, p)
	if v, ok := gaugeValue(t, metricActivitySourceUp); !ok || v != 0 {
		t.Errorf("%s = %v (%v) after a failed read, want 0", metricActivitySourceUp, v, ok)
	}
	got = waitForAssignment(t, ga, "Idle Unknown with unknownSince", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionIdle, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable) &&
			g.Status.Usage != nil && g.Status.Usage.UnknownSince != nil
	})

	// The source is switched off (--activity-source=none after a restart):
	// the next reconcile removes the Idle condition and status.usage, and
	// with them the reservation's usage series.
	testReconciler.usage.Store(nil)
	testReconciler.usageChanged <- event.GenericEvent{Object: got}
	waitForAssignment(t, ga, "no Idle condition and no usage without a source", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Usage == nil && meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionIdle) == nil
	})
	eventually(t, waitTimeout, "no usage series of the reservation", func(context.Context) (bool, string) {
		var left []string
		for _, name := range []string{metricReservationsIdle, metricReservationsUnknown, metricReservationsOversized} {
			if f := gather(t)[name]; f != nil {
				for _, s := range labelSets(f) {
					if strings.Contains(s, "pool="+testPoolB) {
						left = append(left, name+"{"+s+"}")
					}
				}
			}
		}
		return len(left) == 0, strings.Join(left, " ")
	})
}

// pollReader is a cache holding fixed reservations, claims and slices, and
// no GPUPools.
type pollReader struct {
	gas    []v1alpha1.GPUReservation
	claims []resourcev1.ResourceClaim
	slices []resourcev1.ResourceSlice
}

func (r *pollReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("not supported")
}

func (r *pollReader) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	switch l := list.(type) {
	case *v1alpha1.GPUReservationList:
		l.Items = slices.Clone(r.gas)
	case *resourcev1.ResourceClaimList:
		l.Items = slices.Clone(r.claims)
	case *resourcev1.ResourceSliceList:
		l.Items = slices.Clone(r.slices)
	case *v1alpha1.GPUPoolList:
	default:
		return fmt.Errorf("list %T is not supported", list)
	}
	return nil
}

func pollCount(t *testing.T, result string) float64 {
	t.Helper()
	var m dto.Metric
	if err := activityPolls.WithLabelValues(result).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// TestUsagePollResults: a reservation on two devices the source does not
// report counts two unmatched devices; a poll that read the source but could
// not signal before its deadline is a signal error, not a source error; a
// failed read is a source error.
func TestUsagePollResults(t *testing.T) {
	ga := v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "poll", Name: "two", UID: "uid-two"},
		Spec:       v1alpha1.GPUReservationSpec{Pool: testPoolB, Memory: sliceOf("80Gi")},
		Status:     v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved},
	}
	claim := resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "poll", Name: ClaimName("two")},
		Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
			Results: []resourcev1.DeviceRequestAllocationResult{
				{Request: RequestName, Driver: testDriverB, Pool: testSlicePool, Device: "gpu-0-full"},
				{Request: RequestName, Driver: testDriverB, Pool: testSlicePool, Device: "gpu-1-full"},
			},
		}}},
	}
	reader := &pollReader{gas: []v1alpha1.GPUReservation{ga}, claims: []resourcev1.ResourceClaim{claim}}
	src := &fakeSource{}
	settings := func() usage.Settings { return usage.Settings{Threshold: time.Hour} }

	// Nobody reads the channel: the signal misses the deadline.
	p := newUsagePoller(reader, src, usage.Attributes{UUID: []string{testCardAttribute}}, time.Minute, settings, make(chan event.GenericEvent))
	signalBefore, errorBefore := pollCount(t, pollSignalError), pollCount(t, pollError)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := p.poll(ctx)
	var se *sourceError
	if !errors.Is(err, errSignal) || errors.As(err, &se) {
		t.Errorf("poll = %v, want a signal error and no source error", err)
	}
	if v, ok := gaugeValue(t, metricActivitySourceUp); !ok || v != 1 {
		t.Errorf("%s = %v (%v), want 1: the source was read", metricActivitySourceUp, v, ok)
	}
	if v, ok := gaugeValue(t, metricActivityDevicesUnmatched); !ok || v != 2 {
		t.Errorf("%s = %v (%v), want 2 devices", metricActivityDevicesUnmatched, v, ok)
	}
	if d := pollCount(t, pollSignalError) - signalBefore; d != 1 {
		t.Errorf("signal errors counted %v, want 1", d)
	}
	if d := pollCount(t, pollError) - errorBefore; d != 0 {
		t.Errorf("errors counted %v, want 0 for a signal error", d)
	}

	// A failed read, with a reader for the signal: a source error only.
	src.set(nil, errors.New("down"))
	p = newUsagePoller(reader, src, usage.Attributes{UUID: []string{testCardAttribute}}, time.Minute, settings, make(chan event.GenericEvent, 1))
	err = p.poll(testCtx(t))
	if !errors.As(err, &se) || errors.Is(err, errSignal) {
		t.Errorf("poll = %v, want a source error only", err)
	}
	if d := pollCount(t, pollError) - errorBefore; d != 1 {
		t.Errorf("errors counted %v, want 1", d)
	}
}

// TestUsagePollMIGProfiles: with the controller's default attributes, a
// reservation on an NVIDIA MIG slice (no GPU instance attribute) is measured
// through its profile when it is the only one of its kind on the card
// (decision 59); a slice whose profile repeats stays unknown, and that is
// logged once at info with the reason, not at every poll (PH-6).
func TestUsagePollMIGProfiles(t *testing.T) {
	const card, driver, pool = "GPU-d27f47e7", "gpu.nvidia.com", "node-gpu"
	mig := func(name, profile string) resourcev1.Device {
		return resourcev1.Device{Name: name, Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			"parentUUID": {StringValue: ptrTo(card)}, "uuid": {StringValue: ptrTo("MIG-" + name)}, "profile": {StringValue: ptrTo(profile)}}}
	}
	sl := resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{Driver: driver, Pool: resourcev1.ResourcePool{Name: pool, Generation: 1},
		Devices: []resourcev1.Device{mig("gpu-0-mig-3g40gb-9-4", "3g.40gb"), mig("gpu-0-mig-1g10gb-19-2", "1g.10gb"), mig("gpu-0-mig-1g10gb-19-3", "1g.10gb")}}}
	reserved := func(name, device string) (v1alpha1.GPUReservation, resourcev1.ResourceClaim) {
		ga := v1alpha1.GPUReservation{
			ObjectMeta: metav1.ObjectMeta{Namespace: "poll", Name: name, UID: types.UID("uid-" + name)},
			Spec:       v1alpha1.GPUReservationSpec{Pool: testPoolB, Memory: sliceOf("40192Mi")},
			Status:     v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved},
		}
		claim := resourcev1.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "poll", Name: ClaimName(name)},
			Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
				Results: []resourcev1.DeviceRequestAllocationResult{{Request: RequestName, Driver: driver, Pool: pool, Device: device}},
			}}},
		}
		return ga, claim
	}
	big, bigClaim := reserved("big", "gpu-0-mig-3g40gb-9-4")
	small, smallClaim := reserved("small", "gpu-0-mig-1g10gb-19-2")
	// Unknown already (a source outage, or a status read after a restart):
	// its reason is still logged once.
	small.Status.Usage = &v1alpha1.GPUReservationUsage{UnknownSince: &metav1.Time{Time: time.Now().Add(-time.Hour)}}
	reader := &pollReader{gas: []v1alpha1.GPUReservation{big, small}, claims: []resourcev1.ResourceClaim{bigClaim, smallClaim},
		slices: []resourcev1.ResourceSlice{sl}}
	src := &fakeSource{}
	reading := func(profile string) usage.Reading {
		return usage.Reading{PeakPercent: 40, AvgPercent: 20, PowerWatts: math.NaN(), TemperatureC: math.NaN(), Profiles: []string{profile}}
	}
	src.set(map[usage.Device]usage.Reading{
		{UUID: card, Instance: "1"}: reading("3g.40gb"), {UUID: card, Instance: "13"}: reading("1g.10gb"), {UUID: card, Instance: "14"}: reading("1g.10gb"),
	}, nil)
	p := newUsagePoller(reader, src, activityAttributes(ActivityConfig{UUIDAttributes: SplitList(DefaultActivityUUIDAttributes)}),
		time.Minute, func() usage.Settings { return usage.Settings{Threshold: time.Hour} }, make(chan event.GenericEvent, 16))
	clock := &fakeClock{now: time.Now()}
	p.now = clock.Now
	var buf bytes.Buffer
	ctx := logf.IntoContext(testCtx(t), logr.FromSlogHandler(slog.NewTextHandler(&buf, nil)))
	poll := func() {
		t.Helper()
		if err := p.poll(ctx); err != nil {
			t.Fatalf("poll: %v", err)
		}
	}
	for range 2 {
		poll()
		clock.add(time.Minute)
	}
	logged := strings.Split(buf.String(), "\n")
	if f, _ := p.get(big.UID); f.SampledAt.IsZero() || f.PeakPercent != 40 {
		t.Errorf("3g.40gb reservation figures = %+v; want measured through GPU instance 1", f)
	}
	if f, _ := p.get(small.UID); !f.SampledAt.IsZero() || f.UnknownSince.IsZero() {
		t.Errorf("1g.10gb reservation figures = %+v; want unknown: two 1g.10gb slices on the card", f)
	}
	if v, ok := gaugeValue(t, metricActivityDevicesUnmatched); !ok || v != 1 {
		t.Errorf("%s = %v (%v), want 1", metricActivityDevicesUnmatched, v, ok)
	}
	var unknown []string
	for _, l := range logged {
		if strings.Contains(l, "usage is unknown") {
			unknown = append(unknown, l)
		}
	}
	if len(unknown) != 1 || !strings.Contains(unknown[0], "level=INFO") || !strings.Contains(unknown[0], "reservation=small") ||
		!strings.Contains(unknown[0], "gpu-0-mig-1g10gb-19-2") {
		t.Errorf("unknown-usage log lines = %q; want one, naming reservation small and its device", unknown)
	}

	// The driver republishes the pool (a new generation, a re-cut): the
	// window may still hold series of the layout before, so the card is
	// not matched until a whole window (and the scrape slack) has passed.
	reader.slices[0].Spec.Pool.Generation = 2
	for i := range 3 {
		poll()
		f, _ := p.get(big.UID)
		if settled := i == 2; (f.UnknownSince.IsZero()) != settled {
			t.Errorf("poll %d after the new generation: 3g.40gb figures %+v; want unknown for two polls, measured at the third", i, f)
		}
		clock.add(time.Minute)
	}
}

// TestUsagePollWaitsForTheCopy: while the copy is behind the poller reads
// nothing and changes no figure; a claim the copy lacks would make the use of a
// reservation that runs unknown.
func TestUsagePollWaitsForTheCopy(t *testing.T) {
	p := newUsagePoller(&pollReader{}, &fakeSource{}, usage.Attributes{}, time.Minute, func() usage.Settings { return usage.Settings{} }, nil)
	kept := usage.Figures{IdleSince: time.Now().Add(-time.Hour)}
	p.figures["runs"] = kept
	p.ready = func() bool { return false }
	if err := p.poll(t.Context()); err != nil {
		t.Error(err)
	}
	if got, ok := p.get("runs"); !ok || !got.IdleSince.Equal(kept.IdleSince) {
		t.Errorf("figures %+v (%v), want them as they were", got, ok)
	}
	p.ready = func() bool { return true }
	if err := p.poll(t.Context()); err != nil {
		t.Error(err)
	}
	if _, ok := p.get("runs"); ok {
		t.Error("with a complete copy the poller must read it and forget what is gone")
	}
}

// TestUsagePollerWindow: the window since the last poll is capped like the
// first one.
func TestUsagePollerWindow(t *testing.T) {
	now := time.Now()
	p := newUsagePoller(&pollReader{}, &fakeSource{}, usage.Attributes{}, time.Minute, nil, nil)
	if w := p.window(nil, now); w != time.Minute {
		t.Errorf("first window without a stored sample = %s, want the interval", w)
	}
	p.lastPoll = now.Add(-30 * time.Second)
	if w := p.window(nil, now); w != 30*time.Second {
		t.Errorf("window = %s, want the 30 s since the last poll", w)
	}
	p.lastPoll = now.Add(-8 * time.Hour)
	if w := p.window(nil, now); w != usageBackfillCap {
		t.Errorf("window 8 h after the last poll = %s, want the cap %s", w, usageBackfillCap)
	}
}

// TestUsagePollerStart: the poller runs on the leader only and its Start
// returns when its context ends.
func TestUsagePollerStart(t *testing.T) {
	p := newUsagePoller(&pollReader{}, &fakeSource{}, usage.Attributes{}, 10*time.Millisecond,
		func() usage.Settings { return usage.Settings{Threshold: time.Hour} }, make(chan event.GenericEvent, 1))
	if !p.NeedLeaderElection() {
		t.Error("the poller must run on the leader only")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Start(ctx) }()
	time.Sleep(50 * time.Millisecond) // a few polls
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Start = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after its context ended")
	}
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

// idleReady reserves a whole card of pool b that, as far as the poller can
// tell, was reserved an hour ago, and gives the reconciler a poller whose
// clock starts a minute after that; set drives the card's activity.
func idleReady(t *testing.T, name string) (ga *v1alpha1.GPUReservation, clock *fakeClock, p *usagePoller, set func(pct float64)) {
	t.Helper()
	requirePoolBFree(t)
	ns := newNamespace(t, true)
	ga = createAssignment(t, ns, name, time.Hour, onPool(testPoolB, "80Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	pod := waitForPod(t, ga)
	allocateDevice(t, ga, pod, testDriverB, testSlicePool, "gpu-0-full")
	waitForPodGone(t, ga)
	removeEntry(t, ga, pod.UID)
	waitForAssignment(t, ga, "phase Reserved", func(g *v1alpha1.GPUReservation) bool { return g.Status.Phase == v1alpha1.PhaseReserved })

	start := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur, err := getAssignment(testCtx(t), ga)
		if err != nil {
			return err
		}
		meta.FindStatusCondition(cur.Status.Conditions, v1alpha1.ConditionReserved).LastTransitionTime = metav1.NewTime(start)
		return k8sClient.Status().Update(testCtx(t), cur)
	})
	if err != nil {
		t.Fatalf("backdate the reservation: %v", err)
	}
	eventually(t, waitTimeout, "the controller's cache has the reservation reserved an hour ago", func(ctx context.Context) (bool, string) {
		var cur v1alpha1.GPUReservation
		if err := testReconciler.client.Get(ctx, client.ObjectKeyFromObject(ga), &cur); err != nil {
			return false, err.Error()
		}
		at := reservedAt(&cur)
		return at.Equal(start), at.String()
	})

	src := &fakeSource{}
	clock = &fakeClock{now: start.Add(time.Minute)}
	p = attachUsage(t, src, clock)
	card := usage.Device{UUID: testCardB}
	set = func(pct float64) {
		src.set(map[usage.Device]usage.Reading{card: {PeakPercent: pct, AvgPercent: pct, PeakMemory: 1 << 30}}, nil)
	}
	return ga, clock, p, set
}

// TestUnusedGPUStaysReserved: an unused GPU gives the flag and one Warning
// event, and the reservation stays for its team to use, far past the stored
// release delay with the release On.
func TestUnusedGPUStaysReserved(t *testing.T) {
	setParamKey(t, usage.ParamIdleThreshold, "1m")
	setParamKey(t, usage.ParamIdleReleaseDelay, "2m")
	setParamKey(t, usage.ParamIdleRelease, "On")
	eventually(t, waitTimeout, "the controller reads the threshold", func(context.Context) (bool, string) {
		got := testReconciler.teamPublisher.Settings().Idle
		return got.Threshold == time.Minute, fmt.Sprintf("%+v", got)
	})
	ga, clock, p, set := idleReady(t, "unused")
	set(35)
	if err := pollOnce(t, p); err != nil {
		t.Fatalf("poll: %v", err)
	}
	set(0)
	for _, later := range []time.Duration{time.Minute, 2 * time.Minute, 100 * time.Hour} {
		clock.add(later)
		if err := pollOnce(t, p); err != nil {
			t.Fatalf("poll: %v", err)
		}
	}
	stays := func(what string) {
		t.Helper()
		consistently(t, 2*time.Second, what, func(ctx context.Context) string {
			cur, err := getAssignment(ctx, ga)
			if err != nil {
				return err.Error()
			}
			if !cur.DeletionTimestamp.IsZero() || cur.Status.Phase != v1alpha1.PhaseReserved || cur.Status.DeleteAfter != nil {
				return describe(cur)
			}
			return ""
		})
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, eventGPUIdle)
	stays("an unused GPU")
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventGPUIdle); n != 1 {
		t.Errorf("%d warnings, want 1", n)
	}
	createPod(t, consumerPod(ga.Namespace, "again", ClaimName(ga.Name)))
}
