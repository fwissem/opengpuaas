package billing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// off is a discount in force from from.
func off(percent string, from time.Time) v1alpha1.AppliedTeamDiscount {
	return v1alpha1.AppliedTeamDiscount{TeamDiscount: v1alpha1.TeamDiscount{Percent: percent}, EffectiveFrom: metav1.NewTime(from)}
}

func teamAttrs(team string) Attrs {
	a := redAttrs()
	a.Team = team
	return a
}

// percentText is the discount stored with w; "" for none.
func percentText(w Weights) string {
	if w.Discount == nil {
		return ""
	}
	return w.Discount.String()
}

// TestPercentText: a percent is written as short as it reads back.
func TestPercentText(t *testing.T) {
	for in, want := range map[string]string{"0": "0", "0.00": "0", "0.05": "0.05", "10": "10", "12.5": "12.5", "12.50": "12.5", "100.00": "100", "99.99": "99.99"} {
		p, err := ParsePercent(in)
		if err != nil || p.String() != want {
			t.Errorf("%q reads as %s (%v), want %s", in, p, err, want)
		}
	}
}

// discountWorld is a price of 1 per GB-hour and the discounts of red and
// blue, by hours from t0.
type discountWorld struct {
	red, blue []v1alpha1.AppliedTeamDiscount
	since     time.Time // of red's GPUTeams, when it can have several
}

func discountHour(n float64) time.Time { return t0.Add(time.Duration(n * float64(time.Hour))) }

func (w discountWorld) at(now float64, team string) Observation {
	o := holding(t0, discountHour(now), teamAttrs(team), applied("1", discountHour(-1)))
	o.Tariff.SetDiscounts("red", w.since, w.red)
	o.Tariff.SetDiscounts("blue", time.Time{}, w.blue)
	return o
}

