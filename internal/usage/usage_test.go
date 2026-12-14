package usage

import (
	"math"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

var (
	t0    = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	start = t0.Add(-time.Hour)
	gi    = int64(1) << 30
)

func reading(peak, avg float64, mem int64) Reading {
	return Reading{PeakPercent: peak, AvgPercent: avg, PeakMemory: mem}
}

func TestFoldAccumulates(t *testing.T) {
	var f Figures
	f = f.Fold([]Reading{reading(35, 10, 9*gi)}, true, time.Minute, t0, start)
	f = f.Fold([]Reading{reading(20, 30, 4*gi)}, true, time.Minute, t0.Add(time.Minute), start)
	if f.PeakPercent != 35 || f.PeakMemory != 9*gi {
		t.Errorf("peak = %d %%, %d bytes; want 35 %% and 9Gi (the highest seen)", f.PeakPercent, f.PeakMemory)
	}
	if f.AvgPercent != 20 {
		t.Errorf("average = %d %%, want 20 (two equal windows at 10 and 30)", f.AvgPercent)
	}
	if f.ObservedSeconds != 120 || f.GPUSeconds != 24 {
		t.Errorf("observed %v s, GPU %v s; want 120 and 24", f.ObservedSeconds, f.GPUSeconds)
	}
	if !f.SampledAt.Equal(t0.Add(time.Minute)) {
		t.Errorf("sampledAt = %s, want the last poll", f.SampledAt)
	}
}

func TestFoldActivity(t *testing.T) {
	var f Figures
	f = f.Fold([]Reading{reading(1, 1, 0)}, true, time.Minute, t0, start)
	if !f.LastActivity.Equal(t0) || !f.IdleSince.IsZero() {
		t.Errorf("1 %%: lastActivity %s idleSince %s; want activity now and no idle clock", f.LastActivity, f.IdleSince)
	}
	f = f.Fold([]Reading{reading(0.9, 0.9, 30*gi)}, true, time.Minute, t0.Add(time.Minute), start)
	if !f.LastActivity.Equal(t0) {
		t.Errorf("below 1 %% (memory alone): lastActivity moved to %s", f.LastActivity)
	}
	if !f.IdleSince.Equal(t0) {
		t.Errorf("idleSince = %s, want the last activity %s", f.IdleSince, t0)
	}
	if got := f.State(time.Minute, t0.Add(time.Minute)); got != StateIdle {
		t.Errorf("state after the threshold = %v, want idle", got)
	}
	if got := f.State(2*time.Minute, t0.Add(time.Minute)); got != StateActive {
		t.Errorf("state before the threshold = %v, want active", got)
	}
}

func TestFoldNeverActiveStartsAtCoverage(t *testing.T) {
	var f Figures
	// First poll: nothing was measured before the window, so the clock
	// starts at its beginning, not at the reservation's start.
	f = f.Fold([]Reading{reading(0, 0, 0)}, true, time.Minute, t0, start)
	if want := t0.Add(-time.Minute); !f.IdleSince.Equal(want) {
		t.Errorf("idleSince = %s, want the start of the first window %s", f.IdleSince, want)
	}
	// A reservation younger than the window starts at its own start.
	var g Figures
	g = g.Fold([]Reading{reading(0, 0, 0)}, true, time.Hour, t0, t0.Add(-time.Minute))
	if want := t0.Add(-time.Minute); !g.IdleSince.Equal(want) {
		t.Errorf("idleSince = %s, want the reservation's start %s", g.IdleSince, want)
	}
}

func TestFoldMissingReadingIsUnknown(t *testing.T) {
	var f Figures
	f = f.Fold([]Reading{reading(0, 0, 0)}, true, time.Minute, t0, start)
	idle := f.IdleSince
	f = f.Fold(nil, false, time.Minute, t0.Add(time.Minute), start)
	if !f.UnknownSince.Equal(t0.Add(time.Minute)) {
		t.Errorf("unknownSince = %s, want the poll time", f.UnknownSince)
	}
	if got := f.State(time.Nanosecond, t0.Add(time.Hour)); got != StateUnknown {
		t.Errorf("state while unknown = %v, want unknown (never idle)", got)
	}
	f = f.Fold(nil, false, time.Minute, t0.Add(2*time.Minute), start)
	if !f.UnknownSince.Equal(t0.Add(time.Minute)) {
		t.Errorf("unknownSince moved to %s, want it kept", f.UnknownSince)
	}
	// Readings return: the idle clock restarts at the end of the gap.
	back := t0.Add(10 * time.Minute)
	f = f.Fold([]Reading{reading(0, 0, 0)}, true, time.Minute, back, start)
	if !f.UnknownSince.IsZero() {
		t.Errorf("unknownSince = %s after readings returned, want cleared", f.UnknownSince)
	}
	if want := back.Add(-time.Minute); !f.IdleSince.Equal(want) || !f.IdleSince.After(idle) {
		t.Errorf("idleSince = %s, want the end of the gap %s", f.IdleSince, want)
	}
}

func TestFoldGap(t *testing.T) {
	var f Figures
	f = f.Fold([]Reading{reading(0, 0, 0)}, true, time.Minute, t0, start)
	idle := f.IdleSince
	// Within the tolerance: the clock runs on.
	f = f.Fold([]Reading{reading(0, 0, 0)}, true, time.Minute, t0.Add(80*time.Second), start)
	if !f.IdleSince.Equal(idle) {
		t.Errorf("idleSince = %s after a late poll within the tolerance, want %s", f.IdleSince, idle)
	}
	// A gap over the tolerance (polls missed): the clock restarts.
	later := t0.Add(time.Hour)
	f = f.Fold([]Reading{reading(0, 0, 0)}, true, time.Minute, later, start)
	if want := later.Add(-time.Minute); !f.IdleSince.Equal(want) {
		t.Errorf("idleSince = %s after a gap, want %s", f.IdleSince, want)
	}
}

func TestFoldBackfillKeepsIdleClock(t *testing.T) {
	// A restart seeds the figures from the status; the first window covers
	// the time since the oldest sample (within the 6 h cap), so no gap.
	seeded := Figures{SampledAt: t0, IdleSince: t0.Add(-3 * time.Hour), ObservedSeconds: 600}
	later := t0.Add(2 * time.Hour)
	f := seeded.Fold([]Reading{reading(0, 0, 0)}, true, 2*time.Hour, later, start)
	if !f.IdleSince.Equal(seeded.IdleSince) {
		t.Errorf("idleSince = %s after a backfill window, want %s kept", f.IdleSince, seeded.IdleSince)
	}
	if f.ObservedSeconds != 600+7200 {
		t.Errorf("observed = %v s, want the 2 h of the window added", f.ObservedSeconds)
	}
}

func TestFoldBackfillBeyondCapRestarts(t *testing.T) {
	// The last sample is 8 h old and the window capped at 6 h: the 2 h
	// before the window are not covered, so the idle clock restarts at the
	// window's start, whatever it said before.
	now := t0.Add(8 * time.Hour)
	seeded := Figures{SampledAt: t0, IdleSince: t0.Add(-time.Hour)}
	f := seeded.Fold([]Reading{reading(0, 0, 0)}, true, 6*time.Hour, now, start)
	if want := now.Add(-6 * time.Hour); !f.IdleSince.Equal(want) {
		t.Errorf("idleSince = %s, want the start of the capped window %s", f.IdleSince, want)
	}
	// Last activity 7 h ago, outside the window: the clock still starts at
	// the window, not at that activity.
	active := Figures{SampledAt: t0, LastActivity: t0.Add(time.Hour)}
	if g := active.Fold([]Reading{reading(0, 0, 0)}, true, 6*time.Hour, now, start); !g.IdleSince.Equal(now.Add(-6 * time.Hour)) {
		t.Errorf("idleSince = %s after uncovered activity, want %s", g.IdleSince, now.Add(-6*time.Hour))
	}
}

func TestFoldFirstPollSpanFromStart(t *testing.T) {
	// Reserved 5 s before a poll of a 60 s window: 5 s were measured.
	var f Figures
	f = f.Fold([]Reading{reading(50, 50, 0)}, true, time.Minute, t0, t0.Add(-5*time.Second))
	if f.ObservedSeconds != 5 || f.GPUSeconds != 2.5 {
		t.Errorf("observed %v s, GPU %v s; want 5 and 2.5 (since the reservation's start)", f.ObservedSeconds, f.GPUSeconds)
	}
}

func TestFoldSampleAfterNow(t *testing.T) {
	// A sample stored by a replica whose clock runs ahead: no negative time.
	seeded := Figures{SampledAt: t0.Add(time.Minute), ObservedSeconds: 60, GPUSeconds: 30, AvgPercent: 50}
	f := seeded.Fold([]Reading{reading(10, 10, 0)}, true, time.Minute, t0, start)
	if f.ObservedSeconds != 60 || f.GPUSeconds != 30 || f.AvgPercent != 50 {
		t.Errorf("observed %v s, GPU %v s, average %d; want 60, 30, 50 unchanged", f.ObservedSeconds, f.GPUSeconds, f.AvgPercent)
	}
}

func TestFoldNonFinite(t *testing.T) {
	for name, r := range map[string]Reading{
		"NaN peak":     {PeakPercent: math.NaN()},
		"Inf average":  {AvgPercent: math.Inf(1)},
		"-Inf average": {AvgPercent: math.Inf(-1)},
	} {
		var f Figures
		f = f.Fold([]Reading{r}, true, time.Minute, t0, start)
		if f.UnknownSince.IsZero() || !f.SampledAt.IsZero() || f.GPUSeconds != 0 {
			t.Errorf("%s: %+v; want the reading treated as missing (unknown, nothing counted)", name, f)
		}
	}
	// Memory: a negative value counts as none, a huge sum saturates.
	var f Figures
	f = f.Fold([]Reading{reading(5, 5, math.MaxInt64), reading(5, 5, math.MaxInt64), reading(5, 5, -gi)}, true, time.Minute, t0, start)
	if f.PeakMemory != math.MaxInt64 {
		t.Errorf("peak memory = %d, want saturated at MaxInt64", f.PeakMemory)
	}
}

func TestFoldSeveralDevices(t *testing.T) {
	var f Figures
	f = f.Fold([]Reading{reading(5, 2, 3*gi), reading(40, 20, 9*gi)}, true, time.Minute, t0, start)
	if f.PeakPercent != 40 || f.AvgPercent != 20 || f.PeakMemory != 12*gi {
		t.Errorf("peak %d avg %d mem %d; want max activity 40/20 and summed memory 12Gi", f.PeakPercent, f.AvgPercent, f.PeakMemory)
	}
}

func TestSuggest(t *testing.T) {
	q := resource.MustParse
	poolA := []resource.Quantity{q("20Gi"), q("80Gi")}
	poolB := []resource.Quantity{q("40Gi"), q("80Gi")}
	active := func(peak int64) Figures { return Figures{PeakMemory: peak, LastActivity: t0} }
	for _, tc := range []struct {
		name     string
		f        Figures
		sizes    []resource.Quantity
		reserved string
		want     string
	}{
		{"pool a, peak 9Gi of 80Gi", active(9 * gi), poolA, "80Gi", "20Gi"},
		{"peak exactly 20Gi", active(20 * gi), poolA, "80Gi", "20Gi"},
		{"peak 21Gi: 80Gi is not smaller", active(21 * gi), poolA, "80Gi", ""},
		{"no activity yet", Figures{PeakMemory: 9 * gi}, poolA, "80Gi", ""},
		{"activity but no memory reading", active(0), poolA, "80Gi", ""},
		{"pool b, peak 9Gi of 80Gi", active(9 * gi), poolB, "80Gi", "40Gi"},
		{"already the smallest", active(gi), poolA, "20Gi", ""},
		{"no sizes published", active(gi), nil, "80Gi", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tc.f.Suggest(q(tc.reserved), tc.sizes)
			if tc.want == "" {
				if ok {
					t.Errorf("Suggest = %s, want none", got.String())
				}
				return
			}
			if !ok || got.Cmp(q(tc.want)) != 0 {
				t.Errorf("Suggest = %s, %v; want %s", got.String(), ok, tc.want)
			}
		})
	}
}

