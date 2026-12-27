package controller

import (
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// gather returns the metric families of the controller-runtime registry by name.
func gather(t *testing.T) map[string]*dto.MetricFamily {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := map[string]*dto.MetricFamily{}
	for _, f := range families {
		out[f.GetName()] = f
	}
	return out
}

// labelSets returns the label sets of a family's series, as "k=v,k=v".
func labelSets(f *dto.MetricFamily) []string {
	var out []string
	for _, m := range f.GetMetric() {
		var s string
		for i, l := range m.GetLabel() {
			if i > 0 {
				s += ","
			}
			s += l.GetName() + "=" + l.GetValue()
		}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// TestMetricsRegistered checks that the pool and placement metrics are in
// the registry the manager serves, with their labels, and that a refresh of
// a pool replaces its series.
func TestMetricsRegistered(t *testing.T) {
	const pool = "metrics-test.example.com"
	recordPool(&inventory.Pool{
		Name:  pool,
		Sizes: []inventory.Size{{Memory: resource.MustParse("20Gi"), Total: 8, Free: 5}},
		Cards: []inventory.Card{
			{ID: "node/gpu-0", Sizes: []inventory.Size{{Memory: resource.MustParse("20Gi"), Total: 4, Free: 1}}},
			{ID: "node/gpu-1", Sizes: []inventory.Size{{Memory: resource.MustParse("20Gi"), Total: 4, Free: 4}}},
		},
	})
	countPlacement(pool, placementPreferred)
	countPlacement(pool, placementFallback)
	countPlacement(pool, placementNone)

	got := gather(t)
	for _, name := range []string{metricPoolDevices, metricCardRemainingRatio, metricPlacements, metricRequestsRejected} {
		if got[name] == nil {
			t.Errorf("metric %s is not registered", name)
		}
	}
	if t.Failed() {
		return
	}
	poolSeries := func(name string) []string {
		var out []string
		for _, s := range labelSets(got[name]) {
			if strings.HasPrefix(s, "pool="+pool+",") {
				out = append(out, s)
			}
		}
		return out
	}
	if want := []string{"pool=" + pool + ",size=20Gi,state=free", "pool=" + pool + ",size=20Gi,state=held",
		"pool=" + pool + ",size=20Gi,state=maintenance", "pool=" + pool + ",size=20Gi,state=total",
		"pool=" + pool + ",size=20Gi,state=unhealthy"}; !slices.Equal(poolSeries(metricPoolDevices), want) {
		t.Errorf("%s series = %v, want %v", metricPoolDevices, poolSeries(metricPoolDevices), want)
	}
	if want := []string{"card=node/gpu-0,pool=" + pool, "card=node/gpu-1,pool=" + pool}; !slices.Equal(cardSeries(got[metricCardRemainingRatio], pool), want) {
		t.Errorf("%s series = %v, want %v", metricCardRemainingRatio, cardSeries(got[metricCardRemainingRatio], pool), want)
	}
	if want := []string{"pool=" + pool + ",result=fallback", "pool=" + pool + ",result=none", "pool=" + pool + ",result=preferred"}; !slices.Equal(poolSeries(metricPlacements), want) {
		t.Errorf("%s series = %v, want %v", metricPlacements, poolSeries(metricPlacements), want)
	}
	reasons := labelSets(got[metricRequestsRejected])
	for _, r := range rejectionReasons {
		if !slices.Contains(reasons, "reason="+r) {
			t.Errorf("%s has no series for reason %s: %v", metricRequestsRejected, r, reasons)
		}
	}

	// A card that goes away loses its series.
	recordPool(&inventory.Pool{Name: pool, Cards: []inventory.Card{{ID: "node/gpu-1"}}})
	got = gather(t)
	if want := []string{"card=node/gpu-1,pool=" + pool}; !slices.Equal(cardSeries(got[metricCardRemainingRatio], pool), want) {
		t.Errorf("after a refresh: %s series = %v, want %v", metricCardRemainingRatio, cardSeries(got[metricCardRemainingRatio], pool), want)
	}
	forgetPool(pool)
	got = gather(t)
	if f := got[metricCardRemainingRatio]; f != nil && len(cardSeries(f, pool)) != 0 {
		t.Errorf("after forgetPool: %s series = %v, want none", metricCardRemainingRatio, cardSeries(f, pool))
	}
}

// cardSeries returns the card gauge's series of one pool.
func cardSeries(f *dto.MetricFamily, pool string) []string {
	var out []string
	for _, m := range f.GetMetric() {
		var card, p string
		for _, l := range m.GetLabel() {
			switch l.GetName() {
			case "card":
				card = l.GetValue()
			case "pool":
				p = l.GetValue()
			}
		}
		if p == pool {
			out = append(out, "card="+card+",pool="+p)
		}
	}
	slices.Sort(out)
	return out
}

// TestActivitySourceInfoHelp: the help text of activity_source_info names
// every value of --activity-source.
func TestActivitySourceInfoHelp(t *testing.T) {
	ch := make(chan *prometheus.Desc, 1)
	activitySourceInfo.Describe(ch)
	desc := (<-ch).String()
	for _, source := range []string{ActivityNone, ActivityPrometheus, ActivitySimulated} {
		if !strings.Contains(desc, source) {
			t.Errorf("the help of %s does not name the source %q: %s", metricActivitySourceInfo, source, desc)
		}
	}
}

// pool_info has one series per pool: a new name replaces the old one.
func TestPoolInfo(t *testing.T) {
	const pool = "info-pool.example.com"
	t.Cleanup(func() { poolInfo.DeletePartialMatch(prometheus.Labels{"pool": pool}) })
	series := func() []string {
		f := gather(t)[metricPoolInfo]
		if f == nil {
			return nil
		}
		var out []string
		for _, m := range f.GetMetric() {
			s := labelSets(&dto.MetricFamily{Metric: []*dto.Metric{m}})[0]
			if strings.Contains(s, "pool="+pool) && m.GetGauge().GetValue() == 1 {
				out = append(out, s)
			}
		}
		return out
	}
	recordPoolInfo(pool, "SIM-A-80GB 80 GB", "SIM-A-80GB")
	if want := []string{"model=SIM-A-80GB,name=SIM-A-80GB 80 GB,pool=" + pool}; !slices.Equal(series(), want) {
		t.Fatalf("series = %v, want %v", series(), want)
	}
	recordPoolInfo(pool, "Sim A", "SIM-A-80GB")
	if want := []string{"model=SIM-A-80GB,name=Sim A,pool=" + pool}; !slices.Equal(series(), want) {
		t.Errorf("after a rename: series = %v, want %v", series(), want)
	}
}
