package controller

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// twoClocks are the node's clock and that of the API server, each off from the
// right time now.
type twoClocks struct {
	now          time.Time
	node, server time.Duration
	undated      bool // the API server's answers have no date
}

// publisher is a sizes publisher that has them.
func (c *twoClocks) publisher(w client.Client) *SizesPublisher {
	return &SizesPublisher{writer: w, now: func() time.Time { return c.now.Add(c.node) },
		serverDate: func(context.Context) (time.Time, error) {
			if c.undated {
				return time.Time{}, nil
			}
			return c.now.Add(c.server), nil
		}}
}

// wrongClocks are the ways in which one of the two is wrong or not known.
var wrongClocks = map[string]twoClocks{
	"the node ahead":        {node: 3 * time.Hour},
	"the node behind":       {node: -3 * time.Hour},
	"the API server ahead":  {server: 3 * time.Hour},
	"the API server behind": {server: -3 * time.Hour},
	"no date":               {undated: true},
}

// clockedPool is a pool and its publisher.
type clockedPool struct {
	t *testing.T
	twoClocks
	s *poolServer
	p *SizesPublisher
}

func newClockedPool(t *testing.T, prices ...v1alpha1.PriceWeight) *clockedPool {
	t.Helper()
	c := &clockedPool{t: t, s: &poolServer{pool: gpuPool("pool-x", "", 3)}}
	c.s.pool.ResourceVersion, c.s.pool.Spec.Pricing = "7", prices
	c.p = c.publisher(c.s)
	return c
}

// edit writes the prices of the pool, as an administrator does.
func (c *clockedPool) edit(prices []v1alpha1.PriceWeight) {
	if !equality.Semantic.DeepEqual(c.s.pool.Spec.Pricing, prices) {
		c.s.pool.Spec.Pricing, c.s.pool.Generation = prices, c.s.pool.Generation+1
	}
}

// pass is one pass at the right time now; it tells whether it comes back by
// itself.
func (c *clockedPool) pass(now time.Time) (again bool) {
	c.t.Helper()
	c.now = now
	err := c.s.pass(c.p)
	if err != nil && !errors.Is(err, errPricesWait) {
		c.t.Fatal(err)
	}
	return err != nil
}

// aSlice and aCard are holdings of 1 GB, and of a card of 20 GB.
var (
	aSlice = billing.Record{UID: "u", Pool: "pool-x", Memory: 1 << 30}
	aCard  = billing.Record{UID: "u", Pool: "pool-x", Memory: 20 << 30, Cards: 1}
)

// bill is what the holding costs from from to to at the prices of the pool.
func (c *clockedPool) bill(held billing.Record, from, to time.Time, level ...string) float64 {
	c.t.Helper()
	cost := billOf(billing.PoolTariff(c.s.pool), held, from, to, level...)
	if cost == "" {
		return 0
	}
	v, err := strconv.ParseFloat(cost, 64)
	if err != nil {
		c.t.Fatal(err)
	}
	return v
}

// billOf is what a hold of held from from to to costs at tariff; "" without a
// price. The level is none unless given.
func billOf(tariff *billing.Tariff, held billing.Record, from, to time.Time, level ...string) string {
	attrs := billing.Attrs{Team: "red", Kind: v1alpha1.KindTimed, Level: strings.Join(level, "")}
	r, _ := billing.Next(held, billing.Observation{Now: from, Holding: true, HeldSince: from, AttrsKnown: true, Attrs: attrs, Tariff: tariff})
	r, _ = billing.Next(r, billing.Observation{Now: to, HeldSince: to, Released: true, AttrsKnown: true, Attrs: attrs, Tariff: tariff})
	return billing.Decimal(billing.Figures([]billing.Record{r}, billing.MonthOf(from), to, nil)[0].Cost)
}

