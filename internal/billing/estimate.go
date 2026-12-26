package billing

import (
	"math/big"
	"slices"
	"time"
)

// Holding is what a reservation holds, or would: Cards is 0 for a slice.
type Holding struct {
	Memory int64 // bytes, those of the cards for whole cards
	Cards  int32
}

// record is one that holds h.
func (h Holding) record() Record { return Record{Memory: h.Memory, Cards: h.Cards} }

// Costs is what hours cost: Amounts by currency, "" being cost units, never
// added up, and Unpriced the time that has no price, which is not a cost of
// 0. No amount and no unpriced time: nothing is held.
type Costs struct {
	Amounts  map[string]*big.Rat
	Unpriced time.Duration
}

// add adds secs of h at w.
func (c *Costs) add(h Holding, w Weights, secs int64) {
	amount := cost(h.record(), Interval{Attrs: Attrs{Weights: w}}, secs)
	if amount == nil {
		c.Unpriced += time.Duration(secs) * time.Second
		return
	}
	if c.Amounts == nil {
		c.Amounts = map[string]*big.Rat{}
	}
	if sum := c.Amounts[w.Currency]; sum != nil {
		amount.Add(amount, sum)
	}
	c.Amounts[w.Currency] = amount
}

// Estimate is what a period to come costs, at the prices and discounts known
// now. Changes are the dates in it from which an hour costs something else,
// or in another currency; not the first price of hours that had none, which
// Unpriced tells.
type Estimate struct {
	Costs
	Changes []time.Time
}

// Estimate is what h costs from from to to, both to the second, when it is
// held all that time with the attributes a: what the bill will say, as long
// as no price, label or discount changes. t must hold the discounts of the
// team (SetTeam): without them it is the full price, and nothing says so.
func (t *Tariff) Estimate(h Holding, a Attrs, from, to time.Time) Estimate {
	t = t.forHolding(h.record())
	var e Estimate
	at, to := toSecond(from), toSecond(to)
	var before Weights
	for at.Before(to) {
		w, next := t.At(at, a)
		until := to
		if !next.IsZero() && next.Before(to) {
			until = next
		}
		was, is := hourly(h, before), hourly(h, w)
		if was != nil && is != nil && (before.Currency != w.Currency || was.Cmp(is) != 0) {
			e.Changes = append(e.Changes, at)
		}
		e.add(h, w, int64(until.Sub(at)/time.Second))
		at, before = until, w
	}
	return e
}

// hourly is what an hour of h costs at w; nil: no price.
func hourly(h Holding, w Weights) *big.Rat {
	return cost(h.record(), Interval{Attrs: Attrs{Weights: w}}, 3600)
}

// Day is what a day of h costs at the price in force at the instant at,
// whatever comes later: a Lifetime has no end to estimate up to. It needs the
// discounts of the team as Estimate does.
func (t *Tariff) Day(h Holding, a Attrs, at time.Time) Costs {
	var c Costs
	w, _ := t.forHolding(h.record()).At(at, a)
	c.add(h, w, 24*3600)
	return c
}

// SoFar is what a reservation has cost.
type SoFar struct {
	Costs
	// Since is when the hours counted start, when hours before it were another
	// team's; zero: they are all counted.
	Since time.Time
	// SetAside: some of the hours cannot be right and are not charged (Row).
	SetAside bool
}

// CostSoFar is what the reservation of r has cost team, the one its namespace
// has now, up to now. Only the hours since the namespace joined the team
// count: with those before, a team could work out what the one before it had
// off. A move that the record does not show yet leaves nothing to count.
func CostSoFar(r Record, team string, now time.Time) SoFar {
	var s SoFar
	first := len(r.Intervals)
	for first > 0 && r.Intervals[first-1].Team == team {
		first--
	}
	if first > 0 {
		s.Since = toSecond(now)
		if first < len(r.Intervals) {
			s.Since = r.Intervals[first].Start
		}
	}
	r.Intervals = slices.Clone(r.Intervals[first:])
	if len(r.Intervals) == 0 {
		return s
	}
	// A closed interval with a wrong date can be in no month from its start to
	// now; one that still runs is told by its row alone. Every amount comes from
	// Rows, which charges no hour that cannot be right.
	s.SetAside = r.Impossible()
	for m := MonthOf(r.Intervals[0].Start); m.Start().Before(now); m = MonthOf(m.End()) {
		for _, row := range Rows([]Record{r}, m, now) {
			s.addRow(row)
			s.SetAside = s.SetAside || row.Impossible
		}
	}
	return s
}

// addRow adds what row is charged.
func (c *Costs) addRow(row Row) {
	c.add(Holding{Memory: row.Memory, Cards: row.Cards}, row.Weights, row.Seconds)
}
