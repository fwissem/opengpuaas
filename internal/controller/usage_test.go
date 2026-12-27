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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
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

// idleParams creates a parameter ConfigMap with the team key and data, and
// a publisher that reads it uncached.
func idleParams(t *testing.T, data map[string]string) (*corev1.ConfigMap, *TeamPublisher) {
	t.Helper()
	ctx := testCtx(t)
	key := types.NamespacedName{Namespace: policyParamsKey.Namespace, Name: "idle-release-" + randomSuffix(t)}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Data:       map[string]string{teams.ParamTeamLabel: testTeamKey},
	}
	maps.Copy(cm.Data, data)
	if err := adminClient.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), cm) })
	p := NewTeamPublisher(nil, adminClient, key)
	p.reader = adminClient
	return cm, p
}

// TestIdleReleaseFailSafe: the release is Off until a valid idleRelease has
// been read: before any read, after an unreadable ConfigMap, and after an
// invalid first value; an absent key means On (decision 25), and On and Off
// are read in any case. An invalid delay alone never turns it on.
func TestIdleReleaseFailSafe(t *testing.T) {
	ctx := testCtx(t)
	_, p := idleParams(t, nil)
	if got := p.Settings().Idle; got.Release {
		t.Errorf("before any read: %+v, want the release Off", got)
	}
	unreadable := NewTeamPublisher(nil, adminClient, types.NamespacedName{Namespace: policyParamsKey.Namespace, Name: "absent-" + randomSuffix(t)})
	unreadable.reader = adminClient
	if unreadable.readSettings(ctx) || unreadable.Settings().Idle.Release {
		t.Errorf("an unreadable ConfigMap at start: release %v, want Off", unreadable.Settings().Idle.Release)
	}
	for _, c := range []struct {
		name        string
		data        map[string]string
		wantRelease bool
		wantDelay   time.Duration
	}{
		{"absent key is On", nil, true, 48 * time.Hour},
		{"first read off in lower case", map[string]string{usage.ParamIdleRelease: "off"}, false, 48 * time.Hour},
		{"first read on in lower case", map[string]string{usage.ParamIdleRelease: "on"}, true, 48 * time.Hour},
		{"first read invalid stays Off", map[string]string{usage.ParamIdleRelease: "false"}, false, 48 * time.Hour},
		{"an invalid delay alone keeps the default, the release Off",
			map[string]string{usage.ParamIdleRelease: "nope", usage.ParamIdleReleaseDelay: "7d"}, false, 48 * time.Hour},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, p := idleParams(t, c.data)
			if !p.readSettings(testCtx(t)) {
				t.Fatal("the keys were not read")
			}
			if got := p.Settings().Idle; got.Release != c.wantRelease || got.ReleaseDelay != c.wantDelay {
				t.Errorf("%+v, want release %v after %s", got, c.wantRelease, c.wantDelay)
			}
		})
	}
}

