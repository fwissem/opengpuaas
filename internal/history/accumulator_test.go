package history

import (
	"math"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

var nan = math.NaN()

func sample(mem, util float64) Sample {
	return Sample{MemoryMiB: mem, Utilization: util, Power: nan, Temperature: nan, State: none, XidCode: nan, ECCUncorrected: nan}
}

const maxSpan = 10 * time.Minute

// errSample is sample with an Xid code and new uncorrected ECC errors.
func errSample(xid, ecc float64) Sample {
	s := sample(1, 1)
	s.XidCode, s.ECCUncorrected = xid, ecc
	return s
}

// A slot holds the last Xid code of its polls and the sum of their ECC
// errors; a poll without one of them changes nothing; 0 is a reading.
func TestAccumulatorErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		polls    []Sample // one a minute
		xid, ecc int32
	}{
		{"none read", []Sample{errSample(nan, nan)}, none, none},
		{"no error", []Sample{errSample(0, 0), errSample(0, 0)}, 0, 0},
		{"the last code, the sum", []Sample{errSample(79, 1), errSample(31, 2), errSample(nan, nan)}, 31, 3},
		{"a 0 after a code does not erase it", []Sample{errSample(0, nan), errSample(79, nan), errSample(0, nan)}, 79, none},
		{"above the bounds", []Sample{errSample(79, 1), errSample(1e6, 1e6)}, none, v1alpha1.MaxHistoryECCErrors},
		{"negative", []Sample{errSample(-5, -5)}, none, none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := NewAccumulator[string](step, maxSpan)
			for i, s := range tc.polls {
				a.Add("c", t0.Add(time.Duration(i+1)*time.Minute), time.Minute, s)
			}
			a.Close(t0.Add(step), nil)
			if p := a.Take()["c"][0].Point; p.XidCode != tc.xid || p.ECCUncorrected != tc.ecc {
				t.Errorf("xid %d ecc %d, want %d and %d", p.XidCode, p.ECCUncorrected, tc.xid, tc.ecc)
			}
		})
	}
}

// A poll whose window spans two slots gives its errors to the slot it was
// made in, once: they are read at the poll, never spread or counted twice. A
// poll made at a slot's very end belongs to that slot.
func TestAccumulatorErrorsCountedOnce(t *testing.T) {
	a := NewAccumulator[string](step, maxSpan)
	a.Add("c", t0.Add(6*time.Minute), 2*time.Minute, errSample(48, 3))
	a.Add("c", t0.Add(2*step), 4*time.Minute, errSample(48, 1))
	a.Close(t0.Add(2*step), nil)
	got := a.Take()["c"]
	if len(got) != 2 || got[0].Point.ECCUncorrected != none || got[0].Point.XidCode != none ||
		got[1].Point.ECCUncorrected != 4 || got[1].Point.XidCode != 48 {
		t.Fatalf("closed %+v, want nothing in the first slot, 4 errors and code 48 in the second", got)
	}
}

// The simulated source's known values (35 % and 9 GiB) give the points 35
// and 9216 MiB.
func TestAccumulatorKnownValues(t *testing.T) {
	a := NewAccumulator[string](step, maxSpan)
	for i := 1; i <= 5; i++ {
		a.Add("r", t0.Add(time.Duration(i)*time.Minute), time.Minute, sample(9216, 35))
	}
	a.Close(t0.Add(step), nil)
	got := a.Take()["r"]
	if len(got) != 1 || !got[0].Slot.Equal(t0) || got[0].Point != pt(9216, 35) {
		t.Fatalf("closed %+v, want slot %v with 9216 MiB and 35 %%", got, t0)
	}
	if len(a.Take()) != 0 {
		t.Fatal("Take clears what it returns")
	}
}

// A poll whose window spans two slots fills both, each with the share of
// the window it covers (time-weighted).
func TestAccumulatorWindowSpansTwoSlots(t *testing.T) {
	a := NewAccumulator[string](step, maxSpan)
	a.Add("r", t0.Add(4*time.Minute), 4*time.Minute, sample(100, 0))
	// 10:04 to 10:06 at 60 %: one minute in each slot.
	a.Add("r", t0.Add(6*time.Minute), 2*time.Minute, sample(200, 60))
	a.Close(t0.Add(2*step), nil)
	got := a.Take()["r"]
	if len(got) != 2 {
		t.Fatalf("closed %+v, want two slots", got)
	}
	// Slot 10:00: 4 min at 0 % and 1 min at 60 %: 12 %; memory the highest.
	if got[0].Point != pt(200, 12) || got[1].Point != pt(200, 60) || !got[1].Slot.Equal(t0.Add(step)) {
		t.Fatalf("closed %+v", got)
	}
}

// The backfill window after a restart (up to 6 h) fills only the current
// slot: one aggregate is never spread over hours.
func TestAccumulatorBackfillCurrentSlotOnly(t *testing.T) {
	a := NewAccumulator[string](step, maxSpan)
	a.Add("r", t0.Add(2*time.Minute), 6*time.Hour, sample(1, 1))
	a.Close(t0.Add(step), nil)
	got := a.Take()["r"]
	if len(got) != 1 || !got[0].Slot.Equal(t0) {
		t.Fatalf("closed %+v, want the current slot only", got)
	}
}

