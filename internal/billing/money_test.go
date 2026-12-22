package billing

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// eur is a price per GB-hour in EUR; in is it in another currency.
func eur(gb string, from time.Time) v1alpha1.AppliedPriceWeight { return in("EUR", gb, from) }

func in(currency, gb string, from time.Time) v1alpha1.AppliedPriceWeight {
	a := applied(gb, from)
	a.Currency = currency
	return a
}

// stored is r as the store reads it back, through the JSON of its object.
func stored(t *testing.T, r Record) Record {
	t.Helper()
	raw, err := json.Marshal((&CRStore{}).toObject(r))
	if err != nil {
		t.Fatal(err)
	}
	var obj v1alpha1.GPUUsageRecord
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	got, err := toRecord(&obj)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestStoredRecordKeepsItsRate: a record read back has the same rates, so the
// same observation writes nothing again.
func TestStoredRecordKeepsItsRate(t *testing.T) {
	hour := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Hour) }
	o := holding(t0, hour(3), redAttrs(), applied("0.5", hour(-1)), eur("0.5", hour(1)), in("USD", "0", hour(2)))
	r, _ := next(t, newRecord(), o)
	got := stored(t, r)
	if !reflect.DeepEqual(got.Intervals, r.Intervals) {
		t.Fatalf("read back %+v\nwant %+v", got.Intervals, r.Intervals)
	}
	if _, changed := Next(got, o); changed {
		t.Error("the record read back is written again")
	}
	var units []string
	for _, iv := range got.Intervals {
		units = append(units, iv.Weights.Currency)
	}
	// A line of defence against a rate the store would lose: every field set.
	full := r
	full.Intervals = []Interval{{Attrs: redAttrs(), Start: t0}}
	percent := Percent(1205)
	full.Intervals[0].Weights = Weights{PerGBHour: weight(t, "1"), PerCardHour: weight(t, "2"), From: t0, Currency: "EUR", Factor: weight(t, "1.5"),
		Discount: &percent, DiscountFrom: t0.Add(-time.Hour)}
	for i, v := 0, reflect.ValueOf(full.Intervals[0].Weights); i < v.NumField(); i++ {
		if v.Field(i).IsZero() {
			t.Errorf("the test does not set %s of the rate", v.Type().Field(i).Name)
		}
	}
	if got := stored(t, full); !reflect.DeepEqual(got.Intervals, full.Intervals) {
		t.Errorf("read back %+v\nwant %+v", got.Intervals, full.Intervals)
	}
	if !slices.Equal(units, []string{"", "EUR", "USD"}) {
		t.Errorf("currencies %q", units)
	}
}

// moneyRecords are an hour of 20 GB in each of EUR, USD, cost units and no
// price, for team red.
func moneyRecords(t *testing.T) []Record {
	t.Helper()
	var rs []Record
	for i, w := range []Weights{
		{PerGBHour: weight(t, "0.1"), From: t0, Currency: "EUR"},
		{PerGBHour: weight(t, "0.2"), From: t0, Currency: "USD"},
		{PerGBHour: weight(t, "0.5"), From: t0},
		{},
	} {
		a := redAttrs()
		a.Weights = w
		rs = append(rs, closedRecord(string(rune('a'+i)), "ns-a", 20*gi, 0, a, t0, t0.Add(time.Hour)))
	}
	return rs
}

// TestLineAddKeepsCurrenciesApart: hours are added once, amounts by currency,
// and no line shares its amounts with another.
func TestLineAddKeepsCurrenciesApart(t *testing.T) {
	l := one(t, moneyRecords(t), MonthOf(t0), t0.Add(time.Hour))
	sum := NewLine(Key{})
	sum.Add(l)
	sum.Add(l)
	for name, want := range map[string]struct {
		l                             Line
		gb, eur, usd, units, unpriced string
	}{
		"line": {l, "80", "2", "4", "10", "20"},
		"sum":  {sum, "160", "4", "8", "20", "40"},
	} {
		if !equalRat(want.l.GBHours(), rat(t, want.gb)) || len(want.l.Amounts) != 2 || !equalRat(want.l.Amounts["EUR"], rat(t, want.eur)) ||
			!equalRat(want.l.Amounts["USD"], rat(t, want.usd)) || !equalRat(want.l.Cost, rat(t, want.units)) ||
			!equalRat(want.l.UnpricedGBHours(), rat(t, want.unpriced)) {
			t.Errorf("%s: %s GB-hours, %v, %s cost units, %s unpriced; want %+v", name, ratString(want.l.GBHours()), want.l.Amounts,
				ratString(want.l.Cost), ratString(want.l.UnpricedGBHours()), want)
		}
	}
}

