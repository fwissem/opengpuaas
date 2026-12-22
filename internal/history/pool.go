package history

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const day = 24 * time.Hour

// PoolValues are a pool's capacity, held, idle, unavailable and unmeasured
// memory, in MiB, as GPUPoolHistory.spec.hourly keeps them.
type PoolValues [5]float64

// PoolPoint is a pool's hour that ended.
type PoolPoint struct {
	Slot   time.Time
	Values [5]int32
}

// PoolSampler turns the sizes publisher's samples into hourly time-weighted
// means: each sample holds until the next one, the last one past the hour.
// O(1) per configured pool; safe for concurrent use.
type PoolSampler struct {
	step time.Duration

	mu     sync.Mutex
	acc    map[string]*poolSum
	closed map[string][]PoolPoint
}

// NewPoolSampler returns a sampler of slots of step (an hour).
func NewPoolSampler(step time.Duration) *PoolSampler {
	return &PoolSampler{step: step, acc: map[string]*poolSum{}, closed: map[string][]PoolPoint{}}
}

type poolSum struct {
	slot, last time.Time
	value      PoolValues
	sums       PoolValues
	secs       float64
}

// Sample records the pool's values at at.
func (s *PoolSampler) Sample(pool string, at time.Time, v PoolValues) {
	at = at.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.acc[pool]
	if cur != nil && at.Before(cur.last) {
		return
	}
	if cur != nil {
		s.advanceLocked(pool, cur, at)
	} else {
		cur = &poolSum{slot: at.Truncate(s.step), last: at}
		s.acc[pool] = cur
	}
	cur.value = v
}

// advanceLocked integrates the held value up to at, closing every slot that
// ends before it.
func (s *PoolSampler) advanceLocked(pool string, cur *poolSum, at time.Time) {
	for {
		end := cur.slot.Add(s.step)
		upTo := at
		if end.Before(at) || end.Equal(at) {
			upTo = end
		}
		secs := upTo.Sub(cur.last).Seconds()
		for i := range cur.sums {
			cur.sums[i] += cur.value[i] * secs
		}
		cur.secs += secs
		cur.last = upTo
		if upTo.Before(end) {
			return
		}
		if cur.secs > 0 {
			var p PoolPoint
			p.Slot = cur.slot
			for i := range cur.sums {
				p.Values[i] = clamp(cur.sums[i]/cur.secs, v1alpha1.MaxPoolMemoryMiB)
			}
			all := append(s.closed[pool], p)
			s.closed[pool] = all[max(len(all)-MaxPending, 0):]
		}
		cur.slot, cur.sums, cur.secs = end, PoolValues{}, 0
		if !at.After(end) {
			return
		}
	}
}

// Close closes the slots that ended by now.
func (s *PoolSampler) Close(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for pool, cur := range s.acc {
		if !now.Before(cur.slot.Add(s.step)) {
			s.advanceLocked(pool, cur, now.UTC())
		}
	}
}

// Take returns the hours that ended, by pool, and forgets them.
func (s *PoolSampler) Take() map[string][]PoolPoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.closed
	s.closed = map[string][]PoolPoint{}
	return out
}

// Requeue gives back hours the writer could not store, under the bound.
func (s *PoolSampler) Requeue(pool string, pts []PoolPoint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := append(slices.Clone(pts), s.closed[pool]...)
	s.closed[pool] = all[max(len(all)-MaxPending, 0):]
}

// PutHourly stores an hour in the pool's hourly ring, as Put does a slot.
func PutHourly(h **v1alpha1.PoolHourly, step time.Duration, slot time.Time, v [5]int32) bool {
	secs := int32(step / time.Second) //nolint:gosec // G115: a pool step is at most an hour
	if *h == nil || (*h).StepSeconds != secs {
		*h = &v1alpha1.PoolHourly{StepSeconds: secs, CapacityMiB: []int32{}, HeldMiB: []int32{}, IdleMiB: []int32{}, UnavailableMiB: []int32{}}
	}
	r := ring{
		end:      &(*h).End,
		cols:     []*[]int32{&(*h).CapacityMiB, &(*h).HeldMiB, &(*h).IdleMiB, &(*h).UnavailableMiB},
		optional: []bool{false, false, false, false},
	}
	slot = slot.UTC().Truncate(step)
	changed := r.put(step, v1alpha1.PoolHistoryHours, slot, v[:4])
	// The unmeasured memory is part of the held memory of the same sample: an
	// hour that keeps another sample's stays not known.
	if stored, _ := r.at(step, slot); !slices.Equal(stored, v[:4]) {
		return changed
	}
	if (*h).Unmeasured == nil {
		(*h).Unmeasured = &v1alpha1.PoolUnmeasured{MemoryMiB: []int32{}}
	}
	// A clone: gosec takes the length of v[4:] for that of every put (G602).
	return unmeasuredRing((*h).Unmeasured).put(step, v1alpha1.PoolHistoryHours, slot, slices.Clone(v[4:])) || changed
}

