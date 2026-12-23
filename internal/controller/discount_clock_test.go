package controller

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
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

// pass is one pass at the right time now; it tells whether discounts wait.
func (c *clockedTeam) pass(now time.Time) (waits bool) {
	c.t.Helper()
	c.now = now
	err := passOf(c.p, c.team())
	if err != nil && !errors.Is(err, errPricesWait) {
		c.t.Fatal(err)
	}
	return err != nil
}

func (c *clockedTeam) reason() string {
	if cond := meta.FindStatusCondition(c.team().Status.Conditions, v1alpha1.GPUTeamDiscountsApplied); cond != nil {
		return string(cond.Status) + " " + cond.Reason
	}
	return ""
}

// TestDiscountsAreSeenWhenTheClocksAgree is TestPricesAreSeenWhenTheClocksAgree
// for the discounts of a team: a hold from 08:00 to 20:00 at 1.
func TestDiscountsAreSeenWhenTheClocksAgree(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	list := func(ds ...v1alpha1.TeamDiscount) []v1alpha1.TeamDiscount { return ds }
	half, more := percentFrom("50", hour(-9)), percentFrom("100", hour(13))
	price := v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: "1"}, EffectiveFrom: metav1.NewTime(hour(-9))}
	for clock, wrong := range wrongClocks {
		for _, tc := range []struct {
			name         string
			before, spec []v1alpha1.TeamDiscount
			want         string // the bill
		}{
			{"a smaller one dated in the past", list(half), list(half, percentFrom("0", hour(6))), "9.000000"},
			{"a smaller one dated now", list(half), list(half, percentFrom("0", hour(12))), "9.000000"},
			{"a smaller one to come", list(half), list(half, percentFrom("0", hour(15))), "8.500000"},
			{"a larger one dated now", list(half), list(half, percentFrom("100", hour(12))), "3.000000"},
			{"a larger one to come made smaller", list(half, more), list(half, percentFrom("0", hour(13))), "2.500000"},
			{"a larger one to come removed", list(half, more), list(half), "2.500000"},
			{"a first one", nil, list(percentFrom("50", hour(6))), "9.000000"},
		} {
			c := newClockedTeam(t, tc.before...)
			c.pass(hour(7))
			stored := c.team().DeepCopy().Status.AppliedDiscounts
			c.twoClocks = wrong
			c.edit(tc.spec)
			for _, h := range []int{12, 13} {
				if !c.pass(hour(h)) || !equality.Semantic.DeepEqual(c.team().Status.AppliedDiscounts, stored) || c.reason() != "False "+v1alpha1.PoolReasonClocksDiffer {
					t.Errorf("%s, %s, at %d:00: %q, applied %+v, want them as stored", clock, tc.name, h, c.reason(), c.team().Status.AppliedDiscounts)
				}
				patches := c.s.patches
				if c.pass(hour(h).Add(time.Minute)); c.s.patches != patches {
					t.Errorf("%s, %s: a pass that waits writes again", clock, tc.name)
				}
			}
			c.twoClocks = twoClocks{}
			if c.pass(hour(14)) || c.reason() == "False "+v1alpha1.PoolReasonClocksDiffer {
				t.Errorf("%s, %s: still waits once the clocks agree: %q", clock, tc.name, c.reason())
			}
			tariff := billing.NewTariff([]v1alpha1.AppliedPriceWeight{price})
			if err := tariff.SetTeam("red", []v1alpha1.GPUTeam{*c.team()}); err != nil {
				t.Fatal(err)
			}
			if got := billOf(tariff, hour(8), hour(20)); got != tc.want {
				t.Errorf("%s, %s: bill %s, want %s", clock, tc.name, got, tc.want)
			}
		}
	}
}

// TestDiscountClockWorlds is TestPriceClockWorlds for the discounts of a team.
func TestDiscountClockWorlds(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	waited := 0
	for seed := range uint64(100) {
		rng := rand.New(rand.NewPCG(seed, 13)) //nolint:gosec // G404: a reproducible test world, no secret
		c, away := newClockedTeam(t), newClockedTeam(t)
		written := map[string]time.Time{} // by the percent, which names the hour
		for h := range 60 {
			c.randomClocks(rng)
			spec := slices.Clone(c.team().Spec.Discounts)
			percent := fmt.Sprintf("%d.%02d", rng.IntN(100), h+1)
			i := rng.IntN(len(spec) + 1)
			switch n := rng.IntN(10); {
			case n < 2:
				from := hour(h + rng.IntN(24) - 12)
				if !slices.ContainsFunc(spec, func(d v1alpha1.TeamDiscount) bool { return d.From.Time.Equal(from) }) {
					spec, written[percent] = append(spec, percentFrom(percent, from)), hour(h)
				}
			case n == 2 && i < len(spec):
				spec[i].Percent, written[percent] = percent, hour(h)
			case n == 3 && i < len(spec):
				spec = slices.Delete(spec, i, i+1)
			}
			c.edit(spec)
			away.edit(slices.Clone(spec))
			if c.pass(hour(h)) {
				waited++
			}
			if c.agree() {
				away.node = c.node // at most a minute off
				away.pass(hour(h))
			}
			got := c.team().Status.AppliedDiscounts
			if want := away.team().Status.AppliedDiscounts; !equality.Semantic.DeepEqual(got, want) {
				t.Fatalf("seed %d, hour %d: %+v, a publisher that was away has %+v", seed, h, got, want)
			}
			for _, a := range got {
				if at := written[a.Percent]; a.EffectiveFrom.Time.Before(at.Add(-clockTolerance)) {
					t.Fatalf("seed %d, hour %d: %s written at %s counts from %s", seed, h, a.Percent, at, a.EffectiveFrom)
				}
			}
		}
	}
	if waited < 200 {
		t.Errorf("only %d passes had to wait", waited)
	}
}
