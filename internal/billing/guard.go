package billing

import (
	"slices"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The guard against hours nobody held (decision 103). An interval's own times
// come from the controller's clock, which can be wrong; the creation of the
// reservation and of its claim, and the writes of the record, are dated by
// the API server. What the first says outside the second is not charged.

// clockMargin is how far the controller's clock may be from the API server's
// before an interval is impossible. Below it nothing is flagged, so that a
// small difference never takes right hours back; at most that long is charged
// too much.
const clockMargin = 5 * time.Minute

// window is the time in which interval i can have been held, by the API
// server's clock: from the later creation, of the reservation or of the
// hold's claim, or the start as the API server dated it (HeldFrom), until the write that showed its hold over. to is zero while
// nothing says it: the reservation goes on with the hold of an interval that
// a change of price or label closed, maybe past that wrong time. A zero from
// is not known.
func (r Record) window(i int) (from, to time.Time) {
	iv := r.Intervals[i]
	from = later(later(r.Created, iv.ClaimCreated), iv.HeldFrom)
	for _, o := range r.Overruns {
		if o.Start.Equal(iv.Start) {
			return from, o.PossibleEnd
		}
	}
	if r.over(i) {
		to = r.Written
	}
	return from, to
}

// over tells whether the hold of interval i has ended: no interval is open,
// or one from i on closed for another reason than a split of a hold that
// goes on. The next hold can be open in the same write (a release or a loss
// written late).
func (r Record) over(i int) bool {
	return r.open() < 0 || slices.ContainsFunc(r.Intervals[i:], func(iv Interval) bool {
		return !iv.Open() && iv.CloseReason != "" && !isSplit(iv.CloseReason) // SplitsExhausted is on an open interval too
	})
}

// isSplit tells whether a change of a hold that goes on closed an interval.
func isSplit(reason v1alpha1.UsageCloseReason) bool {
	switch reason {
	case v1alpha1.UsageCloseTeamChanged, v1alpha1.UsageCloseOrganisationChanged, v1alpha1.UsageCloseLevelChanged,
		v1alpha1.UsageCloseKindChanged, v1alpha1.UsageClosePriceChanged:
		return true
	}
	return false
}

// outside tells whether [start, end) is not within [from, to].
func outside(start, end, from, to time.Time) bool {
	return start.Before(from.Add(-clockMargin)) || !to.IsZero() && end.After(to.Add(clockMargin))
}

// Impossible tells whether an interval of r says more hours than the
// reservation can have held, or has a wrong end: the record's dates are wrong.
func (r Record) Impossible() bool {
	for i, iv := range r.Intervals {
		if from, to := r.window(i); !iv.Open() && (iv.WrongEnd || outside(iv.Start, iv.End, from, to)) {
			return true
		}
	}
	return false
}

// possible is the most of interval i that can have been held within m, end
// being its end or now.
func (r Record) possible(i int, m Month, end time.Time) time.Duration {
	from, to := r.window(i)
	if from.IsZero() {
		from = r.Intervals[i].Start
	}
	switch {
	case !to.IsZero():
	case end.Before(from): // dated wholly before: all of it can have been held after
		to = from.Add(end.Sub(r.Intervals[i].Start))
	default:
		to = end
	}
	if i > 0 { // the hours before belong to that one, at most until its hold was over
		prev := r.Intervals[i-1].End
		if _, over := r.window(i - 1); !isSplit(r.Intervals[i-1].CloseReason) && !over.IsZero() && over.Before(prev) {
			prev = over
		}
		from = later(from, prev)
	}
	return max(clampTime(to, m.Start(), m.End()).Sub(clampTime(from, m.Start(), m.End())), 0)
}

// strayIn tells whether m shows interval i though its own times have no hour
// there. One with a wrong end has none at all: it is in each month it can
// have been held in, or the month of its start when nothing says them. One
// that lies wholly outside its window is in the month it was held in: its own
// times are of another month, where nobody looks for it.
func (r Record) strayIn(i int, m Month) bool {
	iv := r.Intervals[i]
	from, to := r.window(i)
	if iv.WrongEnd {
		return r.possible(i, m, iv.End) > 0 || to.IsZero() && m == MonthOf(iv.Start)
	}
	if iv.Open() || !iv.End.After(iv.Start) || !outside(iv.Start, iv.End, from, to) {
		return false
	}
	switch {
	case iv.End.Before(from):
		return m == MonthOf(from)
	case !to.IsZero() && iv.Start.After(to):
		return m == MonthOf(to)
	}
	return false
}

// keepOverruns adds to r the intervals of stored, the record as the API server
// has it, that end after it was written: the write to come moves that time.
// Only those of a hold that is over: another may really run past the wrong
// time.
func (r *Record) keepOverruns(stored Record) {
	for i, iv := range stored.Intervals {
		_, to := stored.window(i)
		r.keepOverrun(iv, to)
	}
}

// judge keeps the overruns of the hold just closed, when the API server says
// that its end was stored by the time at: the write to come can be days later.
func (r *Record) judge(at time.Time) {
	last := len(r.Intervals) - 1
	for _, iv := range r.Intervals[r.firstOf(last):] {
		r.keepOverrun(iv, toSecond(at))
	}
}

// keepOverrun adds iv to the overruns when it cannot have run to its end, and
// to at most; a zero to is not known.
func (r *Record) keepOverrun(iv Interval, to time.Time) {
	if to.IsZero() || !iv.WrongEnd && !iv.End.After(to.Add(clockMargin)) ||
		slices.ContainsFunc(r.Overruns, func(o Overrun) bool { return o.Start.Equal(iv.Start) }) {
		return
	}
	r.Overruns = append(slices.Clone(r.Overruns), Overrun{Start: iv.Start, PossibleEnd: to})
}

// lastSeen is the latest of the ends of the record's intervals and its last
// write: what the retention counts from.
func (r Record) lastSeen() time.Time {
	last := r.Written
	for _, iv := range r.Intervals {
		last = later(last, iv.End)
	}
	return last
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
