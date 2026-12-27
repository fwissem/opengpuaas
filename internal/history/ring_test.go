package history

import (
	"slices"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

var t0 = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

const step = v1alpha1.HistoryFineStep

func pt(mem, util int32) Point {
	return Point{MemoryMiB: mem, Utilization: util, Power: -1, Temperature: -1, State: -1, XidCode: -1, ECCUncorrected: -1}
}

// checkSeries fails unless every array present has the length of memoryMiB.
func checkSeries(t *testing.T, s *v1alpha1.UsageSeries, limit int) {
	t.Helper()
	if s == nil {
		return
	}
	n := len(s.MemoryMiB)
	if n > limit {
		t.Fatalf("series holds %d slots, want at most %d", n, limit)
	}
	for name, col := range map[string][]int32{"util": s.UtilizationPercent, "power": s.PowerWatts, "temp": s.TemperatureCelsius, "state": s.State,
		"xid": s.XidCode, "ecc": s.ECCUncorrected} {
		if col != nil && len(col) != n {
			t.Fatalf("%s holds %d slots, memory %d", name, len(col), n)
		}
	}
}

// errPt is pt with an Xid code and new uncorrected ECC errors.
func errPt(xid, ecc int32) Point {
	p := pt(1, 1)
	p.XidCode, p.ECCUncorrected = xid, ecc
	return p
}

// TestRingErrorsOfAnOldHistory: a full history stored before the Xid and ECC
// arrays existed keeps its past; the arrays start at -1 with the first
// reading, 0 is a reading, and both rings stay bounded.
func TestRingErrorsOfAnOldHistory(t *testing.T) {
	var h v1alpha1.GPUUsageHistorySpec
	last := t0.Add(400 * time.Hour)
	for slot := t0; slot.Before(last); slot = slot.Add(step) {
		Put(&h, step, slot, pt(7, 7))
	}
	if h.Fine.XidCode != nil || h.Fine.ECCUncorrected != nil || h.Coarse.XidCode != nil || h.Coarse.ECCUncorrected != nil {
		t.Fatal("an error array without any reading is present, want absent")
	}
	past := h.DeepCopy()
	// The next hour: no Xid and no ECC error until its last slot.
	for i := range 12 {
		p := errPt(-1, 0)
		if i == 11 {
			p = errPt(79, 2)
		}
		Put(&h, step, last.Add(time.Duration(i)*step), p)
	}
	checkSeries(t, h.Fine, v1alpha1.HistoryFinePoints)
	checkSeries(t, h.Coarse, v1alpha1.HistoryCoarsePoints)
	if !slices.Equal(h.Fine.MemoryMiB[:276], past.Fine.MemoryMiB[12:]) || !slices.Equal(h.Coarse.MemoryMiB[:335], past.Coarse.MemoryMiB[1:]) {
		t.Error("the past of the old history changed")
	}
	if n := len(h.Fine.XidCode); n != v1alpha1.HistoryFinePoints || h.Fine.XidCode[n-1] != 79 || h.Fine.XidCode[n-2] != -1 {
		t.Errorf("fine xid %v, want 288 slots of -1 but the last, 79", h.Fine.XidCode)
	}
	if n := len(h.Fine.ECCUncorrected); n != v1alpha1.HistoryFinePoints || h.Fine.ECCUncorrected[n-1] != 2 ||
		h.Fine.ECCUncorrected[n-2] != 0 || h.Fine.ECCUncorrected[n-13] != -1 {
		t.Errorf("fine ecc %v, want -1 before the upgrade, then 0, then 2", h.Fine.ECCUncorrected)
	}
	if n := len(h.Coarse.XidCode); n != v1alpha1.HistoryCoarsePoints || h.Coarse.XidCode[n-1] != 79 || h.Coarse.XidCode[0] != -1 ||
		h.Coarse.ECCUncorrected[n-1] != 2 || h.Coarse.ECCUncorrected[0] != -1 {
		t.Errorf("coarse xid %v ecc %v, want -1 but the last hour, 79 and 2", h.Coarse.XidCode, h.Coarse.ECCUncorrected)
	}
}

// TestCoarseErrors: an hour holds the last Xid code read in it (not the
// highest) and the sum of its ECC errors, at most the bound; -1 without any.
func TestCoarseErrors(t *testing.T) {
	for _, tc := range []struct {
		name             string
		xid, ecc         []int32 // the hour's first slots; -1 after them
		wantXid, wantECC int32
	}{
		{"no reading", nil, nil, -1, -1},
		{"no error is 0", []int32{0, 0}, []int32{0, 0}, 0, 0},
		{"the last code, the sum", []int32{79, 31, -1}, []int32{1, -1, 2}, 31, 3},
		{"a 0 after a code does not erase it", []int32{0, 0, 79, 0, 0}, nil, 79, -1},
		{"the sum at the bound", nil, []int32{9999, 9999}, -1, v1alpha1.MaxHistoryECCErrors},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h v1alpha1.GPUUsageHistorySpec
			at := func(col []int32, i int) int32 {
				if i < len(col) {
					return col[i]
				}
				return -1
			}
			for i := range 12 {
				Put(&h, step, t0.Add(time.Duration(i)*step), errPt(at(tc.xid, i), at(tc.ecc, i)))
			}
			got := []int32{-1, -1}
			for i, col := range [][]int32{h.Coarse.XidCode, h.Coarse.ECCUncorrected} {
				if col != nil {
					got[i] = col[0]
				}
			}
			if !slices.Equal(got, []int32{tc.wantXid, tc.wantECC}) {
				t.Errorf("hour: xid and ecc %v, want %d and %d", got, tc.wantXid, tc.wantECC)
			}
		})
	}
}

