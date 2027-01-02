//go:build !e2e

package e2e

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func TestDeviceTarget(t *testing.T) {
	const ns = "gpu-operator"
	for _, tt := range []struct {
		name  string
		attrs map[string]string
		want  string // the query of a minute; "" for an error
	}{
		{"slice", map[string]string{"parentUUID": "GPU-1", "profile": "2g.20gb", "uuid": "MIG-1"}, `UUID="GPU-1",GPU_I_PROFILE=~"(MIG )?2g\\.20gb"}[60s]`},
		{"whole card", map[string]string{"gpu.nvidia.com/uuid": "GPU-1"}, `UUID="GPU-1",GPU_I_ID=""}[60s]`},
		{"slice without its card", map[string]string{"profile": "2g.20gb", "uuid": "MIG-1"}, ""},
		{"nothing", nil, ""},
	} {
		to, err := deviceTarget(textDevice(tt.attrs), "gpu.nvidia.com", ns, "19968Mi")
		if (err == nil) != (tt.want != "") {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		want := `{__name__=~"DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO|DCGM_FI_DEV_FB_USED_BYTES",namespace="gpu-operator",` + tt.want
		if err == nil && to.query(time.Minute) != want {
			t.Errorf("%s: %s, want %s", tt.name, to.query(time.Minute), want)
		}
	}
	if _, err := deviceTarget(textDevice(map[string]string{"uuid": "GPU-1"}), "gpu.nvidia.com", "", "80Gi"); err == nil {
		t.Error("a target without the exporter's namespace is accepted: it would take the series of any")
	}
}

// exporterSeries is one series of an answer: value at each age before now.
func exporterSeries(now time.Time, name, labels, value string, ages ...time.Duration) string {
	var values []string
	for _, age := range ages {
		values = append(values, fmt.Sprintf(`[%d,%q]`, now.Add(-age).Unix(), value))
	}
	return fmt.Sprintf(`{"metric":{"__name__":%q,%s},"values":[%s]}`, name, labels, strings.Join(values, ","))
}

func exporterAnswer(series ...string) string {
	return `{"status":"success","data":{"resultType":"matrix","result":[` + strings.Join(series, ",") + `]}}`
}

// TestParseExporter: an answer is figures only when every part of it is right.
func TestParseExporter(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	from := now.Add(-2 * time.Minute)
	to := exporterTarget{namespace: "gpu-operator", uuid: "GPU-1", profile: "2g.20gb", memory: 19968 << 20}
	labels := func(ns, card, instance, profile string) string {
		return fmt.Sprintf(`"namespace":%q,"UUID":%q,"GPU_I_ID":%q,"GPU_I_PROFILE":%q`, ns, card, instance, profile)
	}
	const use, memory = seriesUse, seriesMemory
	one, two := labels("gpu-operator", "GPU-1", "3", "2g.20gb"), labels("gpu-operator", "GPU-1", "4", "2g.20gb")
	good := []time.Duration{90 * time.Second, 60 * time.Second, 30 * time.Second}
	series := func(name, labels, value string, ages ...time.Duration) string {
		return exporterSeries(now, name, labels, value, ages...)
	}
	busy, held := series(use, one, "0.03", good...), series(memory, one, "3009413120", good...)
	whole := exporterTarget{namespace: "gpu-operator", uuid: "GPU-1", memory: 80 << 30}
	for _, tt := range []struct {
		name, answer string
		to           exporterTarget
		devices      int // 0: an error
		want         string
	}{
		{"a load", exporterAnswer(busy, held), to, 1, ""},
		{"the profile as another version writes it", exporterAnswer(strings.ReplaceAll(busy, "2g.20gb", "MIG 2g.20gb"), strings.ReplaceAll(held, "2g.20gb", "MIG 2g.20gb")), to, 1, ""},
		{"one slice under both spellings", exporterAnswer(busy, held, series(use, strings.ReplaceAll(one, "2g.20gb", "MIG 2g.20gb"), "0.03", good...)), to, 1, ""},
		{"one slice, busy and quiet under two spellings", exporterAnswer(busy, held, series(use, strings.ReplaceAll(one, "2g.20gb", "MIG 2g.20gb"), "0", good...)), to, 0, "0.03 and 0"},
		{"a new exporter pod gives a second series", exporterAnswer(busy, held, series(use, one+`,"pod":"new"`, "0.01", 10*time.Second)), to, 1, ""},
		{"two slices", exporterAnswer(busy, held, series(use, two, "0", good...), series(memory, two, "1", good...)), to, 2, ""},
		{"a whole card", exporterAnswer(series(use, labels("gpu-operator", "GPU-1", "", ""), "1", good...), series(memory, labels("gpu-operator", "GPU-1", "", ""), "5", good...)), whole, 1, ""},

		{"a warning", strings.Replace(exporterAnswer(busy, held), `"data"`, `"warnings":["no answer from one store"],"data"`, 1), to, 0, "partial"},
		{"an information", strings.Replace(exporterAnswer(busy, held), `"data"`, `"infos":["a note"],"data"`, 1), to, 0, "partial"},
		{"an error", strings.Replace(exporterAnswer(busy, held), "success", "error", 1), to, 0, `status "error"`},
		{"no status", strings.Replace(exporterAnswer(busy, held), "success", "", 1), to, 0, `status ""`},
		{"figures in place of samples", strings.Replace(exporterAnswer(busy, held), "matrix", "vector", 1), to, 0, "want the samples"},
		{"cut short", exporterAnswer(busy, held)[:80], to, 0, "the answer: "},
		{"nothing", exporterAnswer(), to, 0, "no series"},
		{"another namespace", exporterAnswer(busy, held, series(use, labels("team", "GPU-1", "3", "2g.20gb"), "0.9", good...)), to, 0, "not what was asked"},
		{"another card", exporterAnswer(busy, held, series(use, labels("gpu-operator", "GPU-2", "3", "2g.20gb"), "0.9", good...)), to, 0, "not what was asked"},
		{"another profile", exporterAnswer(busy, held, series(use, labels("gpu-operator", "GPU-1", "3", "2g.20gb.me"), "0.9", good...)), to, 0, "not what was asked"},
		{"a slice where a whole card is asked for", exporterAnswer(busy, held), whole, 0, "not what was asked"},
		{"use of one slice, memory of another", exporterAnswer(busy, series(memory, two, "1", good...)), to, 0, "want both"},
		{"no memory", exporterAnswer(busy), to, 0, "want both"},
		{"another series", exporterAnswer(busy, held, series("DCGM_FI_DEV_GPU_UTIL", one, "1", good...)), to, 0, "DCGM_FI_DEV_GPU_UTIL"},
		{"a use that is no number", exporterAnswer(busy, held, series(use, one+`,"pod":"new"`, "NaN", 10*time.Second)), to, 0, "NaN"},
		{"a use without end", exporterAnswer(series(use, one, "+Inf", good...), held), to, 0, "+Inf"},
		{"a use below 0", exporterAnswer(series(use, one, "-0.01", good...), held), to, 0, "-0.01"},
		{"a use in percent", exporterAnswer(series(use, one, "3", good...), held), to, 0, "want from 0 to 1"},
		{"more memory than the slice has", exporterAnswer(busy, series(memory, one, "40000000000", good...)), to, 0, seriesMemory + " of"},
		{"no value", exporterAnswer(series(use, one, "x", good...), held), to, 0, `parsing "x"`},
		{"a quiet slice with a value that is none", exporterAnswer(busy, held, series(use, two, "NaN", good...), series(memory, two, "1", good...)), to, 0, "NaN"},
		{"two values of one moment", exporterAnswer(busy, held, series(use, one+`,"pod":"new"`, "0.5", 30*time.Second)), to, 0, "0.03 and 0.5"},
		{"no time with both series", exporterAnswer(series(use, one, "0.03", 90*time.Second), series(memory, one, "1", 30*time.Second)), to, 0, "no time with both"},
		{"a sample of before", exporterAnswer(busy, held, series(use, one, "0.03", 121*time.Second)), to, 0, "outside"},
		{"a sample of a second later", exporterAnswer(busy, held, series(use, one, "0", -time.Second)), to, 0, "outside"},
		{"a sample of three parts", strings.Replace(exporterAnswer(busy, held), `"0.03"]`, `"0.03","0.9"]`, 1), to, 0, "3 parts"},
		{"a sample of one part", strings.Replace(exporterAnswer(busy, held), `,"0.03"]`, `]`, 1), to, 0, "1 parts"},
	} {
		got, err := tt.to.parseExporter([]byte(tt.answer), from, now)
		if len(got) != tt.devices || (err == nil) != (tt.devices > 0) || err != nil && !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, %v; want %d devices or an error with %q", tt.name, got, err, tt.devices, tt.want)
		}
	}

	got, err := to.parseExporter([]byte(exporterAnswer(busy, series(memory, one, "3009413120", 60*time.Second))), from, now)
	if err != nil {
		t.Fatal(err)
	}
	r, err := oneDevice(got)
	// Both series are there at one moment only.
	if want := (exporterRead{samples: 3, percent: 3, bytes: 3009413120, oldest: now.Add(-time.Minute), newest: now.Add(-time.Minute)}); err != nil || math.Abs(r.percent-3) > 1e-9 ||
		r.samples != want.samples || r.bytes != want.bytes || !r.oldest.Equal(want.oldest) || !r.newest.Equal(want.newest) {
		t.Errorf("got %+v, %v; want %+v", r, err, want)
	}
	// Over a long time the newest sample must still be young: an exporter that
	// stopped leaves old ones. Use and memory share the moment of the newest use, so
	// that only its age can be refused.
	long := now.Add(-time.Hour)
	for _, age := range []time.Duration{150 * time.Second, 151 * time.Second} {
		_, err := to.parseExporter([]byte(exporterAnswer(series(use, one, "0.03", age), series(memory, one, "1", age, 30*time.Second))), long, now)
		if young := age <= 150*time.Second; (err == nil) != young || !young && !strings.Contains(err.Error(), "the last "+use+" of") {
			t.Errorf("the newest sample of use is %s old: %v, want accepted %v or its age refused", age, err, young)
		}
	}
}

