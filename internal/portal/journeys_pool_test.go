package portal

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// syncJourneyPools plays the controller (applyPricing) after a completed write:
// it records the prices of spec.pricing in status.appliedPricing. A price not in
// force yet follows the spec, one in force stays as it was recorded. Only a
// change is stored and moves the resourceVersion, never the generation, and it
// is no write of the portal (k.writes). New prices are in cost units: the
// policy parameters of the fake set no currency. Conditions are left out.
func syncJourneyPools(k *fakeKube, now time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	now = now.UTC().Truncate(time.Second)
	for i := range k.gpuPools {
		p := &k.gpuPools[i]
		applied := slices.DeleteFunc(slices.Clone(p.Status.AppliedPricing), func(a v1alpha1.AppliedPriceWeight) bool {
			return a.EffectiveFrom.After(now) && !slices.ContainsFunc(p.Spec.Pricing, func(w v1alpha1.PriceWeight) bool {
				return equality.Semantic.DeepEqual(w, a.PriceWeight)
			})
		})
		for _, w := range p.Spec.Pricing {
			if slices.ContainsFunc(applied, func(a v1alpha1.AppliedPriceWeight) bool { return a.From.Equal(&w.From) }) {
				continue
			}
			a := v1alpha1.AppliedPriceWeight{PriceWeight: *w.DeepCopy(), EffectiveFrom: w.From}
			if w.From.Time.Before(now) {
				a.EffectiveFrom = metav1.NewTime(now)
			}
			applied = append(applied, a)
		}
		slices.SortStableFunc(applied, func(a, b v1alpha1.AppliedPriceWeight) int {
			return a.EffectiveFrom.Compare(b.EffectiveFrom.Time)
		})
		if equality.Semantic.DeepEqual(p.Status.AppliedPricing, applied) {
			continue
		}
		p.Status.AppliedPricing = applied
		version, _ := strconv.Atoi(p.ResourceVersion)
		p.ResourceVersion = strconv.Itoa(version + 1)
	}
}

func TestSyncJourneyPools(t *testing.T) {
	now := time.Date(2026, 3, 10, 9, 0, 0, 0, time.UTC)
	price := func(days int, cost string) v1alpha1.PriceWeight {
		return v1alpha1.PriceWeight{From: metav1.NewTime(now.Truncate(24*time.Hour).AddDate(0, 0, days)), CostPerGBHour: cost}
	}
	applied := func(p v1alpha1.PriceWeight, currency string) v1alpha1.AppliedPriceWeight {
		return v1alpha1.AppliedPriceWeight{PriceWeight: p, EffectiveFrom: p.From, Currency: currency}
	}
	type prices = []v1alpha1.PriceWeight
	type recorded = []v1alpha1.AppliedPriceWeight
	inForce, tomorrow := applied(price(-1, "0.20"), "EUR"), applied(price(1, "0.40"), "EUR")
	for _, tt := range []struct {
		name   string
		stored recorded
		spec   prices
		want   recorded
	}{
		{"new", nil, prices{price(1, "0.55")}, recorded{applied(price(1, "0.55"), "")}},
		{"new beside recorded ones", recorded{inForce, tomorrow}, prices{price(-1, "0.20"), price(1, "0.40"), price(2, "0.55")},
			recorded{inForce, tomorrow, applied(price(2, "0.55"), "")}},
		{"new from a past day counts from now", nil, prices{price(-1, "0.55")},
			recorded{{PriceWeight: price(-1, "0.55"), EffectiveFrom: metav1.NewTime(now)}}},
		{"changed", recorded{tomorrow}, prices{price(1, "0.55")}, recorded{applied(price(1, "0.55"), "")}},
		{"removed", recorded{tomorrow}, nil, nil},
		{"changed in force", recorded{inForce}, prices{price(-1, "0.55")}, recorded{inForce}},
		{"removed in force", recorded{inForce}, nil, recorded{inForce}},
		{"nothing new", recorded{inForce, tomorrow}, prices{price(-1, "0.20"), price(1, "0.40")}, recorded{inForce, tomorrow}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newFakeKube()
			k.gpuPools = []v1alpha1.GPUPool{poolObject("pool-a"), poolObject("pool-b")}
			k.gpuPools[0].Status.AppliedPricing = tt.stored
			other := k.pool("pool-b")
			saved := k.pool("pool-a")
			saved.Spec.Pricing = tt.spec
			if err := k.Update(t.Context(), saved); err != nil {
				t.Fatal(err)
			}
			before := k.pool("pool-a")

			syncJourneyPools(k, now)

			got := k.pool("pool-a")
			if !equality.Semantic.DeepEqual(got.Status.AppliedPricing, tt.want) {
				t.Errorf("recorded %+v, want %+v", got.Status.AppliedPricing, tt.want)
			}
			version := "8" // the save alone: poolObject has 7
			if !equality.Semantic.DeepEqual(tt.stored, tt.want) {
				version = "9"
				if err := k.Update(t.Context(), before); !apierrors.IsConflict(err) {
					t.Errorf("a save on the version before the record: %v, want a conflict", err)
				}
			}
			if got.ResourceVersion != version || got.Generation != before.Generation {
				t.Errorf("version %s, generation %d, want %s and %d", got.ResourceVersion, got.Generation, version, before.Generation)
			}
			if !equality.Semantic.DeepEqual(got.Spec, before.Spec) || !equality.Semantic.DeepEqual(k.pool("pool-b"), other) {
				t.Error("only the status of the pool with the new prices may change")
			}
			if len(k.writes) != 1 {
				t.Errorf("writes %q, want the save only", k.writes)
			}
			syncJourneyPools(k, now)
			if again := k.pool("pool-a"); again.ResourceVersion != version {
				t.Errorf("a second look moved the version to %s, want %s", again.ResourceVersion, version)
			}
		})
	}
}
