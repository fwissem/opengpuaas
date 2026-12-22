package portal

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// observedHold is a reservation of the inventory holding device of node in
// pool, reserved an hour before now, with the Idle condition idle ("" for
// none).
func observedHold(ns, name, pool, node, device, size string, now time.Time, idle metav1.ConditionStatus) v1alpha1.GPUReservation {
	ga := assignment(name, pool, node, device, v1alpha1.PhaseReserved)
	ga.Namespace, ga.UID = ns, types.UID("uid-"+ns+"-"+name)
	ga.Spec.Memory = sliceOf(size)
	ga.Status.Team, ga.Status.Node = ns, node
	ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue,
		Reason: v1alpha1.ReasonReserved, LastTransitionTime: metav1.NewTime(now.Add(-time.Hour))}}
	if idle != "" {
		withUsage(&ga, v1alpha1.GPUReservationUsage{}, idle)
	}
	return ga
}

// observeServer is a cluster of two nodes. node-a: pool-a on static MIG, card
// 1 cut 20, 20 and 40 GB (team-a at work, team-b idle, 40 GB free) and card 2
// one free 80 GB slice. node-b: one whole GPU of pool-b, held by team-c with
// no usage reading.
func observeServer(t *testing.T) testServer {
	t.Helper()
	s := newWriteServer(t)
	gpu := dev(modelB, "gpu-0", "80Gi", "GPU-B0")
	gpu.Attributes["type"] = resourcev1.DeviceAttribute{StringValue: ptr.To("gpu")}
	now := s.clk.Now()
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	s.invr.slices = append(staticSlices(false), resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "node-b-devices"},
		Spec: resourcev1.ResourceSliceSpec{Driver: driverB, NodeName: ptr.To("node-b"),
			Pool: resourcev1.ResourcePool{Name: "node-b", Generation: 1, ResourceSliceCount: 1}, Devices: []resourcev1.Device{gpu}}})
	s.invr.assignments = []v1alpha1.GPUReservation{
		observedHold("team-a", "train", "pool-a", "node-a", "s-0-0", "20Gi", now, metav1.ConditionFalse),
		observedHold("team-b", "notebook", "pool-a", "node-a", "s-0-1", "20Gi", now, metav1.ConditionTrue),
		observedHold("team-c", "whole", "pool-b", "node-b", "gpu-0", "80Gi", now, ""),
	}
	return s
}

// observe is the main content of an Observe page for the administrator.
func observe(t *testing.T, s testServer, path string) string {
	t.Helper()
	rec := s.do(http.MethodGet, path, "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d", path, rec.Code)
	}
	return mainContent(rec.Body.String())
}

var tilePattern = regexp.MustCompile(`<dt>([^<]+)</dt><dd class="tile-figure">([^<]*)</dd>`)

// tileFigures are the tiles of body, by label.
func tileFigures(body string) map[string]string {
	out := map[string]string{}
	for _, m := range tilePattern.FindAllStringSubmatch(body, -1) {
		out[m[1]] = strings.ReplaceAll(m[2], nbsp, " ")
	}
	return out
}

func wantTiles(t *testing.T, body string, want map[string]string) {
	t.Helper()
	got := tileFigures(body)
	for label, figure := range want {
		if got[label] != figure {
			t.Errorf("tile %q is %q, want %q (tiles %v)", label, got[label], figure, got)
		}
	}
}