// TestImpossibleHoursCostNothingInMoney: a flagged interval is charged 0 in
// its currency: neither unpriced nor what it recorded.
func TestImpossibleHoursCostNothingInMoney(t *testing.T) {
	for name, spoil := range map[string]func(*Record){
		"more hours than it can have held": func(r *Record) {
			r.Overruns = []Overrun{{Start: t0, PossibleEnd: t0.Add(10 * time.Minute)}}
		},
		"a wrong end after its start": func(r *Record) { r.Intervals[0].WrongEnd = true },
	} {
		t.Run(name, func(t *testing.T) {
			r := moneyRecords(t)[0]
			spoil(&r)
			row := Rows([]Record{r}, MonthOf(t0), t0.Add(time.Hour))[0]
			l := one(t, []Record{r}, MonthOf(t0), t0.Add(time.Hour))
			if !row.Impossible || row.Recorded == 0 || row.Amount == nil || row.Amount.Sign() != 0 || row.Cost != nil {
				t.Errorf("row %+v", row)
			}
			if !equalRat(l.Amounts["EUR"], new(big.Rat)) || l.UnpricedByteSeconds.Sign() != 0 || l.NotCharged != 1 {
				t.Errorf("line %+v", l)
			}
		})
	}
}

// readCSV is a CSV file as rows by column name, and its header.
func readCSV(t *testing.T, raw string) (header []string, rows []map[string]string) {
	t.Helper()
	recs, err := csv.NewReader(strings.NewReader(raw)).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range recs[1:] {
		row := map[string]string{}
		for i, v := range rec {
			row[recs[0][i]] = v
		}
		rows = append(rows, row)
	}
	return recs[0], rows
}

// TestMoneyColumns: the columns of the money come last, in a file that has
// any or of a site with a currency; a file without is the one of a site
// without prices, byte for byte.
func TestMoneyColumns(t *testing.T) {
	m, now := MonthOf(t0), t0.Add(time.Hour)
	rs := moneyRecords(t)
	write := func(e Export, rs []Record) (intervals, report string) {
		t.Helper()
		e.Month = m
		var a, b bytes.Buffer
		if err := e.WriteCSV(&a, Rows(rs, m, now)); err != nil {
			t.Fatal(err)
		}
		if err := e.WriteLinesCSV(&b, Figures(rs, m, now, nil)); err != nil {
			t.Fatal(err)
		}
		return a.String(), b.String()
	}
	plainRows, plainLines := write(Export{}, rs[2:])
	if strings.Contains(plainRows, "currency") || strings.Contains(plainLines, "currency") {
		t.Error("money columns in a file without money")
	}
	for name, file := range map[string]struct {
		e  Export
		rs []Record
	}{"a row in a currency": {Export{}, rs}, "a site with a currency": {Export{Currency: true}, rs[2:]}} {
		t.Run(name, func(t *testing.T) {
			intervals, report := write(file.e, file.rs)
			for plain, got := range map[string]string{plainRows: intervals, plainLines: report} {
				header, _ := readCSV(t, got)
				old, _ := readCSV(t, plain)
				if !slices.Equal(header, append(old, "currency", "amount")) {
					t.Errorf("header %v, want the old one, then currency and amount", header)
				}
			}
		})
	}

	intervals, report := write(Export{}, rs)
	_, rows := readCSV(t, intervals)
	for i, want := range [][3]string{{"", "EUR", "2.000000"}, {"", "USD", "4.000000"}, {"10.000000", "", ""}, {"", "", ""}} {
		if got := [3]string{rows[i]["cost_units"], rows[i]["currency"], rows[i]["amount"]}; got != want {
			t.Errorf("interval %d: %q, want %q", i, got, want)
		}
	}
	// One row per currency; the hours and the cost units on the first only, so
	// that a sum over the file is right.
	_, lines := readCSV(t, report)
	if len(lines) != 2 {
		t.Fatalf("%d lines, want one per currency: %v", len(lines), lines)
	}
	for i, want := range []map[string]string{
		{"team": "red", "gb_hours": "80.000000", "unpriced_gb_hours": "20.000000", "cost_units": "10.000000", "currency": "EUR", "amount": "2.000000"},
		{"team": "red", "gb_hours": "0.000000", "unpriced_gb_hours": "0.000000", "cost_units": "", "currency": "USD", "amount": "4.000000"},
	} {
		for k, v := range want {
			if lines[i][k] != v {
				t.Errorf("line %d: %s = %q, want %q", i, k, lines[i][k], v)
			}
		}
	}
}
