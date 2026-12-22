package billing

import (
	"math/big"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// closedRecord holds memory bytes (and cards) over [start, end) with the
// attributes a.
func closedRecord(uid, ns string, memory int64, cards int32, a Attrs, start, end time.Time) Record {
	return Record{
		UID: types.UID(uid), Namespace: ns, Name: "r-" + uid, Pool: "gpu-a", Model: "SIM-A", Memory: memory, Cards: cards,
		Intervals: []Interval{{Attrs: a, Start: start, End: end, CloseReason: v1alpha1.UsageCloseReleased}},
	}
}

func rat(t *testing.T, s string) *big.Rat {
	t.Helper()
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		t.Fatalf("bad rational %q", s)
	}
	return r
}

func equalRat(got *big.Rat, want *big.Rat) bool {
	if got == nil || want == nil {
		return got == want
	}
	return got.Cmp(want) == 0
}

func ratString(r *big.Rat) string {
	if r == nil {
		return "nil"
	}
	return r.RatString()
}

// one returns the single line of the figures.
func one(t *testing.T, rs []Record, m Month, now time.Time) Line {
	t.Helper()
	lines := Figures(rs, m, now, nil)
	if len(lines) != 1 {
		t.Fatalf("%d lines: %+v", len(lines), lines)
	}
	return lines[0]
}

func TestFiguresExact(t *testing.T) {
	dec := MonthOf(t0)
	now := t0.Add(24 * time.Hour)
	priced := func(gb, card string) Attrs {
		a := redAttrs()
		if gb != "" {
			a.Weights.PerGBHour = weight(t, gb)
		}
		if card != "" {
			a.Weights.PerCardHour = weight(t, card)
		}
		a.Weights.From = t0.Add(-time.Hour)
		return a
	}
	for _, tc := range []struct {
		name                     string
		memory                   int64
		cards                    int32
		a                        Attrs
		held                     time.Duration
		gbHours, cardHours, cost string // cost "nil": unpriced
		unpricedGBHours          string
	}{
		{"20Gi for an hour", 20 * gi, 0, redAttrs(), time.Hour, "20", "0", "nil", "20"},
		{"20Gi for an hour at 0.5", 20 * gi, 0, priced("0.5", ""), time.Hour, "20", "0", "10", "0"},
		{"two 80Gi cards for 90 min, card weight", 160 * gi, 2, priced("", "2"), 90 * time.Minute, "240", "3", "6", "0"},
		{"two 80Gi cards for 90 min, GB weight", 160 * gi, 2, priced("0.1", ""), 90 * time.Minute, "240", "3", "24", "0"},
		{"two 80Gi cards for 90 min, both weights: the card weight, never the sum", 160 * gi, 2, priced("0.1", "2"), 90 * time.Minute, "240", "3", "6", "0"},
		{"a card weight on a sliced pool prices nothing", 20 * gi, 0, priced("", "2"), time.Hour, "20", "0", "nil", "20"},
		{"a zero weight is priced at 0", 20 * gi, 0, priced("0", ""), time.Hour, "20", "0", "0", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := one(t, []Record{closedRecord("u", "ns-a", tc.memory, tc.cards, tc.a, t0, t0.Add(tc.held))}, dec, now)
			if !equalRat(l.GBHours(), rat(t, tc.gbHours)) || !equalRat(l.CardHours(), rat(t, tc.cardHours)) {
				t.Errorf("GB-hours %s, card-hours %s; want %s and %s", ratString(l.GBHours()), ratString(l.CardHours()), tc.gbHours, tc.cardHours)
			}
			var wantCost *big.Rat
			if tc.cost != "nil" {
				wantCost = rat(t, tc.cost)
			}
			if !equalRat(l.Cost, wantCost) {
				t.Errorf("cost %s, want %s", ratString(l.Cost), tc.cost)
			}
			unpriced := new(big.Rat).SetFrac(l.UnpricedByteSeconds, big.NewInt(gi*3600))
			if !equalRat(unpriced, rat(t, tc.unpricedGBHours)) {
				t.Errorf("unpriced GB-hours %s, want %s", ratString(unpriced), tc.unpricedGBHours)
			}
		})
	}
}

