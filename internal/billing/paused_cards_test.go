package billing

import (
	"encoding/csv"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// eightCards is a record of 8 whole cards of 80 GB, created at at.
func eightCards(at time.Time) Record {
	r := newRecord()
	r.Cards, r.Memory, r.Created, r.Written = 8, 8*80*gi, at, at
	return r
}

// perCard is a price per card-hour in force from from.
func perCard(w string, from time.Time) v1alpha1.AppliedPriceWeight {
	p := applied("", from)
	p.CostPerCardHour = w
	return p
}

// paused is a hold of eight cards seen at now, paused of them not billed since since.
func paused(since, now time.Time, n int32, prices ...v1alpha1.AppliedPriceWeight) Observation {
	o := holding(since, now, redAttrs(), prices...)
	o.PausedCards = n
	return o
}

// TestPausedCardsNotBilled: 8 cards held 101 h, one unhealthy after the first
// hour: 8 + 7 x 100 card hours, by the card or by the GB, in the figures, in
// the rows of the export and across a month's edge.
func TestPausedCardsNotBilled(t *testing.T) {
	start := time.Date(2026, time.November, 28, 0, 0, 0, 0, time.UTC) // 72 h before December
	at := func(h int) time.Time { return start.Add(time.Duration(h) * time.Hour) }
	for name, tt := range map[string]struct {
		price v1alpha1.AppliedPriceWeight
		cost  int64
	}{
		"price per card": {perCard("2", start.Add(-time.Hour)), 2 * 708},
		"price per GB":   {applied("3", start.Add(-time.Hour)), 3 * 80 * 708},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := next(t, eightCards(start), paused(start, start, 0, tt.price))
			o := paused(at(1), at(1), 1, tt.price)
			o.PendingCloses = []Hold{{Start: start, End: at(1), Reason: v1alpha1.UsageCloseCardUnhealthy}}
			r, _ = next(t, r, o)
			r.Written = at(1)
			end := paused(at(101), at(101), 0, tt.price)
			end.Holding, end.Released = false, true
			end.PendingCloses = []Hold{{Start: at(1), End: at(101), Reason: v1alpha1.UsageCloseReleased, PausedCards: 1}}
			r, _ = next(t, r, end)
			r.Written = at(101)

			nov, dec := MonthOf(start), MonthOf(at(100))
			total := NewLine(Key{})
			var cards []int32
			for _, m := range []Month{nov, dec} {
				for _, l := range Figures([]Record{r}, m, at(200), nil) {
					total.Add(l)
				}
				for _, row := range Rows([]Record{r}, m, at(200)) {
					cards = append(cards, row.Cards)
					if row.Memory != int64(row.Cards)*80*gi {
						t.Errorf("%d bytes of %d cards", row.Memory, row.Cards)
					}
				}
			}
			if got := total.CardHours(); got.Cmp(big.NewRat(708, 1)) != 0 {
				t.Errorf("%s card hours, want 708", got.FloatString(3))
			}
			if got := total.GBHours(); got.Cmp(big.NewRat(80*708, 1)) != 0 {
				t.Errorf("%s GB hours, want %d", got.FloatString(3), 80*708)
			}
			if total.Cost == nil || total.Cost.Cmp(big.NewRat(tt.cost, 1)) != 0 {
				t.Errorf("cost %v, want %d", total.Cost, tt.cost)
			}
			if !slices.Equal(cards, []int32{8, 7, 7}) {
				t.Errorf("cards of the rows %v, want 8 and 7 in November, 7 in December", cards)
			}
			if r.Cards != 8 || r.Memory != 8*80*gi || r.Impossible() {
				t.Errorf("the record holds %d cards, impossible %v: what is held must not change", r.Cards, r.Impossible())
			}
		})
	}
}