func TestLookup(t *testing.T) {
	a, b := Device{UUID: "GPU-A"}, Device{UUID: "GPU-B", Instance: "1"}
	m := map[Device]Reading{a: reading(5, 5, 0)}
	if _, ok := Lookup(m, []Device{a, b}); ok {
		t.Error("a device without a reading must make the reservation unknown")
	}
	if _, ok := Lookup(m, nil); ok {
		t.Error("no device must be unknown")
	}
	rs, ok := Lookup(m, []Device{a})
	if !ok || len(rs) != 1 || rs[0].PeakPercent != 5 {
		t.Errorf("Lookup = %v, %v; want the reading of a", rs, ok)
	}
	m[Device{}] = Reading{}
	if rs, ok := Lookup(m, []Device{a, b}); !ok || len(rs) != 2 {
		t.Errorf("with the zero device standing for the unlisted ones: %v, %v; want two readings", rs, ok)
	}
}

func TestParseThreshold(t *testing.T) {
	for in, want := range map[string]time.Duration{"": DefaultThreshold, "4h": 4 * time.Hour, "1m": time.Minute, " 720h ": 720 * time.Hour} { //nolint:gocritic // the whitespace is the input under test
		if got, err := ParseThreshold(in); err != nil || got != want {
			t.Errorf("ParseThreshold(%q) = %s, %v; want %s", in, got, err, want)
		}
	}
	for _, in := range []string{"59s", "721h", "soon", "-1h"} {
		if _, err := ParseThreshold(in); err == nil {
			t.Errorf("ParseThreshold(%q) accepted, want an error", in)
		}
	}
}