// TestReadingsOf: the figures of a card come from its latest closed slot; a
// missing one is never 0 and says why, a real 0 stays 0, a slot past the
// limit gives no figure at all.
func TestReadingsOf(t *testing.T) {
	t.Parallel()
	now := newFakeClock().Now()
	const step = 5 * time.Minute
	slot := func(closed time.Duration, mem, util, power, temp int32) *v1alpha1.GPUUsageHistorySpec {
		f := usageSeries(now.Add(-closed-step), step, []int32{99, mem}, []int32{99, util})
		f.PowerWatts, f.TemperatureCelsius = []int32{99, power}, []int32{99, temp}
		return &v1alpha1.GPUUsageHistorySpec{Fine: f}
	}
	sliced := slot(time.Minute, 9856, 20, -1, -1)
	sliced.Fine.PowerWatts, sliced.Fine.TemperatureCelsius = nil, nil
	noSlot := &v1alpha1.GPUUsageHistorySpec{Coarse: usageSeries(now.Add(-3*time.Hour), time.Hour, []int32{4096}, []int32{5})}
	for _, tt := range []struct {
		name                                     string
		spec                                     *v1alpha1.GPUUsageHistorySpec
		off                                      bool
		why, age, compute, memory, temp, power   string
		computeWhy, memoryWhy, tempWhy, powerWhy string
	}{
		{name: "healthy", spec: slot(3*time.Minute, 30720, 73, 300, 62), age: "3 min ago", compute: "73 %", memory: "30 GB", temp: "62 °C", power: "300 W"},
		{name: "real zero", spec: slot(20*time.Second, 0, 0, 0, 0), age: "just now", compute: "0 %", memory: "0 GB", temp: "0 °C", power: "0 W"},
		{name: "little memory is not zero", spec: slot(0, 10, 0, 1, 1), age: "just now", compute: "0 %", memory: "under 0.1 GB", temp: "1 °C", power: "1 W"},
		{name: "source off", off: true, why: "activity source is off"},
		{name: "no history", why: "no measurement yet"},
		{name: "empty history", spec: &v1alpha1.GPUUsageHistorySpec{Fine: &v1alpha1.UsageSeries{}}, why: "no measurement yet"},
		{name: "one late slot is still current", spec: slot(14*time.Minute, 1024, 1, 1, 1), age: "14 min ago", compute: "1 %", memory: "1 GB", temp: "1 °C", power: "1 W"},
		{name: "at the limit", spec: slot(15*time.Minute+30*time.Second, 1024, 1, 1, 1), age: "15 min ago", compute: "1 %", memory: "1 GB", temp: "1 °C", power: "1 W"},
		{name: "past the limit", spec: slot(15*time.Minute+31*time.Second, 1024, 1, 1, 1), why: "last read 15 min ago"},
		{name: "stale", spec: slot(40*time.Minute, 30720, 73, 300, 62), why: "last read 40 min ago"},
		{name: "only hourly figures", spec: noSlot, why: "last read 2 h ago"},
		{name: "gap in the last slot", spec: slot(time.Minute, -1, -1, -1, 50), age: "1 min ago", temp: "50 °C",
			computeWhy: "not in the last reading", memoryWhy: "not in the last reading", powerWhy: "not in the last reading"},
		{name: "no sensor", spec: sliced, age: "1 min ago", compute: "20 %", memory: "9.6 GB",
			tempWhy: "the source gives none", powerWhy: "the source gives none"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := readingsOf(tt.spec, tt.off, now)
			plainText := func(r reading) reading { return reading{Value: strings.ReplaceAll(r.Value, nbsp, " "), Why: r.Why} }
			want := figures{Why: tt.why, Age: tt.age, Compute: reading{tt.compute, tt.computeWhy}, Memory: reading{tt.memory, tt.memoryWhy},
				Temperature: reading{tt.temp, tt.tempWhy}, Power: reading{tt.power, tt.powerWhy}}
			got.At = time.Time{}
			got.Compute, got.Memory, got.Temperature, got.Power = plainText(got.Compute), plainText(got.Memory), plainText(got.Temperature), plainText(got.Power)
			if got != want {
				t.Errorf("got  %+v\nwant %+v", got, want)
			}
		})
	}
}

