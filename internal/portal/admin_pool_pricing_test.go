package portal

import (
	"os"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// priceBlocks are the price blocks of Pools and cards, in the order of the page.
func priceBlocks(t *testing.T, s testServer) string {
	t.Helper()
	rest := mainContent(s.do("GET", routeAdminPools, "root").Body.String())
	var blocks []string
	for {
		_, after, ok := strings.Cut(rest, `<h4 id="pricing-`)
		if !ok {
			break
		}
		block, next, ok := strings.Cut(after, `<summary>Advanced settings: maintenance of`)
		if !ok {
			t.Fatalf("a price block has no end:\n%s", after)
		}
		blocks, rest = append(blocks, `<h4 id="pricing-`+block), next
	}
	return csrfValue.ReplaceAllString(withoutBlankLines(strings.Join(blocks, "\n<!-- next pool -->\n")), `name="csrf_token" value="TOKEN"`)
}

// pricedPools are the pools of s with a price entry in each state: applied,
// in force, applied without its currency, begun, and to come.
func pricedPools(t *testing.T, s testServer) []v1alpha1.GPUPool {
	t.Helper()
	now := s.clk.Now().UTC().Truncate(24 * time.Hour)
	entry := func(days int, gb, card string) v1alpha1.PriceWeight {
		return v1alpha1.PriceWeight{From: metav1.NewTime(now.AddDate(0, 0, days)), CostPerGBHour: gb, CostPerCardHour: card}
	}
	applied := func(p v1alpha1.PriceWeight, currency string, unread bool) v1alpha1.AppliedPriceWeight {
		return v1alpha1.AppliedPriceWeight{PriceWeight: p, EffectiveFrom: p.From, Currency: currency, CurrencyUnread: unread}
	}
	old, last, waits, begun, next := entry(-90, "0.4", ""), entry(-30, "0.5", "6.50"), entry(-10, "0.45", ""), entry(0, "0.6", ""), entry(5, "0.7", "7")
	priced := make([]v1alpha1.GPUPool, 0, len(s.kube.gpuPools))
	for i := range s.kube.gpuPools {
		gp := s.kube.gpuPools[i].DeepCopy()
		gp.Spec.Pricing = []v1alpha1.PriceWeight{old, last, waits, begun, next}
		gp.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{applied(old, "", false), applied(last, "EUR", false), applied(waits, "", true)}
		priced = append(priced, *gp)
	}
	priced[1].Status.PricingByServerClock = &v1alpha1.PricingByClock{}
	return priced
}

// handMadePrices are the price blocks of a sliced pool and of one of whole
// cards, both made by hand: without a price, then with an entry in each state.
func handMadePrices(t *testing.T) string {
	t.Helper()
	s := newWriteServer(t)
	s.kube.gpuPools[1].Spec.Mode = v1alpha1.PoolModeWholeCard
	without := priceBlocks(t, s)
	s.kube.gpuPools = pricedPools(t, s)
	return without + "\n<!-- with prices -->\n" + priceBlocks(t, s)
}

// TestPriceBlockOfHandMadePools: the price block of a pool that is made by hand
// is, line by line, the one of before the managed pools.
func TestPriceBlockOfHandMadePools(t *testing.T) {
	t.Parallel()
	want, err := os.ReadFile("testdata/pool_prices_by_hand.html")
	if err != nil {
		t.Fatal(err)
	}
	if got := handMadePrices(t); got != withoutBlankLines(string(want)) {
		t.Errorf("the block changed:\n%s", got)
	}
}