// Power only on whole cards is the caller's rule; here: a NaN power gives no
// power, a real one its time-weighted mean, temperature the highest.
func TestAccumulatorPowerAndTemperature(t *testing.T) {
	a := NewAccumulator[string](step, maxSpan)
	a.Add("c", t0.Add(time.Minute), time.Minute, Sample{MemoryMiB: 10, Utilization: 10, Power: 200, Temperature: 50, State: v1alpha1.CardStateOK})
	a.Add("c", t0.Add(2*time.Minute), time.Minute, Sample{MemoryMiB: 10, Utilization: 10, Power: 300, Temperature: 70, State: v1alpha1.CardStateMaintenance})
	a.Add("s", t0.Add(time.Minute), time.Minute, sample(10, 10))
	a.Close(t0.Add(step), nil)
	got := a.Take()
	if p := got["c"][0].Point; p.Power != 250 || p.Temperature != 70 || p.State != v1alpha1.CardStateMaintenance {
		t.Fatalf("card %+v, want 250 W, 70 °C, maintenance", p)
	}
	if p := got["s"][0].Point; p.Power != none || p.Temperature != none || p.State != none {
		t.Fatalf("slice %+v, want no power, temperature or state", p)
	}
}

// No slot closes without a reading, and an open slot of a key no longer
// kept (released, deleted) is dropped.
func TestAccumulatorCloseAndForget(t *testing.T) {
	a := NewAccumulator[string](step, maxSpan)
	a.Close(t0.Add(time.Hour), nil)
	if len(a.Take()) != 0 {
		t.Fatal("nothing read, nothing closed")
	}
	a.Add("gone", t0.Add(time.Minute), time.Minute, sample(1, 1))
	a.Add("kept", t0.Add(time.Minute), time.Minute, sample(1, 1))
	a.Close(t0.Add(step), func(k string) bool { return k == "kept" })
	if got := a.Take(); len(got) != 1 || got["kept"] == nil {
		t.Fatalf("closed %+v, want kept only", got)
	}
}

// Pending points are bounded to two slots per key; older ones are dropped.
func TestAccumulatorPendingBounded(t *testing.T) {
	a := NewAccumulator[string](step, maxSpan)
	dropped := 0
	for i := range 4 {
		at := t0.Add(time.Duration(i)*step + time.Minute)
		a.Add("r", at, time.Minute, sample(float64(i), 1))
		dropped += a.Close(at.Add(step), nil)
	}
	got := a.Take()["r"]
	if dropped != 2 || len(got) != MaxPending || got[0].Point.MemoryMiB != 2 || got[1].Point.MemoryMiB != 3 {
		t.Fatalf("dropped %d, pending %+v; want 2 dropped and the two newest", dropped, got)
	}
	// Requeued points merge with newer ones under the same bound.
	a.Add("r", t0.Add(4*step+time.Minute), time.Minute, sample(4, 1))
	a.Close(t0.Add(5*step), nil)
	if n := a.Requeue("r", got); n != 1 {
		t.Fatalf("requeue dropped %d, want 1", n)
	}
	if again := a.Take()["r"]; len(again) != 2 || again[0].Point.MemoryMiB != 3 || again[1].Point.MemoryMiB != 4 {
		t.Fatalf("after requeue %+v", again)
	}
}

// Values are clamped to what the CRD accepts.
func TestAccumulatorClamps(t *testing.T) {
	a := NewAccumulator[string](step, maxSpan)
	a.Add("r", t0.Add(time.Minute), time.Minute, Sample{MemoryMiB: 1e12, Utilization: 250, Power: 1e9, Temperature: 900, State: none})
	a.Close(t0.Add(step), nil)
	p := a.Take()["r"][0].Point
	if p.MemoryMiB != v1alpha1.MaxHistoryMemoryMiB || p.Utilization != 100 || p.Power != v1alpha1.MaxHistoryPowerWatts || p.Temperature != v1alpha1.MaxHistoryTemperature {
		t.Fatalf("point %+v, want the bounds", p)
	}
}

// A value that is not a number (an overflow of the sums) is no reading,
// never an out-of-range integer.
func TestClampNotFinite(t *testing.T) {
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if got := clamp(v, 100); got != none {
			t.Errorf("clamp(%v) = %d, want %d", v, got, none)
		}
	}
}

// A slot closed again after its point was taken (a late poll) never wins
// over the requeued point closed first.
func TestAccumulatorRequeueKeepsFirstClosed(t *testing.T) {
	a := NewAccumulator[string](step, maxSpan)
	for i := 1; i <= 4; i++ {
		a.Add("r", t0.Add(time.Duration(i)*time.Minute), time.Minute, sample(9216, 35))
	}
	a.Close(t0.Add(step), nil)
	full := a.Take()["r"]
	// A late poll covering the slot's last minute, after the take.
	a.Add("r", t0.Add(step), time.Minute, sample(1, 1))
	a.Close(t0.Add(step+time.Second), nil)
	a.Requeue("r", full)
	got := a.Take()["r"]
	if len(got) != 1 || got[0].Point != pt(9216, 35) {
		t.Fatalf("pending %+v, want the full point of the slot", got)
	}
}
