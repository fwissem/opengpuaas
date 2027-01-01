package billing

import (
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestPricedAsBilled: on every reviewed case of the prices, an hour that is
// billed has a price here, 0 included, and one billed without a price has
// none; the answer turns exactly where the bill does.
func TestPricedAsBilled(t *testing.T) {
	priced, unpriced := 0, 0
	for _, c := range readCases(t).Times {
		tariff, h := NewTariff(c.applied()), Holding{Memory: c.MemoryBytes, Cards: c.Cards}
		for _, iv := range c.Expected.Intervals {
			want := iv.Export != nil
			if want {
				priced++
			} else {
				unpriced++
			}
			last := iv.Start
			if iv.End != nil {
				last = iv.End.Add(-time.Second)
			}
			level := c.observe(iv.Start).Attrs.Level
			for _, at := range []time.Time{iv.Start, last} {
				p := tariff.Priced(h, level, at)
				if p.Now != want || p.Unread {
					t.Errorf("%s at %s: %+v, billed with a price: %v", c.ID, at, p, want)
				}
				if !p.Changes.IsZero() && (!p.Changes.After(at) || tariff.Priced(h, level, p.Changes).Now == want ||
					tariff.Priced(h, level, p.Changes.Add(-time.Second)).Now != want) {
					t.Errorf("%s at %s: it does not turn at %s", c.ID, at, p.Changes)
				}
			}
		}
	}
	if priced == 0 || unpriced == 0 {
		t.Fatalf("%d intervals with a price, %d without: the cases show nothing", priced, unpriced)
	}
}

// TestLastChange: nothing changes from there on, by either clock, however far.
func TestLastChange(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	far, farther := now.AddDate(101, 0, 0), now.AddDate(280, 0, 0)
	entry := func(at time.Time) v1alpha1.AppliedPriceWeight {
		return v1alpha1.AppliedPriceWeight{EffectiveFrom: metav1.NewTime(at), Currency: "EUR", CostPerGBHour: "1"}
	}
	for name, tt := range map[string]struct {
		applied, byServer []v1alpha1.AppliedPriceWeight
		want              time.Time
	}{
		"no price":           {want: now},
		"in force":           {applied: []v1alpha1.AppliedPriceWeight{entry(now.Add(-time.Hour))}, want: now},
		"far":                {applied: []v1alpha1.AppliedPriceWeight{entry(now), entry(far)}, want: far},
		"the other clock":    {applied: []v1alpha1.AppliedPriceWeight{entry(now)}, byServer: []v1alpha1.AppliedPriceWeight{entry(now), entry(farther)}, want: farther},
		"both, other sooner": {applied: []v1alpha1.AppliedPriceWeight{entry(farther)}, byServer: []v1alpha1.AppliedPriceWeight{entry(far)}, want: farther},
	} {
		t.Run(name, func(t *testing.T) {
			tariff := PoolTariff(&v1alpha1.GPUPool{Status: v1alpha1.GPUPoolStatus{AppliedPricing: tt.applied, PricingByServerClock: &v1alpha1.PricingByClock{Applied: tt.byServer}}})
			if got := tariff.LastChange(now, Attrs{}); !got.Equal(tt.want) {
				t.Errorf("last change %s, want %s", got, tt.want)
			}
		})
	}
}

// TestLevels: those named by either clock, once each, and the rest.
func TestLevels(t *testing.T) {
	entry := func(levels ...string) (a v1alpha1.AppliedPriceWeight) {
		for _, l := range levels {
			a.LevelFactors = append(a.LevelFactors, v1alpha1.LevelFactor{Level: l, Factor: "0"})
		}
		return a
	}
	pool := &v1alpha1.GPUPool{Status: v1alpha1.GPUPoolStatus{AppliedPricing: []v1alpha1.AppliedPriceWeight{entry("gold"), entry("silver", "gold")}}}
	if got, want := PoolTariff(pool).Levels(), []string{"", "gold", "silver"}; !slices.Equal(got, want) {
		t.Errorf("one clock: %q, want %q", got, want)
	}
	pool.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: []v1alpha1.AppliedPriceWeight{entry("bronze", "gold")}}
	if got, want := PoolTariff(pool).Levels(), []string{"", "bronze", "gold", "silver"}; !slices.Equal(got, want) {
		t.Errorf("two clocks: %q, want %q", got, want)
	}
}