// TestNextDiscounts: what each hour of 20 GB costs at 1 when the discounts,
// the teams and the GPUTeams change, however late it is written. Each step is
// a write; after each the record read back is not written again.
func TestNextDiscounts(t *testing.T) {
	list := func(ds ...v1alpha1.AppliedTeamDiscount) []v1alpha1.AppliedTeamDiscount { return ds }
	h := discountHour
	type step struct {
		now  float64
		team string
		discountWorld
	}
	red50 := discountWorld{red: list(off("50", h(1)))}
	for _, tc := range []struct {
		name  string
		steps []step
		// intervals is "hours percent" of each, the last one closed at the time
		// of the last step.
		intervals []string
		cost      string
	}{
		{"dated discounts passed in one outage", []step{{0, "red", discountWorld{}}, {4, "red", discountWorld{red: list(off("50", h(1)), off("10", h(3)))}}},
			[]string{"1 ", "2 50", "1 10"}, "58"},
		{"a move seen after the old team's discount (H1)", []step{{0, "red", red50}, {3, "blue", red50}, {4, "blue", red50}},
			[]string{"1 ", "2 50", "1 "}, "60"},
		{"a move to a team with a discount of its own", []step{{0, "red", discountWorld{blue: list(off("25", h(-9)))}}, {2, "blue", discountWorld{blue: list(off("25", h(-9)), off("50", h(3)))}},
			{4, "blue", discountWorld{blue: list(off("25", h(-9)), off("50", h(3)))}}}, []string{"2 ", "1 25", "1 50"}, "65"},
		{"both teams change in the second of the move", []step{{0, "red", discountWorld{}},
			{2, "blue", discountWorld{red: list(off("50", h(2))), blue: list(off("10", h(2)))}}, {3, "blue", discountWorld{blue: list(off("10", h(2)))}}},
			[]string{"2 ", "1 10"}, "58"},
		{"the GPUTeam deleted: nothing off from when it is seen (H4)", []step{{0, "red", discountWorld{red: list(off("50", h(-1)))}}, {2, "red", discountWorld{}}, {4, "red", discountWorld{}}},
			[]string{"2 50", "2 "}, "60"},
		{"made again with a discount to come (D2)", []step{{0, "red", discountWorld{red: list(off("50", h(-1)))}},
			{2, "red", discountWorld{red: list(off("20", h(3)))}}, {4, "red", discountWorld{red: list(off("20", h(3)))}}},
			[]string{"2 50", "1 ", "1 20"}, "56"},
		{"made again in the second it was seen gone", []step{{0, "red", discountWorld{red: list(off("50", h(-1)))}}, {2, "red", discountWorld{}},
			{3, "red", discountWorld{red: list(off("20", h(2)))}}, {4, "red", discountWorld{red: list(off("20", h(2)))}}},
			[]string{"2 50", "2 20"}, "52"},
		{"made again in that second, seen at the release", []step{{0, "red", discountWorld{red: list(off("50", h(-1)))}}, {2, "red", discountWorld{}},
			{4, "red", discountWorld{red: list(off("20", h(2)))}}}, []string{"2 50", "2 20"}, "52"},
		{"0 % after a discount keeps its date (D1)", []step{{0, "red", discountWorld{red: list(off("50", h(-1)), off("0", h(1)))}},
			{3, "red", discountWorld{red: list(off("50", h(-1)), off("0", h(1)))}}}, []string{"1 50", "2 "}, "50"},
		{"the same percent again does not split (M9)", []step{{0, "red", discountWorld{red: list(off("50", h(-1)), off("50.00", h(1)), off("10", h(2)))}},
			{3, "red", discountWorld{red: list(off("50", h(-1)), off("50.00", h(1)), off("10", h(2)))}}}, []string{"2 50", "1 10"}, "38"},
		{"a second GPUTeam gone: the first one counts from then, not from its date (L2)", []step{
			{0, "red", discountWorld{since: h(-1), red: list(off("0", h(-1)))}},
			{3, "red", discountWorld{since: h(2), red: list(off("20", h(-9)), off("30", h(1)))}}},
			[]string{"2 ", "1 30"}, "54"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecord()
			var last step
			for _, last = range tc.steps {
				o := last.at(last.now, last.team)
				r, _ = next(t, r, o)
				r = stored(t, r)
				if _, changed := Next(r, o); changed {
					t.Fatalf("hour %g: the record read back is written again: %+v", last.now, r.Intervals)
				}
			}
			end := last.at(last.now, last.team)
			end.Holding, end.Released, end.HeldSince = false, true, end.Now
			r, _ = next(t, r, end)
			var got []string
			for _, iv := range r.Intervals {
				got = append(got, strings.TrimSuffix(iv.End.Sub(iv.Start).String(), "h0m0s")+" "+percentText(iv.Weights))
			}
			if !slices.Equal(got, tc.intervals) {
				t.Errorf("intervals %q, want %q", got, tc.intervals)
			}
			if sum, _ := reported(r, end.Now); !equalRat(sum[""], rat(t, tc.cost)) {
				t.Errorf("cost %v, want %s", sum, tc.cost)
			}
		})
	}
}

// TestDiscountOfHoursWithoutAPrice: a discount splits no hours that have no
// price, since a user would see that something changed; the price that comes
// later still has it.
func TestDiscountOfHoursWithoutAPrice(t *testing.T) {
	h := discountHour
	seen := func(now float64) Observation {
		o := holding(t0, h(now), teamAttrs("red"), applied("1", h(3)))
		o.Tariff.SetDiscounts("red", time.Time{}, []v1alpha1.AppliedTeamDiscount{off("50", h(1)), off("20", h(2))})
		return o
	}
	for name, looks := range map[string][]float64{"seen at each date": {0, 1, 2, 3, 4}, "seen once": {4}, "seen late": {0, 4}} {
		r := newRecord()
		for _, now := range looks {
			r, _ = next(t, r, seen(now))
			r = stored(t, r)
		}
		end := seen(5)
		end.Holding, end.Released, end.HeldSince = false, true, end.Now
		r, _ = next(t, r, end)
		if n := len(r.Intervals); n != 2 || !r.Intervals[0].End.Equal(h(3)) || percentText(r.Intervals[1].Weights) != "20" {
			t.Errorf("%s: %+v, want one split, at the price, then 20 %% off", name, r.Intervals)
		}
		if sum, free := reported(r, end.Now); !equalRat(sum[""], rat(t, "32")) || free != 3*time.Hour {
			t.Errorf("%s: cost %v and %s without a price, want 32 and 3h", name, sum, free)
		}
	}
}

