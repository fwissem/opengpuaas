package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// currencyWorld is a pool and the currency of the site, passed over by the
// publisher at times of the test.
type currencyWorld struct {
	t        *testing.T
	pool     *v1alpha1.GPUPool
	currency string
	unread   bool // the currency has not been read
}

func (w *currencyWorld) price(from time.Time, gb string) {
	for i, p := range w.pool.Spec.Pricing {
		if p.From.Time.Equal(from) {
			w.pool.Spec.Pricing[i].CostPerGBHour = gb
			return
		}
	}
	w.pool.Spec.Pricing = append(w.pool.Spec.Pricing, v1alpha1.PriceWeight{From: metav1.NewTime(from), CostPerGBHour: gb})
}

// pass is one pass at now; it returns the applied prices as "price currency",
// by their date.
func (w *currencyWorld) pass(now time.Time) map[time.Time]string {
	w.t.Helper()
	st := listedStatus(w.pool, nil)
	applyPricing(w.pool, &st, now, pricingSite{currency: func() (string, bool) { return w.currency, !w.unread }})
	raw, err := json.Marshal(st)
	if err != nil {
		w.t.Fatal(err)
	}
	w.pool.Status = v1alpha1.GPUPoolStatus{}
	if err := json.Unmarshal(raw, &w.pool.Status); err != nil {
		w.t.Fatal(err)
	}
	out := map[time.Time]string{}
	for _, a := range w.pool.Status.AppliedPricing {
		out[a.From.UTC()] = a.CostPerGBHour + " " + a.Currency
	}
	return out
}

// TestAppliedPricingCurrency: a price gets the currency of the site when the
// controller first sees it, and again only when the entry is edited: another
// currency later never renames a number, not even one not in force yet.
func TestAppliedPricingCurrency(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return now.Add(time.Duration(n) * 24 * time.Hour) }
	w := &currencyWorld{t: t, pool: gpuPool("pool-x", "", 3)}
	check := func(what string, got map[time.Time]string, want map[time.Time]string) {
		t.Helper()
		if len(got) != len(want) {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
		for at, v := range want {
			if got[at] != v {
				t.Errorf("%s: the price from %s is %q, want %q", what, at.Format(time.DateOnly), got[at], v)
			}
		}
	}

	w.price(day(-1), "0.5")
	w.price(day(1), "0.6")
	check("no currency", w.pass(now), map[time.Time]string{day(-1): "0.5 ", day(1): "0.6 "})
	w.currency = "EUR"
	w.price(day(2), "0.7")
	check("a first currency", w.pass(now), map[time.Time]string{day(-1): "0.5 ", day(1): "0.6 ", day(2): "0.7 EUR"})
	w.currency = "USD"
	w.price(day(3), "0.8")
	check("another currency", w.pass(now), map[time.Time]string{day(-1): "0.5 ", day(1): "0.6 ", day(2): "0.7 EUR", day(3): "0.8 USD"})
	w.price(day(1), "0.65")
	check("an edit before its date", w.pass(now), map[time.Time]string{day(-1): "0.5 ", day(1): "0.65 USD", day(2): "0.7 EUR", day(3): "0.8 USD"})
	w.currency = "GBP"
	w.price(day(1), "9")
	check("an edit once in force", w.pass(day(1).Add(time.Hour)), map[time.Time]string{day(-1): "0.5 ", day(1): "0.65 USD", day(2): "0.7 EUR", day(3): "0.8 USD"})
}

// TestAppliedPricingWaitsForTheCurrency: while the currency has not been read
// a new or edited price is not applied, since it would keep the wrong unit
// for good; the prices seen before stay.
func TestAppliedPricingWaitsForTheCurrency(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	hour := func(n int) time.Time { return now.Add(time.Duration(n) * time.Hour) }
	w := &currencyWorld{t: t, pool: gpuPool("pool-x", "", 3), currency: "EUR"}
	w.price(hour(-2), "1")
	w.price(hour(2), "2")
	w.price(hour(8), "3")
	w.pass(now)
	w.unread = true
	w.price(hour(2), "2.5")
	w.price(hour(1), "4")
	for _, at := range []time.Time{now.Add(time.Minute), hour(3)} {
		if got := w.pass(at); len(got) != 2 || got[hour(-2)] != "1 EUR" || got[hour(8)] != "3 EUR" {
			t.Errorf("before the currency is read, at %s: %v, want the two prices seen before", at, got)
		}
	}
	w.unread = false
	if got := w.pass(hour(4)); len(got) != 4 || got[hour(2)] != "2.5 EUR" || got[hour(1)] != "4 EUR" {
		t.Errorf("once it is read: %v", got)
	}
	if at, _ := billing.NewTariff(w.pool.Status.AppliedPricing).At(hour(3), billing.Attrs{}); at.PerGBHour.String() != "1" {
		t.Errorf("price %s at an hour already counted, want 1", at.PerGBHour)
	}
}

// TestCurrencyOfTheSite: the currency is read apart from the team keys; not
// read and none are two answers, and a value that is no currency never counts
// as none.
func TestCurrencyOfTheSite(t *testing.T) {
	r := &paramsReader{data: map[string]string{teams.ParamTeamLabel: "not a key!", billing.ParamCurrency: "euro"}}
	p := NewTeamPublisher(nil, nil, policyParamsKey)
	p.reader = r
	published := 0
	p.settingChanged = func() { published++ }
	ctx := testCtx(t)
	for i, step := range []struct {
		value, want string
		known       bool
	}{
		{"euro", "", false},
		{"EUR", "EUR", true},
		{"usd", "EUR", true},
		{"", "", true},
		{"USD", "USD", true},
	} {
		r.data[billing.ParamCurrency] = step.value
		if got, known := p.Currency(ctx); got != step.want || known != step.known {
			t.Errorf("step %d, %q: %q, known %v; want %q, %v", i, step.value, got, known, step.want, step.known)
		}
	}
	if published != 1 {
		t.Errorf("the pools were published %d times for the currency, want once, when it was first read", published)
	}
	if got, known := NewTeamPublisher(nil, nil, policyParamsKey).currencyRead(); known {
		t.Errorf("before any read: %q is known", got)
	}
	var none TeamPublisher
	if got, known := none.Currency(context.Background()); got != "" || !known {
		t.Errorf("without parameters: %q, known %v; want cost units", got, known)
	}
}
