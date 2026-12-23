package billing

import (
	"math/big"
	"slices"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Tariff is what the hours of a pool cost over time: its prices as the
// controller applied them, the superseded ones included, oldest first and to
// the second. The zero value has no price: every hour is unpriced.
type Tariff struct {
	prices []tariffPrice
}

// tariffPrice is a price and its factors by level; its Weights have none.
type tariffPrice struct {
	Weights
	factors map[string]Weight
}

// of are the weights of p for a level. A factor of 1 is none, as it is
// stored.
func (p tariffPrice) of(level string) Weights {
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
		p := tariffPrice{Weights: Weights{From: toSecond(a.EffectiveFrom.Time), Currency: a.Currency,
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

// At is the price in force at the instant at for an interval with the
// attributes a (none: unpriced) and when the next one takes effect (zero:
// none is known).
func (t *Tariff) At(at time.Time, a Attrs) (w Weights, next time.Time) {
	for _, p := range t.prices {
		if p.From.After(at) {
			return w, p.From
		}
		w = p.of(a.Level)
	}
	return w, time.Time{}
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

// Dearer tells whether some holding would pay more by a than by b, applied
// prices of one pool, at some level; the zero value is no price. Two currencies
// cannot be compared: then it is, unless a is free.
func Dearer(a, b v1alpha1.AppliedPriceWeight) bool {
	priceOf := func(p v1alpha1.AppliedPriceWeight) tariffPrice {
		return NewTariff([]v1alpha1.AppliedPriceWeight{p}).prices[0]
	}
	x, y := priceOf(a), priceOf(b)
	cost := func(w Weights, list *Weight) *big.Rat {
		if list == nil {
			return new(big.Rat)
		}
		return w.effective(list.rat())
	}
	levels := []string{""} // one without a factor
	for _, f := range slices.Concat(a.LevelFactors, b.LevelFactors) {
		levels = append(levels, f.Level)
	}
	return slices.ContainsFunc(levels, func(level string) bool {
		more, had := x.of(level), y.of(level)
		if a.Currency != b.Currency {
			had = Weights{}
		}
		return cost(more, more.PerGBHour).Cmp(cost(had, had.PerGBHour)) > 0 || cost(more, more.PerCardHour).Cmp(cost(had, had.PerCardHour)) > 0
	})
}
