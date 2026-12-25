package billing

import (
	"slices"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Tariff is what the hours of a pool cost over time: its prices as the
// controller applied them, the superseded ones included, oldest first and to
// the second. The zero value has no price: every hour is unpriced.
type Tariff struct {
	prices []tariffPrice
	// byServer are the prices by the second of two clocks that differed when
	// they were changed: one of the two is right, so an hour costs the lower
	// (forHolding). Nil: there is one list.
	byServer *Tariff
}

// tariffPrice is a price and its factors by level; its Weights have none.
type tariffPrice struct {
	Weights
	unread  bool // its currency was not known (settled)
	factors map[string]Weight
	// levels are the weights of each level that the lists by two clocks name,
	// in place of a factor (forHolding).
	levels map[string]Weights
}

// of are the weights of p for a level. A factor of 1 is none, as it is
// stored.
func (p tariffPrice) of(level string) Weights {
	if w, ok := p.levels[level]; ok {
		return w
	}
	w := p.Weights
	if f, ok := p.factors[level]; ok && f != weightScale {
		w.Factor = &f
	}
	return w
}

// NewTariff is the tariff of a pool's status.appliedPricing. Of two prices
// effective in the same second the later in the list counts.
func NewTariff(applied []v1alpha1.AppliedPriceWeight) *Tariff {
	t := &Tariff{prices: make([]tariffPrice, 0, len(applied))}
	for _, a := range applied {
		p := tariffPrice{unread: a.CurrencyUnread, Weights: Weights{From: toSecond(a.EffectiveFrom.Time), Currency: a.Currency,
			PerGBHour: parsedWeight(a.CostPerGBHour), PerCardHour: parsedWeight(a.CostPerCardHour)}}
		for _, l := range a.LevelFactors {
			if f, err := ParseFactor(l.Factor); err == nil {
				if p.factors == nil {
					p.factors = make(map[string]Weight, len(a.LevelFactors))
				}
				p.factors[l.Level] = f
			}
		}
		t.prices = append(t.prices, p)
	}
	slices.SortStableFunc(t.prices, func(a, b tariffPrice) int { return a.From.Compare(b.From) })
	return t
}

// PoolTariff is the tariff of a pool, by both clocks.
func PoolTariff(pool *v1alpha1.GPUPool) *Tariff {
	t := NewTariff(pool.Status.AppliedPricing)
	if other := pool.Status.PricingByServerClock; other != nil {
		t.byServer = NewTariff(other.Applied)
	}
	return t
}

// settled is the list of t, without that of the other clock, for the holding of
// r at each of levels: a price whose currency was not known counts only where r
// pays less by it than by the price before, both in the currency of that one. So
// nobody pays more than if it had been known, nor than before, within this list: between
// two lists in two currencies the older price counts (forHolding). Without a price
// before the hours stay unpriced. With keep, for that choice, a level that keeps the
// price before keeps its date too.
func (t *Tariff) settled(r Record, levels map[string]bool, keep bool) *Tariff {
	one := &Tariff{prices: make([]tariffPrice, 0, len(t.prices))}
	var before tariffPrice
	for _, p := range t.prices {
		if p.unread {
			both, less := tariffPrice{levels: make(map[string]Weights, len(levels))}, false
			for level := range levels {
				w, was := p.of(level), before.of(level)
				w.Currency = before.Currency
				if r.paysLess(w, was) {
					less = true
				} else if w = was; !keep {
					w.From = p.From
				}
				both.levels[level] = w
			}
			if !less {
				continue
			}
			both.Weights = both.levels[""]
			both.Weights.From = p.From // from when on it is this one
			p = both
		}
		one.prices = append(one.prices, p)
		before = p
	}
	return one
}

// nameLevels adds the levels that the prices of t have a factor for.
func (t *Tariff) nameLevels(levels map[string]bool) {
	for _, p := range t.prices {
		for level := range p.factors {
			levels[level] = true
		}
	}
}

// forHolding is t as one list for the holding of r: from each date of either
// list the price by which it pays less (settled), at each level. No price is the least; of
// two currencies, which cannot be compared, the older price stays.
func (t *Tariff) forHolding(r Record) *Tariff {
	if t == nil {
		return t
	}
	byServer := t.byServer
	levels := map[string]bool{"": true} // one without a factor
	t.nameLevels(levels)
	if byServer == nil {
		return t.settled(r, levels, false)
	}
	byServer.nameLevels(levels)
	t, byServer = t.settled(r, levels, true), byServer.settled(r, levels, true)
	one := &Tariff{}
	var dates []time.Time
	for _, p := range slices.Concat(t.prices, byServer.prices) {
		dates = append(dates, p.From)
	}
	slices.SortFunc(dates, time.Time.Compare)
	for _, at := range slices.CompactFunc(dates, time.Time.Equal) {
		p := tariffPrice{levels: map[string]Weights{}}
		for level := range levels {
			w, _ := t.At(at, Attrs{Level: level})
			if other, _ := byServer.At(at, Attrs{Level: level}); r.paysLess(other, w) {
				w = other
			}
			if !w.From.IsZero() { // no price by one of them yet
				w.From = at
				p.levels[level] = w
			}
		}
		if p.Weights = p.levels[""]; !p.From.IsZero() {
			one.prices = append(one.prices, p)
		}
	}
	return one
}

// paysLess tells whether the holding of r pays less at a than at b.
func (r Record) paysLess(a, b Weights) bool {
	x, y := cost(r, Interval{Attrs: Attrs{Weights: a}}, 3600), cost(r, Interval{Attrs: Attrs{Weights: b}}, 3600)
	switch {
	case x == nil || y == nil:
		return a.From.IsZero() || x == nil && !b.From.IsZero()
	case a.Currency != b.Currency && x.Sign() != 0 && y.Sign() != 0:
		return a.From.Before(b.From)
	}
	return x.Cmp(y) < 0
}

// InForce is when the latest price in force at the instant at, by either
// clock, took effect.
func (t *Tariff) InForce(at time.Time) time.Time {
	w, _ := t.At(at, Attrs{})
	if t.byServer == nil {
		return w.From
	}
	return later(w.From, t.byServer.InForce(at))
}

// At is the price in force at the instant at for an interval with the
// attributes a (none: unpriced) and when the next one takes effect (zero:
// none is known).
func (t *Tariff) At(at time.Time, a Attrs) (w Weights, next time.Time) {
	for _, p := range t.prices {
		if p.From.After(at) {
			next = p.From
			break
		}
		w = p.of(a.Level)
	}
	if t.byServer != nil { // a date by either clock is one to look at
		if _, n := t.byServer.At(at, a); next.IsZero() || !n.IsZero() && n.Before(next) {
			next = n
		}
	}
	return w, next
}

// changesAfter are the prices that took effect after the one of an interval
// with the attributes a and before to, in time order, as changes of it. The
// price it has is never looked up again at its start: that would price again
// hours already counted. Each takes the factor of the level the interval has
// by then.
func (t *Tariff) changesAfter(a Attrs, to time.Time) []change {
	var changes []change
	for _, p := range t.prices {
		if p.From.After(a.Weights.From) && p.From.Before(to) {
			changes = append(changes, change{at: p.From, reason: v1alpha1.UsageClosePriceChanged,
				apply: func(a *Attrs) { a.Weights = p.of(a.Level) }})
		}
	}
	return changes
}

// parsedWeight is a weight of the CRD's pattern, nil when absent.
func parsedWeight(s string) *Weight {
	if w, err := ParseWeight(s); err == nil {
		return &w
	}
	return nil
}
