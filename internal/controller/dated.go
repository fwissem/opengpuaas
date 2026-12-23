package controller

import (
	"cmp"
	"slices"
	"time"
)

// maxAppliedPricing bounds status.appliedPricing and status.appliedDiscounts
// (the CRDs' MaxItems).
const maxAppliedPricing = 64

// datedEntry is an entry of a list of the spec that counts from a date, or the
// controller's copy of one in the status: from is its date, effective when it
// took or takes effect (zero in the spec).
type datedEntry[T any] struct {
	from, effective time.Time
	value           T
}

// applyDated is the list of the status after the one of the spec was seen at
// now: the prices of a pool, the discounts of a team. An entry is effective
// from the later of its date and the time it is first seen here, so that a
// change never rewrites the past, and always after the last entry applied,
// whatever this clock says. Until then an edit or a removal applies to it;
// from then on it is frozen: an edit is ignored, as is the removal of the
// entry in force, and edited is true. An entry superseded since stays too:
// an hour of its time may still be written late (an outage of the controller
// or of the billing store). When the list is full the superseded entries no
// longer in the spec go, the oldest first; an entry still in the spec is
// never dropped, so it never comes back as a first sighting. Dates are
// compared to the second, as the status stores them.
//
// same tells whether two entries of one date say the same. take is what an
// entry not frozen is stored as, given the stored one that says the same
// (nil: new or edited); false: not now, and waits counts it. The stored entry
// that an edit replaces then stays, unless it is dearer (withoutDearer).
func applyDated[T any](spec, stored []datedEntry[T], now time.Time, same, dearer func(a, b T) bool,
	take func(value T, seen *T) (T, bool)) (out []datedEntry[T], edited bool, waits int) {
	now = toSecond(now)
	onDate := func(list []datedEntry[T], from time.Time) int {
		return slices.IndexFunc(list, func(d datedEntry[T]) bool { return toSecond(d.from).Equal(toSecond(from)) })
	}
	byTime := func(a, b datedEntry[T]) int { return cmp.Or(a.effective.Compare(b.effective), a.from.Compare(b.from)) }
	for _, a := range stored {
		// Effective later than its date: a first sighting, which happened
		// even if this clock is behind the one that stored it.
		if !a.effective.After(now) || a.effective.After(toSecond(a.from)) {
			out = append(out, a)
		} // else not in force yet: it follows the spec below
	}
	var replaced []datedEntry[T] // by an edit that waits
	first := now                 // the earliest an entry seen now takes effect
	var inForce datedEntry[T]
	if len(out) > 0 {
		inForce = slices.MaxFunc(out, byTime)
		if after := inForce.effective.Add(time.Second).UTC(); after.After(first) {
			first = after
		}
	}
	superseded := func(a datedEntry[T]) bool { return onDate(spec, a.from) < 0 && byTime(a, inForce) < 0 }
	for _, a := range out {
		if j := onDate(spec, a.from); j >= 0 {
			edited = edited || !same(spec[j].value, a.value)
		} else {
			edited = edited || !superseded(a)
		}
	}
	for _, s := range spec {
		if onDate(out, s.from) >= 0 {
			continue
		}
		s.from = toSecond(s.from)
		s.effective = s.from
		if s.effective.Before(first) {
			s.effective = first
		}
		var seen *T
		i := onDate(stored, s.from)
		if i >= 0 && same(stored[i].value, s.value) {
			seen = &stored[i].value
		}
		v, ok := take(s.value, seen)
		if !ok {
			waits++
			if i >= 0 {
				replaced = append(replaced, stored[i])
			}
			continue
		}
		s.value = v
		out = append(out, s)
	}
	out = append(out, replaced...)
	slices.SortStableFunc(out, byTime)
	out = withoutDearer(out, func(a datedEntry[T]) bool { return onDate(replaced, a.from) >= 0 }, dearer)
	excess := len(out) - maxAppliedPricing
	out = slices.DeleteFunc(out, func(a datedEntry[T]) bool {
		drop := excess > 0 && superseded(a)
		if drop {
			excess--
		}
		return drop
	})
	return out, edited, waits
}

// heldBack is what applies of stored while a change of the spec waits: all but
// each entry announced for later than come that the spec no longer has so and
// that is dearer than the one before. So nobody pays more than before the
// change, nor than after it. left tells that one the spec no longer has stays.
func heldBack[T any](spec, stored []datedEntry[T], come time.Time, same, dearer func(a, b T) bool) (held []datedEntry[T], left bool) {
	takenBack := func(a datedEntry[T]) bool {
		return a.effective.After(come) && !slices.ContainsFunc(spec, func(s datedEntry[T]) bool {
			return toSecond(s.from).Equal(toSecond(a.from)) && same(s.value, a.value)
		})
	}
	held = withoutDearer(stored, takenBack, dearer)
	return held, slices.ContainsFunc(held, takenBack)
}

// withoutDearer is list, in time order, less the entries of which takenBack is
// true and by which somebody would pay more than by the one before; the zero
// value of T is none before.
func withoutDearer[T any](list []datedEntry[T], takenBack func(datedEntry[T]) bool, dearer func(a, b T) bool) []datedEntry[T] {
	var out []datedEntry[T]
	for _, a := range list {
		var before T
		if n := len(out); n > 0 {
			before = out[n-1].value
		}
		if !takenBack(a) || !dearer(a.value, before) {
			out = append(out, a)
		}
	}
	return out
}