// TestIdleReleaseSetting: the publisher reads idleRelease and
// idleReleaseDelay live. Absent means On after 48h; an invalid value keeps
// the last valid one; a change of either requeues every reservation, so
// turning the release off withdraws the scheduled ones at once.
func TestIdleReleaseSetting(t *testing.T) {
	ctx := testCtx(t)
	cm, p := idleParams(t, nil)
	for _, c := range []struct {
		name           string
		release, delay *string
		wantRelease    bool
		wantDelay      time.Duration
		requeue        bool
	}{
		{"absent is On after 48h", nil, nil, true, 48 * time.Hour, true}, // the first read
		{"Off after 4m", ptrTo("Off"), ptrTo("4m"), false, 4 * time.Minute, true},
		{"invalid values keep the last valid ones", ptrTo("nope"), ptrTo("1m"), false, 4 * time.Minute, false},
		{"On again", ptrTo("On"), ptrTo("4m"), true, 4 * time.Minute, true},
		{"invalid values keep On", ptrTo("true"), ptrTo("7d"), true, 4 * time.Minute, false},
		{"empty means absent", ptrTo(""), ptrTo(""), true, 48 * time.Hour, true},
	} {
		for k, v := range map[string]*string{usage.ParamIdleRelease: c.release, usage.ParamIdleReleaseDelay: c.delay} {
			if v == nil {
				delete(cm.Data, k)
			} else {
				cm.Data[k] = *v
			}
		}
		if err := adminClient.Update(ctx, cm); err != nil {
			t.Fatal(err)
		}
		if !p.readSettings(ctx) {
			t.Fatalf("%s: the keys were not read", c.name)
		}
		if got := p.Settings().Idle; got.Release != c.wantRelease || got.ReleaseDelay != c.wantDelay {
			t.Errorf("%s: %+v, want release %v after %s", c.name, got, c.wantRelease, c.wantDelay)
		}
		requeued := false
		select {
		case <-p.keysChanged:
			requeued = true
		default:
		}
		if requeued != c.requeue {
			t.Errorf("%s: requeued %v, want %v", c.name, requeued, c.requeue)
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
	check(metricReservationsIdleReleaseScheduled, []string{"pool=" + a + "=0"})

	// A release scheduled counts in its pool; one already withdrawn does not.
	scheduled := func(i int, status metav1.ConditionStatus) {
		reader.assignments[i].Status.Conditions = append(reader.assignments[i].Status.Conditions,
			metav1.Condition{Type: v1alpha1.ConditionIdleReleaseScheduled, Status: status, Reason: "x"})
	}
	scheduled(0, metav1.ConditionTrue)
	scheduled(2, metav1.ConditionFalse)
	check(metricReservationsIdleReleaseScheduled, []string{"pool=" + a + "=1"})
	// One already released for inactivity is no longer scheduled.
	scheduled(3, metav1.ConditionTrue)
	reader.assignments[3].Status.Conditions = append(reader.assignments[3].Status.Conditions,
		metav1.Condition{Type: v1alpha1.ConditionExpired, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonIdleReleased})
	check(metricReservationsIdleReleaseScheduled, []string{"pool=" + a + "=1"})
}

// TestApplyIdleRelease: an idle release scheduled sets IdleReleaseScheduled
// True with the date and a Warning event, once; withdrawn, the condition
// turns False (IdleReleaseCancelled) with why and a Normal event. A Lifetime
// request still awaiting approval runs as Timed and is scheduled like one;
// an active Lifetime never is, and the message says so.
func TestApplyIdleRelease(t *testing.T) {
	r := newGraceReconciler(DefaultExpiryGrace)
	events := r.recorder.(*record.FakeRecorder).Events
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	idleSince := now.Add(-24 * time.Hour)
	at := now.Add(24 * time.Hour)
	f := usage.Figures{SampledAt: now, IdleSince: idleSince}
	ga := expiredAssignment(now.Add(72 * time.Hour))
	ga.Spec.Kind = v1alpha1.KindLifetime // requested, not approved: Timed

	if c := releaseCandidate(ga); c.Exempt != "" {
		t.Errorf("a Lifetime request awaiting approval is exempt (%q), want it released like a Timed one", c.Exempt)
	}
	ctx := testCtx(t)
	r.applyIdleRelease(ctx, ga, usage.Decision{ReleaseAt: at}, f, now)
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonReleaseScheduled {
		t.Fatalf("after scheduling: %s", describe(ga))
	}
	for _, want := range []string{"no GPU activity since " + idleSince.Format(time.RFC3339),
		"it will be released at " + at.Format(time.RFC3339) + " unless its GPU is used", "Lifetime request"} {
		if !strings.Contains(c.Message, want) {
			t.Errorf("message %q, want it to say %q", c.Message, want)
		}
	}
	if !c.LastTransitionTime.Time.Equal(now) {
		t.Errorf("first published at %s, want the decision's time %s", c.LastTransitionTime, now)
	}
	if e := <-events; !strings.HasPrefix(e, "Warning "+eventIdleReleaseScheduled) {
		t.Errorf("event %q, want a Warning %s", e, eventIdleReleaseScheduled)
	}
	r.applyIdleRelease(ctx, ga, usage.Decision{ReleaseAt: at.Add(time.Hour)}, f, now.Add(time.Minute))
	if len(events) != 0 {
		t.Errorf("a later date emitted %q, want the Warning once", <-events)
	}

	// Approved and active: withdrawn, never released for inactivity.
	ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
	setCondition(ga, v1alpha1.ConditionLifetime, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive, "active")
	cand := releaseCandidate(ga)
	if !strings.Contains(cand.Exempt, "an active Lifetime reservation is never released for inactivity") {
		t.Errorf("an active Lifetime: exempt %q", cand.Exempt)
	}
	r.applyIdleRelease(ctx, ga, usage.Decision{Why: cand.Exempt}, f, now.Add(2*time.Minute))
	c = meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.ReasonIdleReleaseCancelled ||
		!strings.Contains(c.Message, "never released for inactivity") {
		t.Errorf("withdrawn for an active Lifetime: %+v", c)
	}
	if e := <-events; !strings.HasPrefix(e, "Normal "+eventIdleReleaseCancelled) {
		t.Errorf("event %q, want a Normal %s", e, eventIdleReleaseCancelled)
	}
	// Never scheduled: no condition at all.
	fresh := expiredAssignment(now.Add(72 * time.Hour))
	r.applyIdleRelease(ctx, fresh, usage.Decision{Why: "the GPU is in use"}, f, now)
	if meta.FindStatusCondition(fresh.Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled) != nil || len(events) != 0 {
		t.Errorf("a reservation never scheduled: %s", describe(fresh))
	}

	// No longer measured (here: no activity source): a scheduled release is
	// withdrawn with the event, not silently dropped.
	unmeasured := expiredAssignment(now.Add(72 * time.Hour))
	unmeasured.Status.Usage = &v1alpha1.GPUReservationUsage{ReleaseAt: statusTime(at)}
	r.applyIdleRelease(ctx, unmeasured, usage.Decision{ReleaseAt: at}, f, now)
	<-events // the Warning
	r.applyUsage(ctx, unmeasured)
	if unmeasured.Status.Usage != nil ||
		!hasCondition(unmeasured, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionFalse, v1alpha1.ReasonIdleReleaseCancelled) {
		t.Errorf("not measured any more: %s", describe(unmeasured))
	}
	if e := <-events; !strings.HasPrefix(e, "Normal "+eventIdleReleaseCancelled) {
		t.Errorf("event %q, want a Normal %s", e, eventIdleReleaseCancelled)
	}
}

// TestIdleReleaseNeverWithoutUsage: with idle release On and a release date
// long past, a reservation whose usage is unknown (the source fails for
// longer than the delay) or not measured at all (no activity source, as when
// DCGM was never there) is never released: no date, no Expired condition,
// the phase stays Reserved.
func TestIdleReleaseNeverWithoutUsage(t *testing.T) {
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	s := usage.Settings{Threshold: time.Minute, Release: true, ReleaseDelay: 2 * time.Minute}
	due := now.Add(-10 * 24 * time.Hour)
	// Scheduled long ago, with a date long past: the release would fire were
	// the card idle.
	scheduled := func() *v1alpha1.GPUReservation {
		ga := expiredAssignment(now.Add(30 * 24 * time.Hour))
		ga.Status.Usage = &v1alpha1.GPUReservationUsage{ReleaseAt: statusTime(due)}
		setCondition(ga, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionTrue, v1alpha1.ReasonReleaseScheduled, "scheduled")
		meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled).LastTransitionTime = metav1.NewTime(due.Add(-time.Hour))
		return ga
	}
	notReleased := func(t *testing.T, ga *v1alpha1.GPUReservation) {
		t.Helper()
		if ga.Status.Phase != v1alpha1.PhaseReserved || ga.Status.DeleteAfter != nil || isIdleReleased(ga) {
			t.Errorf("released although the usage is unknown: %s", describe(ga))
		}
	}

	t.Run("control: the same reservation idle with known usage is released", func(t *testing.T) {
		ga := scheduled()
		f := usage.Figures{SampledAt: now, IdleSince: due.Add(-2 * time.Minute)}
		_, _, rel := desiredUsage(ga, f, nil, s, now)
		if !rel.Release {
			t.Fatalf("decision %+v, want a release: the fixture must be releasable for the rows below to prove anything", rel)
		}
	})

	t.Run("the source failed for longer than the delay", func(t *testing.T) {
		ga := scheduled()
		f := usage.Figures{SampledAt: now, IdleSince: due.Add(-2 * time.Minute), UnknownSince: due}
		_, cond, rel := desiredUsage(ga, f, nil, s, now)
		if rel.Release || !rel.ReleaseAt.IsZero() || rel.Why == "" {
			t.Errorf("decision %+v, want nothing scheduled and a reason", rel)
		}
		if cond.Status != metav1.ConditionUnknown || cond.Reason != v1alpha1.ReasonSourceUnavailable {
			t.Errorf("Idle condition %s/%s, want Unknown/%s", cond.Status, cond.Reason, v1alpha1.ReasonSourceUnavailable)
		}
		r := newGraceReconciler(DefaultExpiryGrace)
		r.applyIdleRelease(testCtx(t), ga, rel, f, now)
		notReleased(t, ga)
	})

	t.Run("no activity source at all", func(t *testing.T) {
		ga := scheduled()
		r := newGraceReconciler(DefaultExpiryGrace) // r.usage is nil: no source
		r.applyUsage(testCtx(t), ga)
		notReleased(t, ga)
		if ga.Status.Usage != nil || meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdle) != nil {
			t.Errorf("usage or Idle condition left without a source: %s", describe(ga))
		}
		if !hasCondition(ga, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionFalse, v1alpha1.ReasonIdleReleaseCancelled) {
			t.Errorf("the stale schedule was not withdrawn: %s", describe(ga))
		}
	})
}

