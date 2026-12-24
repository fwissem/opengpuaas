package controller

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// clockedTeam is a GPUTeam and its publisher.
type clockedTeam struct {
	t *testing.T
	twoClocks
	s *teamServer
	p *TeamPublisher
}

func newClockedTeam(t *testing.T, discounts ...v1alpha1.TeamDiscount) *clockedTeam {
	t.Helper()
	c := &clockedTeam{t: t, s: newTeamServer(discountedTeam("red", discounts...))}
	c.p = NewTeamPublisher(nil, c.s, policyParamsKey)
	c.p.prices = c.publisher(nil)
	return c
}

func (c *clockedTeam) team() *v1alpha1.GPUTeam { return c.s.teams["red"] }

// edit writes the discounts of the team, as an administrator does.
func (c *clockedTeam) edit(ds []v1alpha1.TeamDiscount) {
	if !equality.Semantic.DeepEqual(c.team().Spec.Discounts, ds) {
		c.team().Spec.Discounts, c.team().Generation = ds, c.team().Generation+1
	}
}

// pass is one pass at the right time now; it tells whether it comes back by
// itself.
func (c *clockedTeam) pass(now time.Time) (again bool) {
	c.t.Helper()
	c.now = now
	err := passOf(c.p, c.team())
	if err != nil && !errors.Is(err, errPricesWait) {
		c.t.Fatal(err)
	}
	return err != nil
}

// TestDiscountsByTwoClocks is TestPricesByTwoClocks for the discounts of a
// team: a hold from 08:00 to 20:00 at 1, 50 % off so far.
func TestDiscountsByTwoClocks(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	list := func(ds ...v1alpha1.TeamDiscount) []v1alpha1.TeamDiscount { return ds }
	half, more, end := percentFrom("50", hour(-9)), percentFrom("100", hour(13)), percentFrom("0", hour(13))
	price := v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: "1"}, EffectiveFrom: metav1.NewTime(hour(-9))}
	for _, tc := range []struct {
		name         string
		before, spec []v1alpha1.TeamDiscount
		right        float64 // the bill with right clocks
	}{
		{"a smaller one dated in the past", list(half), list(half, percentFrom("0", hour(6))), 10},
		{"a smaller one dated now", list(half), list(half, percentFrom("0", hour(12))), 10},
		{"a smaller one to come", list(half), list(half, percentFrom("0", hour(15))), 8.5},
		{"a larger one dated in the past", list(half), list(half, percentFrom("100", hour(6))), 2},
		{"a larger one dated now", list(half), list(half, percentFrom("100", hour(12))), 2},
		{"a first one", nil, list(percentFrom("50", hour(6))), 8},
		{"a larger one taken back", list(half, more), list(half), 6},
		{"a larger one made an end", list(half, more), list(half, end), 9.5},
		{"a first one to come taken back", list(percentFrom("50", hour(13))), nil, 12},
		{"an end taken back", list(half, end), list(half), 6},
		{"an end made larger", list(half, end), list(half, more), 2.5},
		{"an end in force taken back", list(half, percentFrom("0", hour(8))), list(half), 12},
		{"a larger one since 11:00 taken back too late", list(half, percentFrom("100", hour(11))), list(half), 1.5},
	} {
		clocks := map[string]twoClocks{"right": {}}
		for name, c := range wrongClocks {
			clocks[name] = c
		}
		for clock, wrong := range clocks {
			c := newClockedTeam(t, tc.before...)
			c.pass(hour(7))
			stored := c.team().DeepCopy().Status.AppliedDiscounts
			c.twoClocks = wrong
			c.edit(tc.spec)
			again := c.pass(hour(12))
			if other := c.team().Status.DiscountsByServerClock; wrong.undated && (!again || other != nil && !equality.Semantic.DeepEqual(other.Applied, stored)) {
				t.Errorf("%s, %s: comes back %v, by the server %+v; want the discounts before the change until its time is known", clock, tc.name, again, other)
			}
			patches := c.s.patches
			if c.pass(hour(12).Add(time.Minute)); c.s.patches != patches {
				t.Errorf("%s, %s: a pass that sees nothing new writes", clock, tc.name)
			}
			c.pass(hour(13))
			c.twoClocks = twoClocks{}
			if c.pass(hour(14)) {
				t.Errorf("%s, %s: still comes back once both clocks are known", clock, tc.name)
			}
			tariff := billing.NewTariff([]v1alpha1.AppliedPriceWeight{price})
			if err := tariff.SetTeam("red", []v1alpha1.GPUTeam{*c.team()}); err != nil {
				t.Fatal(err)
			}
			got, err := strconv.ParseFloat(billOf(tariff, aSlice, hour(8), hour(20)), 64)
			if err != nil {
				t.Fatal(err)
			}
			if got > tc.right || clock == "right" && got != tc.right {
				t.Errorf("%s, %s: bill %g, with right clocks %g; %+v, by the server %+v", clock, tc.name, got, tc.right,
					c.team().Status.AppliedDiscounts, c.team().Status.DiscountsByServerClock)
			}
		}
	}
}