// TestPricesByTwoClocks: a hold from 08:00 to 20:00; the prices change at
// 12:00, while one clock is wrong or not known until 14:00. No bill is higher
// than with right clocks, whatever is held, and a change that both clocks see
// alike costs the same.
func TestPricesByTwoClocks(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	price := func(h int, gb string, card ...string) v1alpha1.PriceWeight {
		p := v1alpha1.PriceWeight{From: metav1.NewTime(hour(h)), CostPerGBHour: gb}
		if len(card) > 0 {
			p.CostPerCardHour = card[0]
		}
		return p
	}
	list := func(ps ...v1alpha1.PriceWeight) []v1alpha1.PriceWeight { return ps }
	old, cut, rise := price(-9, "1"), price(13, "0.5"), price(13, "3")
	for _, tc := range []struct {
		name         string
		before, spec []v1alpha1.PriceWeight
		held         billing.Record
		right        float64 // the bill with right clocks
	}{
		{"a rise dated in the past", list(old), list(old, price(6, "3")), aSlice, 28},
		{"a rise dated now", list(old), list(old, price(12, "3")), aSlice, 28},
		{"a rise to come", list(old), list(old, price(15, "3")), aSlice, 22},
		{"a cut dated in the past", list(old), list(old, price(6, "0.5")), aSlice, 8},
		{"a cut dated now", list(old), list(old, price(12, "0.5")), aSlice, 8},
		{"a first price", nil, list(price(6, "3")), aSlice, 24},
		{"a cut taken back", list(old, cut), list(old), aSlice, 12},
		{"a cut made a rise", list(old, cut), list(old, price(13, "9")), aSlice, 68},
		{"a rise taken back", list(old, rise), list(old), aSlice, 12},
		{"a rise made larger", list(old, rise), list(old, price(13, "5")), aSlice, 40},
		{"a rise made a cut", list(old, rise), list(old, cut), aSlice, 8.5},
		{"the end of a cut taken back", list(old, cut, price(16, "1")), list(old, cut), aSlice, 8.5},
		{"a first price to come taken back", list(rise), nil, aSlice, 0},
		{"a rise in force taken back", list(old, price(8, "3")), list(old), aSlice, 36},
		{"a cut since 11:00 taken back too late", list(old, price(11, "0.5")), list(old), aSlice, 7.5},
		{"a cut since 11:00 and the rise after it taken back", list(price(-9, "3"), price(11, "1"), price(16, "2")), list(price(-9, "3")), aSlice, 18},
		{"no card price any more, taken back (review P1)", list(price(-9, "1", "2"), price(13, "1")), list(price(-9, "1", "2")), aCard, 24},
		{"less a card, more a GB since 11:00, taken back too late (review P2): a card", list(price(-9, "1", "2"), price(11, "2", "1")), list(price(-9, "1", "2")), aCard, 15},
		{"the same: a slice", list(price(-9, "1", "2"), price(11, "2", "1")), list(price(-9, "1", "2")), aSlice, 21},
	} {
		clocks := map[string]twoClocks{"right": {}}
		for name, c := range wrongClocks {
			clocks[name] = c
		}
		for clock, wrong := range clocks {
			c := newClockedPool(t, tc.before...)
			c.pass(hour(7))
			stored := c.s.pool.DeepCopy().Status.AppliedPricing
			c.twoClocks = wrong
			c.edit(tc.spec)
			again := c.pass(hour(12))
			if other := c.s.pool.Status.PricingByServerClock; wrong.undated && (!again || other != nil && !equality.Semantic.DeepEqual(other.Applied, stored)) {
				t.Errorf("%s, %s: comes back %v, by the server %+v; want the prices before the change until its time is known", clock, tc.name, again, other)
			}
			c.pass(hour(13))
			c.twoClocks = twoClocks{}
			if c.pass(hour(14)) {
				t.Errorf("%s, %s: still comes back once both clocks are known", clock, tc.name)
			}
			if got := c.bill(tc.held, hour(8), hour(20)); got > tc.right || clock == "right" && got != tc.right {
				t.Errorf("%s, %s: bill %g, with right clocks %g; %+v by the server %+v", clock, tc.name, got, tc.right,
					c.s.pool.Status.AppliedPricing, c.s.pool.Status.PricingByServerClock)
			}
		}
	}
}

// TestFactorsByTwoClocks: a price that is a cut for one level and a rise for
// another, started at 11:00 and taken back too late, at 12:00 (review of the
// levels, P2): neither level pays more than with right clocks.
func TestFactorsByTwoClocks(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	old := v1alpha1.PriceWeight{From: metav1.NewTime(hour(-9)), CostPerGBHour: "1"}
	mixed := v1alpha1.PriceWeight{From: metav1.NewTime(hour(11)), CostPerGBHour: "0.5", LevelFactors: factors("gold", "3")}
	for clock, wrong := range wrongClocks {
		c := newClockedPool(t, old, mixed)
		c.pass(hour(7))
		c.twoClocks = wrong
		c.edit([]v1alpha1.PriceWeight{old})
		c.pass(hour(12))
		c.twoClocks = twoClocks{}
		c.pass(hour(14))
		for level, right := range map[string]float64{"default": 7.5, "gold": 16.5} {
			if got := c.bill(aSlice, hour(8), hour(20), level); got > right {
				t.Errorf("%s, level %s: bill %g, with right clocks %g", clock, level, got, right)
			}
		}
	}
}