// setIdleSettings sets the live idle settings of the suite (threshold 1m,
// release delay 2m, so the warning lead is 1m) and waits until the
// controller reads them; the installed values come back when the test ends.
func setIdleSettings(t *testing.T, release string) {
	t.Helper()
	setParamKey(t, usage.ParamIdleThreshold, "1m")
	setParamKey(t, usage.ParamIdleReleaseDelay, "2m")
	setParamKey(t, usage.ParamIdleRelease, release)
	want := usage.Settings{Threshold: time.Minute, Release: release == "On", ReleaseDelay: 2 * time.Minute}
	eventually(t, waitTimeout, "the controller reads the idle settings", func(context.Context) (bool, string) {
		got := testReconciler.teamPublisher.Settings().Idle
		return got == want, fmt.Sprintf("%+v", got)
	})
}

// idleReady reserves a whole card of pool b that, as far as the poller can
// tell, was reserved an hour ago, and gives the reconciler a poller whose
// clock starts a minute after that; set drives the card's activity. The
// dates the release computes are then in the past, so the deletion, which
// runs on the real clock, is not waited for. mutate changes the request
// before it is created.
func idleReady(t *testing.T, name string, mutate ...func(*v1alpha1.GPUReservation)) (ga *v1alpha1.GPUReservation, clock *fakeClock,
	p *usagePoller, set func(pct float64)) {
	t.Helper()
	requirePoolBFree(t)
	ns := newNamespace(t, true)
	ga = createAssignment(t, ns, name, time.Hour, append([]func(*v1alpha1.GPUReservation){onPool(testPoolB, "80Gi")}, mutate...)...)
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

// scheduleIdleRelease runs the card active, then idle for the threshold,
// which with the suite's settings is also the warning time: the release is
// scheduled for the last activity plus the delay, which it returns.
func scheduleIdleRelease(t *testing.T, ga *v1alpha1.GPUReservation, clock *fakeClock, p *usagePoller, set func(float64)) time.Time {
	t.Helper()
	set(35)
	if err := pollOnce(t, p); err != nil {
		t.Fatalf("poll: %v", err)
	}
	lastActivity := clock.Now()
	waitForAssignment(t, ga, "Idle False", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionIdle, metav1.ConditionFalse, v1alpha1.ReasonActive)
	})
	set(0)
	clock.add(time.Minute)
	if err := pollOnce(t, p); err != nil {
		t.Fatalf("poll: %v", err)
	}
	want := lastActivity.Add(2 * time.Minute)
	got := waitForAssignment(t, ga, "IdleReleaseScheduled True with releaseAt", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionIdle, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) &&
			hasCondition(g, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionTrue, v1alpha1.ReasonReleaseScheduled) &&
			g.Status.Usage != nil && g.Status.Usage.ReleaseAt != nil
	})
	if !got.Status.Usage.ReleaseAt.Time.Equal(want) {
		t.Errorf("releaseAt = %s, want the last activity plus the delay %s", got.Status.Usage.ReleaseAt, want)
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, eventIdleReleaseScheduled)
	return want
}