func TestRingBounded(t *testing.T) {
	var h v1alpha1.GPUUsageHistorySpec
	for i := range 10000 {
		Put(&h, step, t0.Add(time.Duration(i)*step), pt(int32(i%1000), 50))
		checkSeries(t, h.Fine, v1alpha1.HistoryFinePoints)
		checkSeries(t, h.Coarse, v1alpha1.HistoryCoarsePoints)
	}
	last := t0.Add(9999 * step)
	if len(h.Fine.MemoryMiB) != v1alpha1.HistoryFinePoints || !h.Fine.End.Time.Equal(last) {
		t.Fatalf("fine: %d slots ending %v, want %d ending %v", len(h.Fine.MemoryMiB), h.Fine.End, v1alpha1.HistoryFinePoints, last)
	}
	// The oldest dropped: the first kept is slot 9999-287.
	if got, want := h.Fine.MemoryMiB[0], int32((9999-287)%1000); got != want {
		t.Errorf("oldest fine slot holds %d, want %d", got, want)
	}
	if len(h.Coarse.MemoryMiB) != v1alpha1.HistoryCoarsePoints {
		t.Errorf("coarse holds %d slots, want %d", len(h.Coarse.MemoryMiB), v1alpha1.HistoryCoarsePoints)
	}
	if h.Fine.StepSeconds != 300 || h.Coarse.StepSeconds != 3600 {
		t.Errorf("steps %d and %d, want 300 and 3600", h.Fine.StepSeconds, h.Coarse.StepSeconds)
	}
}

func TestRingSlotIsKey(t *testing.T) {
	var h v1alpha1.GPUUsageHistorySpec
	if !Put(&h, step, t0, pt(-1, -1)) {
		t.Fatal("a first slot without reading is a change: it sets end")
	}
	if !Put(&h, step, t0, pt(100, 10)) {
		t.Fatal("-1 to a reading is a change")
	}
	if Put(&h, step, t0, pt(200, 20)) {
		t.Fatal("a slot with a reading is never rewritten")
	}
	if !Put(&h, step, t0.Add(step), pt(300, 30)) {
		t.Fatal("the next slot is appended")
	}
	if Put(&h, step, t0, pt(400, 40)) || Put(&h, step, t0.Add(-10*step), pt(400, 40)) {
		t.Fatal("a slot at or before end that holds a reading, or before the ring, changes nothing")
	}
	if !slices.Equal(h.Fine.MemoryMiB, []int32{100, 300}) || !slices.Equal(h.Fine.UtilizationPercent, []int32{10, 30}) {
		t.Fatalf("fine %v %v", h.Fine.MemoryMiB, h.Fine.UtilizationPercent)
	}
}

func TestRingGapFill(t *testing.T) {
	var h v1alpha1.GPUUsageHistorySpec
	Put(&h, step, t0, pt(1, 1))
	Put(&h, step, t0.Add(3*step), pt(4, 4))
	if !slices.Equal(h.Fine.MemoryMiB, []int32{1, -1, -1, 4}) {
		t.Fatalf("fine %v, want the gap as -1", h.Fine.MemoryMiB)
	}
	// A gap longer than the ring leaves the ring full of -1 and the point.
	Put(&h, step, t0.Add(1000*step), pt(9, 9))
	checkSeries(t, h.Fine, v1alpha1.HistoryFinePoints)
	if n := len(h.Fine.MemoryMiB); n != v1alpha1.HistoryFinePoints || h.Fine.MemoryMiB[n-1] != 9 || h.Fine.MemoryMiB[0] != -1 {
		t.Fatalf("after a long gap: %d slots, last %d", n, h.Fine.MemoryMiB[n-1])
	}
}

