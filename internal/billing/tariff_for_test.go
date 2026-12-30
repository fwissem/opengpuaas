package billing

import (
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestForIsTheBillOfOneHolding: the tariff made once for a holding says of each
// level and instant what the whole tariff says.
func TestForIsTheBillOfOneHolding(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	price := func(hour int, gb, card string, unread bool, factors ...v1alpha1.LevelFactor) v1alpha1.AppliedPriceWeight {
		from := metav1.NewTime(start.Add(time.Duration(hour) * time.Hour))
		return v1alpha1.AppliedPriceWeight{EffectiveFrom: from, CurrencyUnread: unread,
			PriceWeight: v1alpha1.PriceWeight{From: from, CostPerGBHour: gb, CostPerCardHour: card, LevelFactors: factors}}
	}
	gold := v1alpha1.LevelFactor{Level: "gold", Factor: "0.5"}
	node := []v1alpha1.AppliedPriceWeight{price(1, "4", "9", false, gold), price(3, "3", "", true), price(5, "", "7", false)}
	server := []v1alpha1.AppliedPriceWeight{price(2, "3", "", false), price(4, "5", "2", false, gold)}
	for _, pool := range []*v1alpha1.GPUPool{
		{Status: v1alpha1.GPUPoolStatus{AppliedPricing: node}},
		{Status: v1alpha1.GPUPoolStatus{AppliedPricing: node, PricingByServerClock: &v1alpha1.PricingByClock{Applied: server}}},
	} {
		whole := PoolTariff(pool)
		for _, h := range []Holding{{Memory: 1 << 30}, {Memory: 80 << 30, Cards: 1}} {
			one := whole.For(h, "gold", "other")
			for hour := range 7 {
				for _, level := range []string{"", "gold", "other"} {
					at := start.Add(time.Duration(hour) * time.Hour)
					if got, want := one.Day(h, Attrs{Level: level}, at), whole.Day(h, Attrs{Level: level}, at); !reflect.DeepEqual(got, want) {
						t.Errorf("%+v, %q, hour %d: %+v, want %+v", h, level, hour, got, want)
					} else if p := whole.PricedAt(h, level, at)[0]; p.Now != (want.Unpriced == 0) {
						t.Errorf("%+v, %q, hour %d: %+v, but it costs %+v", h, level, hour, p, want)
					}
				}
			}
		}
	}
}
