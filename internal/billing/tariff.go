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

// tariffPrice is a price; unread: its currency was not known (settled).
type tariffPrice struct {
	Weights
	unread bool
}

// NewTariff is the tariff of a pool's status.appliedPricing. Of two prices
// effective in the same second the later in the list counts.
func NewTariff(applied []v1alpha1.AppliedPriceWeight) *Tariff {
	t := &Tariff{prices: make([]tariffPrice, 0, len(applied))}
	for _, a := range applied {
		t.prices = append(t.prices, tariffPrice{unread: a.CurrencyUnread, Weights: Weights{From: toSecond(a.EffectiveFrom.Time), Currency: a.Currency,
			PerGBHour: parsedWeight(a.CostPerGBHour), PerCardHour: parsedWeight(a.CostPerCardHour)}})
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
// r: a price whose currency was not known counts only where r pays less by it
// than by the price before, both in the currency of that one. So nobody pays
// more than if it had been known, nor than before; without a price before the
// hours stay unpriced.
func (t *Tariff) settled(r Record) *Tariff {
	one := &Tariff{prices: make([]tariffPrice, 0, len(t.prices))}
	var before Weights
	for _, p := range t.prices {
		if p.unread {
			p.unread, p.Currency = false, before.Currency
			if !r.paysLess(p.Weights, before) {
				continue
			}
		}
		one.prices = append(one.prices, p)
		before = p.Weights
	}
	return one
}

// forHolding is t as one list for the holding of r: from each date of either
// list the price by which it pays less (settled). No price is the least; of
// two currencies, which cannot be compared, the older price stays.
func (t *Tariff) forHolding(r Record) *Tariff {
	if t == nil {
		return t
	}
	byServer := t.byServer
	t = t.settled(r)
	if byServer == nil {
		return t
	}
	byServer = byServer.settled(r)
	one := &Tariff{}
	dates := make([]time.Time, 0, len(t.prices)+len(byServer.prices))
	for _, p := range slices.Concat(t.prices, byServer.prices) {
		dates = append(dates, p.From)
	}
	slices.SortFunc(dates, time.Time.Compare)
	for _, at := range slices.CompactFunc(dates, time.Time.Equal) {
		w, _ := t.At(at)
		if other, _ := byServer.At(at); r.paysLess(other, w) {
			w = other
		}
		if !w.From.IsZero() { // no price by one of them yet
			w.From = at
			one.prices = append(one.prices, tariffPrice{Weights: w})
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
	w, _ := t.At(at)
	if t.byServer == nil {
		return w.From
	}
	return later(w.From, t.byServer.InForce(at))
}

// At is the price in force at the instant at (none: unpriced) and when the
// next one takes effect (zero: none is known).
func (t *Tariff) At(at time.Time) (w Weights, next time.Time) {
	for _, p := range t.prices {
		if p.From.After(at) {
			next = p.From
			break
		}
		w = p.Weights
	}
	if t.byServer != nil { // a date by either clock is one to look at
		if _, n := t.byServer.At(at); next.IsZero() || !n.IsZero() && n.Before(next) {
			next = n
		}
	}
	return w, next
}

// After are the prices that took effect after w did and before to, in time
// order. Of an interval still open, w is the price it has, never one looked
// up again at its start: that would price again hours already counted.
func (t *Tariff) After(w Weights, to time.Time) []Weights {
	var later []Weights
	for _, p := range t.prices {
		if p.From.After(w.From) && p.From.Before(to) {
			later = append(later, p.Weights)
		}
	}
	return later
}

// parsedWeight is a weight of the CRD's pattern, nil when absent.
func parsedWeight(s string) *Weight {
	if w, err := ParseWeight(s); err == nil {
		return &w
	}
	return nil
}
