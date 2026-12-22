package usage

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// The five queries for the default namespace and a 90 s window, written out:
// the namespace is a constant label filter and the range is the window in
// seconds widened by one scrape interval (30 s), so 120 s. dcgm-exporter 4.9
// names come first: the or keeps a device of the older name only when the
// newer one has no series for it, so one device is never read twice; the
// framebuffer in bytes is turned into MiB in the query.
const (
	wantPeakQuery = `max by (UUID, GPU_I_ID, GPU_I_PROFILE) (max_over_time(DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{namespace="nvidia-gpu-operator"}[120s]) * 100)` +
		` or max by (UUID, GPU_I_ID, GPU_I_PROFILE) (max_over_time(DCGM_FI_PROF_GR_ENGINE_ACTIVE{namespace="nvidia-gpu-operator"}[120s]) * 100)` +
		` or max by (UUID, GPU_I_ID, GPU_I_PROFILE) (max_over_time(DCGM_FI_DEV_GPU_UTIL{namespace="nvidia-gpu-operator"}[120s]))`
	wantAvgQuery = `max by (UUID, GPU_I_ID, GPU_I_PROFILE) (avg_over_time(DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{namespace="nvidia-gpu-operator"}[120s]) * 100)` +
		` or max by (UUID, GPU_I_ID, GPU_I_PROFILE) (avg_over_time(DCGM_FI_PROF_GR_ENGINE_ACTIVE{namespace="nvidia-gpu-operator"}[120s]) * 100)` +
		` or max by (UUID, GPU_I_ID, GPU_I_PROFILE) (avg_over_time(DCGM_FI_DEV_GPU_UTIL{namespace="nvidia-gpu-operator"}[120s]))`
	wantMemQuery = `max by (UUID, GPU_I_ID, GPU_I_PROFILE) (max_over_time(DCGM_FI_DEV_FB_USED_BYTES{namespace="nvidia-gpu-operator"}[120s]) / 1048576)` +
		` or max by (UUID, GPU_I_ID, GPU_I_PROFILE) (max_over_time(DCGM_FI_DEV_FB_USED{namespace="nvidia-gpu-operator"}[120s]))`
	// Power and temperature are per card (decision 38): by UUID only.
	// The exporter's card series are BOARD_POWER_WATTS and GPU_TEMP_CELSIUS
	// (S14, S14c); the older POWER_USAGE and GPU_TEMP are kept, after them.
	wantPowerQuery = `max by (UUID) (avg_over_time(DCGM_FI_DEV_BOARD_POWER_WATTS{namespace="nvidia-gpu-operator"}[120s]))` +
		` or max by (UUID) (avg_over_time(DCGM_FI_DEV_POWER_USAGE{namespace="nvidia-gpu-operator"}[120s]))`
	wantTempQuery = `max by (UUID) (max_over_time(DCGM_FI_DEV_GPU_TEMP_CELSIUS{namespace="nvidia-gpu-operator"}[120s]))` +
		` or max by (UUID) (max_over_time(DCGM_FI_DEV_GPU_TEMP{namespace="nvidia-gpu-operator"}[120s]))` +
		// The card's errors ride on the same query. The or compares labels
		// without the metric name, so the name is copied into a label:
		// without it the temperature of a card would hide its errors.
		` or label_replace(max by (UUID, __name__) ({__name__=~"DCGM_FI_DEV_XID_ERROR|DCGM_FI_DEV_XID_ERRORS|DCGM_FI_DEV_ECC_DBE_AGG_TOTAL",` +
		`namespace="nvidia-gpu-operator"}), "series", "$1", "__name__", "(.+)")`
)

// querier is a fake Thanos querier: it answers each query text with a
// body, records the requests, and answers 400 to a query it does not know.
type querier struct {
	mu       sync.Mutex
	bodies   map[string]string
	queries  []string
	auth     []string
	nsParams []string
	times    []string
	partial  []string
}

