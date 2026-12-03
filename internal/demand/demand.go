// Package demand keeps the demand figures of the GPU pools for capacity
// planning (docs/architecture.md, section 5): refusals by reason, requests
// waiting for capacity, the peak of devices in use and the time a pool was
// full. Everything is in memory, in fixed-size rings: a restart starts empty.
package demand

import (
	"maps"
	"slices"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Windows are the windows of the peak of devices in use, the values of the
// window label: Gauges.Peak holds them in this order.
var Windows = [3]struct {
	Name string
	Span time.Duration
}{{"1h", time.Hour}, {"24h", 24 * time.Hour}, {"7d", 7 * 24 * time.Hour}}

const (
	// minutes is the length of the minute ring: the longest window and the
	// minute before it.
	minutes = 7*24*60 + 1
	// day is the window of the status figures; dayHours its hours.
	day      = 24 * time.Hour
	dayHours = 24
	// statusEvery is how often the status figures are computed at most.
	statusEvery = time.Minute
)

// slot is one minute of a pool: the most devices in use and the seconds
// full in that minute. minute (Unix minutes) tells which minute it holds; a
// slot holding another one is stale.
type slot struct {
	minute int64
	peak   int32
	full   float32
}

// hour is one hour of refusals by reason.
type hour struct {
	hour   int64
	counts map[string]int32
}

// pool is the state of one pool.
type pool struct {
	slots []slot // minutes long, allocated at the first sample
	hours [dayHours]hour
	// The last sample: its time and figures, held until the next one.
	sampled   bool
	last      time.Time
	inUse     int
	full      bool
	waiting   int
	fullTotal float64
}

// Tracker holds the figures of the configured pools. It is safe for
// concurrent use.
type Tracker struct {
	mu    sync.Mutex
	now   func() time.Time
	since time.Time
	pools map[string]*pool
	// The status figures, computed at most once per every.
	every  time.Duration
	snapAt time.Time
	snap   map[string]*v1alpha1.GPUPoolDemand
}

// New starts an empty tracker for pools; figures of any other pool are
// ignored, so that pool labels stay bounded.
func New(pools []string, now func() time.Time) *Tracker {
	t := &Tracker{now: now, since: now(), pools: make(map[string]*pool, len(pools)), every: statusEvery}
	for _, p := range pools {
		t.pools[p] = &pool{}
	}
	return t
}

// Pools returns the configured pools, sorted.
func (t *Tracker) Pools() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Sorted(maps.Keys(t.pools))
}

// SetStatusEvery changes how often Status recomputes the figures (tests).
func (t *Tracker) SetStatusEvery(d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.every, t.snap = d, nil
}

// Refuse counts a request of the pool refused or held back for reason.
func (t *Tracker) Refuse(name, reason string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.pools[name]
	if p == nil {
		return
	}
	h := t.now().Unix() / 3600
	c := &p.hours[h%dayHours]
	if c.hour != h || c.counts == nil {
		c.hour, c.counts = h, map[string]int32{}
	}
	c.counts[reason]++
}

// Sample records the pool's state now: the devices its reservations hold,
// whether no device of any offered size is free, and the requests waiting
// for capacity. The state holds until the next sample. It returns the
// seconds the pool was full since the previous sample.
func (t *Tracker) Sample(name string, inUse int, full bool, waiting int) float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.pools[name]
	if p == nil {
		return 0
	}
	if p.slots == nil {
		p.slots = make([]slot, minutes)
	}
	at := t.now()
	var added float64
	if p.sampled {
		if at.Before(p.last) {
			at = p.last // the clock went back: the same instant
		}
		// The level held since the last sample covers the minutes between.
		m := minuteOf(at)
		for x := max(minuteOf(p.last), m-minutes+1); x < m; x++ {
			s := p.slot(x)
			s.peak = max(s.peak, int32(p.inUse)) //nolint:gosec // G115: devices of one pool
		}
		if p.full {
			added = at.Sub(p.last).Seconds()
			p.fullTotal += added
			p.addFull(p.last, at)
		}
	}
	s := p.slot(minuteOf(at))
	s.peak = max(s.peak, int32(inUse)) //nolint:gosec // G115: devices of one pool
	p.sampled, p.last, p.inUse, p.full, p.waiting = true, at, inUse, full, waiting
	return added
}

