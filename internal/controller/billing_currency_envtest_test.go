package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// setCurrency writes the currency of the site into the parameters and waits
// until the controller has read it; the end of the test restores none.
func setCurrency(t *testing.T, currency string) {
	t.Helper()
	read := func(want string) {
		eventually(t, waitTimeout, "the controller reads the currency "+want, func(context.Context) (bool, string) {
			got, known := testReconciler.teamPublisher.currencyRead()
			return known && got == want, got
		})
	}
	t.Cleanup(func() { read("") }) // runs after setParamKey's restore
	setParamKey(t, billing.ParamCurrency, currency)
	read(currency)
}

// TestBillingCurrency: a price takes the currency set when it is added, the
// open interval splits at it, and another currency later changes neither.
func TestBillingCurrency(t *testing.T) { forEachStore(t, billingCurrency) }

func billingCurrency(t *testing.T, store billing.Store) {
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "money", time.Hour))
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))
	setCurrency(t, "EUR")
	nextSecond()
	first := v1alpha1.PriceWeight{From: metav1.NewTime(time.Now().Add(-time.Hour)), CostPerGBHour: "0.1"}
	setPricing(t, testDeviceClass, first)
	waitForRecord(t, store, ga, "split at the price in EUR", intervals(2, true))

	setCurrency(t, "USD")
	nextSecond()
	second := v1alpha1.PriceWeight{From: metav1.NewTime(time.Now().Add(-time.Minute)), CostPerGBHour: "0.1"}
	updatePool(t, testDeviceClass, func(p *v1alpha1.GPUPool) { p.Spec.Pricing = []v1alpha1.PriceWeight{first, second} })
	rec := waitForRecord(t, store, ga, "split at the price in USD", intervals(3, true))
	for i, want := range []string{"", "EUR", "USD"} {
		if got := rec.Intervals[i].Weights.Currency; got != want {
			t.Errorf("interval %d is priced in %q, want %q", i, got, want)
		}
	}
}

// TestGPUPoolPricesStartApart: two prices of the same second, written in two
// ways, are refused: the second would price nothing, without a word.
func TestGPUPoolPricesStartApart(t *testing.T) {
	ctx := testCtx(t)
	for name, tc := range map[string]struct {
		dates []string
		ok    bool
	}{
		"the same instant in two offsets": {[]string{"2027-02-01T00:00:00Z", "2027-02-01T01:00:00+01:00"}, false},
		"a fraction of the same second":   {[]string{"2027-02-01T00:00:00Z", "2027-02-01T00:00:00.5Z"}, false},
		"one second apart":                {[]string{"2027-02-01T00:00:00Z", "2027-02-01T00:00:01Z"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			pool := fmt.Sprintf("gpu-apart-%d.example.com", time.Now().UnixNano())
			var pricing []any
			for _, d := range tc.dates {
				pricing = append(pricing, map[string]any{"from": d, "costPerGBHour": "1"})
			}
			gp := &unstructured.Unstructured{Object: map[string]any{
				"spec": map[string]any{"deviceClassName": pool, "enabled": true, "pricing": pricing}}}
			gp.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("GPUPool"))
			gp.SetName(pool)
			err := adminClient.Create(ctx, gp)
			if err == nil {
				t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), gp) })
			}
			if tc.ok {
				if err != nil {
					t.Errorf("refused: %v", err)
				}
				return
			}
			wantRuleRefused(t, err, "two entries start in the same second")
		})
	}
}

// TestGPUUsageRecordCurrency: the currency of an interval is a code, and
// final once the interval is closed, for every writer.
func TestGPUUsageRecordCurrency(t *testing.T) {
	ctx := testCtx(t)
	r := newUsageRecord(fmt.Sprintf("currency-%d", time.Now().UnixNano()))
	createRecord(t, ctx, r)
	set := func(i int, currency string) error {
		return updateRecord(t, ctx, r.Name, func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals[i].Currency = currency })
	}
	wantRuleRefused(t, set(0, "EUR"), "a closed interval is final")
	wantRuleRefused(t, set(1, "eur"), "should match")
	if err := set(1, "EUR"); err != nil {
		t.Errorf("the open interval: %v", err)
	}
}