// TestIdleRelease: an idle Timed reservation with a pod on its claim gets
// the warning (condition and Warning event) a lead before its release; at
// the release date it is Expired (IdleReleased), deleted under the
// controller's fence, its pod stopped at once, and counted; its billing
// record ends as IdleReleased.
func TestIdleRelease(t *testing.T) {
	setIdleSettings(t, "On")
	store := crStore(t)
	before := counterValue(t, idleReleased, testPoolB)
	ga, clock, p, set := idleReady(t, "idle-release")
	claimName := ClaimName(ga.Name)
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })
	user := createPod(t, consumerPod(ga.Namespace, "user", claimName))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID))
	})

	releaseAt := scheduleIdleRelease(t, ga, clock, p, set)
	cur, err := getAssignment(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Status.Phase != v1alpha1.PhaseReserved || !cur.DeletionTimestamp.IsZero() {
		t.Fatalf("released at the warning: %s", describe(cur))
	}

	// The release date: released for inactivity, then deleted at once.
	clock.add(time.Minute)
	if err := pollOnce(t, p); err != nil {
		t.Fatalf("poll: %v", err)
	}
	waitForEvent(t, ga, corev1.EventTypeNormal, eventIdleReleased)
	waitForEvent(t, ga, corev1.EventTypeNormal, eventDeletedAfterIdleRelease)
	deleting := waitForAssignment(t, ga, "being deleted, Expired (IdleReleased) at the release date", func(g *v1alpha1.GPUReservation) bool {
		return !g.DeletionTimestamp.IsZero() && hasCondition(g, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonIdleReleased)
	})
	if deleting.Status.DeleteAfter == nil || !deleting.Status.DeleteAfter.Time.Equal(releaseAt) {
		t.Errorf("deleteAfter = %v, want the release date %s", deleting.Status.DeleteAfter, releaseAt)
	}
	eventually(t, waitTimeout, "the consumer is stopped, with a PodStopped event", func(ctx context.Context) (bool, string) {
		var pod corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(user), &pod); err != nil {
			return false, err.Error()
		}
		n, err := podEvents(ctx, user, eventPodStopped)
		return !pod.DeletionTimestamp.IsZero() && n == 1, fmt.Sprintf("deletion=%v events=%d %v", pod.DeletionTimestamp, n, err)
	})

	// The kubelet ends the pod; the claim and the reservation go. Nobody
	// drops its entry but the controller (decision 46).
	if err := clientAs(t, nodeIdentity).Delete(testCtx(t), user, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	eventually(t, waitTimeout, "allocation cleared", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return len(c.Status.ReservedFor) == 0 && c.Status.Allocation == nil, fmt.Sprintf("reservedFor=%v", c.Status.ReservedFor)
	})
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.RemoveFinalizer(c, resourcev1.Finalizer) })
	eventually(t, waitTimeout, "claim and reservation gone", func(ctx context.Context) (bool, string) {
		_, cerr := getClaim(ctx, ga)
		_, gerr := getAssignment(ctx, ga)
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, reservation: %v", cerr, gerr)
	})
	if d := counterValue(t, idleReleased, testPoolB) - before; d != 1 {
		t.Errorf("%s grew by %v, want 1", metricIdleReleased, d)
	}
	rec := waitForRecord(t, store, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
	if rec.EndReason != v1alpha1.UsageEndIdleReleased {
		t.Errorf("end reason %q, want %q", rec.EndReason, v1alpha1.UsageEndIdleReleased)
	}
}

