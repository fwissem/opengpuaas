package controller

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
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
	undated      bool      // the API server's answers have no date
	created      time.Time // when the last reservation was, by the API server
}

func (c *twoClocks) agree() bool { return !c.undated && (c.node-c.server).Abs() <= clockTolerance }

// publisher is a sizes publisher that has them.
func (c *twoClocks) publisher(w client.Client) *SizesPublisher {
	return &SizesPublisher{writer: w, reader: createdReader{c: c}, now: func() time.Time { return c.now.Add(c.node) },
		serverDate: func(context.Context) (time.Time, error) {
			if c.undated {
				return time.Time{}, nil
			}
			return c.now.Add(c.server), nil
		}}
}

// createdReader lists one reservation, created at c.created.
type createdReader struct {
	client.Reader
	c *twoClocks
}

func (r createdReader) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	l, ok := list.(*v1alpha1.GPUReservationList)
	if !ok {
		return fmt.Errorf("unexpected List of a %T", list)
	}
	l.Items = []v1alpha1.GPUReservation{{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(r.c.created)}}}
	return nil
}

// wrongClocks are the ways in which the two do not agree.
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

// pass is one pass at the right time now; it tells whether prices wait.
func (c *clockedPool) pass(now time.Time) (waits bool) {
	c.t.Helper()
	c.now = now
	err := c.s.pass(c.p)
	if err != nil && !errors.Is(err, errPricesWait) {
		c.t.Fatal(err)
	}
	return err != nil
}

func (c *clockedPool) reason() string {
	if cond := meta.FindStatusCondition(c.s.pool.Status.Conditions, v1alpha1.PoolConditionPricingApplied); cond != nil {
		return string(cond.Status) + " " + cond.Reason
	}
	return ""
}

// billOf is what a hold of 1 GB from from to to costs at tariff.
func billOf(tariff *billing.Tariff, from, to time.Time) string {
	attrs := billing.Attrs{Team: "red", Kind: v1alpha1.KindTimed}
	r, _ := billing.Next(billing.Record{UID: "u", Pool: "pool-x", Memory: 1 << 30},
		billing.Observation{Now: from, Holding: true, HeldSince: from, AttrsKnown: true, Attrs: attrs, Tariff: tariff})
	r, _ = billing.Next(r, billing.Observation{Now: to, HeldSince: to, Released: true, AttrsKnown: true, Attrs: attrs, Tariff: tariff})
	return billing.Decimal(billing.Figures([]billing.Record{r}, billing.MonthOf(from), to, nil)[0].Cost)
}