func TestRingOptionalColumns(t *testing.T) {
	var h v1alpha1.GPUUsageHistorySpec
	Put(&h, step, t0, pt(1, 1))
	if h.Fine.PowerWatts != nil || h.Fine.State != nil {
		t.Fatal("a column never given stays absent")
	}
	Put(&h, step, t0.Add(step), Point{MemoryMiB: 2, Utilization: 2, Power: 250, Temperature: 60, State: -1})
	if !slices.Equal(h.Fine.PowerWatts, []int32{-1, 250}) || !slices.Equal(h.Fine.TemperatureCelsius, []int32{-1, 60}) {
		t.Fatalf("power %v temperature %v", h.Fine.PowerWatts, h.Fine.TemperatureCelsius)
	}
	Put(&h, step, t0.Add(2*step), pt(3, 3))
	checkSeries(t, h.Fine, v1alpha1.HistoryFinePoints)
}

func TestRingStepChangeStartsAgain(t *testing.T) {
	var h v1alpha1.GPUUsageHistorySpec
	Put(&h, step, t0, pt(1, 1))
	Put(&h, 30*time.Second, t0.Add(step), pt(2, 2))
	if h.Fine.StepSeconds != 30 || !slices.Equal(h.Fine.MemoryMiB, []int32{2}) {
		t.Fatalf("fine %d s %v, want a new series at the new step", h.Fine.StepSeconds, h.Fine.MemoryMiB)
	}
}

func TestCoarseFromFine(t *testing.T) {
	var h v1alpha1.GPUUsageHistorySpec
	// Hour 10:00: memory 10..120 in steps of 10, utilisation 0 then 60 for
	// half the slots; power on the last slot only, temperature rising.
	for i := range 12 {
		util := int32(0)
		if i >= 6 {
			util = 60
		}
		p := Point{MemoryMiB: int32(10 * (i + 1)), Utilization: util, Power: -1, Temperature: int32(40 + i), State: -1}
		if i == 11 {
			p.Power = 300
		}
		Put(&h, step, t0.Add(time.Duration(i)*step), p)
	}
	if h.Coarse == nil || len(h.Coarse.MemoryMiB) != 1 {
		t.Fatalf("coarse %+v, want the hour once its last slot is written", h.Coarse)
	}
	c := h.Coarse
	if !c.End.Time.Equal(t0) || c.MemoryMiB[0] != 120 || c.UtilizationPercent[0] != 30 || c.PowerWatts[0] != 300 || c.TemperatureCelsius[0] != 51 {
		t.Fatalf("hour %v: memory %v util %v power %v temp %v, want 120 (max), 30 (mean), 300, 51 (max)",
			c.End, c.MemoryMiB, c.UtilizationPercent, c.PowerWatts, c.TemperatureCelsius)
	}
	before := *c.DeepCopy()
	// The same hour again: equal.
	Put(&h, step, t0.Add(11*step), pt(999, 99))
	if !slices.Equal(h.Coarse.MemoryMiB, before.MemoryMiB) || !slices.Equal(h.Coarse.UtilizationPercent, before.UtilizationPercent) {
		t.Fatalf("an hour computed twice differs: %v %v", h.Coarse.MemoryMiB, h.Coarse.UtilizationPercent)
	}
	// An hour without any reading is -1.
	Put(&h, step, t0.Add(2*time.Hour+11*step), pt(1, 1))
	if !slices.Equal(h.Coarse.MemoryMiB, []int32{120, -1, 1}) {
		t.Fatalf("coarse %v, want 120, -1 for the empty hour, 1", h.Coarse.MemoryMiB)
	}
	// After a year without a write the hours walked are those the rings
	// can hold: the coarse ring is -1 but for the new hour.
	far := t0.Add(24*365*time.Hour + 11*step)
	Put(&h, step, far, pt(7, 7))
	n := len(h.Coarse.MemoryMiB)
	if n != v1alpha1.HistoryCoarsePoints || h.Coarse.MemoryMiB[n-1] != 7 || h.Coarse.MemoryMiB[0] != -1 ||
		!h.Coarse.End.Time.Equal(far.Truncate(time.Hour)) {
		t.Fatalf("coarse after a year: %d slots ending %v, last %d", n, h.Coarse.End, h.Coarse.MemoryMiB[n-1])
	}
}

func FuzzRingAppend(f *testing.F) {
	f.Add(uint16(0), uint16(1), int32(5), int32(50))
	f.Add(uint16(400), uint16(3), int32(-1), int32(-1))
	f.Fuzz(func(t *testing.T, start, n uint16, mem, util int32) {
		var h v1alpha1.GPUUsageHistorySpec
		var end time.Time
		for i := range int(n % 50) {
			slot := t0.Add(time.Duration(int(start)%2000+i*int(n%7)) * step)
			Put(&h, step, slot, pt(max(mem, -1)%1000, max(util, -1)%101))
			checkSeries(t, h.Fine, v1alpha1.HistoryFinePoints)
			checkSeries(t, h.Coarse, v1alpha1.HistoryCoarsePoints)
			if h.Fine.End.Time.Before(end) {
				t.Fatalf("end went back from %v to %v", end, h.Fine.End)
			}
			end = h.Fine.End.Time
		}
	})
}