func TestBusyAndQuiet(t *testing.T) {
	at := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	// device has its use at each second after at, and both series over the span of it.
	device := func(use map[int]float64) exporterRead {
		r := exporterRead{samples: len(use), use: map[time.Time]float64{}}
		for s, percent := range use {
			when := at.Add(time.Duration(s) * time.Second)
			r.use[when], r.percent = percent, max(r.percent, percent)
			if r.oldest.IsZero() || when.Before(r.oldest) {
				r.oldest = when
			}
			if when.After(r.newest) {
				r.newest = when
			}
		}
		return r
	}
	two := func(three, four map[int]float64) map[exporterDevice]exporterRead {
		return map[exporterDevice]exporterRead{{instance: "3"}: device(three), {instance: "4"}: device(four)}
	}
	read := func(percents ...float64) map[exporterDevice]exporterRead {
		m := map[exporterDevice]exporterRead{}
		for i, p := range percents {
			m[exporterDevice{instance: fmt.Sprint(i)}] = device(map[int]float64{0: p, 60: p})
		}
		return m
	}
	// The sibling's memory is there only after the moment of the load.
	late := two(map[int]float64{0: 3, 30: 0, 60: 0}, map[int]float64{0: 0, 30: 0, 60: 0})
	sibling := late[exporterDevice{instance: "4"}]
	sibling.oldest = at.Add(30 * time.Second)
	late[exporterDevice{instance: "4"}] = sibling
	same := map[exporterDevice]exporterRead{{instance: "3", profile: "a"}: read(3)[exporterDevice{instance: "0"}], {instance: "3", profile: "b"}: read(0)[exporterDevice{instance: "0"}]}
	for _, tt := range []struct {
		name string
		read map[exporterDevice]exporterRead
		want string // in the error: how many slices are in use; "" for none
	}{
		{"one of two", read(3, 0), ""},
		{"one of seven", read(0, 0.9, 3, 0, 0, 0, 0), ""},
		{"none", read(0, 0), "0 of 2"},
		{"both", read(3, 3), "2 of 2"},
		{"one alone", read(3), "1 of 1"},
		{"both seen at one moment only", two(map[int]float64{0: 3, 60: 3}, map[int]float64{60: 0, 120: 0}), ""},
		{"the load over before the other one is seen", two(map[int]float64{5: 3, 35: 0, 55: 0}, map[int]float64{35: 0, 55: 0}), "1 of 2"},
		{"the load at the start, the other one seen from the middle", two(map[int]float64{0: 3, 50: 0}, map[int]float64{30: 0, 50: 0}), "1 of 2"},
		{"the load and the quiet one at the same moment", two(map[int]float64{5: 3, 35: 0, 55: 0}, map[int]float64{5: 0, 35: 0, 55: 0}), ""},
		{"the load between two samples of the other one", two(map[int]float64{0: 0, 30: 3, 60: 0}, map[int]float64{0: 0, 60: 0}), "1 of 2"},
		{"the other one without memory at the moment of the load", late, "1 of 2"},
		{"one instance under two names", same, "1 of 2"},
		{"nothing", nil, "0 of 0"},
	} {
		if err := busyAndQuiet(tt.read); (err == nil) != (tt.want == "") || err != nil && !strings.HasPrefix(err.Error(), tt.want+" slices in use") {
			t.Errorf("%s: %v, want an error with %q, or none", tt.name, err, tt.want)
		}
	}
	if _, err := oneDevice(read(3, 0)); err == nil || !strings.HasPrefix(err.Error(), "2 devices") {
		t.Errorf("two devices pass for one: %v", err)
	}
	if _, err := oneDevice(nil); err == nil || !strings.HasPrefix(err.Error(), "0 devices") {
		t.Errorf("no device passes for one: %v", err)
	}
}

// TestQuietFor: a device is quiet for a time only when samples reach over it.
func TestQuietFor(t *testing.T) {
	at := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name string
		r    exporterRead
		ok   bool
	}{
		{"two minutes", exporterRead{samples: 5, oldest: at, newest: at.Add(2 * time.Minute)}, true},
		{"a second less", exporterRead{samples: 5, oldest: at, newest: at.Add(119 * time.Second)}, false},
		{"one sample", exporterRead{samples: 1, oldest: at, newest: at.Add(2 * time.Minute)}, false},
		{"in use", exporterRead{samples: 5, percent: 1, oldest: at, newest: at.Add(2 * time.Minute)}, false},
		{"nothing", exporterRead{}, false},
	} {
		if got := tt.r.quietFor(2 * time.Minute); got != tt.ok {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.ok)
		}
	}
}
