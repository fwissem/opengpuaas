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
// took or takes effect (zero in the spec). unread: what it is stored as was not
// all known (applyDated).
type datedEntry[T any] struct {
	from, effective time.Time
	unread          bool
	value           T
}

// frozen tells whether an entry dated from, stored as effective, no longer follows
// the spec at now. Effective later than its date it was a first sighting, which
// happened even if this clock is behind the one that stored it.
func frozen(from, effective, now time.Time) bool {
	return !effective.After(now) || effective.After(toSecond(from))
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
// (nil: new or edited); false: not all of it is known, the entry is unread and
// waits counts it. It is frozen on its date like any other; when it is in force
// and all is known, one of the same date that is not unread follows it.
func applyDated[T any](spec, stored []datedEntry[T], now time.Time, same func(a, b T) bool,
	take func(value T, seen *T) (T, bool)) (out []datedEntry[T], edited bool, waits int) {
	now = toSecond(now)
	onDate := func(list []datedEntry[T], from time.Time) int {
		return slices.IndexFunc(list, func(d datedEntry[T]) bool { return toSecond(d.from).Equal(toSecond(from)) })
	}
	byTime := func(a, b datedEntry[T]) int { return cmp.Or(a.effective.Compare(b.effective), a.from.Compare(b.from)) }
	for _, a := range stored {
		if frozen(a.from, a.effective, now) {
			out = append(out, a)
		} // else not in force yet: it follows the spec below
	}
	first := now // the earliest an entry seen now takes effect
	var inForce datedEntry[T]
	if len(out) > 0 {
		inForce = slices.MaxFunc(out, byTime)
		if after := inForce.effective.Add(time.Second).UTC(); after.After(first) {
			first = after
		}
	}
	superseded := func(a datedEntry[T]) bool { return onDate(spec, a.from) < 0 && byTime(a, inForce) < 0 }
	followed := func(a datedEntry[T]) bool {
		return a.unread && slices.ContainsFunc(out, func(b datedEntry[T]) bool { return !b.unread && toSecond(b.from).Equal(toSecond(a.from)) })
	}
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
		if i >= 0 && !stored[i].unread && same(stored[i].value, s.value) {
			seen = &stored[i].value
		}
		v, ok := take(s.value, seen)
		if s.value, s.unread = v, !ok; !ok {
			waits++
		}
		out = append(out, s)
	}
	// Unless another entry takes its place right now.
	if inForce.unread && !slices.ContainsFunc(out, func(a datedEntry[T]) bool { return a.effective.Equal(first) }) {
		if v, ok := take(inForce.value, nil); ok {
			out = append(out, datedEntry[T]{from: inForce.from, effective: first, value: v})
		} else {
			waits++
		}
	}
	slices.SortStableFunc(out, byTime)
	excess := len(out) - maxAppliedPricing
	kept := slices.DeleteFunc(slices.Clone(out), func(a datedEntry[T]) bool { // followed reads out
		drop := excess > 0 && (superseded(a) || followed(a))
		if drop {
			excess--
		}
		return drop
	})
	return kept, edited, waits
}
