package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
// a new or edited price has none and is marked, since it would keep the wrong
// unit for good; the others stay as they are. Once it is read, the last one in
// force counts in full from then on, not one superseded meanwhile.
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
		got := w.pass(at)
		if len(got) != 4 || got[hour(-2)] != "1 EUR" || got[hour(1)] != "4 " || got[hour(2)] != "2.5 " || got[hour(8)] != "3 EUR" {
			t.Errorf("before the currency is read, at %s: %v, want the edited ones without a currency", at, got)
		}
		for _, a := range w.pool.Status.AppliedPricing {
			if a.CurrencyUnread != (a.Currency == "") {
				t.Errorf("at %s: the mark of %+v", at, a)
			}
		}
	}
	w.unread = false
	for range 2 { // and only once
		if got := w.pass(hour(4)); len(w.pool.Status.AppliedPricing) != 5 || got[hour(2)] != "2.5 EUR" || got[hour(1)] != "4 " {
			t.Errorf("once it is read: %+v", w.pool.Status.AppliedPricing)
		}
	}
	if at, _ := billing.NewTariff(w.pool.Status.AppliedPricing).At(hour(4), billing.Attrs{}); !at.From.Equal(hour(4)) || at.Currency != "EUR" {
		t.Errorf("once it is read: the price in force is %+v, want the edited one from now", at)
	}
}

// TestAppliedPricingWithTwoEntriesOfADate: an entry that was in force without
// a currency, and the one that followed it, both stay; the first goes before
// the list is longer than the CRD allows, the date never being seen again.
func TestAppliedPricingWithTwoEntriesOfADate(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	w := &currencyWorld{t: t, pool: gpuPool("pool-x", "", 3)}
	for i := range maxAppliedPricing / 2 {
		w.unread = true
		w.price(now.Add(time.Duration(2*i)*time.Hour), "1")
		w.pass(now.Add(time.Duration(2*i) * time.Hour))
		w.unread = false
		w.pass(now.Add(time.Duration(2*i+1) * time.Hour))
	}
	if n := len(w.pool.Status.AppliedPricing); n != maxAppliedPricing {
		t.Fatalf("%d entries, want two for each date", n)
	}
	w.price(now.Add(1000*time.Hour), "2")
	w.pass(now.Add(500 * time.Hour))
	if got := w.pool.Status.AppliedPricing; len(got) != maxAppliedPricing || got[0].CurrencyUnread || !got[0].From.Time.Equal(now) || !got[1].CurrencyUnread {
		t.Errorf("%d entries, the first %+v; want the oldest without a currency gone", len(got), got[0])
	}
}

// TestAnnouncedPriceWhileItsEditWaits: while the currency of an edited price is
// not known, an hour costs the lower of the price before and of the edited one,
// never the announced one that is no longer wanted; once it is known the
// edited price counts.
func TestAnnouncedPriceWhileItsEditWaits(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	for _, tc := range []struct{ old, edited, want string }{
		{"0.5", "0.4", "7.800000"}, // review R2: 9.6 when the cut disappeared
		{"0.5", "3", "20.000000"},
		{"3", "2", "16.000000"}, // 1 until 16:00, then 2
		{"3", "5", "28.000000"},
	} {
		w := &currencyWorld{t: t, pool: gpuPool("pool-x", "", 3)}
		w.price(hour(-9), "1")
		w.price(hour(13), tc.old)
		w.pass(hour(7))
		w.unread = true
		w.price(hour(13), tc.edited)
		for h := 12; h < 16; h++ {
			w.pass(hour(h))
		}
		w.unread = false
		w.pass(hour(16))
		if got := billOf(billing.NewTariff(w.pool.Status.AppliedPricing), aSlice, hour(8), hour(20)); got != tc.want {
			t.Errorf("%s from 13:00 edited to %s at 12:00: %s, want %s; applied %+v", tc.old, tc.edited, got, tc.want, w.pool.Status.AppliedPricing)
		}
	}
}

// TestCurrencyOfTheSite: a new price takes the currency that the API server
// has now. One that cannot be read, or that is none, is not "no currency".
func TestCurrencyOfTheSite(t *testing.T) {
	r := &paramsReader{data: map[string]string{}}
	currency := liveCurrency(r, policyParamsKey)
	for i, step := range []struct {
		value, want string
		known       bool
	}{
		{"euro", "", false},
		{"EUR", "EUR", true},
		{"usd", "", false}, // not the last valid one: the price would keep it
		{"", "", true},
		{"USD", "USD", true},
	} {
		r.data[billing.ParamCurrency] = step.value
		if got, known := currency(testCtx(t)); got != step.want || known != step.known {
			t.Errorf("step %d, %q: %q, known %v; want %q, %v", i, step.value, got, known, step.want, step.known)
		}
	}
	r.data = nil
	if got, known := currency(testCtx(t)); known {
		t.Errorf("without its ConfigMap: %q is known", got)
	}
	if got, known := liveCurrency(r, types.NamespacedName{})(context.Background()); got != "" || !known {
		t.Errorf("an installation without parameters: %q, known %v; want cost units", got, known)
	}
}

