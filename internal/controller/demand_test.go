package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/demand"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// demandTestPool is a pool of the demand unit tests only: no other test
// labels a series with it.
const demandTestPool = "demand-test.example.com"

// seriesValue is the value of the served series of a family with exactly
// labels ("k=v,k=v", names sorted), a counter or a gauge, and whether it is
// served. Reading it creates no series.
func seriesValue(t *testing.T, name, labels string) (float64, bool) {
	t.Helper()
	for _, m := range gather(t)[name].GetMetric() {
		if labelString(m) == labels {
			return m.GetCounter().GetValue() + m.GetGauge().GetValue(), true
		}
	}
	return 0, false
}

// TestCountDemand: a refusal counts by pool and reason and in the pool's
// figures; a wait for capacity counts as waited, not refused; a pool that is
// not configured and a reason outside the enum count nothing by pool.
func TestCountDemand(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	tr := demand.New([]string{demandTestPool}, func() time.Time { return now })
	tr.SetStatusEvery(0)
	tests := []struct {
		name, pool, reason string
		refused, waited    float64
	}{
		{"over quota", demandTestPool, v1alpha1.ReasonOverQuota, 1, 0},
		{"over creation limit", demandTestPool, v1alpha1.ReasonOverCreationLimit, 1, 0},
		{"pool not open", demandTestPool, v1alpha1.ReasonPoolNotOpen, 1, 0},
		{"no capacity waits", demandTestPool, v1alpha1.ReasonNoCapacity, 0, 1},
		{"pool not configured", "other.example.com", v1alpha1.ReasonOverQuota, 0, 0},
		{"reason outside the enum", demandTestPool, "Reserved", 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			byPool := "pool=" + tt.pool + ",reason=" + tt.reason
			refused, _ := seriesValue(t, metricRequestsRejectedByPool, byPool)
			waited, _ := seriesValue(t, metricRequestsWaited, "pool="+tt.pool)
			countDemand(tr, tt.pool, tt.reason)
			got, served := seriesValue(t, metricRequestsRejectedByPool, byPool)
			if got-refused != tt.refused {
				t.Errorf("%s{%s} grew by %v, want %v", metricRequestsRejectedByPool, byPool, got-refused, tt.refused)
			}
			if tt.refused == 0 && tt.waited == 0 && served {
				t.Errorf("%s{%s} is served: an out-of-bounds label made a series", metricRequestsRejectedByPool, byPool)
			}
			got, served = seriesValue(t, metricRequestsWaited, "pool="+tt.pool)
			if got-waited != tt.waited {
				t.Errorf("%s{pool=%s} grew by %v, want %v", metricRequestsWaited, tt.pool, got-waited, tt.waited)
			}
			if tt.pool != demandTestPool && served {
				t.Errorf("%s{pool=%s} is served for a pool that is not configured", metricRequestsWaited, tt.pool)
			}
		})
	}
	got := tr.Status(demandTestPool).Refused24h
	if len(got) != 3 || slices.ContainsFunc(got, func(c v1alpha1.DemandReasonCount) bool {
		return c.Count != 1 || c.Reason == v1alpha1.ReasonNoCapacity
	}) {
		t.Errorf("refused24h = %v, want OverQuota, OverCreationLimit and PoolNotOpen once each", got)
	}
}

// TestRejectionReasonsByPool: every reason of the old counter but the
// capacity wait and the unknown pool has a by-pool series from the start.
func TestRejectionReasonsByPool(t *testing.T) {
	for _, r := range refusalReasons() {
		if r == v1alpha1.ReasonNoCapacity || r == v1alpha1.ReasonUnknownPool {
			t.Errorf("refusalReasons holds %s", r)
		}
	}
	if len(refusalReasons()) != len(rejectionReasons)-2 {
		t.Errorf("refusalReasons = %v, want rejectionReasons without NoCapacity and UnknownPool", refusalReasons())
	}
}

func demandReservation(pool string, phase v1alpha1.GPUReservationPhase, devices []string, waitReason string) v1alpha1.GPUReservation {
	ga := v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Pool: pool}}
	ga.Status.Phase = phase
	if len(devices) > 0 {
		ga.Status.Device, ga.Status.Devices = devices[0], devices
	}
	if waitReason != "" {
		meta.SetStatusCondition(&ga.Status.Conditions, metav1.Condition{
			Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: waitReason,
		})
	}
	return ga
}

