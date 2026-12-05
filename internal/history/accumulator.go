package history

import (
	"math"
	"slices"
	"sync"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// MaxPending bounds the closed points kept per key until they are written:
// older ones are dropped (the writer counts them).
const MaxPending = 2

// Sample is what one poll read for a subject over its window: memory in
// MiB, utilisation in percent, power in watts and temperature in degrees
// Celsius (NaN: none), and a card's state (NoReading: none).
type Sample struct {
	MemoryMiB, Utilization, Power, Temperature float64
	State                                      int32
}

// Closed is a slot that ended, with its point.
type Closed struct {
	Slot  time.Time
	Point Point
}

// Accumulator folds the polls of each key into its open slot and keeps the
// slots that ended until the writer takes them. It holds O(1) per key: one
// open slot and at most MaxPending closed ones. Safe for concurrent use; its
// lock is never held across I/O.
type Accumulator[K comparable] struct {
	step, maxSpan time.Duration

	mu     sync.Mutex
	open   map[K]*slotSum
	closed map[K][]Closed
}

// NewAccumulator returns an accumulator of slots of step; a window longer
// than maxSpan (the backfill after a restart) counts for the current slot
// only.
func NewAccumulator[K comparable](step, maxSpan time.Duration) *Accumulator[K] {
	return &Accumulator[K]{step: step, maxSpan: maxSpan, open: map[K]*slotSum{}, closed: map[K][]Closed{}}
}

// Add folds a sample covering the window before now into each slot it
// overlaps, weighted by the time it covers there. A slot that ended before
// a later one is touched is closed. A sample older than the key's open slot
// is ignored. It returns the points dropped by the bound.
func (a *Accumulator[K]) Add(k K, now time.Time, window time.Duration, s Sample) int {
	now = now.UTC()
	from := now.Add(-window)
	if window > a.maxSpan {
		from = later(from, now.Truncate(a.step))
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	dropped := 0
	for slot := from.Truncate(a.step); slot.Before(now); slot = slot.Add(a.step) {
		end := slot.Add(a.step)
		if now.Before(end) {
			end = now
		}
		secs := end.Sub(later(from, slot)).Seconds()
		cur := a.open[k]
		switch {
		case cur != nil && cur.slot.After(slot):
			continue
		case cur != nil && cur.slot.Before(slot):
			dropped += a.closeLocked(k, cur)
			cur = nil
		}
		if cur == nil {
			cur = &slotSum{slot: slot, state: none}
			a.open[k] = cur
		}
		cur.add(s, secs)
	}
	return dropped
}

// Close closes every open slot that ended by now, and drops the open slot
// of each key keep rejects (nil keeps all): a reservation no longer measured
// adds no point. It returns the points dropped by the bound.
func (a *Accumulator[K]) Close(now time.Time, keep func(K) bool) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	dropped := 0
	for k, cur := range a.open {
		switch {
		case keep != nil && !keep(k):
			delete(a.open, k)
		case !cur.slot.Add(a.step).After(now):
			dropped += a.closeLocked(k, cur)
		}
	}
	return dropped
}

func (a *Accumulator[K]) closeLocked(k K, cur *slotSum) int {
	delete(a.open, k)
	return a.pendLocked(k, a.closed[k], []Closed{{Slot: cur.slot, Point: cur.point()}})
}

// pendLocked merges k's pending points from first and then, by slot,
// keeping the newest MaxPending. Of two points of one slot the one in first
// wins: first holds the points closed earlier, which a late poll's partial
// re-close of the same slot must not replace.
func (a *Accumulator[K]) pendLocked(k K, first, then []Closed) int {
	all := append(slices.Clone(first), then...)
	slices.SortStableFunc(all, func(x, y Closed) int { return x.Slot.Compare(y.Slot) })
	all = slices.CompactFunc(all, func(x, y Closed) bool { return x.Slot.Equal(y.Slot) })
	dropped := max(len(all)-MaxPending, 0)
	a.closed[k] = all[dropped:]
	return dropped
}

// Take returns the closed points of every key, oldest first, and forgets
// them.
func (a *Accumulator[K]) Take() map[K][]Closed {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.closed
	a.closed = map[K][]Closed{}
	return out
}

// Requeue gives back points the writer could not store, under the bound,
// and returns how many it dropped.
func (a *Accumulator[K]) Requeue(k K, pts []Closed) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	// The requeued points were closed before those pending now.
	return a.pendLocked(k, pts, a.closed[k])
}

// slotSum is one open slot: the highest memory and temperature, the
// time-weighted sums of utilisation and power, every state seen.
type slotSum struct {
	slot             time.Time
	mem, temp        float64
	memOK, tempOK    bool
	util, utilSecs   float64
	power, powerSecs float64
	state            int32
}

func (s *slotSum) add(x Sample, secs float64) {
	secs = max(secs, 1e-3) // a zero window still counts once
	if finite(x.MemoryMiB) {
		s.mem, s.memOK = max(s.mem, x.MemoryMiB), true
	}
	if finite(x.Utilization) {
		s.util, s.utilSecs = s.util+x.Utilization*secs, s.utilSecs+secs
	}
	if finite(x.Power) {
		s.power, s.powerSecs = s.power+x.Power*secs, s.powerSecs+secs
	}
	if finite(x.Temperature) {
		s.temp, s.tempOK = max(s.temp, x.Temperature), true
	}
	if x.State != none {
		s.state = max(s.state, 0) | x.State
	}
}

func (s *slotSum) point() Point {
	p := NoPoint
	if s.memOK {
		p.MemoryMiB = clamp(s.mem, v1alpha1.MaxHistoryMemoryMiB)
	}
	if s.utilSecs > 0 {
		p.Utilization = clamp(s.util/s.utilSecs, 100)
	}
	if s.powerSecs > 0 {
		p.Power = clamp(s.power/s.powerSecs, v1alpha1.MaxHistoryPowerWatts)
	}
	if s.tempOK {
		p.Temperature = clamp(s.temp, v1alpha1.MaxHistoryTemperature)
	}
	p.State = s.state
	return p
}

// clamp rounds v into 0..hi; a value that is not a number is no reading.
func clamp(v float64, hi int32) int32 {
	if !finite(v) {
		return none
	}
	return int32(min(max(math.Round(v), 0), float64(hi)))
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