func (q *querier) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q.mu.Lock()
	defer q.mu.Unlock()
	query := r.URL.Query().Get("query")
	q.queries = append(q.queries, query)
	q.auth = append(q.auth, r.Header.Get("Authorization"))
	q.nsParams = append(q.nsParams, r.URL.Query().Get("namespace"))
	q.times = append(q.times, r.URL.Query().Get("time"))
	q.partial = append(q.partial, r.URL.Query().Get("partial_response"))
	body, ok := q.bodies[query]
	if r.URL.Path != "/api/v1/query" || !ok {
		http.Error(w, `{"status":"error","error":"unexpected query"}`, http.StatusBadRequest)
		return
	}
	_, _ = w.Write([]byte(body))
}

// vectorBody is a successful instant-vector answer with the samples given
// as label sets (JSON objects) and values.
func vectorBody(samples ...string) string {
	return `{"status":"success","data":{"resultType":"vector","result":[` + strings.Join(samples, ",") + `]}}`
}

func sample(labels, value string) string {
	return fmt.Sprintf(`{"metric":%s,"value":[1764720000.123,%q]}`, labels, value)
}

// writeFile writes content to a new file of the test and returns its path.
func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// newTestPrometheus starts the fake querier over plain HTTP on loopback and
// returns a source reading it with the default namespace.
func newTestPrometheus(t *testing.T, q *querier) (*Prometheus, string) {
	t.Helper()
	srv := httptest.NewServer(q)
	t.Cleanup(srv.Close)
	token := writeFile(t, "token", "token-1\n")
	p, err := NewPrometheus(PrometheusConfig{URL: srv.URL, Namespace: DefaultPrometheusNamespace, TokenFile: token})
	if err != nil {
		t.Fatalf("NewPrometheus: %v", err)
	}
	return p, token
}

// allQueries answers the three activity and memory queries with the given
// bodies, and power and temperature with no series.
func allQueries(peak, avg, mem string) *querier {
	return &querier{bodies: map[string]string{wantPeakQuery: peak, wantAvgQuery: avg, wantMemQuery: mem,
		wantPowerQuery: vectorBody(), wantTempQuery: vectorBody()}}
}

// TestPrometheusPowerAndTemperature: power (the mean) and temperature (the
// highest) are read per card and carried by every reading of the card, a
// slice's included; a card without the series has none (NaN), never 0.
func TestPrometheusPowerAndTemperature(t *testing.T) {
	q := allQueries(
		vectorBody(sample(`{"UUID":"GPU-A","GPU_I_ID":"2"}`, "35"), sample(`{"UUID":"GPU-B"}`, "50")),
		vectorBody(sample(`{"UUID":"GPU-A","GPU_I_ID":"2"}`, "6.5"), sample(`{"UUID":"GPU-B"}`, "20")),
		vectorBody(),
	)
	q.bodies[wantPowerQuery] = vectorBody(sample(`{"UUID":"GPU-A"}`, "250.5"))
	q.bodies[wantTempQuery] = vectorBody(sample(`{"UUID":"GPU-A"}`, "61"))
	p, _ := newTestPrometheus(t, q)
	got, err := p.Read(t.Context(), 89500*time.Millisecond)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(q.queries) != 5 || q.queries[3] != wantPowerQuery || q.queries[4] != wantTempQuery {
		t.Errorf("queries = %q, want the three of activity and memory, then power and temperature", q.queries)
	}
	if a := got[Device{UUID: "GPU-A", Instance: "2"}]; a.PowerWatts != 250.5 || a.TemperatureC != 61 {
		t.Errorf("GPU-A/2 = %+v; want its card's 250.5 W and 61 °C", a)
	}
	if b := got[Device{UUID: "GPU-B"}]; !math.IsNaN(b.PowerWatts) || !math.IsNaN(b.TemperatureC) {
		t.Errorf("GPU-B = %+v; want no power and no temperature (NaN)", b)
	}
}

