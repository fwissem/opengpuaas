package billing

import (
	"bytes"
	"math/big"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// byTeam is the grouping of the finance file.
func byTeam(k Key) Key { return Key{Team: k.Team, Organisation: k.Organisation} }

// financeRecord is a hold of memory GiB for an hour at 1 a GB-hour, in the
// currency given ("": cost units), or without a price at all.
func financeRecord(t *testing.T, uid, team, org string, memory int64, currency string, priced bool) Record {
	t.Helper()
	a := teamAttrs(team)
	a.Organisation = org
	if priced {
		a.Weights = Weights{PerGBHour: weight(t, "1"), From: t0.Add(-time.Hour), Currency: currency}
	}
	return closedRecord(uid, "ns-"+team, memory*gi, 0, a, t0, t0.Add(time.Hour))
}

// TestWriteFinanceCSV: one row for each team, organisation and currency.
func TestWriteFinanceCSV(t *testing.T) {
	flagged := financeRecord(t, "f", "bad", "", 10, "EUR", true)
	flagged.Written, flagged.Intervals[0].End = t0.Add(time.Hour), t0.Add(50*time.Hour)
	m := MonthOf(t0)
	during, after := t0.Add(60*time.Hour), m.End()
	const head = "month,final,team,organisation,currency,amount,gb_hours,card_hours,unpriced_gb_hours,not_charged_gb_hours,generated_at"
	for _, tc := range []struct {
		name    string
		records []Record
		now     time.Time
		org     bool
		want    []string
	}{
		{"nothing held", nil, after, true, []string{head}},
		{"a running month is not final", []Record{financeRecord(t, "a", "red", "acme", 10, "EUR", true)}, during, true,
			[]string{head, "2026-12,no,red,acme,EUR,10.000000,10.000000,0.000000,0.000000,0.000000," + rfc3339(during)}},
		{"two currencies and hours without a price: the hours once", []Record{
			financeRecord(t, "a", "red", "acme", 10, "USD", true), financeRecord(t, "b", "red", "acme", 20, "EUR", true),
			financeRecord(t, "c", "red", "acme", 5, "", false)}, after, true,
			[]string{head, "2026-12,yes,red,acme,EUR,20.000000,35.000000,0.000000,5.000000,0.000000,2027-01-01T00:00:00Z",
				"2026-12,yes,red,acme,USD,10.000000,0.000000,0.000000,0.000000,0.000000,2027-01-01T00:00:00Z"}},
		{"a team without a price has its row", []Record{financeRecord(t, "c", "red", "acme", 5, "", false)}, after, true,
			[]string{head, "2026-12,yes,red,acme,,,5.000000,0.000000,5.000000,0.000000,2027-01-01T00:00:00Z"}},
		{"a team in two organisations", []Record{
			financeRecord(t, "a", "red", "acme", 10, "EUR", true), financeRecord(t, "b", "red", "", 20, "EUR", true)}, after, true,
			[]string{head, "2026-12,yes,red,,EUR,20.000000,20.000000,0.000000,0.000000,0.000000,2027-01-01T00:00:00Z",
				"2026-12,yes,red,acme,EUR,10.000000,10.000000,0.000000,0.000000,0.000000,2027-01-01T00:00:00Z"}},
		{"cost units are told apart, never as money", []Record{
			financeRecord(t, "a", "red", "", 10, "", true), financeRecord(t, "b", "red", "", 20, "EUR", true),
			financeRecord(t, "c", "red", "", 30, "USD", true), financeRecord(t, "d", "blue", "", 1, "EUR", true)}, after, false,
			[]string{strings.Replace(head, "organisation,", "", 1) + ",cost_units",
				"2026-12,yes,blue,EUR,1.000000,1.000000,0.000000,0.000000,0.000000,2027-01-01T00:00:00Z,",
				"2026-12,yes,red,EUR,20.000000,60.000000,0.000000,0.000000,0.000000,2027-01-01T00:00:00Z,10.000000",
				"2026-12,yes,red,USD,30.000000,0.000000,0.000000,0.000000,0.000000,2027-01-01T00:00:00Z,"}},
		{"hours set aside are not charged", []Record{flagged}, after, false,
			[]string{strings.Replace(head, "organisation,", "", 1), "2026-12,yes,bad,EUR,0.000000,0.000000,0.000000,0.000000,500.000000,2027-01-01T00:00:00Z"}},
		{"a team's name is no formula", []Record{financeRecord(t, "a", "=1+1", "", 1, "EUR", true)}, after, false,
			[]string{strings.Replace(head, "organisation,", "", 1), "2026-12,yes,'=1+1,EUR,1.000000,1.000000,0.000000,0.000000,0.000000,2027-01-01T00:00:00Z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			e := Export{Month: m, GeneratedAt: tc.now, WithOrganisation: tc.org}
			if err := e.WriteFinanceCSV(&buf, Figures(tc.records, m, tc.now, byTeam)); err != nil {
				t.Fatal(err)
			}
			if got, want := buf.String(), strings.Join(tc.want, "\r\n")+"\r\n"; got != want {
				t.Errorf("got\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// TestFinanceIsTheReport: whatever the world, the amounts and hours of the
// finance file add up to those of the report, by currency.
func TestFinanceIsTheReport(t *testing.T) {
	for seed := range uint64(300) {
		w := randomPriceWorld(rand.New(rand.NewPCG(seed, 5))) //nolint:gosec // G404: a reproducible test world, no secret
		rs, now := []Record{w.record(t)}, w.hour(w.end)
		m := MonthOf(now)
		total := NewLine(Key{})
		for _, l := range Figures(rs, m, now, nil) {
			total.Add(l)
		}
		var buf bytes.Buffer
		if err := (Export{Month: m, GeneratedAt: now}).WriteFinanceCSV(&buf, Figures(rs, m, now, byTeam)); err != nil {
			t.Fatal(err)
		}
		_, rows := readCSV(t, buf.String())
		sums := map[string]*big.Rat{"hours": new(big.Rat)}
		add := func(key, v string) {
			if v == "" {
				return
			}
			if sums[key] == nil {
				sums[key] = new(big.Rat)
			}
			sums[key].Add(sums[key], rat(t, v))
		}
		for _, r := range rows {
			add("hours", r["gb_hours"])
			add(r["currency"], r["amount"])
			add("", r["cost_units"])
		}
		want := map[string]*big.Rat{"hours": total.GBHours()}
		for c, a := range total.Amounts {
			want[c] = a
		}
		if total.Cost != nil {
			want[""] = total.Cost
		}
		if len(sums) != len(want) {
			t.Fatalf("seed %d: %v, want %v", seed, sums, want)
		}
		for k, v := range want { // each row is rounded once, to a millionth
			if d := new(big.Rat).Sub(v, sums[k]); d.Abs(d).Cmp(big.NewRat(int64(len(rows)), 2_000_000)) > 0 {
				t.Fatalf("seed %d: %q is %s in the file and %s in the report", seed, k, decimal(sums[k]), decimal(v))
			}
		}
	}
}

// TestFiguresBySize: a size is the memory and the cards, in their order, only
// for the groupings that ask for it.
func TestFiguresBySize(t *testing.T) {
	now := t0.Add(time.Hour)
	var rs []Record
	for i, h := range []Holding{{Memory: 20 * gi}, {Memory: 160 * gi, Cards: 2}, {Memory: 5 * gi}, {Memory: 80 * gi}, {Memory: 80 * gi, Cards: 1}, {Memory: 20 * gi}} {
		rs = append(rs, closedRecord(string(rune('a'+i)), "ns-a", h.Memory, h.Cards, redAttrs(), t0, now))
	}
	if lines := Figures(rs, MonthOf(t0), now, nil); len(lines) != 1 || lines[0].Size != (Holding{}) {
		t.Errorf("without a grouping: %d lines, want one without a size", len(lines))
	}
	var got []Holding
	var hours []string
	for _, l := range Figures(rs, MonthOf(t0), now, func(k Key) Key { return Key{Size: k.Size} }) {
		got, hours = append(got, l.Size), append(hours, l.GBHours().RatString())
	}
	if want := []Holding{{Memory: 5 * gi}, {Memory: 20 * gi}, {Memory: 80 * gi}, {Memory: 80 * gi, Cards: 1}, {Memory: 160 * gi, Cards: 2}}; !slices.Equal(got, want) {
		t.Errorf("sizes %v, want %v", got, want)
	}
	if want := []string{"5", "40", "80", "80", "160"}; !slices.Equal(hours, want) {
		t.Errorf("GB-hours %v, want %v", hours, want)
	}
}

// TestFiguresByLevel: the lines of the levels add up to the whole, each with
// the amount of its factor.
func TestFiguresByLevel(t *testing.T) {
	tariff := NewTariff([]v1alpha1.AppliedPriceWeight{withFactor(eur("1", t0), "gold", "2")})
	var rs []Record
	for i, level := range []string{"gold", "default", "gold"} {
		a := levelAttrs(level)
		a.Weights, _ = tariff.At(t0, a)
		rs = append(rs, closedRecord(string(rune('a'+i)), "ns-a", 10*gi, 0, a, t0, t0.Add(time.Hour)))
	}
	var got []string
	for _, l := range Figures(rs, MonthOf(t0), t0.Add(time.Hour), func(k Key) Key { return Key{Level: k.Level} }) {
		got = append(got, l.Level+" "+l.GBHours().RatString()+" "+Cents(l.Amounts["EUR"]))
	}
	if want := []string{"default 10 10.00", "gold 20 40.00"}; !slices.Equal(got, want) {
		t.Errorf("by level %v, want %v", got, want)
	}
}

// TestExhaustedInTheFile: an interval that follows no change any more, the
// record being full, says so in its row while it is open too.
func TestExhaustedInTheFile(t *testing.T) {
	r := closedRecord("a", "ns-a", gi, 0, redAttrs(), t0, time.Time{})
	r.Intervals[0].CloseReason = v1alpha1.UsageCloseSplitsExhausted
	var buf bytes.Buffer
	e := Export{Month: MonthOf(t0), Admin: true}
	if err := e.WriteCSV(&buf, Rows([]Record{r}, MonthOf(t0), t0.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, rows := readCSV(t, buf.String()); rows[0]["end"] != "" || rows[0]["close_reason"] != "SplitsExhausted" {
		t.Errorf("row %v", rows[0])
	}
}
