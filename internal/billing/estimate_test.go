package billing

import (
	"math/big"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// estimateCase is what a period costs before it is held.
type estimateCase struct {
	ID              string
	MemoryBytes     int64
	Cards           int32
	Start, End      time.Time
	Pricing         []casePrice
	DiscountPercent string
	Expected        struct {
		Export, Screen     string
		NamesPriceChangeAt []time.Time
	}
}

// TestEstimateCases: the reviewed estimates.
func TestEstimateCases(t *testing.T) {
	cases := readCases(t).Estimates
	if len(cases) == 0 {
		t.Fatal("no case")
	}
	for _, c := range cases {
		t.Run(c.ID, func(t *testing.T) {
			tariff := NewTariff(appliedOf(c.Pricing))
			if c.DiscountPercent != "" {
				tariff.SetDiscounts("red", time.Time{}, []v1alpha1.AppliedTeamDiscount{off(c.DiscountPercent, c.Start.Add(-time.Hour))})
			}
			got := tariff.Estimate(Holding{Memory: c.MemoryBytes, Cards: c.Cards}, redAttrs(), c.Start, c.End)
			if a := got.Amounts["EUR"]; len(got.Amounts) != 1 || decimal(a) != c.Expected.Export || Cents(a) != c.Expected.Screen || got.Unpriced != 0 {
				t.Errorf("%v and %s unpriced, want %+v", got.Amounts, got.Unpriced, c.Expected)
			}
			if !slices.EqualFunc(got.Changes, c.Expected.NamesPriceChangeAt, time.Time.Equal) {
				t.Errorf("changes %v, want %v", got.Changes, c.Expected.NamesPriceChangeAt)
			}
		})
	}
}

// TestEstimate: two currencies are two amounts, hours without a price are
// told apart, and a change is named only when an hour of this holding costs
// something else after it.
func TestEstimate(t *testing.T) {
	h := discountHour
	ten := Holding{Memory: 10 * gi}
	prices := func(ps ...v1alpha1.AppliedPriceWeight) *Tariff { return NewTariff(ps) }
	card := applied("1", h(2))
	card.CostPerCardHour = "7"
	discounted := prices(eur("1", h(-1)), eur("2", h(2)))
	discounted.SetDiscounts("red", time.Time{}, []v1alpha1.AppliedTeamDiscount{off("0", h(-1)), off("50", h(2)), off("100", h(3))})
	for _, tc := range []struct {
		name     string
		tariff   *Tariff
		holding  Holding
		attrs    Attrs
		from, to float64
		want     map[string]string
		unpriced time.Duration
		changes  []float64
	}{
		{"no price", prices(), ten, redAttrs(), 0, 4, map[string]string{}, 4 * time.Hour, nil},
		{"a first price inside", prices(eur("1", h(1))), ten, redAttrs(), 0, 4, map[string]string{"EUR": "30"}, time.Hour, nil},
		{"another currency inside", prices(eur("1", h(-1)), in("USD", "1", h(3))), ten, redAttrs(), 0, 4, map[string]string{"EUR": "30", "USD": "10"}, 0, []float64{3}},
		{"cost units, then money", prices(applied("1", h(-1)), eur("1", h(3))), ten, redAttrs(), 0, 4, map[string]string{"": "30", "EUR": "10"}, 0, []float64{3}},
		{"the same price again", prices(eur("1", h(-1)), eur("1.0", h(2))), ten, redAttrs(), 0, 4, map[string]string{"EUR": "40"}, 0, nil},
		{"a new card price is nothing to a slice", prices(applied("1", h(-1)), card), ten, redAttrs(), 0, 4, map[string]string{"": "40"}, 0, nil},
		{"a new card price for two cards", prices(applied("1", h(-1)), card), Holding{Memory: 10 * gi, Cards: 2}, redAttrs(), 0, 4, map[string]string{"": "48"}, 0, []float64{2}},
		{"a price and a discount that cancel out, then free", discounted, ten, redAttrs(), 0, 4, map[string]string{"EUR": "30"}, 0, []float64{3}},
		{"another team has no discount", discounted, ten, teamAttrs("blue"), 0, 4, map[string]string{"EUR": "60"}, 0, []float64{2}},
		{"a free level", prices(withFactor(eur("1", h(-1)), "trial", "0")), ten, levelAttrs("trial"), 0, 4, map[string]string{"EUR": "0"}, 0, nil},
		{"nothing to hold", prices(eur("1", h(-1))), ten, redAttrs(), 4, 4, map[string]string{}, 0, nil},
		{"an end before the start", prices(eur("1", h(-1))), ten, redAttrs(), 4, 2, map[string]string{}, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.tariff.Estimate(tc.holding, tc.attrs, h(tc.from), h(tc.to))
			want := map[string]*big.Rat{}
			for c, v := range tc.want {
				want[c] = rat(t, v)
			}
			var changes []time.Time
			for _, c := range tc.changes {
				changes = append(changes, h(c))
			}
			if !sameAmounts(got.Amounts, want) || got.Unpriced != tc.unpriced || !slices.EqualFunc(got.Changes, changes, time.Time.Equal) {
				t.Errorf("%v, %s unpriced, changes %v; want %v, %s, %v", got.Amounts, got.Unpriced, got.Changes, want, tc.unpriced, changes)
			}
		})
	}
	// A Lifetime has no total: a day at the price in force now, whatever comes.
	day := prices(eur("0.1", h(-1)), eur("9", h(1))).Day(ten, redAttrs(), h(0))
	if !sameAmounts(day.Amounts, map[string]*big.Rat{"EUR": rat(t, "24")}) || day.Unpriced != 0 {
		t.Errorf("a day: %+v, want 24 EUR", day)
	}
	if day := prices().Day(ten, redAttrs(), h(0)); len(day.Amounts) != 0 || day.Unpriced != 24*time.Hour {
		t.Errorf("a day without a price: %+v", day)
	}
	// Prices by two clocks: the lower of the two, as the bill.
	pool := &v1alpha1.GPUPool{Status: v1alpha1.GPUPoolStatus{AppliedPricing: []v1alpha1.AppliedPriceWeight{eur("5", h(-1))},
		PricingByServerClock: &v1alpha1.PricingByClock{Applied: []v1alpha1.AppliedPriceWeight{eur("1", h(-1)), eur("9", h(2))}}}}
	got := PoolTariff(pool).Estimate(ten, redAttrs(), h(0), h(4))
	if !sameAmounts(got.Amounts, map[string]*big.Rat{"EUR": rat(t, "120")}) || !slices.EqualFunc(got.Changes, []time.Time{h(2)}, time.Time.Equal) {
		t.Errorf("two lists: %+v, want 120 EUR and a change at 2", got)
	}
	if day := PoolTariff(pool).Day(ten, redAttrs(), h(0)); !sameAmounts(day.Amounts, map[string]*big.Rat{"EUR": rat(t, "240")}) {
		t.Errorf("a day by two lists: %+v, want 240 EUR", day)
	}
}