// TestPrometheusCardErrors: the last Xid code (both names of the exporter, the
// 4.9 one first) and the counter of uncorrected ECC errors come with the
// temperature, still five queries, are the card's on every slice, and never
// pass for a temperature; absent is NaN, 0 stays 0.
func TestPrometheusCardErrors(t *testing.T) {
	activity := vectorBody(sample(`{"UUID":"GPU-A","GPU_I_ID":"2"}`, "35"), sample(`{"UUID":"GPU-A","GPU_I_ID":"3"}`, "0"),
		sample(`{"UUID":"GPU-OLD"}`, "50"), sample(`{"UUID":"GPU-NONE"}`, "50"), sample(`{"UUID":"GPU-ZERO"}`, "50"))
	series := func(uuid, name, value string) string {
		return sample(fmt.Sprintf(`{"UUID":%q,"__name__":%q,"series":%q}`, uuid, name, name), value)
	}
	q := allQueries(activity, activity, vectorBody())
	q.bodies[wantTempQuery] = vectorBody(
		sample(`{"UUID":"GPU-A"}`, "61"),
		series("GPU-A", "DCGM_FI_DEV_XID_ERRORS", "13"),
		series("GPU-A", "DCGM_FI_DEV_XID_ERROR", "79"),
		series("GPU-A", "DCGM_FI_DEV_ECC_DBE_AGG_TOTAL", "300"),
		series("GPU-OLD", "DCGM_FI_DEV_XID_ERRORS", "31"),
		series("GPU-ZERO", "DCGM_FI_DEV_XID_ERROR", "0"),
		series("GPU-ZERO", "DCGM_FI_DEV_ECC_DBE_AGG_TOTAL", "0"),
	)
	p, _ := newTestPrometheus(t, q)
	got, err := p.Read(t.Context(), 89500*time.Millisecond)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(q.queries) != 5 {
		t.Errorf("%d queries, want five: the errors add none", len(q.queries))
	}
	nan := math.NaN()
	same := func(a, b float64) bool { return a == b || (math.IsNaN(a) && math.IsNaN(b)) }
	for d, want := range map[Device][3]float64{ // temperature, Xid, ECC
		{UUID: "GPU-A", Instance: "2"}: {61, 79, 300},
		{UUID: "GPU-A", Instance: "3"}: {61, 79, 300},
		{UUID: "GPU-OLD"}:              {nan, 31, nan},
		{UUID: "GPU-NONE"}:             {nan, nan, nan},
		{UUID: "GPU-ZERO"}:             {nan, 0, 0},
	} {
		r, ok := got[d]
		if !ok || !same(r.TemperatureC, want[0]) || !same(r.XidCode, want[1]) || !same(r.ECCUncorrected, want[2]) {
			t.Errorf("%+v = %+v, %v; want temperature, Xid and ECC %v", d, r, ok, want)
		}
	}
	if len(got) != 5 {
		t.Errorf("%d readings, want the five devices", len(got))
	}
}

// TestPrometheusCardErrorsAlone: a card that shows an error but no activity (a
// GPU fallen off the bus) keeps its error, in a reading without activity: a
// reservation of the card stays unknown, never idle. A card whose slice has
// activity gets no such reading beside it.
func TestPrometheusCardErrorsAlone(t *testing.T) {
	slice := vectorBody(sample(`{"UUID":"GPU-M","GPU_I_ID":"1"}`, "5"))
	q := allQueries(slice, slice, vectorBody())
	q.bodies[wantTempQuery] = vectorBody(
		sample(`{"UUID":"GPU-A"}`, "60"), // a temperature alone still makes no reading
		sample(`{"UUID":"GPU-X","series":"DCGM_FI_DEV_XID_ERRORS"}`, "79"),
		sample(`{"UUID":"GPU-E","series":"DCGM_FI_DEV_ECC_DBE_AGG_TOTAL"}`, "3"),
		sample(`{"UUID":"GPU-M","series":"DCGM_FI_DEV_XID_ERROR"}`, "31"),
	)
	p, _ := newTestPrometheus(t, q)
	got, err := p.Read(t.Context(), 90*time.Second)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	x, e := got[Device{UUID: "GPU-X"}], got[Device{UUID: "GPU-E"}]
	if len(got) != 3 || x.XidCode != 79 || e.ECCUncorrected != 3 || got[Device{UUID: "GPU-M", Instance: "1"}].XidCode != 31 {
		t.Errorf("readings %+v; want GPU-X with 79, GPU-E with 3 and the slice of GPU-M with 31, nothing else", got)
	}
	for _, uuid := range []string{"GPU-X", "GPU-E"} {
		if got[Device{UUID: uuid}].HasActivity() {
			t.Errorf("%s has an activity, want none", uuid)
		}
		if rs, ok := Lookup(got, []Device{{UUID: uuid}}); ok {
			t.Errorf("Lookup of %s = %+v; want unknown", uuid, rs)
		}
	}
	// "unlisted: idle" still stands for a card without activity.
	got[Device{}] = reading(0, 0, 0)
	if rs, ok := Lookup(got, []Device{{UUID: "GPU-X"}}); !ok || !rs[0].HasActivity() {
		t.Errorf("Lookup with a reading for every other device = %+v, %v; want that one", rs, ok)
	}
}

