package billing

import (
	"bytes"
	"slices"
	"testing"
	"time"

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