// TestEstimateIsTheBill: in random worlds the estimate of a period is what
// the bill of the same hold says, labels unchanged.
func TestEstimateIsTheBill(t *testing.T) {
	for seed := range uint64(1000) {
		w := randomPriceWorld(rand.New(rand.NewPCG(seed, 2))) //nolint:gosec // G404: a reproducible test world, no secret
		w.holds = [][2]int{{2, 20}}
		for i := range w.levels {
			w.levels[i], w.teams[i] = w.levels[0], w.teams[0]
		}
		o := w.observe(w.end, nil)
		got := o.Tariff.Estimate(Holding{Memory: newRecord().Memory}, o.Attrs, w.hour(2), w.hour(20))
		if want, free := reported(w.record(t), w.hour(w.end)); !sameAmounts(got.Amounts, want) || got.Unpriced != free {
			t.Fatalf("seed %d: estimate %v with %s unpriced, bill %v with %s", seed, got.Amounts, got.Unpriced, want, free)
		}
	}
}

// TestCostSoFar: what a reservation has cost, up to now.
func TestCostSoFar(t *testing.T) {
	h := discountHour
	open := func(team string, start float64, currency string) Interval {
		a := teamAttrs(team)
		a.Weights = Weights{PerGBHour: weight(t, "1"), From: h(-1), Currency: currency}
		return Interval{Attrs: a, Start: h(start)}
	}
	closed := func(iv Interval, end float64, reason v1alpha1.UsageCloseReason) Interval {
		iv.End, iv.CloseReason = h(end), reason
		return iv
	}
	record := func(ivs ...Interval) Record {
		r := newRecord()
		r.Memory, r.Intervals = 10*gi, ivs
		r.Created, r.Written = h(-1), h(100)
		return r
	}
	half := Percent(wholePercent / 2)
	red := closed(open("red", 0, "EUR"), 2, v1alpha1.UsageCloseTeamChanged)
	red.Weights.Discount, red.Weights.DiscountFrom = &half, h(-1)
	unpriced := closed(open("blue", 0, "EUR"), 1, v1alpha1.UsageClosePriceChanged)
	unpriced.Weights = Weights{}
	late := closed(open("blue", 2, "EUR"), 40, v1alpha1.UsageCloseAllocationLost)
	flagged := record(open("blue", 0, "EUR"), late)
	flagged.Intervals[0] = closed(flagged.Intervals[0], 2, v1alpha1.UsageClosePriceChanged)
	flagged.Written = h(3)
	early := record(open("blue", 0, "EUR")) // still running, dated before the reservation was made
	early.Created = h(1)
	ahead := record(closed(open("blue", 24*40, "EUR"), 24*40+1, v1alpha1.UsageCloseReleased)) // the clock was 40 days ahead
	ahead.Written = h(1)
	undated := record(open("blue", 0, "EUR"))
	undated.Intervals[0].Undated = true
	moved := record(red, open("blue", 2, "EUR")) // the first team's hours cannot be right
	moved.Overruns = []Overrun{{Start: h(0), PossibleEnd: h(0.5)}}
	for _, tc := range []struct {
		name     string
		r        Record
		team     string
		want     map[string]string
		unpriced time.Duration
		since    float64 // -1: from the start
		aside    bool
	}{
		{"no record yet", record(), "blue", map[string]string{}, 0, -1, false},
		{"open, up to now", record(open("blue", 0, "EUR")), "blue", map[string]string{"EUR": "40"}, 0, -1, false},
		{"two units", record(closed(open("blue", 0, ""), 1, v1alpha1.UsageClosePriceChanged), open("blue", 1, "EUR")), "blue",
			map[string]string{"": "10", "EUR": "30"}, 0, -1, false},
		{"hours without a price", record(unpriced, open("blue", 1, "EUR")), "blue", map[string]string{"EUR": "30"}, time.Hour, -1, false},
		{"the old team's hours are not the new one's", record(red, open("blue", 2, "EUR")), "blue", map[string]string{"EUR": "20"}, 0, 2, false},
		{"a move the record does not show yet", record(red, open("blue", 2, "EUR")), "green", map[string]string{}, 0, 4, false},
		{"back in its first team: from the return", record(red, closed(open("blue", 2, "EUR"), 3, v1alpha1.UsageCloseTeamChanged), open("red", 3, "EUR")), "red",
			map[string]string{"EUR": "10"}, 0, 3, false},
		{"hours set aside", flagged, "blue", map[string]string{"EUR": "20"}, 0, -1, true},
		{"hours set aside while it runs", early, "blue", map[string]string{"EUR": "0"}, 0, -1, true},
		{"no known time, still running", undated, "blue", map[string]string{"EUR": "0"}, 0, -1, true},
		{"hours set aside, dated in a month to come", ahead, "blue", map[string]string{}, 0, -1, true},
		{"the old team's hours set aside are not told", moved, "blue", map[string]string{"EUR": "20"}, 0, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := map[string]*big.Rat{}
			for c, v := range tc.want {
				want[c] = rat(t, v)
			}
			var since time.Time
			if tc.since >= 0 {
				since = h(tc.since)
			}
			got := CostSoFar(tc.r, tc.team, h(4))
			if !sameAmounts(got.Amounts, want) || got.Unpriced != tc.unpriced || !got.Since.Equal(since) || got.SetAside != tc.aside {
				t.Errorf("%v, %s unpriced since %s, set aside %v; want %v, %s, %s, %v", got.Amounts, got.Unpriced, got.Since, got.SetAside,
					want, tc.unpriced, since, tc.aside)
			}
		})
	}
}

// TestCostSoFarIsTheReport: over a month's end, whatever the world, the cost
// so far of a reservation that never moved is the sum of its reports.
func TestCostSoFarIsTheReport(t *testing.T) {
	for seed := range uint64(500) {
		w := randomPriceWorld(rand.New(rand.NewPCG(seed, 3))) //nolint:gosec // G404: a reproducible test world, no secret
		for i := range w.teams {
			w.teams[i] = "red"
		}
		r := w.record(t)
		for i := range r.Intervals { // over the end of the year
			r.Intervals[i].Start, r.Intervals[i].End = r.Intervals[i].Start.Add(28*24*time.Hour), r.Intervals[i].End.Add(28*24*time.Hour)
		}
		now := w.hour(28*24 + w.end)
		got := CostSoFar(r, "red", now)
		if want, free := reported(r, now); !sameAmounts(got.Amounts, want) || got.Unpriced != free || !got.Since.IsZero() {
			t.Fatalf("seed %d: %v with %s unpriced since %s, reports %v with %s", seed, got.Amounts, got.Unpriced, got.Since, want, free)
		}
	}
}
