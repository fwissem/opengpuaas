package controller

import (
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

func factors(kv ...string) []v1alpha1.LevelFactor {
	var out []v1alpha1.LevelFactor
	for i := 0; i < len(kv); i += 2 {
		out = append(out, v1alpha1.LevelFactor{Level: kv[i], Factor: kv[i+1]})
	}
	return out
}

// TestAppliedPricingFactors: the factors are frozen with their price: an edit
// or a removal once it is in force is ignored and said; the same factors in
// another order are no edit. A level that is not configured is said too, and
// the price is applied.
func TestAppliedPricingFactors(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	price := v1alpha1.PriceWeight{From: metav1.NewTime(now.Add(-time.Hour)), CostPerGBHour: "1", LevelFactors: factors("gold", "1.5", "premium", "2")}
	levels := teams.Levels{"default", "gold", "premium"}
	for _, tc := range []struct {
		name   string
		spec   []v1alpha1.LevelFactor
		levels teams.Levels
		reason string
	}{
		{"unchanged", factors("gold", "1.5", "premium", "2"), levels, v1alpha1.PoolReasonPricingApplied},
		{"another order", factors("premium", "2", "gold", "1.5"), levels, v1alpha1.PoolReasonPricingApplied},
		{"an edited factor", factors("gold", "1.6", "premium", "2"), levels, v1alpha1.PoolReasonAppliedWeightChanged},
		{"a removed factor", factors("gold", "1.5"), levels, v1alpha1.PoolReasonAppliedWeightChanged},
		{"an added factor", factors("gold", "1.5", "premium", "2", "default", "1"), levels, v1alpha1.PoolReasonAppliedWeightChanged},
		{"a level that is not configured", factors("gold", "1.5", "premium", "2"), levels[:2], v1alpha1.PoolReasonPriceOfUnknownLevel},
		{"the levels are not read yet", factors("gold", "1.5", "premium", "2"), nil, v1alpha1.PoolReasonPricingApplied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := gpuPool("pool-x", "", 3)
			obj.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{PriceWeight: price, EffectiveFrom: price.From}}
			obj.Spec.Pricing = []v1alpha1.PriceWeight{price}
			obj.Spec.Pricing[0].LevelFactors = tc.spec
			st := listedStatus(obj, nil)
			applyPricing(obj, &st, now, pricingSite{levels: tc.levels})
			obj.Status = st
			again := listedStatus(obj, nil)
			applyPricing(obj, &again, now.Add(time.Minute), pricingSite{levels: tc.levels})
			if !equality.Semantic.DeepEqual(again, st) {
				t.Errorf("the next pass writes again: %+v, then %+v", st, again)
			}
			if a := st.AppliedPricing; len(a) != 1 || !sameFactors(a[0].LevelFactors, price.LevelFactors) {
				t.Errorf("applied %+v, want the factors in force", a)
			}
			c := meta.FindStatusCondition(st.Conditions, v1alpha1.PoolConditionPricingApplied)
			if c == nil || c.Reason != tc.reason || (c.Status == metav1.ConditionTrue) != (tc.reason == v1alpha1.PoolReasonPricingApplied) {
				t.Errorf("condition %+v, want %s", c, tc.reason)
			}
		})
	}
}

// TestAppliedPricingFactorEdited: before its date a price takes a new factor,
// with the currency of the day, as for any edit.
func TestAppliedPricingFactorEdited(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	w := &currencyWorld{t: t, pool: gpuPool("pool-x", "", 3), currency: "EUR"}
	w.price(now.Add(time.Hour), "1")
	w.pass(now)
	w.currency = "USD"
	w.pool.Spec.Pricing[0].LevelFactors = factors("gold", "2")
	w.pass(now)
	if a := w.pool.Status.AppliedPricing; len(a) != 1 || !sameFactors(a[0].LevelFactors, factors("gold", "2")) || a[0].Currency != "USD" {
		t.Errorf("applied %+v, want the new factor in USD", a)
	}
}

// TestPublisherKnowsTheLevels: without the levels of the site no pool could
// say that a factor names one that does not exist.
func TestPublisherKnowsTheLevels(t *testing.T) {
	tp := NewTeamPublisher(nil, nil, policyParamsKey)
	tp.settings.Store(&Settings{Levels: teams.Levels{"gold"}})
	p := (&GPUReservationReconciler{teamPublisher: tp}).newSizesPublisher(nil)
	if p.levels == nil || !slices.Equal(p.levels(), teams.Levels{"gold"}) {
		t.Error("the publisher does not read the configured levels")
	}
	if tp.prices != p {
		t.Error("the team publisher does not share the lock of the prices")
	}
}
