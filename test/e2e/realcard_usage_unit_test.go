//go:build !e2e

package e2e

import (
	"maps"
	"math"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func TestUsageSettings(t *testing.T) {
	env := map[string]string{loadImageEnv: "registry.example.com/cuda-sample@sha256:0", idleThresholdEnv: "2m", idleReleaseDelayEnv: "5m"}
	with := func(key, value string) map[string]string {
		m := maps.Clone(env)
		m[key] = value
		return m
	}
	for _, tt := range []struct {
		name string
		env  map[string]string
		card bool
		want usageSettings
		err  string
	}{
		{"simulated, as always", nil, false, usageSettings{threshold: time.Minute, delay: 2 * time.Minute, wait: 2 * time.Minute, judged: 2 * time.Minute, slack: 40 * time.Second, early: 2 * time.Second}, ""},
		{"simulated with a real card's setting", with(idleThresholdEnv, "2m"), false, usageSettings{}, "is for a real card"},
		{"real", env, true, usageSettings{loadImage: env[loadImageEnv], threshold: 2 * time.Minute, delay: 5 * time.Minute, wait: 210 * time.Second,
			judged: 510 * time.Second, slack: 510 * time.Second, lookback: 2 * time.Minute, early: 90 * time.Second, proof: 150 * time.Second}, ""},
		{"real without an image", with(loadImageEnv, ""), true, usageSettings{}, loadImageEnv + " is not set"},
		{"real without a threshold", with(idleThresholdEnv, ""), true, usageSettings{}, idleThresholdEnv + " is not set"},
		{"real without a delay", with(idleReleaseDelayEnv, ""), true, usageSettings{}, idleReleaseDelayEnv + " is not set"},
		{"not a time", with(idleThresholdEnv, "two"), true, usageSettings{}, idleThresholdEnv},
		{"threshold above the delay", with(idleThresholdEnv, "6m"), true, usageSettings{}, "want from 1m"},
		{"threshold too short", with(idleThresholdEnv, "30s"), true, usageSettings{}, "want from 1m"},
		{"delay too short to see a load", with(idleReleaseDelayEnv, "4m"), true, usageSettings{}, "want at least 5m0s"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readUsageSettings(func(k string) string { return tt.env[k] }, tt.card, time.Minute)
			if (err == nil) != (tt.err == "") || err != nil && !strings.Contains(err.Error(), tt.err) {
				t.Fatalf("error %v, want %q", err, tt.err)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// usageRuns are the settings of the two kinds of run.
func usageRuns(t *testing.T) (simulated, onCard usageSettings) {
	t.Helper()
	simulated, err := readUsageSettings(func(string) string { return "" }, false, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{loadImageEnv: "image", idleThresholdEnv: "2m", idleReleaseDelayEnv: "5m"}
	onCard, err = readUsageSettings(func(k string) string { return env[k] }, true, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return simulated, onCard
}

// TestWrittenLately: a busy reservation's last activity is written each five
// minutes only, and later when a higher peak began them anew.
func TestWrittenLately(t *testing.T) {
	source, err := os.ReadFile("../../internal/controller/usage.go")
	if err != nil || !strings.Contains(string(source), "usageWritePeriod = 5 * time.Minute") {
		t.Errorf("the product's usageWritePeriod is no longer 5 minutes (%v): change productWrites", err)
	}
	simulated, onCard := usageRuns(t)
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name string
		set  usageSettings
		age  time.Duration
		want bool
	}{
		{"simulated, one write at the start", simulated, 2*time.Minute + 42*time.Second, true},
		{"real, a higher peak after two minutes", onCard, 4*time.Minute + 32*time.Second, true},
		{"simulated, not read any more", simulated, 7*time.Minute + time.Second, false},
		{"real, not read any more", onCard, 8*time.Minute + 31*time.Second, false},
	} {
		if got := tt.set.writtenLately(now.Add(-tt.age), now); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestIdleAfterLoad(t *testing.T) {
	simulated, onCard := usageRuns(t)
	started := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name         string
		set          usageSettings
		since, ended time.Duration // after the start
		ok           bool
	}{
		{"the poll after the end", onCard, 6 * time.Minute, 5 * time.Minute, true},
		{"the last sample of use", onCard, 3*time.Minute + 30*time.Second, 5 * time.Minute, true},
		{"long before the end", onCard, 3*time.Minute + 29*time.Second, 5 * time.Minute, false},
		{"before a short load", onCard, -3 * time.Second, time.Minute, false},
		{"simulated, the clock cut to the second", simulated, 5*time.Minute - 2*time.Second, 5 * time.Minute, true},
		{"simulated, before the end", simulated, 5*time.Minute - 3*time.Second, 5 * time.Minute, false},
	} {
		if err := tt.set.idleAfterLoad(started.Add(tt.since), started, started.Add(tt.ended)); (err == nil) != tt.ok {
			t.Errorf("%s: %v, want accepted %v", tt.name, err, tt.ok)
		}
	}
	if err := simulated.idleAfterLoad(started, time.Time{}, time.Time{}); err != nil {
		t.Errorf("simulated, without a load: %v", err)
	}
}

func TestSameReservations(t *testing.T) {
	list := func(uids ...types.UID) []v1alpha1.GPUReservation {
		var out []v1alpha1.GPUReservation
		for _, uid := range uids {
			out = append(out, v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "r", UID: uid}})
		}
		return out
	}
	for _, tt := range []struct {
		name string
		have []v1alpha1.GPUReservation
		want []types.UID
		ok   bool
	}{
		{"none", nil, nil, true},
		{"the one", list("1"), []types.UID{"1"}, true},
		{"one more", list("1", "2"), []types.UID{"1"}, false},
		{"the one is missing", nil, []types.UID{"1"}, false},
		{"another one in its place", list("2"), []types.UID{"1"}, false},
		{"one of two", list("1"), []types.UID{"1", "2"}, false},
	} {
		if err := sameReservations(tt.have, tt.want...); (err == nil) != tt.ok {
			t.Errorf("%s: %v, want accepted %v", tt.name, err, tt.ok)
		}
	}
}

// TestReleaseTimes: on a real card a release at its date was not proved, and a
// warning must leave the whole lead; the simulated source releases at the date.
func TestReleaseTimes(t *testing.T) {
	simulated, onCard := usageRuns(t)
	date := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name string
		set  usageSettings
		late time.Duration
		ok   bool
	}{
		{"simulated, at the date", simulated, 0, true},
		{"simulated, before the date", simulated, -time.Second, false},
		{"real, at the date", onCard, 0, false},
		{"real, before the first question", onCard, 149 * time.Second, false},
		{"real, at the first question", onCard, 150 * time.Second, true},
		{"real, after a pause", onCard, 8 * time.Minute, true},
	} {
		if err := tt.set.releasedInTime(date, date.Add(tt.late)); (err == nil) != tt.ok {
			t.Errorf("released, %s: %v, want accepted %v", tt.name, err, tt.ok)
		}
	}
	for _, tt := range []struct {
		name      string
		published time.Time
		ok        bool
	}{
		{"half the delay", date.Add(-150 * time.Second), true},
		{"more", date.Add(-170 * time.Second), true},
		{"a second less", date.Add(-149 * time.Second), false},
		{"never published", time.Time{}, false},
	} {
		if err := onCard.fullNotice(tt.published, date); (err == nil) != tt.ok {
			t.Errorf("notice, %s: %v, want accepted %v", tt.name, err, tt.ok)
		}
	}
}

func TestSourceReads(t *testing.T) {
	text := func(up, unmatched string) string {
		out := "# TYPE opengpuaas_activity_source_up gauge\n# TYPE opengpuaas_activity_devices_unmatched gauge\n"
		if up != "" {
			out += "opengpuaas_activity_source_up " + up + "\n"
		}
		return out + "opengpuaas_activity_devices_unmatched " + unmatched + "\n"
	}
	for _, tt := range []struct {
		name, metrics string
		ok            bool
	}{
		{"read, two slices of one size", text("1", "2"), true},
		{"every read refused", text("0", "2"), false},
		{"no source", text("", "2"), false},
		{"read, and one of them has a figure", text("1", "1"), false},
		{"a number of devices that is none", text("1", "NaN"), false},
		{"devices without end", text("1", "+Inf"), false},
		{"two sources", text("1", "2") + "opengpuaas_activity_source_up{a=\"b\"} 1\n", false},
		{"figures of no type", strings.ReplaceAll(text("1", "2"), " gauge", " untyped"), false},
		{"no metrics", "", false},
		{"no text of metrics", "<html>", false},
	} {
		if err := sourceReads(tt.metrics, 2); (err == nil) != tt.ok {
			t.Errorf("%s: %v, want accepted %v", tt.name, err, tt.ok)
		}
	}
}

// TestReadCounter: a counter counts as proof only when it is one series of its
// type with a number, and rose in one process.
func TestReadCounter(t *testing.T) {
	const name = "opengpuaas_idle_proofs_total"
	text := func(kind, started string, series ...string) string {
		return "# TYPE process_start_time_seconds gauge\nprocess_start_time_seconds " + started + "\n# TYPE " + name + " " + kind + "\n" + strings.Join(series, "\n") + "\n"
	}
	proved := func(value string) string { return name + `{pool="a",result="proved"} ` + value }
	labels := map[string]string{"pool": "a", "result": "proved"}
	before, err := readCounter(text("counter", "100", proved("2"), name+`{pool="a",result="hole"} 9`), name, labels)
	if err != nil || before != (counterRead{value: 2, process: 100}) {
		t.Fatalf("read %+v, %v", before, err)
	}
	for _, tt := range []struct {
		name, metrics string
		rose          float64
		ok            bool
	}{
		{"one more", text("counter", "100", proved("3")), 1, true},
		{"no more", text("counter", "100", proved("2")), 0, true},
		{"less", text("counter", "100", proved("1")), 0, false},
		{"another controller", text("counter", "200", proved("3")), 0, false},
		{"no number", text("counter", "100", proved("NaN")), 0, false},
		{"without end", text("counter", "100", proved("+Inf")), 0, false},
		{"below 0", text("counter", "100", proved("-1")), 0, false},
		{"a gauge", text("gauge", "100", proved("3")), 0, false},
		{"another label beside", text("counter", "100", name+`{pool="a",result="proved",more="b"} 3`), 0, false},
		{"another pool", text("counter", "100", name+`{pool="b",result="proved"} 3`), 0, false},
		{"the series twice", text("counter", "100", proved("3"), proved("4")), 0, false},
		{"nothing", "", 0, false},
	} {
		rose := 0.0
		after, err := readCounter(tt.metrics, name, labels)
		if err == nil {
			rose, err = after.since(before)
		}
		if (err == nil) != tt.ok || rose != tt.rose {
			t.Errorf("%s: rose by %v, %v; want %v, accepted %v", tt.name, rose, err, tt.rose, tt.ok)
		}
	}
	if _, err := before.since(counterRead{value: 1}); err == nil {
		t.Error("a controller that does not say when it started passes for the same one")
	}
	endless := counterRead{value: 2, process: math.Inf(1)}
	if _, err := endless.since(endless); err == nil {
		t.Error("two controllers that started at no real time pass for the same one")
	}
}

func TestMakeLoadPod(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "other"}}}}
	makeLoadPod(pod, "image")
	if d := pod.Spec.ActiveDeadlineSeconds; d == nil || *d != 3600 {
		t.Errorf("deadline %v, want an hour: after a time-out of go test nothing else ends the load", d)
	}
	if c := pod.Spec.Containers[0]; c.Image != "image" || !strings.Contains(strings.Join(c.Command, " "), loadProgram) {
		t.Errorf("container %+v", c)
	}
}

