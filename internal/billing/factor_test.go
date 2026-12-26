package billing

import (
	"bytes"
	"math/big"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// withFactor is a with the factor of a level.
func withFactor(a v1alpha1.AppliedPriceWeight, level, factor string) v1alpha1.AppliedPriceWeight {
	a.LevelFactors = append(slices.Clone(a.LevelFactors), v1alpha1.LevelFactor{Level: level, Factor: factor})
	return a
}

func levelAttrs(level string) Attrs {
	a := redAttrs()
	a.Level = level
	return a
}

// factorText is the factor stored with w; "" for none.
func factorText(w Weights) string { return weightString(w.Factor) }

// TestTariffFactor: the factor is the one of the level in the price in force;
// 1, and a level the price does not name, are no factor at all.
func TestTariffFactor(t *testing.T) {
	hour := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Hour) }
	tariff := NewTariff([]v1alpha1.AppliedPriceWeight{
		withFactor(withFactor(applied("1", hour(0)), "gold", "1.5"), "default", "1.000000"),
		withFactor(applied("1", hour(1)), "trial", "0"),
	})
	for _, tc := range []struct {
		at          int
		level, want string
	}{
		{0, "gold", "1.5"}, {0, "default", ""}, {0, "other", ""}, {0, "", ""}, {-1, "gold", ""}, {1, "gold", ""}, {1, "trial", "0"},
	} {
		if w, _ := tariff.At(hour(tc.at), levelAttrs(tc.level)); factorText(w) != tc.want {
			t.Errorf("hour %d, level %q: factor %q, want %q", tc.at, tc.level, factorText(w), tc.want)
		}
	}
}

// TestNextLevelOfAnotherPrice: the levels can be on different prices, while the
// currency is unread or two clocks give two lists. A hold of 1 GB from 0 to 10
// whose level changes at 4 has the price of its new level from then on, its
// factor and what the factor is of. The price changes at 2.
func TestNextLevelOfAnotherPrice(t *testing.T) {
	type list = []v1alpha1.AppliedPriceWeight
	hour := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
	entry := func(h int, gb, gold string) v1alpha1.AppliedPriceWeight {
		a := v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: metav1.NewTime(hour(h)), CostPerGBHour: gb}, EffectiveFrom: metav1.NewTime(hour(h))}
		if gold != "" {
			a = withFactor(a, "gold", gold)
		}
		return a
	}
	for _, tc := range []struct {
		name           string
		old, new       v1alpha1.AppliedPriceWeight
		from, to       string
		want, readable string // the bill, and with a known currency and right clocks
	}{
		{"a cut, but not for gold: gold to default", entry(-1, "10", "0.1"), entry(2, "2", ""), "gold", "default", "16.000000", "18.000000"},
		{"the same: default to gold", entry(-1, "10", "0.1"), entry(2, "2", ""), "default", "gold", "30.000000", "36.000000"},
		{"a rise, but a cut for gold: gold to default", entry(-1, "1", "3"), entry(2, "2", ""), "gold", "default", "16.000000", "22.000000"},
		{"the same: default to gold", entry(-1, "1", "3"), entry(2, "2", ""), "default", "gold", "16.000000", "18.000000"},
	} {
		unread := tc.new
		unread.CurrencyUnread = true
		for how, st := range map[string]v1alpha1.GPUPoolStatus{
			"known":          {AppliedPricing: list{tc.old, tc.new}},
			"unread":         {AppliedPricing: list{tc.old, unread}},
			"two clocks":     {AppliedPricing: list{tc.old, tc.new}, PricingByServerClock: &v1alpha1.PricingByClock{Applied: list{tc.old}}},
			"the other late": {AppliedPricing: list{tc.old}, PricingByServerClock: &v1alpha1.PricingByClock{Applied: list{tc.old, tc.new}}},
		} {
			r := newRecord()
			r.Memory = 1 << 30
			tariff := PoolTariff(&v1alpha1.GPUPool{Status: st})
			for h := range 11 {
				a := levelAttrs(tc.from)
				if h >= 4 {
					a = levelAttrs(tc.to)
				}
				r, _ = Next(r, Observation{Now: hour(h), Holding: true, HeldSince: hour(0), Attrs: a, AttrsKnown: true, Tariff: tariff})
			}
			want := tc.want
			if how == "known" {
				want = tc.readable
			}
			bill := new(big.Rat)
			for _, row := range Rows([]Record{r}, MonthOf(t0), hour(10)) {
				bill.Add(bill, row.Cost)
			}
			if got := Decimal(bill); got != want {
				t.Errorf("%s, %s: bill %s, want %s; %+v", tc.name, how, got, want, r.Intervals)
			}
		}
	}
}