// TestPriceClockWorlds is that for random changes over 60 hours, while one of
// the clocks goes up to 40 hours wrong now and then and the currency cannot
// always be read: after each pass no hour, past or to come, costs a slice or a
// card more than by a publisher whose clocks are right.
func TestPriceClockWorlds(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	apart, lower := 0, 0
	for seed := range uint64(300) {
		rng := rand.New(rand.NewPCG(seed, 11)) //nolint:gosec // G404: a reproducible test world, no secret
		c, right := newClockedPool(t), newClockedPool(t)
		unread := false
		currency := func(context.Context) (string, bool) { return "", !unread }
		c.p.currency, right.p.currency = currency, currency
		for h := range 60 {
			if rng.IntN(6) == 0 {
				off := []time.Duration{0, 30 * time.Second, 3 * time.Hour, -3 * time.Hour, 40 * time.Hour, -40 * time.Hour}[rng.IntN(6)]
				if seed%2 == 0 {
					c.node = off
				} else {
					c.server, c.undated = off, rng.IntN(4) == 0
				}
			}
			unread = rng.IntN(5) == 0
			spec := slices.Clone(c.s.pool.Spec.Pricing)
			p := v1alpha1.PriceWeight{From: metav1.NewTime(hour(h + rng.IntN(24) - 6)), CostPerGBHour: fmt.Sprint(rng.IntN(5))}
			if rng.IntN(2) == 0 {
				p.CostPerCardHour = fmt.Sprint(rng.IntN(80))
			}
			i := rng.IntN(len(spec) + 1)
			switch n := rng.IntN(10); {
			case n < 2 && !slices.ContainsFunc(spec, func(q v1alpha1.PriceWeight) bool { return q.From.Equal(&p.From) }):
				spec = append(spec, p)
			case n == 2 && i < len(spec):
				p.From = spec[i].From
				spec[i] = p
			case n == 3 && i < len(spec):
				spec = slices.Delete(spec, i, i+1)
			}
			c.edit(spec)
			right.edit(slices.Clone(spec))
			c.pass(hour(h))
			right.pass(hour(h))
			if c.s.pool.Status.PricingByServerClock != nil {
				apart++
			}
			for at := range 90 { // the hour of each, after the minute the clocks may differ
				for _, card := range []bool{false, true} {
					from := hour(at).Add(2 * time.Minute)
					got, most := lowerHour(c.s.pool, from, card), lowerHour(right.s.pool, from, card)
					if got > most {
						t.Fatalf("seed %d, at %d: card %v costs %d in the hour %d, with right clocks %d; %+v, by the server %+v, right %+v", seed, h, card, got, at, most,
							c.s.pool.Status.AppliedPricing, c.s.pool.Status.PricingByServerClock, right.s.pool.Status.AppliedPricing)
					}
					if got < most {
						lower++
					}
				}
			}
		}
	}
	if apart < 300 || lower < 300 {
		t.Errorf("only %d passes with two lists, %d hours that cost less", apart, lower)
	}
}

// lowerHour is what an hour from at costs a slice of 1 GB, or a card of 20 GB,
// read from the lists of the pool by hand: the price of the last entry in
// force, by the GB for a card without a card price, and the lower of two lists.
// One without a known currency counts only below the price before.
func lowerHour(pool *v1alpha1.GPUPool, at time.Time, card bool) int {
	hourOf := func(list []v1alpha1.AppliedPriceWeight) (cost int) {
		for _, a := range list { // in time order
			if a.EffectiveFrom.Time.After(at) {
				break
			}
			gb, _ := strconv.Atoi(a.CostPerGBHour)
			before := cost
			cost = gb
			if card {
				cost = 20 * gb
				if n, err := strconv.Atoi(a.CostPerCardHour); err == nil {
					cost = n
				}
			}
			if a.CurrencyUnread {
				cost = min(cost, before)
			}
		}
		return cost // 0 without a price
	}
	cost := hourOf(pool.Status.AppliedPricing)
	if other := pool.Status.PricingByServerClock; other != nil {
		cost = min(cost, hourOf(other.Applied))
	}
	return cost
}