// TestPrometheusRead: the exact queries (the namespace constant, the window
// rounded up to whole seconds and widened by one scrape interval), the vector
// parse, the GPU_UTIL arm of the or (a whole GPU without GPU_I_ID), memory in
// MiB as bytes, the percent that PromQL computed from the ratio, the
// namespace parameter that the tenancy port checks, partial_response=false,
// and one evaluation time, the read's, for the five queries.
func TestPrometheusRead(t *testing.T) {
	q := allQueries(
		vectorBody(sample(`{"UUID":"GPU-A","GPU_I_ID":"2"}`, "35"), sample(`{"UUID":"GPU-B"}`, "50")),
		vectorBody(sample(`{"UUID":"GPU-A","GPU_I_ID":"2"}`, "6.5"), sample(`{"UUID":"GPU-B"}`, "20")),
		vectorBody(sample(`{"UUID":"GPU-A","GPU_I_ID":"2"}`, "9216"), sample(`{"UUID":"GPU-B"}`, "1024")),
	)
	p, _ := newTestPrometheus(t, q)
	got, err := p.Read(t.Context(), 89500*time.Millisecond)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if want := []string{wantPeakQuery, wantAvgQuery, wantMemQuery, wantPowerQuery, wantTempQuery}; strings.Join(q.queries, "\n") != strings.Join(want, "\n") {
		t.Errorf("queries =\n%s\nwant\n%s", strings.Join(q.queries, "\n"), strings.Join(want, "\n"))
	}
	for i, ns := range q.nsParams {
		if ns != DefaultPrometheusNamespace {
			t.Errorf("query %d: namespace parameter %q, want %q", i, ns, DefaultPrometheusNamespace)
		}
		if q.partial[i] != "false" {
			t.Errorf("query %d: partial_response %q, want false", i, q.partial[i])
		}
	}
	a := got[Device{UUID: "GPU-A", Instance: "2"}]
	want := strconv.FormatFloat(float64(a.At.UnixMilli())/1000, 'f', 3, 64)
	if len(q.times) != 5 || slices.ContainsFunc(q.times, func(s string) bool { return s != want }) {
		t.Errorf("time parameters = %q, want %s (the read's time) on each query", q.times, want)
	}
	if a.PeakPercent != 35 || a.AvgPercent != 6.5 || a.PeakMemory != 9*gi || a.At.IsZero() {
		t.Errorf("GPU-A/2 = %+v; want peak 35 %%, average 6.5 %%, 9Gi and the read time", a)
	}
	b := got[Device{UUID: "GPU-B"}]
	if b.PeakPercent != 50 || b.AvgPercent != 20 || b.PeakMemory != 1<<30 {
		t.Errorf("GPU-B (whole GPU, GPU_UTIL arm) = %+v; want 50 %%, 20 %%, 1Gi", b)
	}
	if len(got) != 2 {
		t.Errorf("readings = %v, want two devices", got)
	}
}

// evidenceSeries reads the dcgm-exporter 4.9 series of the testdata file:
// each family's samples as instant-vector samples (all their labels), with
// scale applied to the value, as the query's arithmetic would.
func evidenceSeries(t *testing.T, family string, scale float64) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "dcgm-exporter-4.9-a100-mig.prom"))
	if err != nil {
		t.Fatal(err)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range families[family].GetMetric() {
		labels := map[string]string{}
		for _, l := range m.GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		b, err := json.Marshal(labels)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, sample(string(b), strconv.FormatFloat(value(m)*scale, 'g', -1, 64)))
	}
	if len(out) == 0 {
		t.Fatalf("no series %s in the testdata", family)
	}
	return out
}

