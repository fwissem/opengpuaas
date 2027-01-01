package billing

import (
	"maps"
	"slices"
	"time"
)

// Priced tells whether an hour has a price. A price of 0 is one, as is what is
// left of 100 % off: free is written, a missing price is unknown.
type Priced struct {
	Now bool
	// Unread: it has none because the currency of the price is not known yet.
	Unread bool
	// Changes is when Now turns by the prices known now; zero: never.
	Changes time.Time
}

// Priced tells whether the bill of h, held at level, has a price for the
// instant at. It is the bill's own calculation (forLevels, At): what is not
// settled, as a price by one of two clocks only, is no price here either.
func (t *Tariff) Priced(h Holding, level string, at time.Time) Priced {
	return t.PricedAt(h, level, at)[0]
}

// PricedAt is Priced at each of the instants at: the list for h is made once,
// and for that level only, which is the work when there are many prices.
func (t *Tariff) PricedAt(h Holding, level string, at ...time.Time) []Priced {
	one := t.For(h, level)
	out := make([]Priced, 0, len(at))
	for _, instant := range at {
		out = append(out, t.pricedBy(one, h, level, instant))
	}
	return out
}

// pricedBy is Priced with one, the list of t for h.
func (t *Tariff) pricedBy(one *Tariff, h Holding, level string, at time.Time) Priced {
	var p Priced
	w, next := one.At(at, Attrs{Level: level})
	p.Now = hourly(h, w) != nil
	p.Unread = !p.Now && t.unreadFor(h, at)
	for !next.IsZero() {
		at := next
		if w, next = one.At(at, Attrs{Level: level}); (hourly(h, w) != nil) != p.Now {
			p.Changes = at
			break
		}
	}
	return p
}

// UnreadWithin tells whether, from from to to, a price of h is in force whose
// currency is not known yet. Until it is, an hour has no price or the lower one
// before (settled); then it counts in full: what h costs cannot be said.
func (t *Tariff) UnreadWithin(h Holding, from, to time.Time) bool {
	for at := from; ; {
		if t.unreadFor(h, at) {
			return true
		}
		if _, at = t.At(at, Attrs{}); at.IsZero() || !at.Before(to) {
			return false
		}
	}
}

// Levels are those that may pay another price than the rest by either clock,
// and "", which stands for the rest.
func (t *Tariff) Levels() []string {
	levels := map[string]bool{"": true}
	t.nameLevels(levels)
	if t.byServer != nil {
		t.byServer.nameLevels(levels)
	}
	return slices.Sorted(maps.Keys(levels))
}

// LastChange is the last instant after from when a price, or a discount of the
// team of a, takes effect by either clock, as far as is known now; from itself
// when there is none.
func (t *Tariff) LastChange(from time.Time, a Attrs) time.Time {
	for {
		_, next := t.At(from, a)
		if next.IsZero() {
			return from
		}
		from = next
	}
}

// unreadFor tells whether, by either clock, the price in force at the instant at
// would price h, and only its currency is missing.
func (t *Tariff) unreadFor(h Holding, at time.Time) bool {
	var in tariffPrice
	for _, p := range t.prices {
		if p.From.After(at) {
			break
		}
		in = p
	}
	return in.unread && hourly(h, in.Weights) != nil || t.byServer != nil && t.byServer.unreadFor(h, at)
}
