//go:build !e2e

package e2e

import (
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"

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
			judged: 510 * time.Second, slack: 510 * time.Second, lookback: 2 * time.Minute, early: 90 * time.Second}, ""},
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

func TestReleaseLeftOn(t *testing.T) {
	for _, tt := range []struct {
		name, release, delay string
		ok                   bool
	}{
		{"the product's default", "On", "48h", true},
		{"nothing set", "", "", true},
		{"an hour", "On", "1h", true},
		{"left by a run", "On", "5m0s", false},
		{"left by a run, Off", "Off", "5m0s", true},
		{"not readable", "maybe", "48h", false},
	} {
		if err := releaseLeftOn(map[string]string{"idleRelease": tt.release, "idleReleaseDelay": tt.delay}); (err == nil) != tt.ok {
			t.Errorf("%s: %v, want accepted %v", tt.name, err, tt.ok)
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
		{"no metrics", "", false},
		{"no text of metrics", "<html>", false},
	} {
		if err := sourceReads(tt.metrics, 2); (err == nil) != tt.ok {
			t.Errorf("%s: %v, want accepted %v", tt.name, err, tt.ok)
		}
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

// TestLoadScript runs the pod's program with a stand-in for the load: it
// starts when asked, is seen to stop, starts again, and a load that fails
// leaves its words.
func TestLoadScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on this machine")
	}
	dir := strings.ReplaceAll(t.TempDir(), `\`, "/")
	run := func(load, steps string) string {
		t.Helper()
		script := strings.NewReplacer("/tmp/", dir+"/", "nvidia-smi -L", ":", loadProgram, load).Replace(loadScript())
		out, err := exec.CommandContext(t.Context(), sh, "-c", "cd '"+dir+"'; rm -f load* out-*\n( "+script+" ) &\npid=$!\n"+
			"until_() { i=0; while [ $i -lt 100 ]; do eval \"$1\" && return 0; i=$((i+1)); sleep 0.1; done; echo \"timeout: $1\"; return 1; }\n"+
			steps+"\nkill $pid; wait $pid 2>/dev/null; true").CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	round := ": > load; until_ '[ -e load-on ]' && until_ 'ls out-23 >/dev/null 2>&1' && echo on; rm load; until_ '[ ! -e load-on ]' && echo off; ls run-* 2>/dev/null; rm -f out-*\n"
	if got := run("{ : > run-$i; sleep 0.5; rm run-$i; }", round+round+"[ -e load-failed ] && echo failed"); got != "on\noff\non\noff" {
		t.Errorf("a load started and stopped twice said %q", got)
	}
	if got := run("{ echo no device; false; }", ": > load; until_ '[ -s load-failed ]'; until_ '[ ! -e load-on ]'; cat load-failed; rm -f load"); got != "no device" {
		t.Errorf("a load that fails said %q", got)
	}
}

func textDevice(attrs map[string]string) resourcev1.Device {
	d := resourcev1.Device{Name: "gpu-0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{}}
	for k, v := range attrs {
		d.Attributes[resourcev1.QualifiedName(k)] = resourcev1.DeviceAttribute{StringValue: &v}
	}
	return d
}

func TestDeviceSeries(t *testing.T) {
	for _, tt := range []struct {
		name  string
		attrs map[string]string
		want  string
	}{
		{"slice", map[string]string{"parentUUID": "GPU-1", "profile": "2g.20gb", "uuid": "MIG-1"}, `UUID="GPU-1",GPU_I_PROFILE=~"(MIG )?2g\\.20gb"`},
		{"whole card", map[string]string{"gpu.nvidia.com/uuid": "GPU-1"}, `UUID="GPU-1",GPU_I_ID=""`},
		{"slice without its card", map[string]string{"profile": "2g.20gb", "uuid": "MIG-1"}, ""},
		{"nothing", nil, ""},
	} {
		got, err := deviceSeries(textDevice(tt.attrs), "gpu.nvidia.com")
		if got != tt.want || (err == nil) != (tt.want != "") {
			t.Errorf("%s: %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
}

func TestExporterFigures(t *testing.T) {
	value := func(v string) []any { return []any{1.0, v} }
	all := []string{"samples", "use", "memory"}
	got, err := exporterFigures(all, [][]any{value("3"), value("0.03"), value("3009413120")})
	if want := (exporterRead{samples: 3, percent: 3, bytes: 3009413120}); err != nil || got != want {
		t.Errorf("got %+v, %v; want %+v", got, err, want)
	}
	for name, err := range map[string]error{
		"two devices": func() error {
			_, err := exporterFigures(append(slices.Clone(all), "use"), [][]any{value("3"), value("0"), value("1"), value("0")})
			return err
		}(),
		"no memory": func() error {
			_, err := exporterFigures(all[:2], [][]any{value("3"), value("0")})
			return err
		}(),
		"nothing": func() error { _, err := exporterFigures(nil, nil); return err }(),
		"no number": func() error {
			_, err := exporterFigures(all, [][]any{value("3"), value("x"), value("1")})
			return err
		}(),
		"no value": func() error {
			_, err := exporterFigures(all, [][]any{value("3"), {1.0}, value("1")})
			return err
		}(),
	} {
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Grouped as the product does: two series of one slice are one device.
	if q := exporterQuery(`UUID="GPU-1"`, time.Minute); strings.Count(q, `{UUID="GPU-1"}[60s]`) != 3 || strings.Count(q, " or ") != 2 ||
		strings.Count(q, "label_replace(max by (UUID, GPU_I_ID, GPU_I_PROFILE) (") != 3 {
		t.Errorf("query %s", q)
	}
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
	f := &v1alpha1.UsageSeries{MemoryMiB: []int32{-1, 13, 9216, 2870, 2870}, UtilizationPercent: []int32{-1, 0, 35, 3, 0}}
	if got := loadSlots(f, false, 9216); got != 1 {
		t.Errorf("simulated: %d slots, want the one of 9216 MiB", got)
	}
	if got := loadSlots(f, true, 9216); got != 2 {
		t.Errorf("real: %d slots, want the two with memory and use", got)
	}
}