// TestUndatedHoldSplitByADiscount: a discount that starts in the middle of a
// hold whose times are not known splits it, live or at its end; each part keeps
// the mark, so none of it is charged.
func TestUndatedHoldSplitByADiscount(t *testing.T) {
	h := discountHour
	seen := func(now float64) Observation {
		o := holding(t0, h(now), teamAttrs("red"), eur("1", h(-1)))
		o.Tariff.SetDiscounts("red", time.Time{}, []v1alpha1.AppliedTeamDiscount{off("50", h(2))})
		o.Undated = true
		return o
	}
	for name, looks := range map[string][]float64{"seen while it runs": {0, 3}, "seen at its end": {0}} {
		r := newRecord()
		for _, now := range looks {
			r, _ = next(t, r, seen(now))
		}
		end := seen(4)
		end.Holding, end.Released, end.HeldSince = false, true, end.Now
		r, _ = next(t, r, end)
		r = stored(t, r)
		if len(r.Intervals) != 2 || !r.Intervals[0].Undated || !r.Intervals[1].Undated || !r.Intervals[1].Start.Equal(h(2)) {
			t.Fatalf("%s: %+v, want two parts, both marked", name, r.Intervals)
		}
		if l := one(t, []Record{r}, MonthOf(t0), h(5)); !equalRat(l.Amounts["EUR"], rat(t, "0")) || l.Cost != nil || l.NotCharged != 2 || l.UnpricedByteSeconds.Sign() != 0 {
			t.Errorf("%s: %+v, want 0 EUR and two parts not charged", name, l)
		}
	}
}

// TestDiscountWaitsForAKnownTime: while the time is not known a running hold
// takes neither a discount, a factor of another level nor the end of a
// GPUTeam; once it is, each counts from its own date, or from then.
func TestDiscountWaitsForAKnownTime(t *testing.T) {
	h := discountHour
	seen := func(now float64, level string, ds ...v1alpha1.AppliedTeamDiscount) Observation {
		a := teamAttrs("red")
		a.Level = level
		o := holding(t0, h(now), a, withFactor(eur("1", h(-1)), "gold", "2"))
		o.Tariff.SetDiscounts("red", time.Time{}, ds)
		return o
	}
	for _, tc := range []struct {
		name  string
		late  func(now float64) Observation
		cost  string // of 5 hours of 20 GB, seen at hour 1 and from hour 4 on
		start time.Time
	}{
		{"a discount from hour 2", func(now float64) Observation { return seen(now, "default", off("50", h(-1)), off("20", h(2))) }, "68", h(2)},
		{"another level", func(now float64) Observation { return seen(now, "gold", off("50", h(-1))) }, "60", h(4)},
		{"no GPUTeam any more", func(now float64) Observation { return seen(now, "default") }, "60", h(4)},
	} {
		r, _ := next(t, newRecord(), seen(1, "default", off("50", h(-1))))
		for _, wrong := range []float64{3, 500, -20} {
			o := tc.late(wrong)
			o.NowUnknown = true
			if got, changed := next(t, r, o); changed {
				t.Fatalf("%s: changed at an unknown time: %+v", tc.name, got.Intervals)
			}
		}
		r, _ = next(t, r, tc.late(4))
		end := tc.late(5)
		end.Holding, end.Released, end.HeldSince = false, true, end.Now
		r, _ = next(t, r, end)
		if sum, _ := reported(r, h(5)); len(r.Intervals) != 2 || !r.Intervals[1].Start.Equal(tc.start) || !equalRat(sum["EUR"], rat(t, tc.cost)) {
			t.Errorf("%s: %v for %+v, want %s from %s", tc.name, sum, r.Intervals, tc.cost, tc.start)
		}
	}
}