func unmeasuredRing(u *v1alpha1.PoolUnmeasured) ring {
	return ring{end: &u.End, cols: []*[]int32{&u.MemoryMiB}, optional: []bool{false}}
}

// UnmeasuredHours is the unmeasured memory of each hour of h, one value per
// entry of h.CapacityMiB; NoReading where it is not known: the hour has no
// sample, or was written before the figure was kept or by a controller that
// does not know it. It aligns the two rings, whose ends can differ.
func UnmeasuredHours(h *v1alpha1.PoolHourly) []int32 {
	if h == nil {
		return nil
	}
	n := len(h.CapacityMiB)
	out := fill(n)
	if h.Unmeasured == nil || h.StepSeconds <= 0 {
		return out
	}
	step := time.Duration(h.StepSeconds) * time.Second
	if h.End.Sub(h.Unmeasured.End.Time)%step != 0 {
		return out // not on the same hours: a value would land on a neighbour
	}
	r := unmeasuredRing(h.Unmeasured)
	for i := range out {
		if v, ok := r.at(step, h.End.Add(-time.Duration(n-1-i)*step)); ok {
			out[i] = v[0]
		}
	}
	return out
}

// DayDelta is what a pool counted on one UTC day since the last write.
type DayDelta struct {
	Day     time.Time
	Refused map[string]int32
	Waits   [16]int32
}

// Days keeps the counts of each configured pool by day until they are
// added to its history; the reasons are a fixed set. At most three days are
// kept per pool: older ones are dropped. Safe for concurrent use.
type Days struct {
	pools, reasons []string

	mu     sync.Mutex
	deltas map[string]map[time.Time]*DayDelta
	// dropped counts the days not kept by the bound, until TakeDropped.
	dropped int
}

// maxDays is the most days kept per pool.
const maxDays = 3

// NewDays counts for pools and reasons only.
func NewDays(pools, reasons []string) *Days {
	return &Days{pools: pools, reasons: reasons, deltas: map[string]map[time.Time]*DayDelta{}}
}

// TakeDropped returns how many days the bound dropped since the last call.
func (d *Days) TakeDropped() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := d.dropped
	d.dropped = 0
	return n
}

func (d *Days) deltaLocked(pool string, at time.Time) *DayDelta {
	if !slices.Contains(d.pools, pool) {
		return nil
	}
	k := at.UTC().Truncate(day)
	byDay := d.deltas[pool]
	if byDay == nil {
		byDay = map[time.Time]*DayDelta{}
		d.deltas[pool] = byDay
	}
	if dd := byDay[k]; dd != nil {
		return dd
	}
	// The bound keeps the newest days: a day older than all kept is not
	// kept, else the oldest other goes. Either way it is counted, and the
	// day returned is always kept.
	if len(byDay) >= maxDays {
		oldest := slices.MinFunc(slices.Collect(maps.Keys(byDay)), time.Time.Compare)
		d.dropped++
		if k.Before(oldest) {
			return nil
		}
		delete(byDay, oldest)
	}
	dd := &DayDelta{Day: k, Refused: map[string]int32{}}
	byDay[k] = dd
	return dd
}

// Refuse counts a refusal of reason in pool at at.
func (d *Days) Refuse(pool, reason string, at time.Time) {
	if !slices.Contains(d.reasons, reason) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if dd := d.deltaLocked(pool, at); dd != nil {
		dd.Refused[reason] = saturate(dd.Refused[reason], 1)
	}
}

// Wait counts a request of pool reserved at at after waiting w.
func (d *Days) Wait(pool string, w time.Duration, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if dd := d.deltaLocked(pool, at); dd != nil {
		i := waitBucket(w)
		dd.Waits[i] = saturate(dd.Waits[i], 1)
	}
}

// Take returns the pool's counts by day, oldest first, and forgets them.
func (d *Days) Take(pool string) []*DayDelta {
	d.mu.Lock()
	defer d.mu.Unlock()
	byDay := d.deltas[pool]
	delete(d.deltas, pool)
	return slices.SortedFunc(maps.Values(byDay), func(a, b *DayDelta) int { return a.Day.Compare(b.Day) })
}

// Requeue adds back counts the writer could not store.
func (d *Days) Requeue(pool string, deltas []*DayDelta) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, in := range deltas {
		dd := d.deltaLocked(pool, in.Day)
		if dd == nil {
			continue
		}
		for r, n := range in.Refused {
			dd.Refused[r] = saturate(dd.Refused[r], n)
		}
		for i, n := range in.Waits {
			dd.Waits[i] = saturate(dd.Waits[i], n)
		}
	}
}