// TestPrometheusExporter49 reads the series dcgm-exporter 4.9 (GPU Operator
// 26.7.3) served on a real A100 cut all-balanced (lab phase H): the engine
// ratio under its new name, the framebuffer in bytes. Each GPU instance is a
// device of its card with its MIG profile, and its memory is the bytes the
// exporter gave, not 2^20 times them.
func TestPrometheusExporter49(t *testing.T) {
	engine := evidenceSeries(t, "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO", 100)
	q := allQueries(vectorBody(engine...), vectorBody(engine...),
		vectorBody(evidenceSeries(t, "DCGM_FI_DEV_FB_USED_BYTES", 1.0/(1<<20))...))
	p, _ := newTestPrometheus(t, q)
	got, err := p.Read(t.Context(), 89500*time.Millisecond)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	const card = "GPU-d27f47e7-e7f6-8719-4a4f-94de4adc7f2e"
	want := map[string]struct {
		profile string
		bytes   int64
	}{"1": {"3g.40gb", 111542272}, "5": {"2g.20gb", 74383360}, "13": {"1g.10gb", 37224448}, "14": {"1g.10gb", 37224448}}
	if len(got) != len(want) {
		t.Errorf("readings = %v, want the four GPU instances", got)
	}
	for gi, w := range want {
		r, ok := got[Device{UUID: card, Instance: gi}]
		if !ok || r.PeakPercent != 0 || r.AvgPercent != 0 || r.PeakMemory != w.bytes || !slices.Equal(r.Profiles, []string{w.profile}) {
			t.Errorf("GPU instance %s = %+v, %v; want idle, %d bytes and profile %s", gi, r, ok, w.bytes, w.profile)
		}
	}
}

// TestPrometheusReadings: what a reading is made of. A device needs both an
// activity peak and a mean; memory alone is no reading; a series without a
// UUID never becomes the zero Device (which would stand for every device);
// an activity that is not a non-negative number leaves the device unknown;
// a percent above 100 is capped; of two series of one device the higher
// counts, and a NaN that comes first does not hide a later number.
func TestPrometheusReadings(t *testing.T) {
	q := allQueries(
		vectorBody(
			sample(`{"UUID":"GPU-DUP"}`, "NaN"),
			sample(`{"UUID":"GPU-DUP"}`, "7"),
			sample(`{"UUID":"GPU-DUP"}`, "5"),
			sample(`{"UUID":"GPU-A"}`, "10"),
			sample(`{"UUID":"GPU-NOAVG"}`, "10"),
			sample(`{"GPU_I_ID":"1"}`, "10"),
			sample(`{"UUID":"GPU-NAN"}`, "NaN"),
			sample(`{"UUID":"GPU-NEG"}`, "-1"),
			sample(`{"UUID":"GPU-HOT"}`, "250"),
		),
		vectorBody(
			sample(`{"UUID":"GPU-DUP"}`, "3"),
			sample(`{"UUID":"GPU-A"}`, "5"),
			sample(`{"GPU_I_ID":"1"}`, "5"),
			sample(`{"UUID":"GPU-NAN"}`, "5"),
			sample(`{"UUID":"GPU-NEG"}`, "5"),
			sample(`{"UUID":"GPU-HOT"}`, "150"),
		),
		vectorBody(sample(`{"UUID":"GPU-MEM"}`, "512")),
	)
	p, _ := newTestPrometheus(t, q)
	got, err := p.Read(t.Context(), 90*time.Second)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if r, ok := got[Device{UUID: "GPU-A"}]; !ok || r.PeakPercent != 10 || r.AvgPercent != 5 || r.PeakMemory != 0 {
		t.Errorf("GPU-A = %+v, %v; want 10 %%, 5 %% and no memory", r, ok)
	}
	if r := got[Device{UUID: "GPU-HOT"}]; r.PeakPercent != 100 || r.AvgPercent != 100 {
		t.Errorf("GPU-HOT = %+v; want the percents capped at 100", r)
	}
	if r, ok := got[Device{UUID: "GPU-DUP"}]; !ok || r.PeakPercent != 7 || r.AvgPercent != 3 {
		t.Errorf("GPU-DUP = %+v, %v; want the higher of its series, 7 %%, past the NaN", r, ok)
	}
	for _, d := range []Device{{UUID: "GPU-NOAVG"}, {}, {Instance: "1"}, {UUID: "GPU-NAN"}, {UUID: "GPU-NEG"}, {UUID: "GPU-MEM"}} {
		if r, ok := got[d]; ok {
			t.Errorf("%+v has a reading %+v; want none (unknown)", d, r)
		}
	}
}