// TestSplitKeepsPausedCards: a change of price, team, level or kind during a
// partial pause keeps the number, whether the record is up to date (split) or
// writes a hold it never opened (closeHold).
func TestSplitKeepsPausedCards(t *testing.T) {
	at := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
	old, dear := perCard("1", t0.Add(-time.Hour)), perCard("5", at(3))
	numbers := func(r Record) (ns []int32) {
		for _, iv := range r.Intervals {
			ns = append(ns, iv.PausedCards)
		}
		return ns
	}
	for name, change := range map[string]func(*Observation){
		"price": func(o *Observation) { o.Tariff = NewTariff([]v1alpha1.AppliedPriceWeight{old, dear}) },
		"team":  func(o *Observation) { o.Attrs.Team = "blue" },
		"level": func(o *Observation) { o.Attrs.Level = "high" },
		"kind":  func(o *Observation) { o.Attrs.Kind = v1alpha1.KindLifetime },
	} {
		r, _ := next(t, eightCards(t0), paused(t0, t0, 3, old))
		o := paused(t0, at(3), 3, old)
		change(&o)
		if r, _ = next(t, r, o); !slices.Equal(numbers(r), []int32{3, 3}) {
			t.Errorf("%s: paused cards %v, want 3 before and after", name, numbers(r))
		}
	}
	// The store was down: both holds are new to the record, a price came in each.
	o := paused(at(4), at(6), 1, old, dear, perCard("6", at(5)))
	o.PendingCloses = []Hold{{Start: at(1), End: at(4), Reason: v1alpha1.UsageCloseCardRecovered, PausedCards: 2}}
	if r, _ := next(t, eightCards(t0), o); !slices.Equal(numbers(r), []int32{2, 2, 1, 1}) {
		t.Errorf("after an outage: paused cards %v, want 2 2 1 1", numbers(r))
	}
}

// TestRecoveryEndsTheHoldOfTheRecord: CardRecovered is no split: the hours
// after it are another hold, so an end dated after the write is found (decision
// 103), on a stretch with paused cards too.
func TestRecoveryEndsTheHoldOfTheRecord(t *testing.T) {
	at := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
	r := eightCards(t0)
	r.Written = at(3)
	r.Intervals = []Interval{
		{Attrs: redAttrs(), Start: t0, End: at(2), PausedCards: 1, CloseReason: v1alpha1.UsageCloseCardRecovered},
		{Attrs: redAttrs(), Start: at(2)},
	}
	if r.Impossible() || r.firstOf(1) != 1 {
		t.Errorf("right hours: impossible %v, the second begins at interval %d", r.Impossible(), r.firstOf(1))
	}
	r.Intervals[0].End, r.Intervals[1].Start = at(7), at(7)
	if !r.Impossible() {
		t.Error("an end 4 h after the write is not found")
	}
	row := Rows([]Record{r}, MonthOf(t0), at(8))[0]
	if !row.Impossible || row.Seconds != 0 || row.Cards != 7 {
		t.Errorf("row %+v, want it set aside, of 7 cards", row)
	}
}

// TestPausedCardsStored: the number and the reason survive the store, and a
// record without them is written as before.
func TestPausedCardsStored(t *testing.T) {
	iv := Interval{Attrs: redAttrs(), Start: t0, End: t0.Add(time.Hour), PausedCards: 3, CloseReason: v1alpha1.UsageCloseCardRecovered}
	out := toInterval(iv)
	if out.PausedCards != 3 || out.CloseReason != "CardRecovered" {
		t.Errorf("stored %+v", out)
	}
	obj := &v1alpha1.GPUUsageRecord{Spec: v1alpha1.GPUUsageRecordSpec{Cards: 8, Intervals: []v1alpha1.UsageInterval{out}}}
	back, err := toRecord(obj)
	if err != nil || back.Intervals[0].PausedCards != 3 {
		t.Errorf("read back %+v, %v", back.Intervals, err)
	}
}

// TestExportShowsBilledCards: the export says the cards billed, not a new
// column: amount x hours x price is the cost.
func TestExportShowsBilledCards(t *testing.T) {
	r := eightCards(t0)
	r.Written = t0.Add(3 * time.Hour)
	w := weight(t, "2")
	a := redAttrs()
	a.Weights = Weights{PerCardHour: w, From: t0.Add(-time.Hour)}
	r.Intervals = []Interval{{Attrs: a, Start: t0, End: t0.Add(2 * time.Hour), PausedCards: 1, CloseReason: v1alpha1.UsageCloseReleased}}
	r.EndReason = v1alpha1.UsageEndDeleted
	rows := Rows([]Record{r}, MonthOf(t0), t0.Add(4*time.Hour))
	if len(rows) != 1 || rows[0].Cards != 7 || rows[0].Cost.Cmp(big.NewRat(28, 1)) != 0 {
		t.Fatalf("rows %+v", rows)
	}
	var out strings.Builder
	if err := (Export{Month: MonthOf(t0)}).WriteCSV(&out, rows); err != nil {
		t.Fatal(err)
	}
	lines, err := csv.NewReader(strings.NewReader(out.String())).ReadAll()
	if err != nil || len(lines) != 2 {
		t.Fatalf("export %q: %v", out.String(), err)
	}
	for name, want := range map[string]float64{"cards": 7, "memory_bytes": float64(7 * 80 * gi), "card_hours": 14, "gb_hours": 1120, "cost_units": 28} {
		i := slices.Index(lines[0], name)
		if i < 0 {
			t.Fatalf("no column %s in %v", name, lines[0])
		}
		if got, err := strconv.ParseFloat(lines[1][i], 64); err != nil || got != want {
			t.Errorf("%s is %s, want %g", name, lines[1][i], want)
		}
	}
}