// TestPublisherReadsTheLiveCurrency: the publisher of a manager asks the API
// server, not its cache, which can be behind a change; and once for a pass.
func TestPublisherReadsTheLiveCurrency(t *testing.T) {
	live := &countedParams{paramsReader: paramsReader{data: map[string]string{billing.ParamCurrency: "USD"}}}
	tp := NewTeamPublisher(nil, nil, policyParamsKey)
	tp.reader = &paramsReader{data: map[string]string{billing.ParamCurrency: "EUR"}} // the cache, behind
	r := &GPUReservationReconciler{apiReader: live, teamPublisher: tp}
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	s := &poolServer{pool: gpuPool("pool-x", "", 3)}
	s.pool.ResourceVersion = "7"
	s.pool.Spec.Pricing = []v1alpha1.PriceWeight{
		{From: metav1.NewTime(now.Add(-time.Hour)), CostPerGBHour: "1"}, {From: metav1.NewTime(now.Add(time.Hour)), CostPerGBHour: "2"}}
	p := r.newSizesPublisher(nil)
	p.writer, p.now = s, func() time.Time { return now }
	if err := s.pass(p); err != nil {
		t.Fatal(err)
	}
	for _, a := range s.pool.Status.AppliedPricing {
		if a.Currency != "USD" {
			t.Errorf("the price %s is in %q, want USD", a.CostPerGBHour, a.Currency)
		}
	}
	if len(s.pool.Status.AppliedPricing) != 2 || live.reads != 1 {
		t.Errorf("%d prices after %d reads, want 2 after one", len(s.pool.Status.AppliedPricing), live.reads)
	}
	if err := s.pass(p); err != nil || live.reads != 1 {
		t.Errorf("a pass without a new price: %v, %d reads, want none more", err, live.reads)
	}
}

type countedParams struct {
	paramsReader
	reads int
}

func (c *countedParams) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.reads++
	return c.paramsReader.Get(ctx, key, obj, opts...)
}

// TestWaitingPricesAreSaid: a price that waits for the currency is not
// reported as applied, and the publisher comes back for it by itself.
func TestWaitingPricesAreSaid(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	known := false
	s := &poolServer{pool: gpuPool("pool-x", "", 3)}
	s.pool.ResourceVersion = "7"
	s.pool.Spec.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(now.Add(-time.Hour)), CostPerGBHour: "1"}}
	p := &SizesPublisher{writer: s, now: func() time.Time { return now }, currency: func(context.Context) (string, bool) { return "EUR", known }}
	said := func() string {
		c := meta.FindStatusCondition(s.pool.Status.Conditions, v1alpha1.PoolConditionPricingApplied)
		if c == nil {
			return "nothing"
		}
		return string(c.Status) + " " + c.Reason
	}
	if err := s.pass(p); !errors.Is(err, errPricesWait) {
		t.Errorf("the pass: %v, want an error, so that it is tried again", err)
	}
	if got := said(); got != "False "+v1alpha1.PoolReasonCurrencyUnread || len(s.pool.Status.AppliedPricing) != 1 || !s.pool.Status.AppliedPricing[0].CurrencyUnread {
		t.Errorf("while the price waits: %s, applied %v", got, s.pool.Status.AppliedPricing)
	}
	known = true
	if err := s.pass(p); err != nil {
		t.Error(err)
	}
	if got := said(); got != "True "+v1alpha1.PoolReasonPricingApplied || len(s.pool.Status.AppliedPricing) != 2 || s.pool.Status.AppliedPricing[1].Currency != "EUR" {
		t.Errorf("once it is read: %s, applied %v", got, s.pool.Status.AppliedPricing)
	}
}

// TestCurrencyChangePublishesThePools: a change of the parameter wakes the
// prices that wait for a valid one, valid team keys or not.
func TestCurrencyChangePublishesThePools(t *testing.T) {
	for _, key := range []string{"not a key!", testTeamKey} {
		r := &paramsReader{data: map[string]string{teams.ParamTeamLabel: key}}
		p := NewTeamPublisher(nil, nil, policyParamsKey)
		p.reader = r
		published := 0
		p.settingChanged = func() { published++ }
		for i, step := range []struct {
			value string
			want  int
		}{{"euro", 1}, {"euro", 1}, {"EUR", 2}, {"EUR", 2}, {"", 3}} {
			r.data[billing.ParamCurrency] = step.value
			if p.readSettings(testCtx(t)); published != step.want {
				t.Errorf("team key %q, step %d, %q: the pools were published %d times, want %d", key, i, step.value, published, step.want)
			}
		}
	}
}