func TestPriced(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	entry := func(d int, gb, card string) v1alpha1.AppliedPriceWeight {
		from := metav1.NewTime(day(d))
		return v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: from, CostPerGBHour: gb, CostPerCardHour: card}, EffectiveFrom: from, Currency: "EUR"}
	}
	unread := func(a v1alpha1.AppliedPriceWeight) v1alpha1.AppliedPriceWeight {
		a.Currency, a.CurrencyUnread = "", true
		return a
	}
	units := entry(1, "2", "")
	units.Currency = ""
	factor := entry(1, "2", "")
	factor.LevelFactors = []v1alpha1.LevelFactor{{Level: "gold", Factor: "0"}}
	type list = []v1alpha1.AppliedPriceWeight
	slice, cards := Holding{Memory: 1 << 30}, Holding{Memory: 2 << 30, Cards: 2}
	for _, tt := range []struct {
		name         string
		node, server list // server nil: the clocks agree
		h            Holding
		level        string
		now, notRead bool
		changes      int // the day; 0: never
	}{
		{name: "no price", h: slice},
		{name: "a price", node: list{entry(1, "2", "")}, h: slice, now: true},
		{name: "free, written", node: list{entry(1, "0", "")}, h: slice, now: true},
		{name: "free by a factor", node: list{factor}, h: slice, level: "gold", now: true},
		{name: "a level without a factor", node: list{factor}, h: slice, level: "default", now: true},
		{name: "no currency in the installation", node: list{units}, h: slice, now: true},
		{name: "a card price, a slice", node: list{entry(1, "", "2")}, h: slice},
		{name: "a card price, cards", node: list{entry(1, "", "2")}, h: cards, now: true},
		{name: "a memory price, cards", node: list{entry(1, "2", "")}, h: cards, now: true},
		{name: "starts later", node: list{entry(28, "2", "")}, h: slice, changes: 28},
		{name: "the first entry prices no slice", node: list{entry(20, "", "2"), entry(28, "2", "")}, h: slice, changes: 28},
		{name: "ends", node: list{entry(1, "2", ""), entry(28, "", "2")}, h: slice, now: true, changes: 28},
		{name: "ended", node: list{entry(1, "2", ""), entry(20, "", "2")}, h: slice},
		{name: "a new price only", node: list{entry(1, "2", ""), entry(28, "3", "")}, h: slice, now: true},
		{name: "currency not known", node: list{unread(entry(1, "2", ""))}, h: slice, notRead: true},
		{name: "currency not known, a price before", node: list{entry(1, "2", ""), unread(entry(20, "3", ""))}, h: slice, now: true},
		{name: "currency of a card price not known, a slice", node: list{unread(entry(1, "", "2"))}, h: slice},
		{name: "currency not known of a price to come", node: list{unread(entry(28, "2", ""))}, h: slice},
		{name: "by one clock only", node: list{entry(1, "2", "")}, server: list{}, h: slice},
		{name: "by the second clock later", node: list{entry(1, "2", "")}, server: list{entry(28, "2", "")}, h: slice, changes: 28},
		{name: "by both clocks", node: list{entry(1, "2", "")}, server: list{entry(20, "2", "")}, h: slice, now: true},
		{name: "currency not known by the second clock", node: list{entry(1, "2", "")}, server: list{unread(entry(1, "2", ""))}, h: slice, notRead: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pool := &v1alpha1.GPUPool{Status: v1alpha1.GPUPoolStatus{AppliedPricing: tt.node}}
			if tt.server != nil {
				pool.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: tt.server}
			}
			want := Priced{Now: tt.now, Unread: tt.notRead}
			if tt.changes != 0 {
				want.Changes = day(tt.changes)
			}
			if got := PoolTariff(pool).Priced(tt.h, tt.level, day(26)); got != want {
				t.Errorf("%+v, want %+v", got, want)
			}
		})
	}
	later := PoolTariff(&v1alpha1.GPUPool{Status: v1alpha1.GPUPoolStatus{AppliedPricing: list{entry(1, "2", ""), entry(20, "3", ""), unread(entry(28, "2", ""))}}})
	for to, want := range map[int]bool{27: false, 28: false, 29: true} {
		if got := later.UnreadWithin(slice, day(2), day(to)); got != want {
			t.Errorf("a currency not known from the 28th, up to the %d: %v", to, got)
		}
	}
	if got := (&Tariff{}).Priced(slice, "", time.Time{}); got != (Priced{}) {
		t.Errorf("no tariff: %+v", got)
	}
}