// TestDiscountClockWorlds is TestPriceClockWorlds for the discounts of a team:
// in no hour, past or to come, it has less off than by right clocks.
func TestDiscountClockWorlds(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	apart := 0
	for seed := range uint64(20000) {
		rng := rand.New(rand.NewPCG(seed, 13)) //nolint:gosec // G404: a reproducible test world, no secret
		c, right := newClockedTeam(t), newClockedTeam(t)
		for h := range 60 {
			if rng.IntN(6) == 0 {
				off := []time.Duration{0, 30 * time.Second, 3 * time.Hour, -3 * time.Hour, 40 * time.Hour, -40 * time.Hour}[rng.IntN(6)]
				if seed%2 == 0 {
					c.node = off
				} else {
					c.server, c.undated = off, rng.IntN(4) == 0
				}
			}
			spec := slices.Clone(c.team().Spec.Discounts)
			percent, from := fmt.Sprint(rng.IntN(101)), hour(h+rng.IntN(24)-6)
			i := rng.IntN(len(spec) + 1)
			switch n := rng.IntN(10); {
			case n < 2 && !slices.ContainsFunc(spec, func(d v1alpha1.TeamDiscount) bool { return d.From.Time.Equal(from) }):
				spec = append(spec, percentFrom(percent, from))
			case n == 2 && i < len(spec):
				spec[i].Percent = percent
			case n == 3 && i < len(spec):
				spec = slices.Delete(spec, i, i+1)
			}
			c.edit(spec)
			right.edit(slices.Clone(spec))
			c.pass(hour(h))
			right.pass(hour(h))
			if c.team().Status.DiscountsByServerClock != nil {
				apart++
			}
			for at := range 90 { // the hour of each, after the minute the clocks may differ
				from := hour(at).Add(2 * time.Minute)
				if got, least := largerAt(c.team(), from), largerAt(right.team(), from); got < least {
					t.Fatalf("seed %d, at %d: %d %% off in the hour %d, with right clocks %d; %+v, by the server %+v, right %+v", seed, h, got, at, least,
						c.team().Status.AppliedDiscounts, c.team().Status.DiscountsByServerClock, right.team().Status.AppliedDiscounts)
				}
			}
		}
	}
	if apart < 300 {
		t.Errorf("only %d passes with two lists", apart)
	}
}

// largerAt is what the team has off at at, read from its lists by hand: the
// last one in force, and the larger of two.
func largerAt(gt *v1alpha1.GPUTeam, at time.Time) int {
	of := func(list []v1alpha1.AppliedTeamDiscount) (off int) {
		for _, a := range list { // in time order
			if !a.EffectiveFrom.Time.After(at) {
				off, _ = strconv.Atoi(a.Percent)
			}
		}
		return off
	}
	off := of(gt.Status.AppliedDiscounts)
	if other := gt.Status.DiscountsByServerClock; other != nil {
		off = max(off, of(other.Applied))
	}
	return off
}