func TestFiguresMonths(t *testing.T) {
	midnight := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	r := closedRecord("u", "ns-a", gi, 0, redAttrs(), midnight.Add(-time.Hour), midnight.Add(2*time.Hour))
	now := midnight.Add(48 * time.Hour)
	nov, dec := MonthOf(midnight.Add(-time.Second)), MonthOf(midnight)
	t.Run("the hour before midnight is November's", func(t *testing.T) {
		if got := one(t, []Record{r}, nov, now).GBHours(); !equalRat(got, rat(t, "1")) {
			t.Errorf("November %s GB-hours, want 1", ratString(got))
		}
	})
	t.Run("the two hours after midnight are December's", func(t *testing.T) {
		if got := one(t, []Record{r}, dec, now).GBHours(); !equalRat(got, rat(t, "2")) {
			t.Errorf("December %s GB-hours, want 2", ratString(got))
		}
	})
	t.Run("October has nothing", func(t *testing.T) {
		if lines := Figures([]Record{r}, Month{2026, time.October}, now, nil); len(lines) != 0 {
			t.Errorf("October %+v", lines)
		}
	})

	open := closedRecord("u", "ns-a", gi, 0, redAttrs(), t0, time.Time{})
	open.Intervals[0].CloseReason = ""
	subSecond := t0.Add(30*time.Minute + 999*time.Millisecond)
	t.Run("an open interval counts up to now", func(t *testing.T) {
		if got := one(t, []Record{open}, dec, subSecond).GBHours(); !equalRat(got, rat(t, "1/2")) {
			t.Errorf("%s GB-hours, want 1/2", ratString(got))
		}
	})
	t.Run("an open row has no end, now to the nanosecond", func(t *testing.T) {
		rows := Rows([]Record{open}, dec, subSecond)
		if len(rows) != 1 || !rows[0].End.IsZero() || rows[0].Seconds != 1800 {
			t.Errorf("rows %+v", rows)
		}
	})
	t.Run("an open interval ends at the end of a past month", func(t *testing.T) {
		started := closedRecord("u", "ns-a", gi, 0, redAttrs(), midnight.Add(-time.Hour), time.Time{})
		started.Intervals[0].CloseReason = ""
		rows := Rows([]Record{started}, nov, subSecond)
		if len(rows) != 1 || !rows[0].End.Equal(midnight) {
			t.Errorf("rows %+v", rows)
		}
	})
}

func TestFiguresGroupAndUsed(t *testing.T) {
	dec := MonthOf(t0)
	measured := func(r Record, start, end int64) Record {
		r.Intervals[0].GPUSecondsAtStart, r.Intervals[0].GPUSecondsAtEnd = i64(start), i64(end)
		return r
	}
	a := measured(closedRecord("a", "ns-a", gi, 0, redAttrs(), t0, t0.Add(time.Hour)), 100, 1900)
	b := measured(closedRecord("b", "ns-b", gi, 0, redAttrs(), t0, t0.Add(time.Hour)), 0, 1800)
	c := closedRecord("c", "ns-c", gi, 0, redAttrs(), t0, t0.Add(time.Hour))

	lines := Figures([]Record{a, b}, dec, t0.Add(time.Hour), nil)
	if len(lines) != 2 || lines[0].Namespace != "ns-a" || lines[1].Namespace != "ns-b" {
		t.Fatalf("ungrouped lines %+v", lines)
	}
	byTeam := func(k Key) Key { return Key{Team: k.Team} }
	l := Figures([]Record{a, b}, dec, t0.Add(time.Hour), byTeam)
	if len(l) != 1 || l[0].Key != (Key{Team: "red"}) || !equalRat(l[0].GBHours(), rat(t, "2")) {
		t.Fatalf("by team %+v", l)
	}
	if !l[0].UsedMeasured || l[0].UsedGPUSeconds != 3600 {
		t.Errorf("used %d measured %v, want 3600 measured", l[0].UsedGPUSeconds, l[0].UsedMeasured)
	}
	if l := Figures([]Record{a, c}, dec, t0.Add(time.Hour), byTeam); l[0].UsedMeasured {
		t.Errorf("a line with an unmeasured interval says measured: %+v", l[0])
	}
}