// TestDiscountsNeedTheTeams: a team whose discounts were not read is not a
// team without one: nothing is written, not even after a conflict shows the
// record of another team.
func TestDiscountsNeedTheTeams(t *testing.T) {
	w := discountWorld{red: []v1alpha1.AppliedTeamDiscount{off("50", discountHour(-1))}}
	r, _ := next(t, newRecord(), w.at(0, "red"))
	o := holding(t0, discountHour(2), teamAttrs("green"), applied("1", discountHour(-1)))
	for _, team := range []string{"green", "red"} {
		o.Tariff = NewTariff([]v1alpha1.AppliedPriceWeight{applied("1", discountHour(-1))})
		o.Tariff.SetDiscounts(team, time.Time{})
		if got, changed := Next(r, o); changed {
			t.Errorf("only %s read: %+v", team, got.Intervals)
		}
	}

	store := &Memory{}
	first, err := store.Put(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	moved := first
	moved.Intervals = slices.Clone(first.Intervals)
	moved.Intervals[0].Team = "blue"
	if _, err := store.Put(context.Background(), moved); err != nil {
		t.Fatal(err)
	}
	late := holding(t0, discountHour(2), teamAttrs("red"), applied("1", discountHour(-1)), applied("2", discountHour(1)))
	late.Tariff.SetDiscounts("red", time.Time{})
	if _, err := Apply(context.Background(), store, first, late); !errors.Is(err, ErrConflict) {
		t.Errorf("a record of a team not read: %v, want a conflict to try again", err)
	}
}

// TestSetDiscountsOfSeveral: with several GPUTeams of one team the smallest
// percent counts at each instant, from when they were first known together.
func TestSetDiscountsOfSeveral(t *testing.T) {
	h := discountHour
	tariff := &Tariff{}
	tariff.SetDiscounts("red", h(0), []v1alpha1.AppliedTeamDiscount{off("20", h(-5)), off("40", h(2))},
		[]v1alpha1.AppliedTeamDiscount{off("30", h(-1)), off("10", h(4))})
	for _, tc := range []struct {
		at         float64
		want, next string
	}{{-1, "", "0"}, {0, "20", "2"}, {2, "30", "4"}, {5, "10", ""}} {
		w, next := tariff.At(h(tc.at), teamAttrs("red"))
		until := ""
		if !next.IsZero() {
			until = strings.TrimSuffix(next.Sub(t0).String(), "h0m0s")
			until = strings.TrimSuffix(until, "s")
		}
		if percentText(w) != tc.want || until != tc.next {
			t.Errorf("hour %g: %q until %q, want %q until %q", tc.at, percentText(w), until, tc.want, tc.next)
		}
	}
	tariff.SetDiscounts("red", h(0), []v1alpha1.AppliedTeamDiscount{off("20", h(-5))}, nil)
	if w, _ := tariff.At(h(1), teamAttrs("red")); w.Discount != nil {
		t.Errorf("one with 20 %% and one with none: %s, want none", percentText(w))
	}
}

// TestTariffNext: the record wakes at the earlier of the next price and the
// next discount of its team, not at another team's.
func TestTariffNext(t *testing.T) {
	h := discountHour
	tariff := NewTariff([]v1alpha1.AppliedPriceWeight{applied("1", h(-1)), applied("2", h(2)), applied("3", h(6))})
	tariff.SetDiscounts("red", time.Time{}, []v1alpha1.AppliedTeamDiscount{off("10", h(1)), off("20", h(4)), off("30", h(9))})
	tariff.SetDiscounts("blue", time.Time{})
	for _, tc := range []struct {
		team     string
		at, want float64
	}{{"red", 0, 1}, {"red", 1, 2}, {"red", 2, 4}, {"red", 4, 6}, {"red", 6, 9}, {"blue", 0, 2}, {"blue", 2, 6}} {
		if _, next := tariff.At(h(tc.at), teamAttrs(tc.team)); !next.Equal(h(tc.want)) {
			t.Errorf("%s at hour %g wakes at %s, want hour %g", tc.team, tc.at, next, tc.want)
		}
	}
	if _, next := tariff.At(h(9), teamAttrs("red")); !next.IsZero() {
		t.Errorf("after the last date: %s, want never", next)
	}
}

// TestDiscountColumns: the percent, its date and the list price are in an
// administrator's file only. A user's has what an hour costs him, since the
// last change of it, and the columns of a site without discounts.
func TestDiscountColumns(t *testing.T) {
	a := levelAttrs("gold")
	ten := Percent(1250)
	a.Weights = Weights{PerGBHour: weight(t, "0.1"), From: t0.Add(-2 * time.Hour), Factor: weight(t, "2"), Discount: &ten, DiscountFrom: t0.Add(-time.Hour)}
	discounted := closedRecord("a", "ns-a", 20*gi, 0, a, t0, t0.Add(time.Hour))
	plain := closedRecord("b", "ns-a", 20*gi, 0, redAttrs(), t0, t0.Add(time.Hour))
	write := func(admin bool, r Record) string {
		t.Helper()
		var buf bytes.Buffer
		e := Export{Month: MonthOf(t0), Admin: admin}
		if err := e.WriteCSV(&buf, Rows([]Record{r}, MonthOf(t0), t0.Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	old, _ := readCSV(t, write(true, plain))
	user := write(false, discounted)
	header, rows := readCSV(t, user)
	if !slices.Equal(header, old) || strings.Contains(user, "12.5") || strings.Contains(user, "0.100000") {
		t.Errorf("a user's file tells more than the price paid: %q", user)
	}
	if got := rows[0]; got["cost_per_gb_hour"] != "0.175000" || got["cost_units"] != "3.500000" || got["price_from"] != "2026-12-03T09:00:00Z" {
		t.Errorf("a user's row %v", got)
	}
	header, rows = readCSV(t, write(true, discounted))
	if !slices.Equal(header, append(slices.Clone(old), "currency", "amount", "level_factor", "discount_percent", "discount_from")) {
		t.Errorf("an administrator's columns %v", header)
	}
	if got := rows[0]; got["cost_per_gb_hour"] != "0.100000" || got["cost_units"] != "3.500000" || got["price_from"] != "2026-12-03T08:00:00Z" ||
		got["level_factor"] != "2.000000" || got["discount_percent"] != "12.5" || got["discount_from"] != "2026-12-03T09:00:00Z" {
		t.Errorf("an administrator's row %v", got)
	}
}

// TestFlaggedHoursWithEverything: hours that cannot be right cost 0 and are
// not unpriced, whatever changes their price; hours that nothing can check
// are charged at it.
func TestFlaggedHoursWithEverything(t *testing.T) {
	all, half := Percent(wholePercent), Percent(wholePercent/2)
	for name, d := range map[string]*Percent{"half": &half, "everything off": &all} {
		a := levelAttrs("gold")
		a.Weights = Weights{PerGBHour: weight(t, "1"), From: t0, Currency: "EUR", Factor: weight(t, "2"), Discount: d, DiscountFrom: t0}
		b := a
		b.Team = "blue"
		b.Weights.setDiscount(Weights{})
		// Red until the move after an hour; the end is dated a day too late.
		r := closedRecord("a", "ns-a", 20*gi, 0, a, t0, t0.Add(time.Hour))
		r.Intervals[0].CloseReason = v1alpha1.UsageCloseTeamChanged
		r.Intervals = append(r.Intervals, Interval{Attrs: b, Start: t0.Add(time.Hour), End: t0.Add(25 * time.Hour), CloseReason: v1alpha1.UsageCloseReleased})
		r.EndReason, r.Written = v1alpha1.UsageEndDeleted, t0.Add(2*time.Hour)
		rows := Rows([]Record{r}, MonthOf(t0), t0.Add(48*time.Hour))
		red := "20"
		if name != "half" {
			red = "0"
		}
		if len(rows) != 2 || rows[0].Impossible || !equalRat(rows[0].Amount, rat(t, red)) || !rows[1].Impossible || !equalRat(rows[1].Amount, rat(t, "0")) {
			t.Errorf("%s: %+v", name, rows)
		}
		for _, l := range Figures([]Record{r}, MonthOf(t0), t0.Add(48*time.Hour), nil) {
			if l.UnpricedByteSeconds.Sign() != 0 {
				t.Errorf("%s: hours of %s are unpriced", name, l.Team)
			}
		}
		r.Written = time.Time{} // restored: the time of the last write is gone
		rows = Rows([]Record{r}, MonthOf(t0), t0.Add(48*time.Hour))
		if len(rows) != 2 || !rows[1].NotChecked || !equalRat(rows[1].Amount, rat(t, "960")) {
			t.Errorf("%s, not checked: %+v", name, rows)
		}
		r.Intervals = r.Intervals[:1]
		r.Intervals[0].WrongEnd, r.Intervals[0].End = true, r.Intervals[0].Start
		rows = Rows([]Record{r}, MonthOf(t0), t0.Add(48*time.Hour))
		if len(rows) != 1 || !rows[0].WrongEnd || !equalRat(rows[0].Amount, rat(t, "0")) {
			t.Errorf("%s, a wrong end: %+v", name, rows)
		}
	}
}

// TestLargerOfTwoDiscounts: of the discounts of a GPUTeam by two clocks the team
// has the larger in each hour, against random lists; none is nothing off.
func TestLargerOfTwoDiscounts(t *testing.T) {
	h := discountHour
	for seed := range uint64(500) {
		rng := rand.New(rand.NewPCG(seed, 29)) //nolint:gosec // G404: a reproducible test world, no secret
		plan := func() (list []v1alpha1.AppliedTeamDiscount) {
			for at := rng.IntN(20); at < 60 && rng.IntN(8) != 0; at += 1 + rng.IntN(20) {
				list = append(list, off(fmt.Sprint(rng.IntN(101)), h(float64(at))))
			}
			return list
		}
		gt := v1alpha1.GPUTeam{Status: v1alpha1.GPUTeamStatus{AppliedDiscounts: plan(), DiscountsByServerClock: &v1alpha1.DiscountsByClock{Applied: plan()}}}
		by := func(list []v1alpha1.AppliedTeamDiscount, at float64) (p Percent) {
			for _, a := range list {
				if !a.EffectiveFrom.After(h(at)) {
					p, _ = ParsePercent(a.Percent)
				}
			}
			return p
		}
		tariff := &Tariff{}
		if err := tariff.SetTeam("red", []v1alpha1.GPUTeam{gt}); err != nil {
			t.Fatal(err)
		}
		for at := range 70 {
			want := max(by(gt.Status.AppliedDiscounts, float64(at)), by(gt.Status.DiscountsByServerClock.Applied, float64(at)))
			if got, _ := discountAt(tariff.discounts["red"], h(float64(at))); got.Percent != want {
				t.Fatalf("seed %d, hour %d: %s, want %s of %+v", seed, at, got.Percent, want, gt.Status)
			}
		}
	}
}

// TestNextLevelWhenThePriceIsGoneWithADiscount: which price the new level
// has does not depend on what the team has off, not even when all is off: that
// price is charged once the discount ends.
func TestNextLevelWhenThePriceIsGoneWithADiscount(t *testing.T) {
	entry := func(h float64, gb string) v1alpha1.AppliedPriceWeight { return applied(gb, discountHour(h)) }
	for _, percent := range []string{"0", "50", "100"} {
		r := newRecord()
		r.Memory = 1 << 30
		see := func(now float64, level string, prices ...v1alpha1.AppliedPriceWeight) {
			a := teamAttrs("red")
			a.Level = level
			o := Observation{Now: discountHour(now), Holding: true, HeldSince: discountHour(2), Attrs: a, AttrsKnown: true, Tariff: NewTariff(prices)}
			o.Tariff.SetDiscounts("red", time.Time{}, []v1alpha1.AppliedTeamDiscount{off(percent, discountHour(0)), off("0", discountHour(4))})
			r, _ = Next(r, o)
		}
		see(2, "gold", entry(-1, "2"), withFactor(entry(1, "10"), "gold", "0.1"))
		see(3, "default", entry(-1, "2"))
		see(5, "default", entry(-1, "2"))
		last := r.Intervals[len(r.Intervals)-1]
		if got := Decimal(cost(r, last, 3600)); got != "2.000000" {
			t.Errorf("%s %% off until hour 4: then an hour costs %s, want 2; %+v", percent, got, r.Intervals)
		}
	}
}
