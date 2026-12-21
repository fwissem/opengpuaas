// Package history keeps the bounded usage histories of decision 38: the
// columnar rings of GPUUsageHistory and GPUPoolHistory, and the in-memory
// accumulators the controller fills between two writes. Everything here is
// pure: no API call, no clock of its own.
//
// The rules every ring keeps: one slot per step, the slot's time is its key
// (implied by its position from end), so a point emitted twice is never
// stored twice; a slot holding a reading is never rewritten, only -1 (no
// reading) may become a reading; a slot before the ring is ignored; a gap is
// filled with -1, never invented.
package history

import (
	"math"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const none = v1alpha1.NoReading

// Point is one slot of a usage series; NoReading (-1) where there is none.
type Point struct {
	MemoryMiB, Utilization, Power, Temperature, State, XidCode, ECCUncorrected int32
}

// NoPoint is a slot without any reading.
var NoPoint = Point{none, none, none, none, none, none, none}

func (p Point) values() []int32 {
	return []int32{p.MemoryMiB, p.Utilization, p.Power, p.Temperature, p.State, p.XidCode, p.ECCUncorrected}
}

// ring is a columnar ring: end, step and columns of equal length. A column
// marked optional may be absent (nil) until a reading is given for it.
type ring struct {
	end      *metav1.Time
	cols     []*[]int32
	optional []bool
}

// put stores vals at slot (aligned to step), as the package rules say, and
// keeps at most limit slots. It reports whether anything changed.
func (r ring) put(step time.Duration, limit int, slot time.Time, vals []int32) bool {
	n := r.len()
	end := r.end.Time
	if n == 0 || slot.After(end) {
		gap := 0
		if n > 0 {
			gap = min(int(slot.Sub(end)/step)-1, limit-1)
		}
		for i, c := range r.cols {
			present := *c != nil || !r.optional[i]
			if !present && vals[i] == none {
				continue
			}
			if !present {
				*c = fill(n)
			}
			*c = append(append(*c, fill(gap)...), vals[i])
			if len(*c) > limit {
				*c = append([]int32(nil), (*c)[len(*c)-limit:]...)
			}
		}
		*r.end = metav1.NewTime(slot)
		return true
	}
	idx := n - 1 - int(end.Sub(slot)/step)
	if idx < 0 {
		return false
	}
	changed := false
	for i, c := range r.cols {
		if vals[i] == none {
			continue
		}
		if *c == nil {
			*c = fill(n)
		}
		if (*c)[idx] == none {
			(*c)[idx], changed = vals[i], true
		}
	}
	return changed
}

// len is the number of slots: that of the first column (never optional).
func (r ring) len() int { return len(*r.cols[0]) }

// at returns the values of slot, false when the ring does not hold it.
func (r ring) at(step time.Duration, slot time.Time) ([]int32, bool) {
	n := r.len()
	if n == 0 || slot.After(r.end.Time) {
		return nil, false
	}
	idx := n - 1 - int(r.end.Time.Sub(slot)/step)
	if idx < 0 {
		return nil, false
	}
	out := make([]int32, len(r.cols))
	for i, c := range r.cols {
		out[i] = none
		if *c != nil {
			out[i] = (*c)[idx]
		}
	}
	return out, true
}

func fill(n int) []int32 {
	out := make([]int32, max(n, 0))
	for i := range out {
		out[i] = none
	}
	return out
}

func usageRing(s *v1alpha1.UsageSeries) ring {
	return ring{
		end: &s.End,
		cols: []*[]int32{&s.MemoryMiB, &s.UtilizationPercent, &s.PowerWatts, &s.TemperatureCelsius, &s.State,
			&s.XidCode, &s.ECCUncorrected},
		optional: []bool{false, false, true, true, true, true, true},
	}
}

// series returns *s ready for step: a new series when there is none or its
// step differs (a changed --usage-history-step starts the series again: the
// positions of the old one mean other times).
func series(s **v1alpha1.UsageSeries, step time.Duration) *v1alpha1.UsageSeries {
	secs := int32(step / time.Second) //nolint:gosec // G115: a series step is at most an hour
	if *s == nil || (*s).StepSeconds != secs {
		*s = &v1alpha1.UsageSeries{StepSeconds: secs, MemoryMiB: []int32{}, UtilizationPercent: []int32{}}
	}
	return *s
}

// Put stores p at the fine slot starting at slot (step is the fine step),
// then rolls every complete hour the fine ring holds, from the newest stored
// hour on, into the coarse ring. It reports whether the spec changed: a
// write is due only then.
func Put(h *v1alpha1.GPUUsageHistorySpec, step time.Duration, slot time.Time, p Point) bool {
	slot = slot.UTC().Truncate(step)
	fine := series(&h.Fine, step)
	changed := usageRing(fine).put(step, v1alpha1.HistoryFinePoints, slot, p.values())
	if rollUp(h, step) {
		changed = true
	}
	return changed
}

// rollUp computes the hours of the fine ring whose last slot is stored,
// from the coarse ring's newest hour (it may still be -1) on, and puts them.
// An hour is the maximum memory and temperature, the mean utilisation and
// power of its slots with a reading, every state seen, the last Xid code and
// the sum of the ECC errors; -1 without any. Computing an hour twice gives the same value.
func rollUp(h *v1alpha1.GPUUsageHistorySpec, step time.Duration) bool {
	fine := usageRing(h.Fine)
	n := fine.len()
	if n == 0 {
		return false
	}
	hour := v1alpha1.HistoryCoarseStep
	first := h.Fine.End.Add(-time.Duration(n-1) * step).Truncate(hour)
	coarseAt := func() *v1alpha1.UsageSeries { return series(&h.Coarse, hour) }
	if h.Coarse != nil && h.Coarse.StepSeconds == int32(hour/time.Second) && len(h.Coarse.MemoryMiB) > 0 && h.Coarse.End.After(first) {
		first = h.Coarse.End.Time
	}
	// Never more hours than the coarse ring holds, whatever the stored ends.
	first = later(first, h.Fine.End.Add(-time.Duration(v1alpha1.HistoryCoarsePoints+1)*hour).Truncate(hour))
	changed := false
	for start := first; !start.Add(hour - step).After(h.Fine.End.Time); start = start.Add(hour) {
		agg := aggregate{xid: none, ecc: none}
		for slot := start; slot.Before(start.Add(hour)); slot = slot.Add(step) {
			if v, ok := fine.at(step, slot); ok {
				agg.add(v)
			}
		}
		if usageRing(coarseAt()).put(hour, v1alpha1.HistoryCoarsePoints, start, agg.point().values()) {
			changed = true
		}
	}
	return changed
}

// aggregate folds slots into an hour.
type aggregate struct {
	mem, temp, state           int32
	utilSum, powerSum          int64
	utilN, powerN, memN, tempN int
	stateN                     int
	xid, ecc                   int32
}

func (a *aggregate) add(v []int32) {
	if v[0] != none {
		a.mem, a.memN = max(a.mem, v[0]), a.memN+1
	}
	if v[1] != none {
		a.utilSum, a.utilN = a.utilSum+int64(v[1]), a.utilN+1
	}
	if v[2] != none {
		a.powerSum, a.powerN = a.powerSum+int64(v[2]), a.powerN+1
	}
	if v[3] != none {
		a.temp, a.tempN = max(a.temp, v[3]), a.tempN+1
	}
	if v[4] != none {
		a.state, a.stateN = a.state|v[4], a.stateN+1
	}
	if v[5] != none {
		a.xid = v[5]
	}
	a.ecc = sumErrors(a.ecc, v[6])
}

func (a *aggregate) point() Point {
	p := NoPoint
	p.XidCode, p.ECCUncorrected = a.xid, a.ecc
	if a.memN > 0 {
		p.MemoryMiB = a.mem
	}
	if a.utilN > 0 {
		p.Utilization = mean(a.utilSum, a.utilN)
	}
	if a.powerN > 0 {
		p.Power = mean(a.powerSum, a.powerN)
	}
	if a.tempN > 0 {
		p.Temperature = a.temp
	}
	if a.stateN > 0 {
		p.State = a.state
	}
	return p
}

func mean(sum int64, n int) int32 { return int32(math.Round(float64(sum) / float64(n))) }