func realCard(t *testing.T, size, layout string) cardSettings {
	t.Helper()
	c, err := readCardSettings(realEnv(map[string]string{sliceSizeEnv: size, cardLayoutEnv: layout}))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// journeyTable are the ids of workflowJourneys, read from its source: it is in
// the e2e build only.
func journeyTable(t *testing.T) map[string]bool {
	t.Helper()
	table, err := os.ReadFile("workflows_test.go")
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, m := range regexp.MustCompile(`\{id: "([^"]+)"`).FindAllStringSubmatch(string(table), -1) {
		known[m[1]] = true
	}
	if len(known) != 68 {
		t.Fatalf("read %d journeys of the table, want 68", len(known))
	}
	return known
}

func TestJourneysLeftOut(t *testing.T) {
	known := journeyTable(t)
	simulated, err := readCardSettings(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	for id := range known {
		if why := simulated.journeyLeftOut(id); why != "" {
			t.Errorf("%s is left out on the simulated driver: %s", id, why)
		}
	}
	const always = "A-observe B-no-access U-offline-pool"
	for _, tt := range []struct{ name, size, layout, want string }{
		{"small slices", "9728Mi", "9728Mi,9728Mi,9728Mi,9728Mi,9728Mi,9728Mi,9728Mi", always + " U-reserve-whole-card U-idle-warning U-usage-range"},
		{"mixed, a slice alone of its size", "19968Mi", "9728Mi,9728Mi,19968Mi,40192Mi", always + " U-reserve-whole-card U-lifetime-request"},
		{"not cut", "81920Mi", "81920Mi", always + " U-reserve-slice U-full-pool U-lifetime-request U-show-sizes B-other-team-namespace B-double-click B-csrf B-over-quota"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := realCard(t, tt.size, tt.layout)
			out := c.journeysLeftOut()
			for id, why := range out {
				if !known[id] || why == "" {
					t.Errorf("%q is left out for %q: want a journey of the table and a reason", id, why)
				}
			}
			want := strings.Fields(tt.want)
			for _, id := range want {
				if c.journeyLeftOut(id) == "" {
					t.Errorf("%s runs, want it left out", id)
				}
			}
			if len(out) != len(want) {
				t.Errorf("left out %v, want %v", out, want)
			}
		})
	}
}

func TestAllSlices(t *testing.T) {
	c, err := readCardSettings(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if got := c.first.allSlices(); len(got) != 8 || strings.Join(got, ",") != strings.Repeat("20Gi,", 7)+"20Gi" {
		t.Errorf("the simulated first pool has the slices %v, want eight of 20Gi", got)
	}
	if got := strings.Join(realCard(t, "19968Mi", "40192Mi,19968Mi").first.allSlices(), ","); got != "19968Mi,40192Mi" {
		t.Errorf("slices %s", got)
	}
}

func textDevice(attrs map[string]string) resourcev1.Device {
	d := resourcev1.Device{Name: "gpu-0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{}}
	for k, v := range attrs {
		d.Attributes[resourcev1.QualifiedName(k)] = resourcev1.DeviceAttribute{StringValue: &v}
	}
	return d
}

func TestJudgeFigures(t *testing.T) {
	sizes := []string{"9728Mi", "19968Mi", "40192Mi"}
	figures := func(peak, avg int32, memory int64, suggested string) *v1alpha1.GPUReservationUsage {
		u := &v1alpha1.GPUReservationUsage{PeakGPUPercent: &peak, AverageGPUPercent: &avg, PeakMemory: resource.NewQuantity(memory, resource.BinarySI)}
		if suggested != "" {
			q := resource.MustParse(suggested)
			u.SuggestedSize = &q
		}
		return u
	}
	const gib = 1 << 30
	load := exporterRead{samples: 4, percent: 3.2, bytes: 3 * gib}
	for _, tt := range []struct {
		name        string
		u           *v1alpha1.GPUReservationUsage
		during, all exporterRead
		reserved    string
		err         string
	}{
		{"the load", figures(3, 2, 3*gib, "9728Mi"), load, load, "19968Mi", ""},
		{"nothing smaller", figures(3, 2, 3*gib, ""), load, load, "9728Mi", ""},
		{"none yet", nil, load, load, "19968Mi", "no figures"},
		{"no load", figures(0, 0, gib, ""), exporterRead{samples: 4, percent: 0.4, bytes: gib}, load, "19968Mi", "no load to measure"},
		{"peak too low", figures(2, 2, 3*gib, "9728Mi"), load, load, "19968Mi", "peak 2"},
		{"peak from nowhere", figures(35, 2, 3*gib, "9728Mi"), load, load, "19968Mi", "peak 35"},
		{"no average", figures(3, 0, 3*gib, "9728Mi"), load, load, "19968Mi", "average 0"},
		{"another memory", figures(3, 2, 9*gib, "9728Mi"), load, load, "19968Mi", "peak memory"},
		{"a use that is no number", figures(3, 2, 3*gib, "9728Mi"), exporterRead{samples: 4, percent: math.NaN(), bytes: 3 * gib}, load, "19968Mi", "cannot be"},
		{"a use without end", figures(3, 2, 3*gib, "9728Mi"), load, exporterRead{samples: 4, percent: math.Inf(1), bytes: 3 * gib}, "19968Mi", "cannot be"},
		{"no suggestion", figures(3, 2, 3*gib, ""), load, load, "19968Mi", "suggested size"},
		{"a wrong suggestion", figures(3, 2, 3*gib, "19968Mi"), load, load, "40192Mi", "suggested size"},
	} {
		err := judgeFigures(tt.u, tt.during, tt.all, tt.reserved, sizes)
		if (err == nil) != (tt.err == "") || err != nil && !strings.Contains(err.Error(), tt.err) {
			t.Errorf("%s: %v, want %q", tt.name, err, tt.err)
		}
	}
}

func TestLoadSlots(t *testing.T) {
	// Five slots of 30 s: they began at 11:58:00, 11:58:30 and so on to 12:00:00.
	end := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	f := &v1alpha1.UsageSeries{StepSeconds: 30, End: metav1.NewTime(end), MemoryMiB: []int32{-1, 13, 9216, 2870, 2870}, UtilizationPercent: []int32{-1, 0, 35, 3, 0},
		PowerWatts: []int32{60, 60, -1, 90, 90}, TemperatureCelsius: []int32{40, 40, 41, 42, 42}}
	if got := loadSlots(f, false, 9216); got != 1 {
		t.Errorf("simulated: %d slots, want the one of 9216 MiB", got)
	}
	if got := loadSlots(f, true, 9216); got != 2 {
		t.Errorf("real: %d slots, want the two with memory and use", got)
	}
	// A controller that reads nothing after its restart writes empty slots: the
	// series goes on and shows nothing.
	empty := f.DeepCopy()
	for range 4 {
		empty.MemoryMiB, empty.UtilizationPercent = append(empty.MemoryMiB, -1), append(empty.UtilizationPercent, -1)
		empty.End = metav1.NewTime(empty.End.Add(30 * time.Second))
	}
	apart := f.DeepCopy() // power in one slot, the load in another
	apart.PowerWatts[3] = -1
	for _, tt := range []struct {
		name  string
		f     *v1alpha1.UsageSeries
		from  time.Time
		whole bool
		want  int
	}{
		{"since the slot of 11:59:30", f, end.Add(-30 * time.Second), false, 1},
		{"since a second later", f, end.Add(-29 * time.Second), false, 0},
		{"a series that goes on empty", empty, end.Add(time.Second), false, 0},
		{"a whole card, all four in one slot", f, time.Time{}, true, 1},
		{"a whole card, power in another slot", apart, time.Time{}, true, 0},
		{"no slot", &v1alpha1.UsageSeries{StepSeconds: 30}, time.Time{}, false, 0},
	} {
		if got := realSlots(tt.f, tt.from, tt.whole); got != tt.want {
			t.Errorf("%s: %d slots, want %d", tt.name, got, tt.want)
		}
	}
}
