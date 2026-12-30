package billing

import (
	"errors"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Tariff is what the hours of a pool cost over time: its prices as the
// controller applied them, the superseded ones included, oldest first and to
// the second, and what teams have off them. The zero value has no price and
// no discount: every hour is unpriced.
type Tariff struct {
	prices []tariffPrice
	// discounts are those of the teams read (SetDiscounts). Nil: no team is
	// asked for, and none has one.
	discounts map[string][]discount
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

// discount is what a team has off from From.
type discount struct {
	From    time.Time
	Percent Percent
}

// weights are d as an interval keeps it: 0 % is nothing off, since From.
func (d discount) weights() Weights {
	w := Weights{DiscountFrom: d.From}
	if d.Percent != 0 {
		w.Discount = &d.Percent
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

// SetDiscounts gives t the discounts of a team, from the
// status.appliedDiscounts of its GPUTeams: none when it has no GPUTeam. With
// several the smallest percent counts. since is when that set of GPUTeams was
// first known, zero when only one is possible: a date before it counts from
// then, since nothing says what the team had off until then.
func (t *Tariff) SetDiscounts(team string, since time.Time, applied ...[]v1alpha1.AppliedTeamDiscount) {
	if t.discounts == nil {
		t.discounts = map[string][]discount{}
	}
	since = toSecond(since)
	lists := make([][]discount, 0, len(applied))
	var dates []time.Time
	if !since.IsZero() {
		dates = append(dates, since)
	}
	for _, l := range applied {
		var ds []discount
		for _, a := range l {
			p, err := ParsePercent(a.Percent)
			if err != nil {
				continue // the CRD's pattern keeps such a value out
			}
			ds = append(ds, discount{From: toSecond(a.EffectiveFrom.Time), Percent: p})
			if from := ds[len(ds)-1].From; from.After(since) {
				dates = append(dates, from)
			}
		}
		slices.SortStableFunc(ds, func(a, b discount) int { return a.From.Compare(b.From) })
		lists = append(lists, ds)
	}
	slices.SortFunc(dates, time.Time.Compare)
	merged := []discount{}
	for _, at := range slices.CompactFunc(dates, time.Time.Equal) {
		least := Percent(wholePercent)
		for _, ds := range lists {
			d, _ := discountAt(ds, at)
			least = min(least, d.Percent)
		}
		merged = append(merged, discount{From: at, Percent: least})
	}
	t.discounts[team] = merged
}

// ErrTeamUnjudged is a set of GPUTeams of one team that the controller has
// not published yet: which of them counts since when is not known.
var ErrTeamUnjudged = errors.New("which GPUTeams name the team is not published yet")

// OneGPUTeam tells whether at most one GPUTeam can name team: the CRD makes
// the object of a team whose value is a valid name carry that name.
func OneGPUTeam(team string) bool { return len(validation.IsDNS1123Label(team)) == 0 }

// SetTeam is SetDiscounts from the GPUTeams that name team, none or more.
// Where several are possible they count from the time of their condition
// Unique, which has to fit them (ErrTeamUnjudged).
func (t *Tariff) SetTeam(team string, gts []v1alpha1.GPUTeam) error {
	var since time.Time
	lists := make([][]v1alpha1.AppliedTeamDiscount, 0, len(gts))
	for i := range gts {
		if !OneGPUTeam(team) {
			c := meta.FindStatusCondition(gts[i].Status.Conditions, v1alpha1.GPUTeamUnique)
			if c == nil || (c.Status == metav1.ConditionTrue) != (len(gts) == 1) {
				return ErrTeamUnjudged
			}
			since = later(since, c.LastTransitionTime.Time)
		}
		lists = append(lists, largerDiscounts(&gts[i]))
	}
	t.SetDiscounts(team, since, lists...)
	return nil
}

// largerDiscounts are the discounts of a GPUTeam: while its lists by two clocks
// are not the same, from each date of either the larger one, since one of the
// two clocks is right.
func largerDiscounts(gt *v1alpha1.GPUTeam) []v1alpha1.AppliedTeamDiscount {
	node := gt.Status.AppliedDiscounts
	if gt.Status.DiscountsByServerClock == nil {
		return node
	}
	server := gt.Status.DiscountsByServerClock.Applied
	inForce := func(list []v1alpha1.AppliedTeamDiscount, at metav1.Time) (in v1alpha1.AppliedTeamDiscount, off Percent) {
		for _, a := range list { // in time order
			if !at.Before(&a.EffectiveFrom) {
				in = a
				off, _ = ParsePercent(a.Percent)
			}
		}
		return in, off
	}
	var out []v1alpha1.AppliedTeamDiscount
	for _, a := range slices.Concat(node, server) {
		one, off := inForce(node, a.EffectiveFrom)
		if other, more := inForce(server, a.EffectiveFrom); more > off || one.Percent == "" {
			one = other
		}
		one.EffectiveFrom = a.EffectiveFrom
		out = append(out, one)
	}
	return out
}

// knows tells whether t has the discounts of team: set, or none asked for.
func (t *Tariff) knows(team string) bool {
	_, ok := t.discounts[team]
	return ok || t.discounts == nil || team == ""
}

// discountAt is the one of ds, in time order, in force at the instant at,
// zero when none is, and when the next one takes effect (zero: never).
func discountAt(ds []discount, at time.Time) (d discount, next time.Time) {
	for _, x := range ds {
		if x.From.After(at) {
			return d, x.From
		}
		d = x
	}
	return d, time.Time{}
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
	one := &Tariff{prices: make([]tariffPrice, 0, len(t.prices)), discounts: t.discounts}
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
	levels := map[string]bool{"": true} // one without a factor
	t.nameLevels(levels)
	if t.byServer != nil {
		t.byServer.nameLevels(levels)
	}
	return t.forLevels(r, levels)
}

// forLevels is forHolding at each of levels only.
func (t *Tariff) forLevels(r Record, levels map[string]bool) *Tariff {
	byServer := t.byServer
	if byServer == nil {
		return t.settled(r, levels, false)
	}
	t, byServer = t.settled(r, levels, true), byServer.settled(r, levels, true)
	one := &Tariff{discounts: t.discounts}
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

// For is t as the bill of h reads it, for a holder without a level and at each of
// levels: made once, for one who asks for many instants. It knows no other level.
func (t *Tariff) For(h Holding, levels ...string) *Tariff {
	asked := map[string]bool{"": true}
	for _, level := range levels {
		asked[level] = true
	}
	return t.forLevels(h.record(), asked)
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
// attributes a (none: unpriced), less what its team has off, and when the
// next price or discount takes effect (zero: none is known).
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
	d, then := discountAt(t.discounts[a.Team], at)
	if !d.From.IsZero() {
		w.setDiscount(d.weights())
	}
	if next.IsZero() || !then.IsZero() && then.Before(next) {
		next = then
	}
	return w, next
}

// priceChanges are the prices that took effect after the one of an interval
// with the attributes a and before to, in time order, as changes of it. The
// price it has is never looked up again at its start: that would price again
// hours already counted. Each takes the factor of the level the interval has
// by then.
func (t *Tariff) priceChanges(a Attrs, to time.Time) []change {
	var changes []change
	for _, p := range t.prices {
		if p.From.After(a.Weights.From) && p.From.Before(to) {
			changes = append(changes, change{at: p.From, reason: v1alpha1.UsageClosePriceChanged,
				apply: always(func(a *Attrs) { a.Weights.setPrice(p.of(a.Level)) })})
		}
	}
	return changes
}

// discountChanges are the discounts of the team of a, as priceChanges. They
// close an interval for PriceChanged: another reason would tell a user that
// a discount exists. One that leaves the percent as it is changes nothing,
// and neither does one of a team the interval has left by then. One dated in
// the very second of the discount the interval has counts: that of a GPUTeam
// made again in the second it was seen gone, or dated there because the clock
// was set back (takenAt of the publisher).
func (t *Tariff) discountChanges(a Attrs, to time.Time) []change {
	var changes []change
	team := a.Team
	for _, d := range t.discounts[team] {
		if !d.From.Before(a.Weights.DiscountFrom) && d.From.Before(to) {
			changes = append(changes, change{at: d.From, reason: v1alpha1.UsageClosePriceChanged, apply: func(a *Attrs) bool {
				w := d.weights()
				if a.Team != team || samePercent(a.Weights.Discount, w.Discount) {
					return false
				}
				a.Weights.setDiscount(w)
				return true
			}})
		}
	}
	return changes
}

func samePercent(a, b *Percent) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// parsedWeight is a weight of the CRD's pattern, nil when absent.
func parsedWeight(s string) *Weight {
	if w, err := ParseWeight(s); err == nil {
		return &w
	}
	return nil
}