// TestPausedCardsWithLevelAndDiscount: 8 cards at 4 a card-hour, half of it for
// the level, a quarter off for the team, one card paused after the first hour
// and a new price after the third: every hour costs the billed cards times the
// price, the factor and the discount.
func TestPausedCardsWithLevelAndDiscount(t *testing.T) {
	at := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
	see := func(since, now time.Time, n int32) Observation {
		o := paused(since, now, n, withFactor(perCard("4", at(-1)), "gold", "0.5"), withFactor(perCard("8", at(3)), "gold", "0.5"))
		o.Attrs.Level = "gold"
		o.Tariff.SetDiscounts(o.Attrs.Team, time.Time{}, []v1alpha1.AppliedTeamDiscount{off("25", at(-1))})
		return o
	}
	r, _ := next(t, eightCards(t0), see(t0, t0, 0))
	o := see(at(1), at(1), 1)
	o.PendingCloses = []Hold{{Start: t0, End: at(1), Reason: v1alpha1.UsageCloseCardUnhealthy}}
	r, _ = next(t, r, o)
	r.Written = at(1)
	r, _ = next(t, r, see(at(1), at(5), 1))
	r.Written = at(5)
	var got []string
	for _, row := range Rows([]Record{r}, MonthOf(t0), at(5)) {
		got = append(got, strconv.Itoa(int(row.Cards))+" cards "+Decimal(row.Cost))
	}
	// 8 x 1 h x 4 x 0.5 x 0.75, 7 x 2 h of the same, 7 x 2 h at twice the price.
	if want := []string{"8 cards 12.000000", "7 cards 21.000000", "7 cards 42.000000"}; !slices.Equal(got, want) {
		t.Errorf("rows %v, want %v", got, want)
	}
}

// TestPausedCardsKeepTheSize: a reservation of 8 cards stays one of 8 cards
// while one is paused, by the size it is grouped on; its hours and its cost,
// also so far, are those of the billed cards.
func TestPausedCardsKeepTheSize(t *testing.T) {
	r := eightCards(t0)
	r.Written = t0.Add(3 * time.Hour)
	a := redAttrs()
	a.Weights = Weights{PerCardHour: weight(t, "2"), From: t0.Add(-time.Hour)}
	r.Intervals = []Interval{
		{Attrs: a, Start: t0, End: t0.Add(time.Hour), CloseReason: v1alpha1.UsageCloseCardUnhealthy},
		{Attrs: a, Start: t0.Add(time.Hour), PausedCards: 1},
	}
	now := t0.Add(3 * time.Hour)
	lines := Figures([]Record{r}, MonthOf(t0), now, func(k Key) Key { return Key{Size: k.Size} })
	if len(lines) != 1 || lines[0].Size != (Holding{Memory: 8 * 80 * gi, Cards: 8}) {
		t.Fatalf("%d lines %+v, want one of 8 cards", len(lines), lines)
	}
	if l := lines[0]; Decimal(l.CardHours()) != "22.000000" || Decimal(l.GBHours()) != "1760.000000" || Decimal(l.Cost) != "44.000000" {
		t.Errorf("%s card-hours, %s GB-hours, cost %s; want 22, 1760 and 44", Decimal(l.CardHours()), Decimal(l.GBHours()), Decimal(l.Cost))
	}
	if got := CostSoFar(r, a.Team, now).Amounts[""]; got == nil || Decimal(got) != "44.000000" {
		t.Errorf("cost so far %v, want 44", got)
	}
}
