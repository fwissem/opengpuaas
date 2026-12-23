package controller

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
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
	undated      bool // the API server's answers have no date
}

func (c *twoClocks) agree() bool { return !c.undated && (c.node-c.server).Abs() <= clockTolerance }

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
// Nothing of the applied prices moves until then, and it is said; from then on
// all is as after a controller that was away: no bill is higher.
func TestPricesAreSeenWhenTheClocksAgree(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	price := func(h int, gb string) v1alpha1.PriceWeight {
		return v1alpha1.PriceWeight{From: metav1.NewTime(hour(h)), CostPerGBHour: gb}
	}
	list := func(ps ...v1alpha1.PriceWeight) []v1alpha1.PriceWeight { return ps }
	old, cut := price(-9, "1"), price(13, "0.5")
	for clock, wrong := range wrongClocks {
		for _, tc := range []struct {
			name         string
			before, spec []v1alpha1.PriceWeight
			want         string // the bill
		}{
			{"a rise dated in the past", list(old), list(old, price(6, "3")), "24.000000"},
			{"a rise dated now", list(old), list(old, price(12, "3")), "24.000000"},
			{"a rise to come", list(old), list(old, price(15, "3")), "22.000000"},
			{"a cut dated now", list(old), list(old, price(12, "0.5")), "9.000000"},
			{"a cut to come made a rise", list(old, cut), list(old, price(13, "9")), "8.500000"},
			{"a cut to come removed", list(old, cut), list(old), "8.500000"},
			{"a first price", nil, list(price(6, "3")), "18.000000"},
		} {
			c := newClockedPool(t, tc.before...)
			c.pass(hour(7))
			stored := c.s.pool.DeepCopy().Status.AppliedPricing
			c.twoClocks = wrong
			c.s.pool.Spec.Pricing = tc.spec
			for _, h := range []int{12, 13} {
				if !c.pass(hour(h)) || !equality.Semantic.DeepEqual(c.s.pool.Status.AppliedPricing, stored) || c.reason() != "False "+v1alpha1.PoolReasonClocksDiffer {
					t.Errorf("%s, %s, at %d:00: %q, applied %+v, want them as stored", clock, tc.name, h, c.reason(), c.s.pool.Status.AppliedPricing)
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

// TestPriceClockWorlds: whatever is added, edited or removed, and however one
// clock goes wrong, the applied prices are those of a publisher that was away
// while the clocks differed, and no price counts before it was written.
func TestPriceClockWorlds(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	waited := 0
	for seed := range uint64(800) {
		rng := rand.New(rand.NewPCG(seed, 11)) //nolint:gosec // G404: a reproducible test world, no secret
		c, away := newClockedPool(t), newClockedPool(t)
		written := map[string]time.Time{} // by the price, which names the hour
		for h := range 60 {
			c.randomClocks(rng)
			spec := slices.Clone(c.s.pool.Spec.Pricing)
			gb := fmt.Sprintf("%d.%06d", rng.IntN(9), h+1)
			i := rng.IntN(len(spec) + 1)
			switch n := rng.IntN(10); {
			case n < 2:
				from := metav1.NewTime(hour(h + rng.IntN(24) - 12))
				if !slices.ContainsFunc(spec, func(p v1alpha1.PriceWeight) bool { return p.From.Equal(&from) }) {
					spec, written[gb] = append(spec, v1alpha1.PriceWeight{From: from, CostPerGBHour: gb}), hour(h)
				}
			case n == 2 && i < len(spec):
				spec[i].CostPerGBHour, written[gb] = gb, hour(h)
			case n == 3 && i < len(spec):
				spec = slices.Delete(spec, i, i+1)
			}
			c.s.pool.Spec.Pricing, away.s.pool.Spec.Pricing = spec, slices.Clone(spec)
			if c.pass(hour(h)) {
				waited++
			}
			if c.agree() {
				away.node = c.node // at most a minute off
				away.pass(hour(h))
			}
			got := c.s.pool.Status.AppliedPricing
			if want := away.s.pool.Status.AppliedPricing; !equality.Semantic.DeepEqual(got, want) {
				t.Fatalf("seed %d, hour %d: %+v, a publisher that was away has %+v", seed, h, got, want)
			}
			for _, a := range got {
				if at := written[a.CostPerGBHour]; a.EffectiveFrom.Time.Before(at.Add(-clockTolerance)) {
					t.Fatalf("seed %d, hour %d: %s written at %s counts from %s", seed, h, a.CostPerGBHour, at, a.EffectiveFrom)
				}
			}
		}
	}
	if waited < 1000 {
		t.Errorf("only %d passes had to wait", waited)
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