// TestNextUnreadPriceForAnotherLevel: a price whose currency was not read is lower for
// level gold only. The others keep the price before it, and since when it counts, so of
// two clocks in two currencies the older price stays the older one. Gold has a newer
// price, so it pays by the other clock, as it would after any new price in USD.
func TestNextUnreadPriceForAnotherLevel(t *testing.T) {
	type list = []v1alpha1.AppliedPriceWeight
	entry := func(minutes int, card, currency string) v1alpha1.AppliedPriceWeight {
		at := metav1.NewTime(t0.Add(time.Duration(minutes) * time.Minute))
		return v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: at, CostPerCardHour: card}, EffectiveFrom: at, Currency: currency}
	}
	for gold, wantGold := range map[string]string{"0.25": "43.000000 EUR", "2": "1.000000 USD", "": "1.000000 USD"} {
		unread := entry(15, "2", "")
		unread.CurrencyUnread = true
		if gold != "" {
			unread = withFactor(unread, "gold", gold)
		}
		tariff := PoolTariff(&v1alpha1.GPUPool{Status: v1alpha1.GPUPoolStatus{AppliedPricing: list{entry(0, "43", "EUR")},
			PricingByServerClock: &v1alpha1.PricingByClock{Applied: list{entry(-15, "1", "USD"), unread}}}})
		for level, want := range map[string]string{"": "1.000000 USD", "gold": wantGold} {
			for how, start := range map[string]int{"open before": 5, "new": 20} {
				r := newRecord()
				r.Memory, r.Cards = 20<<30, 1
				for _, minute := range []int{start, 25, 40} {
					r, _ = Next(r, Observation{Now: t0.Add(time.Duration(minute) * time.Minute), Holding: true, HeldSince: t0.Add(time.Duration(start) * time.Minute),
						Attrs: levelAttrs(level), AttrsKnown: true, Tariff: tariff})
				}
				last := r.Intervals[len(r.Intervals)-1]
				if got := cost(r, last, 3600).FloatString(6) + " " + last.Weights.Currency; got != want {
					t.Errorf("factor %q for gold, level %q, %s: an hour costs %s, want %s", gold, level, how, got, want)
				}
			}
		}
	}
}

// TestNextLevelWhenThePriceIsGone: the price that an interval has is in no list
// any more, as after a wrong clock, when the level changes. It is not taken
// back, but the new level pays no more than by the price in force at its date.
func TestNextLevelWhenThePriceIsGone(t *testing.T) {
	entry := func(h int, gb string) v1alpha1.AppliedPriceWeight {
		at := metav1.NewTime(t0.Add(time.Duration(h) * time.Hour))
		return v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: at, CostPerGBHour: gb}, EffectiveFrom: at}
	}
	for name, tc := range map[string]struct {
		had  v1alpha1.AppliedPriceWeight
		left []v1alpha1.AppliedPriceWeight
		want string // what an hour costs the new level
	}{
		"more than the one before":      {withFactor(entry(1, "10"), "gold", "0.1"), []v1alpha1.AppliedPriceWeight{entry(-1, "2")}, "2.000000"},
		"less than the one before":      {withFactor(entry(1, "1"), "gold", "0.1"), []v1alpha1.AppliedPriceWeight{entry(-1, "2")}, "1.000000"},
		"none before: the pool is gone": {withFactor(entry(1, "1"), "gold", "0.1"), nil, ""},
	} {
		at := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
		r := newRecord()
		r.Memory = 1 << 30
		o := Observation{Now: at(2), Holding: true, HeldSince: at(2), Attrs: levelAttrs("gold"), AttrsKnown: true, Tariff: NewTariff([]v1alpha1.AppliedPriceWeight{entry(-1, "2"), tc.had})}
		r, _ = Next(r, o)
		o.Now, o.Attrs, o.Tariff = at(3), levelAttrs("default"), NewTariff(tc.left)
		r, _ = Next(r, o)
		last := r.Intervals[len(r.Intervals)-1]
		if got := Decimal(cost(r, last, 3600)); got != tc.want {
			t.Errorf("%s: an hour costs %q, want %q; %+v", name, got, tc.want, r.Intervals)
		}
	}
}

