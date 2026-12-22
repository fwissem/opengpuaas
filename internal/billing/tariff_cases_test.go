package billing

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"os"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// casesFile holds the reviewed cases of the prices: every amount in it was
// computed apart, with exact fractions.
const casesFile = "testdata/price-cases.json"

// costUnits names, in the file, the amounts without a currency.
const costUnits = "cost units"

type priceCases struct {
	Times     []timeCase
	Segments  []segmentCase
	Estimates []estimateCase
	Inputs    []struct {
		Field, Value, Why string
		Valid             bool
	}
}

// casePrice is a price of a pool in the file.
type casePrice struct {
	v1alpha1.PriceWeight
	Currency     *string
	FirstSeen    *time.Time
	LevelFactors map[string]string `json:"levelFactors"`
}

// timeCase is a reservation and its pool over time, and its report.
type timeCase struct {
	ID          string
	MemoryBytes int64
	Cards       int32
	Holds       []struct{ Start, End *time.Time }
	Pricing     []casePrice
	Levels      []struct {
		At    time.Time
		Level string
	}
	Teams []struct {
		At   time.Time
		Team string
	}
	Discounts []struct {
		Team, Percent string
		From          time.Time
	}
	Now             *time.Time
	NoWritesBetween []time.Time
	Month           string
	Expected        struct {
		Intervals []struct {
			Start            time.Time
			End              *time.Time
			Seconds          int64
			Export, Currency *string
		}
		Totals          map[string]struct{ Export, Screen string }
		UnpricedGBHours string
	}
}

// segmentCase is amounts added up, each of its own hours, size and price.
type segmentCase struct {
	ID       string
	Segments []struct {
		Hours, Quantity         string
		Weight, Currency        *string
		State                   string
		Factor, DiscountPercent string
	}
	Expected struct {
		Exact, Unit, Screen, Export, UnpricedGBHours string
		RowScreens                                   []string
		Groups                                       map[string]string
	}
}

func readCases(t *testing.T) priceCases {
	t.Helper()
	raw, err := os.ReadFile(casesFile)
	if err != nil {
		t.Fatal(err)
	}
	var c priceCases
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if len(c.Times) == 0 || len(c.Segments) == 0 || len(c.Inputs) == 0 {
		t.Fatalf("%s: a list is empty", casesFile)
	}
	return c
}

func orEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (c timeCase) applied() []v1alpha1.AppliedPriceWeight { return appliedOf(c.Pricing) }

// appliedOf are prices as the controller applied them.
func appliedOf(prices []casePrice) []v1alpha1.AppliedPriceWeight {
	var out []v1alpha1.AppliedPriceWeight
	for _, p := range prices {
		a := v1alpha1.AppliedPriceWeight{PriceWeight: p.PriceWeight, EffectiveFrom: p.From, Currency: orEmpty(p.Currency)}
		if p.FirstSeen != nil && p.FirstSeen.After(p.From.Time) {
			a.EffectiveFrom = metav1.NewTime(*p.FirstSeen)
		}
		for level, factor := range p.LevelFactors {
			a.LevelFactors = append(a.LevelFactors, v1alpha1.LevelFactor{Level: level, Factor: factor})
		}
		out = append(out, a)
	}
	return out
}

// observe is the reservation at the instant at.
func (c timeCase) observe(at time.Time) Observation {
	o := Observation{Now: at, Attrs: redAttrs(), AttrsKnown: true, Tariff: NewTariff(c.applied()), Released: true}
	for _, l := range c.Levels {
		if !l.At.After(at) {
			o.Attrs.Level = l.Level
		}
	}
	for _, m := range c.Teams {
		if !m.At.After(at) {
			o.Attrs.Team = m.Team
		}
		var applied []v1alpha1.AppliedTeamDiscount
		for _, d := range c.Discounts {
			if d.Team == m.Team {
				applied = append(applied, off(d.Percent, d.From))
			}
		}
		o.Tariff.SetDiscounts(m.Team, time.Time{}, applied)
	}
	for _, h := range c.Holds {
		if h.Start.After(at) {
			break
		}
		o.Holding, o.HeldSince = true, *h.Start
		if h.End != nil && !h.End.After(at) {
			o.Holding, o.HeldSince, o.HoldEndedAt = false, *h.End, *h.End
			o.PendingCloses = append(o.PendingCloses, Hold{Start: *h.Start, End: *h.End, Reason: v1alpha1.UsageCloseReleased})
		}
	}
	return o
}