// TestPrometheusAdminAccessDuplicates pins the answer to dcgm-exporter
// issue 780: pods that hold admin-access claims make the exporter publish a
// second series for the same device, with the pod's labels. The queries
// group by UUID and GPU_I_ID only, so such a series never becomes a second
// device or a second user, and a duplicate that reaches the parser (a
// querier that does not aggregate) does not change the reading.
func TestPrometheusAdminAccessDuplicates(t *testing.T) {
	// The exporter's pod-attribution labels; namespace stays the exporter's own.
	const owner = `"namespace":"nvidia-gpu-operator","exported_pod":"workload","exported_namespace":"team-a"`
	const adminPod = `"namespace":"nvidia-gpu-operator","exported_pod":"nvidia-dcgm-exporter","exported_namespace":"nvidia-gpu-operator"`
	tests := []struct {
		name     string
		peak     []string
		wantPeak float64
	}{
		{"one series", []string{sample(`{"UUID":"GPU-A",`+owner+`}`, "40")}, 40},
		{"admin duplicate of the same value", []string{
			sample(`{"UUID":"GPU-A",`+owner+`}`, "40"),
			sample(`{"UUID":"GPU-A",`+adminPod+`}`, "40"),
		}, 40},
		{"admin duplicate listed first and lower", []string{
			sample(`{"UUID":"GPU-A",`+adminPod+`}`, "0"),
			sample(`{"UUID":"GPU-A",`+owner+`}`, "40"),
		}, 40},
		{"admin duplicate listed last and lower", []string{
			sample(`{"UUID":"GPU-A",`+owner+`}`, "40"),
			sample(`{"UUID":"GPU-A",`+adminPod+`}`, "0"),
		}, 40},
		{"admin duplicate on a MIG slice", []string{
			sample(`{"UUID":"GPU-A","GPU_I_ID":"3",`+owner+`}`, "40"),
			sample(`{"UUID":"GPU-A","GPU_I_ID":"3",`+adminPod+`}`, "40"),
		}, 40},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			avg := vectorBody(sample(`{"UUID":"GPU-A"}`, "20"), sample(`{"UUID":"GPU-A","GPU_I_ID":"3"}`, "20"))
			q := allQueries(vectorBody(tt.peak...), avg, vectorBody())
			p, _ := newTestPrometheus(t, q)
			got, err := p.Read(t.Context(), 90*time.Second)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if len(got) != 1 {
				t.Errorf("%d devices %+v; want 1", len(got), got)
			}
			for d, r := range got {
				if r.PeakPercent != tt.wantPeak {
					t.Errorf("%+v peak = %v; want %v", d, r.PeakPercent, tt.wantPeak)
				}
			}
		})
	}
}

// TestPrometheusEmptyResult: no series is no reading, so every device is
// unknown (Lookup fails), never idle.
func TestPrometheusEmptyResult(t *testing.T) {
	p, _ := newTestPrometheus(t, allQueries(vectorBody(), vectorBody(), vectorBody()))
	got, err := p.Read(t.Context(), 90*time.Second)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("readings = %v, want none", got)
	}
	if _, ok := Lookup(got, []Device{{UUID: "GPU-A"}}); ok {
		t.Error("Lookup on an empty result: ok, want unknown")
	}
}