// waitBucket is the index of w's bucket in WaitBucketSeconds, or the one
// above the last bound.
func waitBucket(w time.Duration) int {
	secs := w.Seconds()
	for i, le := range v1alpha1.WaitBucketSeconds {
		if secs <= le {
			return i
		}
	}
	return len(v1alpha1.WaitBucketSeconds)
}

func saturate(a, b int32) int32 {
	return int32(min(int64(a)+int64(b), int64(v1alpha1.MaxPoolDayCount))) //nolint:gosec // G115: at most MaxPoolDayCount
}

// AddDay adds a day's counts to the pool's daily history: a newer day
// shifts every array, older days than the window are ignored, a reason seen
// for the first time is added (sorted, at most MaxPoolRefusalReasons). It
// reports whether anything changed.
func AddDay(h **v1alpha1.PoolDaily, dd *DayDelta) bool {
	k := dd.Day.UTC().Truncate(day)
	if *h == nil {
		*h = &v1alpha1.PoolDaily{End: metav1.NewTime(k)}
	}
	d := *h
	known := 0
	if len(d.Waits) > 0 {
		known = len(d.Waits[0].Counts)
	}
	moved := 0
	if k.After(d.End.Time) {
		moved = min(int(k.Sub(d.End.Time)/day), v1alpha1.PoolHistoryDays)
		d.End = metav1.NewTime(k)
	}
	// Every array ends at End with days entries, oldest first.
	days := max(min(known+moved, v1alpha1.PoolHistoryDays), 1)
	for len(d.Waits) < len(v1alpha1.WaitBucketSeconds)+1 {
		d.Waits = append(d.Waits, v1alpha1.PoolDayCounts{})
	}
	for i := range d.Waits {
		d.Waits[i].Counts = shift(d.Waits[i].Counts, moved, days)
	}
	for i := range d.Refused {
		d.Refused[i].Counts = shift(d.Refused[i].Counts, moved, days)
	}
	changed := moved > 0 || known == 0
	idx := days - 1 - int(d.End.Time.Sub(k)/day)
	if idx < 0 {
		return changed
	}
	for _, r := range slices.Sorted(maps.Keys(dd.Refused)) {
		n := dd.Refused[r]
		if n == 0 {
			continue
		}
		j := slices.IndexFunc(d.Refused, func(x v1alpha1.PoolReasonDays) bool { return x.Reason == r })
		if j < 0 {
			if len(d.Refused) >= v1alpha1.MaxPoolRefusalReasons {
				continue
			}
			d.Refused = append(d.Refused, v1alpha1.PoolReasonDays{Reason: r, Counts: make([]int32, days)})
			slices.SortFunc(d.Refused, func(a, b v1alpha1.PoolReasonDays) int { return strings.Compare(a.Reason, b.Reason) })
			j = slices.IndexFunc(d.Refused, func(x v1alpha1.PoolReasonDays) bool { return x.Reason == r })
		}
		d.Refused[j].Counts[idx] = saturate(d.Refused[j].Counts[idx], n)
		changed = true
	}
	for i, n := range dd.Waits {
		if n != 0 {
			d.Waits[i].Counts[idx] = saturate(d.Waits[i].Counts[idx], n)
			changed = true
		}
	}
	return changed
}

// shift appends moved days of zero to c and keeps its last days entries; a
// missing array is days of zero.
func shift(c []int32, moved, days int) []int32 {
	c = append(c, make([]int32, moved)...)
	if len(c) < days {
		c = append(make([]int32, days-len(c)), c...)
	}
	return c[len(c)-days:]
}

// MedianWait is the median of a day's wait buckets, interpolated linearly
// inside its bucket as histogram_quantile does ("to the bucket"); above the
// last bound it is the last bound. ok is false without any wait.
func MedianWait(counts []int32) (time.Duration, bool) {
	var total int64
	for _, n := range counts {
		total += int64(n)
	}
	if total == 0 {
		return 0, false
	}
	rank := float64(total) / 2
	bounds := v1alpha1.WaitBucketSeconds
	var below int64
	for i, n := range counts {
		if float64(below+int64(n)) < rank || n == 0 {
			below += int64(n)
			continue
		}
		if i >= len(bounds) {
			break
		}
		lower := 0.0
		if i > 0 {
			lower = bounds[i-1]
		}
		secs := lower + (bounds[i]-lower)*(rank-float64(below))/float64(n)
		return time.Duration(secs * float64(time.Second)), true
	}
	return time.Duration(bounds[len(bounds)-1] * float64(time.Second)), true
}