// record is the record the controller writes, at each change that the store
// answers, and the time of the report.
func (c timeCase) record(t *testing.T) (r Record, last time.Time) {
	t.Helper()
	at := slices.Clone(c.NoWritesBetween)
	for _, h := range c.Holds {
		at = append(at, *h.Start)
		if h.End != nil {
			at = append(at, *h.End)
		}
	}
	for _, p := range c.applied() {
		at = append(at, p.EffectiveFrom.Time)
	}
	for _, l := range c.Levels {
		at = append(at, l.At)
	}
	for _, m := range c.Teams {
		at = append(at, m.At)
	}
	for _, d := range c.Discounts {
		at = append(at, d.From)
	}
	if c.Now != nil {
		at = append(at, *c.Now)
		at = slices.DeleteFunc(at, c.Now.Before)
	}
	slices.SortFunc(at, time.Time.Compare)
	r = newRecord()
	r.Memory, r.Cards = c.MemoryBytes, c.Cards
	for _, x := range at {
		if len(c.NoWritesBetween) == 2 && !x.Before(c.NoWritesBetween[0]) && x.Before(c.NoWritesBetween[1]) {
			continue
		}
		r, _ = next(t, r, c.observe(x))
	}
	return r, at[len(at)-1]
}

// TestPriceCases: the report of each case, interval by interval and in total.
func TestPriceCases(t *testing.T) {
	for _, c := range readCases(t).Times {
		t.Run(c.ID, func(t *testing.T) {
			r, last := c.record(t)
			m := MonthOf(*c.Holds[0].Start)
			if c.Month != "" {
				m, _ = ParseMonth(c.Month)
			}
			rows := Rows([]Record{r}, m, last)
			if len(rows) != len(c.Expected.Intervals) {
				t.Fatalf("%d rows, want %d: %+v", len(rows), len(c.Expected.Intervals), rows)
			}
			for i, want := range c.Expected.Intervals {
				row := rows[i]
				amount, currency := row.Amount, row.Weights.Currency
				if amount == nil { // cost units, or no price for what it holds
					amount, currency = row.Cost, ""
				}
				var end time.Time
				if want.End != nil {
					end = *want.End
				}
				if !row.Start.Equal(want.Start) || !row.End.Equal(end) || row.Seconds != want.Seconds ||
					decimal(amount) != orEmpty(want.Export) || currency != orEmpty(want.Currency) {
					t.Errorf("row %d: %s to %s, %d s, %q %q, want %+v", i, row.Start, row.End, row.Seconds, decimal(amount), currency, want)
				}
			}
			total := NewLine(Key{})
			for _, l := range Figures([]Record{r}, m, last, nil) {
				total.Add(l)
			}
			got := amountsOf(total)
			if len(got) != len(c.Expected.Totals) {
				t.Errorf("totals %v, want %v", got, c.Expected.Totals)
			}
			for cur, want := range c.Expected.Totals {
				if decimal(got[cur]) != want.Export || Cents(got[cur]) != want.Screen {
					t.Errorf("total %s %s and %s on a page, want %+v", decimal(got[cur]), cur, Cents(got[cur]), want)
				}
			}
			unpriced := "0.000000"
			if c.Expected.UnpricedGBHours != "" {
				unpriced = c.Expected.UnpricedGBHours
			}
			if decimal(total.UnpricedGBHours()) != unpriced {
				t.Errorf("unpriced GB-hours %s, want %s", decimal(total.UnpricedGBHours()), unpriced)
			}
		})
	}
}