// TestIdleReleaseClosesLifetimeRequest (decision 77): a Lifetime request
// still awaiting approval is released for inactivity like a Timed one; its
// request is then closed with the reason (Lifetime=False/RequestClosed) and
// one Normal event before the deletion.
func TestIdleReleaseClosesLifetimeRequest(t *testing.T) {
	setIdleSettings(t, "On")
	ga, clock, p, set := idleReady(t, "idle-lifetime", lifetimeKind)
	waitLifetime(t, ga, metav1.ConditionFalse, v1alpha1.ReasonAwaitingApproval)
	scheduleIdleRelease(t, ga, clock, p, set)
	clock.add(time.Minute)
	if err := pollOnce(t, p); err != nil {
		t.Fatalf("poll: %v", err)
	}
	waitForEvent(t, ga, corev1.EventTypeNormal, eventIdleReleased)
	waitForEvent(t, ga, corev1.EventTypeNormal, v1alpha1.ReasonRequestClosed)
	waitForAssignmentGone(t, ga)
	if n := countEvents(t, ga, corev1.EventTypeNormal, v1alpha1.ReasonRequestClosed); n != 1 {
		t.Errorf("%s events = %d, want 1", v1alpha1.ReasonRequestClosed, n)
	}
}

// TestIdleReleaseOff: switching the release Off withdraws a scheduled
// release at once (IdleReleaseCancelled), and with it Off an idle
// reservation is still there after the delay: flagged, never released.
func TestIdleReleaseOff(t *testing.T) {
	setIdleSettings(t, "On")
	ga, clock, p, set := idleReady(t, "idle-off")
	scheduleIdleRelease(t, ga, clock, p, set)

	setParamKey(t, usage.ParamIdleRelease, "Off")
	got := waitForAssignment(t, ga, "IdleReleaseScheduled False (IdleReleaseCancelled), no releaseAt", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionFalse, v1alpha1.ReasonIdleReleaseCancelled) &&
			g.Status.Usage != nil && g.Status.Usage.ReleaseAt == nil
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled).Message; !strings.Contains(msg, "off") {
		t.Errorf("withdrawal message %q does not say the release is off", msg)
	}
	waitForEvent(t, ga, corev1.EventTypeNormal, eventIdleReleaseCancelled)

	clock.add(5 * time.Minute)
	if err := pollOnce(t, p); err != nil {
		t.Fatalf("poll: %v", err)
	}
	consistently(t, 2*time.Second, "an idle reservation with the release off", func(ctx context.Context) string {
		cur, err := getAssignment(ctx, ga)
		switch {
		case err != nil:
			return err.Error()
		case !cur.DeletionTimestamp.IsZero() || cur.Status.Phase != v1alpha1.PhaseReserved,
			cur.Status.Usage == nil || cur.Status.Usage.ReleaseAt != nil,
			!hasCondition(cur, v1alpha1.ConditionIdle, metav1.ConditionTrue, v1alpha1.ReasonNoActivity):
			return describe(cur)
		}
		return ""
	})
}
