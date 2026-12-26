package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// TestGPUPoolLevelFactors: what a factor takes, one per level.
func TestGPUPoolLevelFactors(t *testing.T) {
	ctx := testCtx(t)
	nine := make([]v1alpha1.LevelFactor, 0, 9)
	for i := range 9 {
		nine = append(nine, v1alpha1.LevelFactor{Level: fmt.Sprint("l", i), Factor: "1"})
	}
	for name, tc := range map[string]struct {
		factors []v1alpha1.LevelFactor
		message string // empty: accepted
	}{
		"from free to the largest": {factors("a", "0", "b", "1.5", "c", "999.999999"), ""},
		"a level twice":            {factors("a", "1", "a", "2"), "Duplicate value"},
		"nine levels":              {nine, "must have at most 8 items"},
		"negative":                 {factors("a", "-1"), "should match"},
		"four digits":              {factors("a", "1000"), "should match"},
		"an exponent":              {factors("a", "1e2"), "should match"},
		"no level":                 {factors("", "1"), "level"},
	} {
		t.Run(name, func(t *testing.T) {
			pool := fmt.Sprintf("gpu-factor-%d.example.com", time.Now().UnixNano())
			price := v1alpha1.PriceWeight{From: metav1.NewTime(time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)), CostPerGBHour: "1", LevelFactors: tc.factors}
			gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool},
				Spec: v1alpha1.GPUPoolSpec{DeviceClassName: pool, Enabled: new(true), Default: new(false), Pricing: []v1alpha1.PriceWeight{price}}}
			err := adminClient.Create(ctx, gp)
			if tc.message != "" {
				wantRuleRefused(t, err, tc.message)
				return
			}
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), gp) })
			gp.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{PriceWeight: price, EffectiveFrom: price.From}}
			if err := adminClient.Status().Update(ctx, gp); err != nil {
				t.Errorf("status appliedPricing: %v", err)
			}
		})
	}
}

// TestBillingLevelFactor: the open interval takes the factor of its level
// with the price, and another factor when the level of the namespace changes.
func TestBillingLevelFactor(t *testing.T) { forEachStore(t, billingLevelFactor) }

func billingLevelFactor(t *testing.T, store billing.Store) {
	const other = "gold"
	ns := newNamespace(t, true)
	ga := reserve(t, createAssignment(t, ns, "factor", time.Hour))
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))
	nextSecond()
	setPricing(t, testDeviceClass, v1alpha1.PriceWeight{From: metav1.NewTime(time.Now().Add(-time.Hour)), CostPerGBHour: "0.1",
		LevelFactors: factors(testLevel, "1.5", other, "2")})
	waitForRecord(t, store, ga, "split at the price", intervals(2, true))
	nextSecond()
	labelNamespace(t, ns, map[string]string{testTeamLabel: ns, testLevelLabel: other})
	rec := waitForRecord(t, store, ga, "split at the level", intervals(3, true))
	for i, want := range []string{"none", "1.5", "2"} {
		got := "none"
		if f := rec.Intervals[i].Weights.Factor; f != nil {
			got = f.String()
		}
		if got != want {
			t.Errorf("interval %d has the factor %s, want %s", i, got, want)
		}
	}
	if iv := rec.Intervals[1]; iv.CloseReason != v1alpha1.UsageCloseLevelChanged {
		t.Errorf("the second interval closed for %s", iv.CloseReason)
	}
	releaseAndWait(t, ga)
}

// TestGPUUsageRecordLevelFactor: the factor of an interval is a decimal, and
// final once the interval is closed.
func TestGPUUsageRecordLevelFactor(t *testing.T) {
	ctx := testCtx(t)
	r := newUsageRecord(fmt.Sprintf("factor-%d", time.Now().UnixNano()))
	createRecord(t, ctx, r)
	set := func(i int, factor string) error {
		return updateRecord(t, ctx, r.Name, func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals[i].LevelFactor = factor })
	}
	wantRuleRefused(t, set(0, "2"), "a closed interval is final")
	wantRuleRefused(t, set(1, "1000"), "should match")
	if err := set(1, "1.5"); err != nil {
		t.Errorf("the open interval: %v", err)
	}
}
