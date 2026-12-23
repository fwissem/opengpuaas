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
	prices []Weights
}

// NewTariff is the tariff of a pool's status.appliedPricing. Of two prices
// effective in the same second the later in the list counts.
func NewTariff(applied []v1alpha1.AppliedPriceWeight) *Tariff {
	t := &Tariff{prices: make([]Weights, 0, len(applied))}
	for _, a := range applied {
		t.prices = append(t.prices, Weights{From: toSecond(a.EffectiveFrom.Time), Currency: a.Currency,
			PerGBHour: parsedWeight(a.CostPerGBHour), PerCardHour: parsedWeight(a.CostPerCardHour)})
	}
	slices.SortStableFunc(t.prices, func(a, b Weights) int { return a.From.Compare(b.From) })
	return t
}

// At is the price in force at the instant at (none: unpriced) and when the
// next one takes effect (zero: none is known).
func (t *Tariff) At(at time.Time) (w Weights, next time.Time) {
	for _, p := range t.prices {
		if p.From.After(at) {
			return w, p.From
		}
		w = p
	}
	return w, time.Time{}
}

// After are the prices that took effect after w did and before to, in time
// order. Of an interval still open, w is the price it has, never one looked
// up again at its start: that would price again hours already counted.
func (t *Tariff) After(w Weights, to time.Time) []Weights {
	var later []Weights
	for _, p := range t.prices {
		if p.From.After(w.From) && p.From.Before(to) {
			later = append(later, p)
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

// Dearer tells whether some holding would pay more by a than by b, applied
// prices of one pool; the zero value is no price. Two currencies cannot be
// compared: then it is, unless a is free.
func Dearer(a, b v1alpha1.AppliedPriceWeight) bool {
	more := func(x, y string) bool {
		var had Weight
		if w := parsedWeight(y); w != nil && a.Currency == b.Currency {
			had = *w
		}
		w := parsedWeight(x)
		return w != nil && *w > had
	}
	return more(a.CostPerGBHour, b.CostPerGBHour) || more(a.CostPerCardHour, b.CostPerCardHour)
}