// TestSampleDemand: devices in use are those the pool's reservations hold
// (a whole-card reservation counts each card), full is no free device of
// any size, waiting is NoCapacity and Queued.
func TestSampleDemand(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	tr := demand.New([]string{"a", "b"}, func() time.Time { return now })
	size := func(free int) inventory.Size {
		return inventory.Size{Memory: resource.MustParse("20Gi"), Total: 2, Free: free}
	}
	items := []v1alpha1.GPUReservation{
		demandReservation("a", v1alpha1.PhaseReserved, []string{"d0"}, ""),
		demandReservation("a", v1alpha1.PhaseExpired, []string{"d1"}, ""),
		demandReservation("a", v1alpha1.PhaseReleasing, []string{"c0", "c1"}, ""),
		demandReservation("a", v1alpha1.PhasePending, nil, v1alpha1.ReasonNoCapacity),
		demandReservation("a", v1alpha1.PhasePending, nil, v1alpha1.ReasonQueued),
		demandReservation("a", v1alpha1.PhasePending, nil, v1alpha1.ReasonPoolNotOpen),
		demandReservation("a", v1alpha1.PhaseFailed, nil, v1alpha1.ReasonOverQuota),
		demandReservation("b", v1alpha1.PhaseReserved, []string{"d0"}, ""),
		demandReservation("x", v1alpha1.PhaseReserved, []string{"d0"}, ""),
	}
	invs := map[string]*inventory.Pool{
		"a": {Name: "a", Sizes: []inventory.Size{size(0), size(0)}},
		"b": {Name: "b", Sizes: []inventory.Size{size(0), size(1)}},
	}
	sampleDemand(tr, []string{"a", "b"}, invs, items)
	now = now.Add(time.Minute)
	if added := tr.Sample("a", 0, false, 0); added != 60 {
		t.Errorf("pool a was full for %v s, want 60", added)
	}
	if added := tr.Sample("b", 0, false, 0); added != 0 {
		t.Errorf("pool b with a free device was full for %v s, want 0", added)
	}
	ga, _ := tr.Gauges("a")
	if ga.Peak[0] != 4 {
		t.Errorf("pool a peak = %d, want 4 (1 + 1 + 2 cards)", ga.Peak[0])
	}
	if gb, _ := tr.Gauges("b"); gb.Peak[0] != 1 {
		t.Errorf("pool b peak = %d, want 1", gb.Peak[0])
	}

	tr2 := demand.New([]string{"a", "gone"}, func() time.Time { return now })
	sampleDemand(tr2, []string{"a", "gone"}, map[string]*inventory.Pool{"a": invs["a"], "gone": nil}, items)
	if g, _ := tr2.Gauges("a"); g.Waiting != 2 {
		t.Errorf("pool a waiting = %d, want 2 (NoCapacity and Queued)", g.Waiting)
	}
	if _, ok := tr2.Gauges("gone"); !ok {
		t.Error("a pool whose DeviceClass is gone is not sampled")
	}
}

func TestPoolFull(t *testing.T) {
	sz := func(free int) inventory.Size { return inventory.Size{Total: 1, Free: free} }
	for _, tt := range []struct {
		name string
		pool *inventory.Pool
		want bool
	}{
		{"no pool", nil, false},
		{"no size", &inventory.Pool{}, false},
		{"one size free", &inventory.Pool{Sizes: []inventory.Size{sz(0), sz(1)}}, false},
		{"nothing free", &inventory.Pool{Sizes: []inventory.Size{sz(0), sz(0)}}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := poolFull(tt.pool); got != tt.want {
				t.Errorf("poolFull = %v, want %v", got, tt.want)
			}
		})
	}
}

// patchCounter is a writer whose status Patch only counts.
type patchCounter struct {
	client.Client
	patches int
}

func (w *patchCounter) Status() client.SubResourceWriter { return patchCounterStatus{w: w} }

type patchCounterStatus struct {
	client.SubResourceWriter
	w *patchCounter
}

func (s patchCounterStatus) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	s.w.patches++
	return nil
}

// TestDemandBlockAsStoredWritesNothing: a pool whose stored block is the
// computed one, as read back from the API server (JSON: whole seconds), gets
// no status Patch.
func TestDemandBlockAsStoredWritesNothing(t *testing.T) {
	tr := demand.New([]string{"a"}, time.Now) // a real clock: sub-second
	tr.Sample("a", 1, false, 0)
	want := v1alpha1.GPUPoolStatus{Demand: tr.Status("a")}
	b, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var stored v1alpha1.GPUPoolStatus
	if err := json.Unmarshal(b, &stored); err != nil {
		t.Fatal(err)
	}
	w := &patchCounter{}
	p := &SizesPublisher{writer: w}
	obj := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Status: stored}
	if err := p.writePoolStatus(testCtx(t), obj, want); err != nil {
		t.Fatal(err)
	}
	if w.patches != 0 {
		t.Errorf("%d status Patch for a block as stored, want 0", w.patches)
	}
}

// TestDemandCollector: the gauges and the full-time counter of each sampled
// pool, the three windows, nothing for a pool not sampled yet.
func TestDemandCollector(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	tr := demand.New([]string{"a", "b"}, func() time.Time { return now })
	tr.Sample("a", 3, true, 2)
	now = now.Add(time.Minute)
	tr.Sample("a", 1, true, 1)
	reg := prometheus.NewRegistry()
	reg.MustRegister(&demandCollector{tracker: func() *demand.Tracker { return tr }})
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			v := m.GetGauge().GetValue() + m.GetCounter().GetValue()
			got[f.GetName()] = append(got[f.GetName()], labelString(m)+"="+fmt.Sprint(v))
		}
	}
	want := map[string][]string{
		metricRequestsWaiting: {"pool=a=1"},
		metricPoolInUsePeak:   {"pool=a,window=1h=3", "pool=a,window=24h=3", "pool=a,window=7d=3"},
		metricPoolFullSeconds: {"pool=a=60"},
	}
	for name, w := range want {
		if !slices.Equal(got[name], w) {
			t.Errorf("%s = %v, want %v", name, got[name], w)
		}
	}
}