// amountsOf are the amounts of l by currency, the cost units among them.
func amountsOf(l Line) map[string]*big.Rat {
	out := map[string]*big.Rat{}
	maps.Copy(out, l.Amounts)
	if l.Cost != nil {
		out[costUnits] = l.Cost
	}
	return out
}

// TestPriceSegments: amounts are added up exactly, by currency, and rounded
// once, when written.
func TestPriceSegments(t *testing.T) {
	for _, c := range readCases(t).Segments {
		t.Run(c.ID, func(t *testing.T) {
			var rs []Record
			for i, s := range c.Segments {
				if s.State == "waiting" {
					continue // it holds nothing: no interval
				}
				a := redAttrs()
				if s.Weight != nil {
					p := in(orEmpty(s.Currency), *s.Weight, t0)
					tariff := NewTariff([]v1alpha1.AppliedPriceWeight{withFactor(p, a.Level, s.Factor)})
					tariff.SetDiscounts(a.Team, time.Time{}, []v1alpha1.AppliedTeamDiscount{off(s.DiscountPercent, t0)})
					a.Weights, _ = tariff.At(t0, a)
				}
				hours, err := time.ParseDuration(s.Hours + "h")
				if err != nil {
					t.Fatal(err)
				}
				bytes := new(big.Rat).Mul(rat(t, s.Quantity), new(big.Rat).SetInt64(gi)).Num().Int64()
				rs = append(rs, closedRecord(fmt.Sprint("u", i), "ns-a", bytes, 0, a, t0, t0.Add(hours)))
			}
			m, now, want := MonthOf(t0), t0.Add(100*time.Hour), c.Expected
			l := one(t, rs, m, now)
			got := amountsOf(l)
			unit := orEmpty(c.Segments[0].Currency)
			if unit == "" {
				unit = costUnits
			}
			switch {
			case want.Groups != nil:
				if len(got) != len(want.Groups) {
					t.Errorf("amounts %v, want %v", got, want.Groups)
				}
				for cur, v := range want.Groups {
					if decimal(got[cur]) != v {
						t.Errorf("%s %s, want %s", decimal(got[cur]), cur, v)
					}
				}
			case want.UnpricedGBHours != "":
				if len(got) != 0 || decimal(l.UnpricedGBHours()) != want.UnpricedGBHours {
					t.Errorf("amounts %v, %s unpriced GB-hours, want none and %s", got, decimal(l.UnpricedGBHours()), want.UnpricedGBHours)
				}
			case len(got) != 1 || !equalRat(got[unit], rat(t, want.Exact)):
				t.Errorf("amounts %v, want %s %s only", got, want.Exact, unit)
			case want.Screen != "" && Cents(got[unit]) != want.Screen || want.Export != "" && decimal(got[unit]) != want.Export:
				t.Errorf("%s on a page and %s in a file, want %s and %s", Cents(got[unit]), decimal(got[unit]), want.Screen, want.Export)
			}
			for i, v := range want.RowScreens {
				if row := Rows(rs, m, now)[i]; Cents(row.Amount) != v {
					t.Errorf("row %d: %s, want %s", i, Cents(row.Amount), v)
				}
			}
		})
	}
}

// TestPriceInputs: what each field takes, no more.
func TestPriceInputs(t *testing.T) {
	parse := map[string]func(string) error{
		"price":    func(s string) error { _, err := ParseWeight(s); return err },
		"currency": func(s string) error { _, err := ParseCurrency(s); return err },
		"factor":   func(s string) error { _, err := ParseFactor(s); return err },
		"discount": func(s string) error { _, err := ParsePercent(s); return err },
	}
	for _, c := range readCases(t).Inputs {
		if err := parse[c.Field](c.Value); (err == nil) != c.Valid {
			t.Errorf("%s %q: %v, want valid %v (%s)", c.Field, c.Value, err, c.Valid, c.Why)
		}
	}
}