// TestNextLevelFactors: the factor changes with the level, from when the
// level is seen, and with the price, from its date, for the level the
// interval has; a record read back is not written again.
func TestNextLevelFactors(t *testing.T) {
	hour := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Hour) }
	p1 := withFactor(applied("1", hour(-1)), "gold", "2")
	p2 := withFactor(withFactor(applied("1", hour(3)), "gold", "3"), "default", "0.5")
	r := newRecord()
	for _, step := range []struct {
		now   int
		level string
		known bool
		want  []string // "level factor" of each interval
	}{
		{0, "default", true, []string{"default "}},
		{1, "gold", true, []string{"default ", "gold 2"}},
		{2, "default", true, []string{"default ", "gold 2", "default "}},
		{4, "", false, []string{"default ", "gold 2", "default ", "default 0.5"}}, // the namespace cannot be read
		{5, "gold", true, []string{"default ", "gold 2", "default ", "default 0.5", "gold 3"}},
	} {
		o := holding(t0, hour(step.now), levelAttrs(step.level), p1, p2)
		o.AttrsKnown = step.known
		r, _ = next(t, r, o)
		var got []string
		for _, iv := range r.Intervals {
			got = append(got, iv.Level+" "+factorText(iv.Weights))
		}
		if !slices.Equal(got, step.want) {
			t.Fatalf("hour %d: %q, want %q", step.now, got, step.want)
		}
		r = stored(t, r)
		if _, changed := Next(r, o); changed {
			t.Errorf("hour %d: the record read back is written again", step.now)
		}
	}
	if at := r.Intervals[3].Start; !at.Equal(hour(3)) {
		t.Errorf("the new price splits at %s, want its date", at)
	}
}

// TestFactorColumns: administrators get the list price and the factor;
// a user gets what an hour costs him, and no more columns than before.
func TestFactorColumns(t *testing.T) {
	a := levelAttrs("gold")
	a.Weights = Weights{PerGBHour: weight(t, "0.1"), PerCardHour: weight(t, "3"), From: t0, Factor: weight(t, "1.5")}
	plain := redAttrs()
	plain.Weights = Weights{PerGBHour: weight(t, "0.1"), From: t0}
	rs := []Record{
		closedRecord("a", "ns-a", 20*gi, 0, a, t0, t0.Add(time.Hour)),
		closedRecord("b", "ns-a", 160*gi, 2, a, t0, t0.Add(time.Hour)),
		closedRecord("c", "ns-a", 20*gi, 0, plain, t0, t0.Add(time.Hour)),
	}
	rows := Rows(rs, MonthOf(t0), t0.Add(time.Hour))
	file := func(admin bool, rows []Row) (header []string, cells []map[string]string) {
		t.Helper()
		var buf bytes.Buffer
		if err := (Export{Month: MonthOf(t0), Admin: admin}).WriteCSV(&buf, rows); err != nil {
			t.Fatal(err)
		}
		return readCSV(t, buf.String())
	}
	old, _ := file(true, rows[2:])
	user, mine := file(false, rows)
	admin, all := file(true, rows)
	if !slices.Equal(user, old) {
		t.Errorf("a user's columns %v, want those of a site without factors", user)
	}
	if !slices.Equal(admin, append(slices.Clone(old), "currency", "amount", "level_factor", "discount_percent", "discount_from")) {
		t.Errorf("an administrator's columns %v", admin)
	}
	for i, want := range []struct{ gb, card, list, factor, cost string }{
		{"0.150000", "4.500000", "0.100000", "1.500000", "3.000000"},
		{"0.150000", "4.500000", "0.100000", "1.500000", "9.000000"},
		{"0.100000", "", "0.100000", "", "2.000000"},
	} {
		if got := mine[i]; got["cost_per_gb_hour"] != want.gb || got["cost_per_card_hour"] != want.card || got["cost_units"] != want.cost {
			t.Errorf("a user's row %d: %v, want %+v", i, got, want)
		}
		if got := all[i]; got["cost_per_gb_hour"] != want.list || got["level_factor"] != want.factor || got["cost_units"] != want.cost {
			t.Errorf("an administrator's row %d: %v, want %+v", i, got, want)
		}
	}
}
