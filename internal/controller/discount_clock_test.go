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
	half, more, end := percentFrom("50", hour(-9)), percentFrom("100", hour(13)), percentFrom("0", hour(13))
	price := v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: "1"}, EffectiveFrom: metav1.NewTime(hour(-9))}
	for clock, wrong := range wrongClocks {
		for _, tc := range []struct {
			name         string
			before, spec []v1alpha1.TeamDiscount
			want         string // the bill
			kept         int    // the entries applied while it waits
			done         bool   // the change is made then: a discount is taken back
		}{
			{"a smaller one dated in the past", list(half), list(half, percentFrom("0", hour(6))), "9.000000", 1, false},
			{"a smaller one dated now", list(half), list(half, percentFrom("0", hour(12))), "9.000000", 1, false},
			{"a smaller one to come", list(half), list(half, percentFrom("0", hour(15))), "8.500000", 1, false},
			{"a larger one dated now", list(half), list(half, percentFrom("100", hour(12))), "3.000000", 1, false},
			{"a first one", nil, list(percentFrom("50", hour(6))), "9.000000", 0, false},
			{"a larger one made smaller", list(half, more), list(half, end), "2.500000", 2, false},
			{"a larger one taken back", list(half, more), list(half), "2.500000", 2, false},
			{"a larger one taken back that a clock ahead takes for over", list(half, more, percentFrom("50", hour(14))), list(half, percentFrom("50", hour(14))), "5.500000", 3, false},
			{"a first one to come taken back", list(percentFrom("50", hour(13))), nil, "8.500000", 1, false},
			{"an end taken back", list(half, end), list(half), "6.000000", 1, true},
			{"an end made larger", list(half, end), list(half, more), "3.000000", 1, false},
			{"an end made less of one", list(half, end), list(half, percentFrom("30", hour(13))), "7.200000", 1, false},
			{"a smaller one made an end", list(half, percentFrom("20", hour(13))), list(half, end), "9.000000", 1, false},
			{"an end in force taken back", list(half, percentFrom("0", hour(8))), list(half), "12.000000", 2, false},
		} {
			c := newClockedTeam(t, tc.before...)
			c.pass(hour(7))
			stored := c.team().DeepCopy().Status.AppliedDiscounts
			c.twoClocks = wrong
			c.created = hour(11)
			c.edit(tc.spec)
			for _, h := range []int{12, 13} {
				waits, got := c.pass(hour(h)), c.team().Status.AppliedDiscounts
				if len(got) != tc.kept || !equality.Semantic.DeepEqual(got, stored[:tc.kept]) {
					t.Errorf("%s, %s, at %d:00: applied %+v, want the first %d of those stored", clock, tc.name, h, got, tc.kept)
				}
				// What is done is said at the next pass.
				if said := c.reason() == "False "+v1alpha1.PoolReasonClocksDiffer; tc.done && h == 13 && (waits || said) || !tc.done && h == 12 && !(waits && said) {
					t.Errorf("%s, %s: waits %v, %q", clock, tc.name, waits, c.reason())
				}
				patches := c.s.patches
				if c.pass(hour(h).Add(time.Minute)); !tc.done && c.s.patches != patches {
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

// TestDiscountClockWorlds is TestPriceClockWorlds for the discounts of a team:
// one only falls to a percent that the spec had until then, none counts before
// it was written, and no hour that is over gets dearer.
func TestDiscountClockWorlds(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	waited, fell := 0, 0
	for seed := range uint64(100) {
		rng := rand.New(rand.NewPCG(seed, 13)) //nolint:gosec // G404: a reproducible test world, no secret
		c := newClockedTeam(t)
		written := map[string]time.Time{} // by the percent, which names the hour
		var given []float64
		for h := range 60 {
			c.randomClocks(rng)
			if rng.IntN(3) == 0 {
				c.created = hour(h)
			}
			before := c.team().Spec.Discounts
			spec := slices.Clone(before)
			percent := fmt.Sprintf("%d.%02d", rng.IntN(100), h+1)
			i := rng.IntN(len(spec) + 1)
			switch n := rng.IntN(10); {
			case n < 2:
				from := hour(h + rng.IntN(24) - 6)
				if !slices.ContainsFunc(spec, func(d v1alpha1.TeamDiscount) bool { return d.From.Time.Equal(from) }) {
					spec, written[percent] = append(spec, percentFrom(percent, from)), hour(h)
				}
			case n == 2 && i < len(spec):
				spec[i].Percent, written[percent] = percent, hour(h)
			case n == 3 && i < len(spec):
				spec = slices.Delete(spec, i, i+1)
			}
			c.edit(spec)
			if c.pass(hour(h)) {
				waited++
			}
			applied := c.team().Status.AppliedDiscounts
			off := func(h int) (percent string, v float64) { // in the hour h, seen after the minute the clocks may differ
				for _, a := range applied {
					if a.EffectiveFrom.Time.Before(hour(h).Add(2 * time.Minute)) {
						percent = a.Percent
					}
				}
				v, _ = strconv.ParseFloat(percent, 64) // 0 without one
				return percent, v
			}
			for past, was := range given {
				if _, v := off(past); v < was {
					t.Fatalf("seed %d, hour %d: hour %d had %g off and now %g", seed, h, past, was, v)
				}
			}
			name, now := off(h)
			given = append(given, now)
			if h > 0 && now < given[h-1] {
				fell++
				if !slices.ContainsFunc(append(slices.Clone(spec), before...), func(d v1alpha1.TeamDiscount) bool { return d.Percent == name }) {
					t.Fatalf("seed %d, hour %d: the discount falls from %g to %q, which the spec does not have: %+v", seed, h, given[h-1], name, spec)
				}
			}
			for _, a := range applied {
				if at := written[a.Percent]; a.EffectiveFrom.Time.Before(at.Add(-clockTolerance)) {
					t.Fatalf("seed %d, hour %d: %s written at %s counts from %s", seed, h, a.Percent, at, a.EffectiveFrom)
				}
			}
		}
	}
	if waited < 200 || fell < 50 {
		t.Errorf("only %d passes had to wait, and the discount fell %d times", waited, fell)
	}
}