// TestPricesAreSeenWhenTheClocksAgree: a hold from 08:00 to 20:00 at 1; the
// prices change at 12:00, while one clock is wrong or not known until 14:00.
// Nothing new is applied until then, and it is said; then it is seen as after a
// controller that was away. An announced price that the change takes back or
// edits starts all the same when nobody pays more by it, and else not: no bill
// is higher than with the prices before the change and after it.
func TestPricesAreSeenWhenTheClocksAgree(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	price := func(h int, gb string) v1alpha1.PriceWeight {
		return v1alpha1.PriceWeight{From: metav1.NewTime(hour(h)), CostPerGBHour: gb}
	}
	list := func(ps ...v1alpha1.PriceWeight) []v1alpha1.PriceWeight { return ps }
	old, cut, rise := price(-9, "1"), price(13, "0.5"), price(13, "3")
	for clock, wrong := range wrongClocks {
		for _, tc := range []struct {
			name         string
			before, spec []v1alpha1.PriceWeight
			want         string // the bill
			kept         int    // the entries applied while it waits
			done         bool   // the change is made then: a price is taken back
		}{
			{"a rise dated in the past", list(old), list(old, price(6, "3")), "24.000000", 1, false},
			{"a rise dated now", list(old), list(old, price(12, "3")), "24.000000", 1, false},
			{"a rise to come", list(old), list(old, price(15, "3")), "22.000000", 1, false},
			{"a cut dated now", list(old), list(old, price(12, "0.5")), "9.000000", 1, false},
			{"a first price", nil, list(price(6, "3")), "18.000000", 0, false},
			{"a cut taken back", list(old, cut), list(old), "8.500000", 2, false},
			{"a cut made a rise", list(old, cut), list(old, price(13, "9")), "8.500000", 2, false},
			{"a cut made smaller", list(old, cut), list(old, price(13, "0.7")), "8.500000", 2, false},
			{"a cut made larger", list(old, cut), list(old, price(13, "0.2")), "8.500000", 2, false},
			{"a cut taken back that a clock ahead takes for over", list(old, cut, price(14, "1")), list(old, price(14, "1")), "11.500000", 3, false},
			{"a rise taken back", list(old, rise), list(old), "12.000000", 1, true},
			{"a rise made larger", list(old, rise), list(old, price(13, "5")), "36.000000", 1, false},
			{"a rise made smaller", list(old, rise), list(old, price(13, "2")), "18.000000", 1, false},
			{"a rise made a cut", list(old, rise), list(old, price(13, "0.5")), "9.000000", 1, false},
			{"the end of a cut taken back", list(old, cut, price(16, "1")), list(old, cut), "8.500000", 2, true},
			{"another price beside a rise that stays", list(old, rise), list(old, rise, price(18, "4")), "28.000000", 2, false},
			{"a first price to come taken back", list(rise), nil, "", 0, true},
			{"a price per card to come taken back", list(old, v1alpha1.PriceWeight{From: metav1.NewTime(hour(13)), CostPerGBHour: "0.5", CostPerCardHour: "1"}), list(old), "12.000000", 1, true},
			{"a cut that costs one level more taken back", list(old, v1alpha1.PriceWeight{From: metav1.NewTime(hour(13)), CostPerGBHour: "0.5", LevelFactors: factors("gold", "3")}), list(old), "12.000000", 1, true},
			{"the factor of a cut edited", list(old, v1alpha1.PriceWeight{From: metav1.NewTime(hour(13)), CostPerGBHour: "0.5", LevelFactors: factors("gold", "2")}), list(old, cut), "8.500000", 2, false},
			{"a rise in force taken back", list(old, price(8, "3")), list(old), "36.000000", 2, false},
		} {
			c := newClockedPool(t, tc.before...)
			c.pass(hour(7))
			stored := c.s.pool.DeepCopy().Status.AppliedPricing
			c.twoClocks = wrong
			c.created = hour(11)
			c.edit(tc.spec)
			for _, h := range []int{12, 13} {
				waits, got := c.pass(hour(h)), c.s.pool.Status.AppliedPricing
				if len(got) != tc.kept || !equality.Semantic.DeepEqual(got, stored[:tc.kept]) {
					t.Errorf("%s, %s, at %d:00: applied %+v, want the first %d of those stored", clock, tc.name, h, got, tc.kept)
				}
				// What is done is said at the next pass.
				if said := c.reason() == "False "+v1alpha1.PoolReasonClocksDiffer; tc.done && h == 13 && (waits || said) || !tc.done && h == 12 && !(waits && said) {
					t.Errorf("%s, %s: waits %v, %q", clock, tc.name, waits, c.reason())
				}
			}
			c.twoClocks = twoClocks{}
			if c.pass(hour(14)) || c.reason() == "False "+v1alpha1.PoolReasonClocksDiffer {
				t.Errorf("%s, %s: still waits once the clocks agree: %q", clock, tc.name, c.reason())
			}
			if got := billOf(billing.NewTariff(c.s.pool.Status.AppliedPricing), hour(8), hour(20)); got != tc.want {
				t.Errorf("%s, %s: bill %s, want %s", clock, tc.name, got, tc.want)
			}
		}
	}
}

// randomClocks changes one of c's clocks now and then; the other one is right.
func (c *twoClocks) randomClocks(rng *rand.Rand) {
	if rng.IntN(6) != 0 {
		return
	}
	off := []time.Duration{0, 0, 30 * time.Second, 3 * time.Hour, -3 * time.Hour, 40 * time.Hour, -40 * time.Hour}[rng.IntN(7)]
	c.node, c.server, c.undated = off, 0, rng.IntN(8) == 0
	if rng.IntN(2) == 0 {
		c.node, c.server = 0, off
	}
}