// Gauges are the figures of /metrics.
type Gauges struct {
	// Waiting are the requests waiting for capacity at the last sample.
	Waiting int
	// Peak is the most devices in use over each of Windows.
	Peak [len(Windows)]int
	// FullSecondsTotal is the seconds the pool was full, up to the last
	// sample, since the tracker started.
	FullSecondsTotal float64
}

// Gauges returns the pool's figures; false before its first sample.
func (t *Tracker) Gauges(name string) (Gauges, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.pools[name]
	if p == nil || !p.sampled {
		return Gauges{}, false
	}
	now := t.now()
	g := Gauges{Waiting: p.waiting, FullSecondsTotal: p.fullTotal}
	for i, w := range Windows {
		g.Peak[i] = p.peak(now, w.Span)
	}
	return g, true
}

// Status returns the pool's status figures, computed at most once a minute
// for every pool; nil for a pool that is not configured.
func (t *Tracker) Status(name string) *v1alpha1.GPUPoolDemand {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pools[name] == nil {
		return nil
	}
	now := t.now()
	if t.snap == nil || now.Sub(t.snapAt) >= t.every {
		t.snapAt, t.snap = now, make(map[string]*v1alpha1.GPUPoolDemand, len(t.pools))
		for n, p := range t.pools {
			t.snap[n] = p.status(now, t.since)
		}
	}
	return t.snap[name].DeepCopy()
}

func (p *pool) status(now, since time.Time) *v1alpha1.GPUPoolDemand {
	st := &v1alpha1.GPUPoolDemand{Since: metav1.NewTime(since)}
	h := now.Unix() / 3600
	counts := map[string]int32{}
	for _, c := range p.hours {
		if c.hour > h-dayHours && c.hour <= h {
			for r, n := range c.counts {
				counts[r] += n
			}
		}
	}
	for r, n := range counts {
		st.Refused24h = append(st.Refused24h, v1alpha1.DemandReasonCount{Reason: r, Count: n})
	}
	slices.SortFunc(st.Refused24h, func(a, b v1alpha1.DemandReasonCount) int {
		if a.Count != b.Count {
			return int(b.Count - a.Count)
		}
		if a.Reason < b.Reason {
			return -1
		}
		return 1
	})
	if !p.sampled {
		return st
	}
	st.Waiting = int32(p.waiting)             //nolint:gosec // G115: requests of one pool
	st.PeakInUse24h = int32(p.peak(now, day)) //nolint:gosec // G115: devices of one pool
	var full float64
	for x := minuteOf(now.Add(-day)); x <= minuteOf(now); x++ {
		if s := p.slots[mod(x)]; s.minute == x {
			full += float64(s.full)
		}
	}
	if p.full { // still full: up to now
		full += now.Sub(p.last).Seconds()
	}
	st.FullSeconds24h = int64(min(full, day.Seconds()))
	return st
}

// peak is the most devices in use over span up to now, counting the level
// of the last sample, which holds until now. Windows are counted by the
// minute: the minute span ago counts whole.
func (p *pool) peak(now time.Time, span time.Duration) int {
	most := int32(p.inUse) //nolint:gosec // G115: devices of one pool
	for x := minuteOf(now.Add(-span)); x <= minuteOf(now); x++ {
		if s := p.slots[mod(x)]; s.minute == x {
			most = max(most, s.peak)
		}
	}
	return int(most)
}

// addFull spreads the seconds from..to over their minutes, keeping a day.
func (p *pool) addFull(from, to time.Time) {
	from = later(from, to.Add(-day))
	for from.Before(to) {
		end := time.Unix((minuteOf(from)+1)*60, 0)
		if end.After(to) {
			end = to
		}
		p.slot(minuteOf(from)).full += float32(end.Sub(from).Seconds())
		from = end
	}
}

// slot returns minute x's slot, emptied first when it held another minute.
func (p *pool) slot(x int64) *slot {
	s := &p.slots[mod(x)]
	if s.minute != x {
		*s = slot{minute: x}
	}
	return s
}

func minuteOf(t time.Time) int64 { return t.Unix() / 60 }

func mod(x int64) int { return int(((x % minutes) + minutes) % minutes) }

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