// TestTheClockOfTheCurrencyRead: the date of the answer that brings the
// currency is the one compared: no other read is made.
func TestTheClockOfTheCurrencyRead(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	for _, ahead := range []time.Duration{0, 3 * time.Hour} {
		c := newClockedPool(t, v1alpha1.PriceWeight{From: metav1.NewTime(now), CostPerGBHour: "1"})
		c.p.currency = func(ctx context.Context) (string, bool) {
			if date, asked := ctx.Value(dateKey{}).(*time.Time); asked {
				*date = now.Add(ahead)
			}
			return "EUR", true
		}
		c.p.serverDate = func(context.Context) (time.Time, error) {
			t.Error("a second read")
			return now, nil
		}
		c.pass(now)
		if apart := c.s.pool.Status.PricingByServerClock != nil; apart != (ahead != 0) {
			t.Errorf("the API server %s ahead: two lists %v", ahead, apart)
		}
	}
}

// TestPublisherComparesTheClocks: the publisher of a manager has the API
// server's time, by the same read as the turns of a hold.
func TestPublisherComparesTheClocks(t *testing.T) {
	want := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	r := &GPUReservationReconciler{teamPublisher: NewTeamPublisher(nil, nil, policyParamsKey),
		serverTime: func(context.Context, client.ObjectKey) (time.Time, error) { return want, nil }}
	p := r.newSizesPublisher(nil)
	if p.serverDate == nil {
		t.Fatal("the publisher compares no clocks")
	}
	if got, err := p.serverDate(context.Background()); err != nil || !got.Equal(want) {
		t.Errorf("the API server's time %s, %v", got, err)
	}
}

// TestAClockCorrectedDuringTheRead: the time a price gets is taken before the
// answer of the API server. A clock that was behind then and is right now has
// dated it, so the server's list counts too.
func TestAClockCorrectedDuringTheRead(t *testing.T) {
	now := time.Date(2026, time.December, 3, 12, 0, 0, 0, time.UTC)
	c := newClockedPool(t, v1alpha1.PriceWeight{From: metav1.NewTime(now.Add(-6 * time.Hour)), CostPerGBHour: "1"})
	c.node = -3 * time.Hour
	c.p.serverDate = func(context.Context) (time.Time, error) {
		c.node = 0
		return now, nil
	}
	c.pass(now)
	if got := c.bill(aSlice, now.Add(-4*time.Hour), now.Add(time.Hour)); got > 1 {
		t.Errorf("bill %g, want the hour since the price was written: %+v, by the server %+v", got, c.s.pool.Status.AppliedPricing, c.s.pool.Status.PricingByServerClock)
	}
}

// TestNoPriceNotedAtAnUnknownTime (review P3): a record written while the node
// is ahead and the answer has no date does not make an announced price one in
// force: taken back later, it is not billed.
func TestNoPriceNotedAtAnUnknownTime(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	old := v1alpha1.PriceWeight{From: metav1.NewTime(hour(-9)), CostPerGBHour: "1"}
	c := newClockedPool(t, old, v1alpha1.PriceWeight{From: metav1.NewTime(hour(13)), CostPerGBHour: "3"})
	c.pass(hour(7))
	r := &GPUReservationReconciler{sizesPublisher: c.p, apiReader: &poolView{get: c.s.get}}
	r.clock = &turnClock{ask: func() (time.Time, error) { return time.Time{}, nil }, now: func() time.Time { return hour(15) }}
	store, ledger := &billing.Memory{}, &billing.Ledger{}
	buf := &eventBuffer{}
	r.recorder, r.events = buf, buf
	o := billing.Observation{Now: hour(15), Holding: true, HeldSince: hour(8), AttrsKnown: true, Attrs: billing.Attrs{Team: "red", Kind: v1alpha1.KindTimed},
		Tariff: billing.PoolTariff(c.s.pool)}
	if _, err := r.applyBilling(context.Background(), &billingBackend{store: store, ledger: ledger}, &v1alpha1.GPUReservation{}, aSlice, o); err != nil {
		t.Fatal(err)
	}
	c.edit([]v1alpha1.PriceWeight{old})
	c.pass(hour(12))
	if got := c.bill(aSlice, hour(8), hour(20)); got != 12 {
		t.Errorf("bill %g, want 12; %+v", got, c.s.pool.Status.AppliedPricing)
	}
}