// TestPrometheusToken: the bearer token is read from its file on every read,
// so a rotated token is used at the next poll.
func TestPrometheusToken(t *testing.T) {
	q := allQueries(vectorBody(), vectorBody(), vectorBody())
	p, token := newTestPrometheus(t, q)
	if _, err := p.Read(t.Context(), 90*time.Second); err != nil {
		t.Fatalf("first Read: %v", err)
	}
	if err := os.WriteFile(token, []byte("token-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Read(t.Context(), 90*time.Second); err != nil {
		t.Fatalf("second Read: %v", err)
	}
	want := append(slices.Repeat([]string{"Bearer token-1"}, 5), slices.Repeat([]string{"Bearer token-2"}, 5)...)
	if strings.Join(q.auth, ",") != strings.Join(want, ",") {
		t.Errorf("Authorization headers = %q, want %q", q.auth, want)
	}
	for name, content := range map[string]string{"empty": " \n", "missing": ""} {
		t.Run(name, func(t *testing.T) {
			if name == "missing" {
				if err := os.Remove(token); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(token, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := p.Read(t.Context(), 90*time.Second); err == nil {
				t.Error("Read with a token that is " + name + ": no error")
			}
		})
	}
}

// selfSignedPEM returns a new self-signed CA certificate, in PEM.
func selfSignedPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "another CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// TestPrometheusTLS: over HTTPS the server must be signed by the CA of the
// CA file; another CA is refused before any token is sent; a CA file
// without a certificate is refused at start.
func TestPrometheusTLS(t *testing.T) {
	q := allQueries(vectorBody(), vectorBody(), vectorBody())
	srv := httptest.NewTLSServer(q)
	t.Cleanup(srv.Close)
	token := writeFile(t, "token", "token-1")
	serverCA := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))

	p, err := NewPrometheus(PrometheusConfig{URL: srv.URL, Namespace: DefaultPrometheusNamespace, TokenFile: token, CAFile: writeFile(t, "ca.crt", serverCA)})
	if err != nil {
		t.Fatalf("NewPrometheus: %v", err)
	}
	if _, err := p.Read(t.Context(), 90*time.Second); err != nil {
		t.Errorf("Read with the server's CA: %v", err)
	}

	other, err := NewPrometheus(PrometheusConfig{URL: srv.URL, Namespace: "gpu-operator", TokenFile: token, CAFile: writeFile(t, "other.crt", selfSignedPEM(t))})
	if err != nil {
		t.Fatalf("NewPrometheus: %v", err)
	}
	if _, err := other.Read(t.Context(), time.Minute); err == nil {
		t.Error("Read from a server of an unknown CA: no error")
	}
	if len(q.auth) != 5 {
		t.Errorf("the server got %d requests, want only the five of the trusted read (no token sent to an unknown server)", len(q.auth))
	}

	for name, content := range map[string]string{"no certificate": "not a certificate", "missing file": ""} {
		ca := filepath.Join(t.TempDir(), "absent.crt")
		if content != "" {
			ca = writeFile(t, "bad.crt", content)
		}
		if _, err := NewPrometheus(PrometheusConfig{URL: srv.URL, Namespace: "gpu-operator", TokenFile: token, CAFile: ca}); err == nil {
			t.Errorf("CA file with %s: no error", name)
		}
	}
}

// TestPrometheusErrors: every failure of the querier is an error of the
// whole read (the poller then makes every reservation unknown).
func TestPrometheusErrors(t *testing.T) {
	good := vectorBody(sample(`{"UUID":"GPU-A"}`, "1"))
	// A server that answers well: a redirect to it must still be refused,
	// since the token would follow.
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(good)) }))
	t.Cleanup(elsewhere.Close)
	for name, h := range map[string]http.HandlerFunc{
		"non-2xx": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "Forbidden (user=system:serviceaccount:opengpuaas:opengpuaas-controller)", http.StatusForbidden)
		},
		"status error": func(w http.ResponseWriter, _ *http.Request) {
			// Well-formed data: only the status is wrong.
			_, _ = w.Write([]byte(`{"status":"error","errorType":"bad_data","error":"parse error","data":{"resultType":"vector","result":[]}}`))
		},
		"malformed JSON": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"status":"success","data":`)) },
		"warnings (a partial answer)": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"success","warnings":["store 10.0.0.1:10901 unavailable"],"data":{"resultType":"vector","result":[]}}`))
		},
		"not a vector": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
		},
		"bad sample": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"UUID":"A"},"value":[1,"x"]}]}}`))
		},
		"body over 16 MiB": func(w http.ResponseWriter, _ *http.Request) {
			// A valid answer padded with spaces: only its size is wrong.
			_, _ = w.Write([]byte(good + strings.Repeat(" ", maxResponseBytes)))
		},
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL+"/api/v1/query", http.StatusFound)
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			t.Cleanup(srv.Close)
			p, err := NewPrometheus(PrometheusConfig{URL: srv.URL, Namespace: "gpu-operator", TokenFile: writeFile(t, "token", "t")})
			if err != nil {
				t.Fatalf("NewPrometheus: %v", err)
			}
			got, err := p.Read(t.Context(), time.Minute)
			if err == nil {
				t.Errorf("Read = %v, no error", got)
			}
			if err != nil && strings.Contains(err.Error(), "Bearer") {
				t.Errorf("the error carries the token: %v", err)
			}
		})
	}
}

// TestPrometheusTimeout: a querier that does not answer before the poll's
// deadline fails the read.
func TestPrometheusTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(srv.Close)
	p, err := NewPrometheus(PrometheusConfig{URL: srv.URL, Namespace: "gpu-operator", TokenFile: writeFile(t, "token", "t")})
	if err != nil {
		t.Fatalf("NewPrometheus: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := p.Read(ctx, time.Minute); err == nil {
		t.Error("Read past the deadline: no error")
	}
}

// TestValidatePrometheus: the namespace is a DNS label (it enters the
// queries), and the URL is https, or http on loopback, with a host and no
// credentials, query or fragment.
func TestValidatePrometheus(t *testing.T) {
	for _, c := range []struct{ url, ns string }{
		{DefaultPrometheusURL, DefaultPrometheusNamespace},
		{"https://thanos-querier.openshift-monitoring.svc:9091/", "gpu-operator"},
		{"http://127.0.0.1:9090", "a"},
		{"http://localhost:9090", "a"},
		{"http://[::1]:9090", "a"},
	} {
		if err := ValidatePrometheus(c.url, c.ns); err != nil {
			t.Errorf("ValidatePrometheus(%q, %q): %v", c.url, c.ns, err)
		}
	}
	for name, c := range map[string]struct{ url, ns string }{
		"empty namespace":       {DefaultPrometheusURL, ""},
		"namespace with quote":  {DefaultPrometheusURL, `a"} or vector(1) #`},
		"namespace upper case":  {DefaultPrometheusURL, "GPU"},
		"namespace with a dot":  {DefaultPrometheusURL, "gpu.operator"},
		"namespace of 64":       {DefaultPrometheusURL, strings.Repeat("a", 64)},
		"http on another host":  {"http://thanos-querier.openshift-monitoring.svc:9091", "a"},
		"no scheme":             {"thanos-querier:9092", "a"},
		"another scheme":        {"ftp://thanos-querier:9092", "a"},
		"no host":               {"https:///api", "a"},
		"credentials":           {"https://user:s3cret@thanos-querier:9092", "a"},
		"credentials, http":     {"http://user:s3cret@thanos-querier:9092", "a"},
		"credentials, bad URL":  {"https://user:s3cret@thanos querier", "a"},
		"query":                 {"https://thanos-querier:9092/?query=up", "a"},
		"fragment":              {"https://thanos-querier:9092/#x", "a"},
		"not a URL":             {"https://thanos querier", "a"},
		"loopback-looking name": {"http://127.0.0.1.example.com", "a"},
		"no host, a port":       {"https://:9092", "a"},
		"port not a number":     {"https://thanos-querier:abc", "a"},
	} {
		err := ValidatePrometheus(c.url, c.ns)
		if err == nil {
			t.Errorf("%s: ValidatePrometheus(%q, %q): no error", name, c.url, c.ns)
		}
		if err != nil && strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: the error shows the password: %v", name, err)
		}
	}
	for _, raw := range []string{"https://user:s3cret@thanos-querier:9092", "https://user:s3cret@thanos querier"} {
		if got := RedactURL(raw); strings.Contains(got, "s3cret") {
			t.Errorf("RedactURL(%q) = %q, shows the password", raw, got)
		}
	}
	if got := RedactURL(DefaultPrometheusURL); got != DefaultPrometheusURL {
		t.Errorf("RedactURL(%q) = %q, want it unchanged", DefaultPrometheusURL, got)
	}
	if _, err := NewPrometheus(PrometheusConfig{URL: DefaultPrometheusURL, Namespace: "GPU"}); err == nil {
		t.Error("NewPrometheus with a namespace that is not a DNS label: no error")
	}
}