// TestCardErrors: the last Xid code with when it was first seen, never a
// number of errors; a healthy card has no series, which is "no Xid reported"
// and not missing, as is a code 0; the ECC errors are the sum of the slots,
// "not collected" without the field.
func TestCardErrors(t *testing.T) {
	t.Parallel()
	const none = v1alpha1.NoReading
	now := newFakeClock().Now()
	mem := []int32{10, 10, 10, 10}
	notCollected := reading{Why: "not collected (the exporter does not publish DCGM_FI_DEV_ECC_DBE_AGG_TOTAL)"}
	for _, tt := range []struct {
		name string
		in   errorColumns
		want errorWords
	}{
		{"no series", errorColumns{Memory: mem}, errorWords{Xid: reading{Value: "no Xid reported"}, ECC: notCollected}},
		{"no reading in a measured slot", errorColumns{Memory: mem, Xid: []int32{none, none, none, none}},
			errorWords{Xid: reading{Value: "no Xid reported"}, ECC: notCollected}},
		{"code 0", errorColumns{Memory: mem, Xid: []int32{0, 0, 0, 0}}, errorWords{Xid: reading{Value: "no Xid reported"}, ECC: notCollected}},
		{"nothing measured", errorColumns{Memory: []int32{none, none, none, none}, Xid: []int32{none, none, none, none}, ECC: []int32{none, none, none, none}},
			errorWords{Xid: reading{Why: "not in the last reading"}, ECC: reading{Why: "not in the last reading"}}},
		{"nothing at all", errorColumns{}, errorWords{Xid: reading{Why: "not in the last reading"}, ECC: reading{Why: "not in the last reading"}}},
		// The same code in a run of slots is one report still shown.
		{"one report", errorColumns{Memory: mem, Xid: []int32{none, 79, 79, 79}, ECC: []int32{0, 0, 0, 0}},
			errorWords{Code: 79, Xid: reading{Value: "last error: 79"}, Seen: "first seen 15 min ago", ECC: reading{Value: "0 uncorrected memory errors in 20 min"}}},
		{"another code", errorColumns{Memory: mem, Xid: []int32{79, 79, 79, 48}, ECC: []int32{none, 1, 0, 2}},
			errorWords{Code: 48, Xid: reading{Value: "last error: 48"}, Seen: "first seen 5 min ago", ECC: reading{Value: "3 uncorrected memory errors in 20 min"}}},
		{"older than the history", errorColumns{Memory: mem, Xid: []int32{79, 79, 79, 79}, ECC: []int32{none, none, 1, none}},
			errorWords{Code: 79, Xid: reading{Value: "last error: 79"}, Seen: "first seen more than 20 min ago", ECC: reading{Value: "1 uncorrected memory error in 20 min"}}},
		{"the bound means at least", errorColumns{Memory: mem, ECC: []int32{0, 9999, 0, 2}},
			errorWords{Xid: reading{Value: "no Xid reported"}, ECC: reading{Value: "at least 10001 uncorrected memory errors in 20 min"}}},
		// A card off the bus: the errors alone, then a slot with nothing at all.
		{"errors without figures", errorColumns{Memory: []int32{10, none, none, none}, Xid: []int32{none, 79, 79, none}},
			errorWords{Code: 79, Xid: reading{Value: "last error: 79"}, Seen: "first seen 15 min ago", ECC: notCollected}},
		{"0 without figures", errorColumns{Memory: []int32{10, none, none, none}, Xid: []int32{0, 0, 0, 0}},
			errorWords{Xid: reading{Value: "no Xid reported"}, ECC: notCollected}},
		// The counter says nothing of the code: as on Problems, the last one stands.
		{"the counter alone, after a code", errorColumns{Memory: []int32{10, 10, none, none}, Xid: []int32{none, 79, none, none}, ECC: []int32{0, 0, 0, 0}},
			errorWords{Code: 79, Xid: reading{Value: "last error: 79"}, Seen: "first seen 15 min ago", ECC: reading{Value: "0 uncorrected memory errors in 20 min"}}},
		{"short columns", errorColumns{Memory: mem, Xid: []int32{79}, ECC: []int32{}}, errorWords{Xid: reading{Value: "no Xid reported"}, ECC: notCollected}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.in.Start, tt.in.Step = now.Add(-20*time.Minute), 5*time.Minute
			if got := cardErrors(tt.in, now); got != tt.want {
				t.Errorf("got  %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

// TestObserveOverview: the counts per model, the sizes of the slices and the
// five numbers, each from the driver and the reservations, with their age.
func TestObserveOverview(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	body := observe(t, s, "/admin/observe")
	wantTiles(t, body, map[string]string{"Free": "2", "Reserved": "3", "In use": "1", "Idle": "1", "Unhealthy": "0"})
	containsAll(t, "the Overview", body, "<h1>Fleet overview</h1>", "1 not measured", "read just now")
	models := section(t, s.do(http.MethodGet, "/admin/observe", "root").Body.String(), "models")
	// Model, nodes, cards, whole, sliced, slices per size.
	models = regexp.MustCompile(` data-label="[^"]*"`).ReplaceAllString(models, "") // the phone's column names
	containsAll(t, "the models", strings.ReplaceAll(models, nbsp, " "),
		`<th scope="row">SIM-A-80GB</th><td class="num">1</td><td class="num">2</td><td class="num">0</td><td class="num">2</td><td>20 GB × 2, 40 GB × 1, 80 GB × 1</td>`,
		`</th><td class="num">1</td><td class="num">1</td><td class="num">1</td><td class="num">0</td><td>none</td>`)
	if strings.Contains(body, "<script>alert") {
		t.Error("a product name reached the page unescaped")
	}

	// An unhealthy card: counted, and none of its slices is free.
	s = observeServer(t)
	taintDevices(s.invr, driverA, "Lost", "s-1-0")
	wantTiles(t, observe(t, s, "/admin/observe"), map[string]string{"Free": "1", "Reserved": "3", "Unhealthy": "1"})
}

// TestObserveOverviewUnmeasuredIsNotZero: with reservations and no activity
// reading at all, "in use" and "idle" are not known; with none, they are 0.
func TestObserveOverviewUnmeasuredIsNotZero(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	s.invr.assignments = s.invr.assignments[2:]
	body := observe(t, s, "/admin/observe")
	wantTiles(t, body, map[string]string{"Reserved": "1", "In use": "no data", "Idle": "no data"})
	containsAll(t, "the Overview", body, "activity source is off")

	s = observeServer(t)
	s.invr.assignments = nil
	wantTiles(t, observe(t, s, "/admin/observe"), map[string]string{"Free": "5", "Reserved": "0", "In use": "0", "Idle": "0"})
}

// TestObservePoolThatCannotBeShown: the cards of a pool whose class is
// missing are not counted as none: the page says which pool is not in it.
func TestObservePoolThatCannotBeShown(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	delete(s.invr.classes, "pool-b")
	for _, p := range []string{"/admin/observe", "/admin/observe/cards"} {
		containsAll(t, p, observe(t, s, p), "GPU pool 2 is not in these figures: its device class does not exist.")
	}
}

// TestObserveNodesOutside: a node outside OpenGPUaaS has its own line and is
// in none of the numbers; a node leaving names the reservations left on it
// and the end of the last; its figures are no data, with the reason.
func TestObserveNodesOutside(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	end := s.clk.Now().Add(26 * time.Hour)
	outside(s, "node-b", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseDraining, Reservations: 1, LastEnd: ptr.To(metav1.NewTime(end))})
	// A node on whole cards publishes no slice any more: its labels say what it has.
	outside(s, "node-c", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-c", Phase: v1alpha1.NodePhaseUnmanaged, GPUStack: v1alpha1.GPUStackWholeCards})
	s.kube.nodeLabels = map[string]map[string]string{"node-c": {v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse, labelGPUCount: "4", labelGPUProduct: "SIM-A-80GB"}}

	body := observe(t, s, "/admin/observe")
	wantTiles(t, body, map[string]string{"Free": "2", "Reserved": "2", "In use": "1", "Idle": "1", "Unhealthy": "0"})
	for _, p := range []string{"/admin/observe", "/admin/observe/cards"} {
		out := section(t, s.do(http.MethodGet, p, "root").Body.String(), "outside")
		containsAll(t, p, out, "Nodes outside OpenGPUaaS", "node-b", "Leaving OpenGPUaaS - 1 reservation left, last ends", "team-c/whole",
			"node-c", "4 GPUs", "SIM-A-80GB", "Not managed", "no data", "not measured outside OpenGPUaaS")
	}
	// The cards of the pools, without node-b's.
	if n := strings.Count(observe(t, s, "/admin/observe/cards"), `<tr id="card-`); n != 2 {
		t.Errorf("%d card rows, want 2: a card outside is not a pool's", n)
	}
	// Without a node outside there is no such line, and the nodes are not read.
	s = observeServer(t)
	if strings.Contains(observe(t, s, "/admin/observe"), "Nodes outside OpenGPUaaS") || s.kube.listKinds["*v1.PartialObjectMetadataList/"] != 0 {
		t.Error("a cluster with every node managed shows or reads nodes outside")
	}
}

// TestObserveFilters: node, model, pool and team, alone and together, on both
// pages; the choice stays in the form.
func TestObserveFilters(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	rows := func(query string) int {
		return strings.Count(observe(t, s, "/admin/observe/cards?"+query), `<tr id="card-`)
	}
	for query, want := range map[string]int{
		"": 3, "node=node-a": 2, "node=node-b": 1, "node=node-z": 0, "pool=pool-b": 1, "team=team-b": 1, "team=team-z": 0,
		"model=SIM-A-80GB": 2, "model=" + url.QueryEscape(modelB): 1, "node=node-a&team=team-a": 1, "node=node-b&team=team-a": 0,
	} {
		if got := rows(query); got != want {
			t.Errorf("?%s: %d cards, want %d", query, got, want)
		}
	}
	wantTiles(t, observe(t, s, "/admin/observe?node=node-b"), map[string]string{"Free": "0", "Reserved": "1"})
	containsAll(t, "the form", observe(t, s, "/admin/observe/cards?node=node-b&team=team-c"),
		`<option value="node-b" selected>`, `<option value="team-c" selected>`)
	containsAll(t, "no match", observe(t, s, "/admin/observe/cards?team=team-z"), "No card matches the filters", `href="/admin/observe/cards"`)
}

// TestObserveFilterInputIsBounded: a value no filter can hold is ignored, and
// the page says so; it is never echoed.
func TestObserveFilterInputIsBounded(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	long := strings.Repeat("x", 300)
	for name, q := range map[string]url.Values{
		"node name":      {"node": {"<script>node"}},
		"long node":      {"node": {long}},
		"model control":  {"model": {"a\x00b"}},
		"long model":     {"model": {long}},
		"unknown pool":   {"pool": {"zzz-pool"}},
		"team form":      {"team": {"Team A!"}},
		"page not a one": {"page": {"zzz-page"}},
		"page negative":  {"page": {"-7123"}},
	} {
		body := observe(t, s, "/admin/observe/cards?"+q.Encode())
		if n := strings.Count(body, `<tr id="card-`); n != 3 || !strings.Contains(body, "is not valid and is ignored") {
			t.Errorf("%s: %d cards, and the note is there: %v", name, n, strings.Contains(body, "is ignored"))
		}
		for _, vs := range q {
			if strings.Contains(body, vs[0]) || strings.Contains(body, "zzz") || strings.Contains(body, "7123") {
				t.Errorf("%s: the page repeats the value", name)
			}
		}
	}
	if rec := s.do(http.MethodGet, "/admin/observe/cards?node="+strings.Repeat("x", maxFieldBytes+1), "root"); rec.Code != http.StatusBadRequest {
		t.Errorf("a field past the portal's bound: %d, want 400", rec.Code)
	}
}

// TestObservePagesShowNoClassName (F15 c): the pools are named by their
// titles, everywhere a reader sees; nothing on the pages needs a script, and
// no layout link is there before the layouts are (F1).
func TestObservePagesShowNoClassName(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	s.kube.events = append(s.kube.events, assignmentEvent("team-a", "train", "Reserved", "reserved in pool-a", s.clk.Now()))
	tags := regexp.MustCompile(`<[^>]*>`)
	for _, p := range []string{"/admin/observe", "/admin/observe/cards", cardPath(t, s, "pool-a", 0), problemsPath} {
		body := observe(t, s, p)
		if text := tags.ReplaceAllString(body, " "); strings.Contains(text, "pool-a") || strings.Contains(text, "pool-b") {
			t.Errorf("%s shows a class name", p)
		}
		for _, bad := range []string{"<script", "layout?", "/layouts", "/mig"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s holds %q", p, bad)
			}
		}
	}
}