// TestPriceClockWorlds: whatever is added, edited or removed, however one clock
// goes wrong and while the currency cannot be read: a price only rises to one
// that the spec had until then, no price counts before it was written, and no hour
// that is over gets dearer.
func TestPriceClockWorlds(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	waited, took := 0, 0
	for seed := range uint64(200) {
		rng := rand.New(rand.NewPCG(seed, 11)) //nolint:gosec // G404: a reproducible test world, no secret
		c := newClockedPool(t)
		unread := false
		c.p.currency = func(context.Context) (string, bool) { return "", !unread }
		written := map[string]time.Time{} // by the price, which names the hour
		var charged []float64
		for h := range 60 {
			c.randomClocks(rng)
			unread = rng.IntN(5) == 0
			if rng.IntN(3) == 0 {
				c.created = hour(h)
			}
			spec := slices.Clone(c.s.pool.Spec.Pricing)
			gb := fmt.Sprintf("%d.%06d", rng.IntN(9), h+1)
			i := rng.IntN(len(spec) + 1)
			switch n := rng.IntN(10); {
			case n < 2:
				from := metav1.NewTime(hour(h + rng.IntN(24) - 6))
				if !slices.ContainsFunc(spec, func(p v1alpha1.PriceWeight) bool { return p.From.Equal(&from) }) {
					spec, written[gb] = append(spec, v1alpha1.PriceWeight{From: from, CostPerGBHour: gb}), hour(h)
				}
			case n == 2 && i < len(spec):
				spec[i].CostPerGBHour, written[gb] = gb, hour(h)
			case n == 3 && i < len(spec):
				spec = slices.Delete(spec, i, i+1)
			}
			before := c.s.pool.Spec.Pricing
			c.edit(spec)
			if c.pass(hour(h)) {
				waited++
			}
			price := func(h int) (gb string, v float64) { // of the hour h, seen after the minute the clocks may differ
				for _, a := range c.s.pool.Status.AppliedPricing {
					if a.EffectiveFrom.Time.Before(hour(h).Add(2 * time.Minute)) {
						gb = a.CostPerGBHour
					}
				}
				v, _ = strconv.ParseFloat(gb, 64) // 0 without a price
				return gb, v
			}
			for past, was := range charged {
				if _, v := price(past); v > was {
					t.Fatalf("seed %d, hour %d: hour %d cost %g and now %g", seed, h, past, was, v)
				}
			}
			name, now := price(h)
			charged = append(charged, now)
			if h > 0 && now > charged[h-1] {
				took++
				// The spec of the hour before counts too: an edit in the second a price starts is too late.
				if !slices.ContainsFunc(append(slices.Clone(spec), before...), func(p v1alpha1.PriceWeight) bool { return p.CostPerGBHour == name }) {
					t.Fatalf("seed %d, hour %d: the price rises from %g to %s, which the spec does not have: %+v", seed, h, charged[h-1], name, spec)
				}
			}
			for _, a := range c.s.pool.Status.AppliedPricing {
				if at := written[a.CostPerGBHour]; a.EffectiveFrom.Time.Before(at.Add(-clockTolerance)) {
					t.Fatalf("seed %d, hour %d: %s written at %s counts from %s", seed, h, a.CostPerGBHour, at, a.EffectiveFrom)
				}
			}
		}
	}
	if waited < 300 || took < 100 {
		t.Errorf("only %d passes had to wait, and %d rises", waited, took)
	}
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
		if waits := c.pass(now); waits != (ahead != 0) {
			t.Errorf("the API server %s ahead: waits %v", ahead, waits)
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
// not dated it.
func TestAClockCorrectedDuringTheRead(t *testing.T) {
	now := time.Date(2026, time.December, 3, 12, 0, 0, 0, time.UTC)
	c := newClockedPool(t, v1alpha1.PriceWeight{From: metav1.NewTime(now.Add(-6 * time.Hour)), CostPerGBHour: "1"})
	c.node = -3 * time.Hour
	c.p.serverDate = func(context.Context) (time.Time, error) {
		c.node = 0
		return now, nil
	}
	if !c.pass(now) || len(c.s.pool.Status.AppliedPricing) != 0 {
		t.Errorf("applied %+v by the clock before it was corrected", c.s.pool.Status.AppliedPricing)
	}
	if c.pass(now) || len(c.s.pool.Status.AppliedPricing) != 1 || c.s.pool.Status.AppliedPricing[0].EffectiveFrom.Time.Before(now) {
		t.Errorf("then applied %+v, want it from %s", c.s.pool.Status.AppliedPricing, now)
	}
}