// TestImpossibleHours: an interval with more hours than its reservation can
// have held, by the API server's own times, is flagged and not charged. The
// other intervals of the reservation are.
func TestImpossibleHours(t *testing.T) {
	hour := func(n float64) time.Time { return t0.Add(time.Duration(n * float64(time.Hour))) }
	iv := func(start, end float64) Interval {
		a := redAttrs()
		a.Weights = Weights{PerGBHour: weight(t, "0.5"), From: hour(-2000)}
		out := Interval{Attrs: a, Start: hour(start), CloseReason: v1alpha1.UsageClosePriceChanged}
		if end != 0 {
			out.End = hour(end)
		}
		return out
	}
	ended := v1alpha1.UsageEndDeleted
	for _, tc := range []struct {
		name               string
		created, written   time.Time
		end                v1alpha1.UsageEndReason
		now                float64
		intervals          []Interval
		charged, flagged   float64 // hours in the months of the report
		recorded, possible float64 // of the flagged interval
	}{
		{name: "3 hours billed as 721, the clock 30 days ahead at a price change", created: hour(-0.01), written: hour(3), end: ended, now: 1000,
			intervals: []Interval{iv(0, 721), iv(721, 721)}, flagged: 721, recorded: 721, possible: 3},
		{name: "the same, still running", created: hour(-0.01), written: hour(1), now: 2,
			intervals: []Interval{iv(0, 721), iv(721, 0)}, flagged: 721, recorded: 721, possible: 2},
		{name: "it did run past the wrong time", created: hour(-0.01), written: hour(730), end: ended, now: 1000,
			intervals: []Interval{iv(0, 721), iv(721, 730)}, charged: 730},
		{name: "the clock behind at the start", created: hour(0), written: hour(3), end: ended, now: 10,
			intervals: []Interval{iv(-24, 3)}, flagged: 27, recorded: 27, possible: 3},
		{name: "good months before a bad interval stay charged", created: hour(-0.01), written: hour(103), end: ended, now: 1000,
			intervals: []Interval{iv(0, 100), iv(100, 800)}, charged: 100, flagged: 700, recorded: 700, possible: 3},
		{name: "a clock a few minutes off", created: hour(0.05), written: hour(2.95), end: ended, now: 10,
			intervals: []Interval{iv(0, 3)}, charged: 3},
		{name: "written late, after an outage", created: hour(0), written: hour(9), end: ended, now: 10, intervals: []Interval{iv(0, 3)}, charged: 3},
		{name: "times not known", end: ended, now: 1, intervals: []Interval{iv(0, 721)}, charged: 721},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecord()
			r.Created, r.Written, r.EndReason, r.Intervals = tc.created, tc.written, tc.end, tc.intervals
			var charged, flagged, recorded, possible int64
			total := NewLine(Key{})
			for m := MonthOf(t0).Prev(); m.Start().Before(hour(1000)); m = MonthOf(m.End()) {
				for _, row := range Rows([]Record{r}, m, hour(tc.now)) {
					charged += row.Seconds
					if row.Impossible {
						flagged += row.Recorded
						recorded += row.Recorded
						possible += row.Possible
						if row.Seconds != 0 || row.Cost == nil || row.Cost.Sign() != 0 || row.UsedGPUSeconds != nil {
							t.Errorf("a flagged row is charged: %+v", row)
						}
					}
				}
				for _, l := range Figures([]Record{r}, m, hour(tc.now), func(Key) Key { return Key{} }) {
					total.Add(l)
				}
			}
			secs := func(h float64) int64 { return int64(h * 3600) }
			if charged != secs(tc.charged) || flagged != secs(tc.flagged) || recorded != secs(tc.recorded) || possible != secs(tc.possible) {
				t.Errorf("charged %d s, flagged %d s, recorded %d s, possible %d s; want %v h, %v h, %v h, %v h",
					charged, flagged, recorded, possible, tc.charged, tc.flagged, tc.recorded, tc.possible)
			}
			gb := func(h float64) *big.Rat { return new(big.Rat).SetFrac64(20*secs(h), 3600) }
			cost := total.Cost
			if cost == nil {
				cost = new(big.Rat)
			}
			if total.GBHours().Cmp(gb(tc.charged)) != 0 || total.NotChargedGBHours().Cmp(gb(tc.flagged)) != 0 || (total.NotCharged > 0) != (tc.flagged > 0) ||
				cost.Cmp(new(big.Rat).Mul(gb(tc.charged), big.NewRat(1, 2))) != 0 {
				t.Errorf("figures: %s GB-hours, %s cost, %s GB-hours not charged in %d intervals", decimal(total.GBHours()), decimal(total.Cost),
					decimal(total.NotChargedGBHours()), total.NotCharged)
			}
		})
	}
}

func TestRows(t *testing.T) {
	midnight := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	a := redAttrs()
	a.Weights = Weights{PerGBHour: weight(t, "0.5"), From: midnight.Add(-48 * time.Hour)}
	r := closedRecord("u", "ns-a", 20*gi, 0, a, midnight.Add(-time.Hour), midnight.Add(time.Hour))
	r.EndReason = v1alpha1.UsageEndDeleted
	rows := Rows([]Record{r}, MonthOf(midnight), midnight.Add(time.Hour))
	if len(rows) != 1 {
		t.Fatalf("rows %+v", rows)
	}
	row := rows[0]
	if !row.Start.Equal(midnight) || !row.End.Equal(midnight.Add(time.Hour)) || row.Seconds != 3600 {
		t.Errorf("row not clipped to December: %+v", row)
	}
	if !equalRat(row.Cost, rat(t, "10")) || row.EndReason != v1alpha1.UsageEndDeleted || row.Estimated || row.UsedGPUSeconds != nil {
		t.Errorf("row %+v", row)
	}
}
