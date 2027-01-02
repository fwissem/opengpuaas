package portal

import (
	"fmt"
	"math/big"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// drawnPrices is a list of up to four prices, some with a level, some in a
// currency not known.
func drawnPrices(r *rand.Rand, at time.Time) []v1alpha1.AppliedPriceWeight {
	var out []v1alpha1.AppliedPriceWeight
	for i := range r.IntN(5) {
		from := metav1.NewTime(at.Add(time.Duration(i-3) * time.Hour))
		a := v1alpha1.AppliedPriceWeight{EffectiveFrom: from, PriceWeight: v1alpha1.PriceWeight{From: from}, Currency: "EUR", CurrencyUnread: r.IntN(3) == 0}
		if a.CurrencyUnread {
			a.Currency = ""
		}
		if kind := r.IntN(3); kind != 0 {
			a.CostPerGBHour = fmt.Sprint(r.IntN(4))
			if kind == 2 {
				a.CostPerCardHour = fmt.Sprint(r.IntN(9))
			}
		} else {
			a.CostPerCardHour = fmt.Sprint(r.IntN(9))
		}
		if r.IntN(3) == 0 {
			a.LevelFactors = []v1alpha1.LevelFactor{{Level: "gold", Factor: []string{"0.5", "2"}[r.IntN(2)]}}
		}
		out = append(out, a)
	}
	return out
}

// saidPrice is a price among several: its amount, its currency or the one it is
// counted in, its unit, and what the level "gold" pays of it.
var saidPrice = regexp.MustCompile(`([0-9.]+)( EUR)? per (GB|card)-hour( counted in EUR while its currency is not known)?(?: \(gold x ([0-9.]+)\))?`)

// lowestSaid is the lowest price in words for a card with memory GiB of a team of level.
func lowestSaid(t *testing.T, words string, memory int64, level string) *big.Rat {
	t.Helper()
	line, _, _ := strings.Cut(words, " From ")
	var low *big.Rat
	for _, m := range saidPrice.FindAllStringSubmatch(line, -1) {
		if (m[2] == "") == (m[4] == "") {
			t.Fatalf("no currency, or two: %q", m[0])
		}
		cost, _ := new(big.Rat).SetString(m[1])
		if m[3] == "GB" {
			cost.Mul(cost, big.NewRat(memory, 1))
		}
		if level == "gold" && m[5] != "" {
			factor, _ := new(big.Rat).SetString(m[5])
			cost.Mul(cost, factor)
		}
		if low == nil || cost.Cmp(low) < 0 {
			low = cost
		}
	}
	if low == nil {
		t.Fatalf("no price in %q", words)
	}
	return low
}

// TestDrawnPricesReadAsTheyAreBilled holds the words to the bill: "none" when
// and only when an hour has no price, and an amount is what 1 GiB, or one card,
// costs, for the level "gold" too.
func TestDrawnPricesReadAsTheyAreBilled(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	r := rand.New(rand.NewPCG(332, 3))
	amount := regexp.MustCompile(`^([0-9.]+) EUR per (GB|card)-hour`)
	gold := regexp.MustCompile(`gold ([0-9.]+) EUR per`)
	seen := map[string]int{}
	for range 4000 {
		gp := poolObject("pool-a")
		gp.Spec.Mode = []v1alpha1.PoolMode{v1alpha1.PoolModeSliced, v1alpha1.PoolModeWholeCard}[r.IntN(2)]
		gp.Status.AppliedPricing = drawnPrices(r, at)
		if r.IntN(2) == 0 {
			gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: drawnPrices(r, at)}
		}
		words, _, _ := strings.Cut(strings.TrimPrefix(poolPriceInWords(&gp, teams.DefaultLevels(), siteUnit{"EUR", true}, at), "Price now: "), " Once the controller")
		bill := func(level string) (string, bool) {
			e := billing.PoolTariff(&gp).Estimate(pools.LeastHolding(gp.Spec.Mode), billing.Attrs{Level: level}, at, at.Add(time.Hour))
			if e.Unpriced != 0 {
				return "", false
			}
			return e.Amounts["EUR"].RatString(), true
		}
		rat := func(s string) string { x, _ := new(big.Rat).SetString(s); return x.RatString() }
		cost, priced := bill("")
		several := strings.HasPrefix(words, "the lower of two prices, for each reservation") || strings.HasPrefix(words, "the lowest of ")
		m := amount.FindStringSubmatch(words)
		switch {
		case !priced && !strings.HasPrefix(words, "none"), priced && strings.HasPrefix(words, "none"):
			t.Fatalf("the bill has a price: %v; the page says %q\n%+v\n%+v", priced, words, gp.Status.AppliedPricing, gp.Status.PricingByServerClock)
		case !priced:
			seen["none"]++
		case several:
			seen["several"]++
			for _, memory := range []int64{1, 80} {
				for _, level := range []string{"", "gold"} {
					e := billing.PoolTariff(&gp).Estimate(billing.Holding{Memory: memory << 30, Cards: 1}, billing.Attrs{Level: level}, at, at.Add(time.Hour))
					if got, want := lowestSaid(t, words, memory, level), e.Amounts["EUR"]; want == nil || got.Cmp(want) != 0 {
						t.Fatalf("a card of %d GiB, level %q: the bill says %v, the lowest price on the page is %v: %q\n%+v\n%+v",
							memory, level, want, got, words, gp.Status.AppliedPricing, gp.Status.PricingByServerClock)
					}
				}
			}
		case m == nil || rat(m[1]) != cost:
			t.Fatalf("the bill says %s, the page %q\n%+v\n%+v", cost, words, gp.Status.AppliedPricing, gp.Status.PricingByServerClock)
		default:
			seen["amount"]++
			if g := gold.FindStringSubmatch(words); g != nil {
				if cost, _ := bill("gold"); rat(g[1]) != cost {
					t.Fatalf("the bill of gold says %s, the page %q", cost, words)
				}
				seen["gold"]++
			}
		}
	}
	for _, what := range []string{"none", "several", "amount", "gold"} {
		if seen[what] < 50 {
			t.Errorf("only %d drawn pools of the kind %q: %v", seen[what], what, seen)
		}
	}
}

// TestLargestPriceListsAnswer: two lists as long as the API server takes them,
// every entry with other service levels, and the confirmation comes at once.
func TestLargestPriceListsAnswer(t *testing.T) {
	t.Parallel()
	s := scheduleSite(t, v1alpha1.PoolModeSliced)
	gp := &s.kube.gpuPools[0]
	gp.Spec.Enabled, gp.Spec.Pricing, gp.Status.AppliedPricing = nil, nil, nil
	server := &v1alpha1.PricingByClock{}
	for i := range 64 {
		from := metav1.NewTime(midnight(s, i-31))
		a := v1alpha1.AppliedPriceWeight{EffectiveFrom: from, PriceWeight: v1alpha1.PriceWeight{From: from, CostPerGBHour: fmt.Sprint(i + 1)}}
		for j := range v1alpha1.MaxServiceLevels {
			level := fmt.Sprintf("level-%d-%d", i, j)
			if j == 0 {
				level = "gold"
			}
			a.LevelFactors = append(a.LevelFactors, v1alpha1.LevelFactor{Level: level, Factor: "0.5"})
		}
		gp.Status.AppliedPricing = append(gp.Status.AppliedPricing, a)
		if i > 31 {
			gp.Spec.Pricing = append(gp.Spec.Pricing, a.PriceWeight)
		}
		a.EffectiveFrom = metav1.NewTime(from.Add(time.Minute))
		server.Applied = append(server.Applied, a)
	}
	gp.Status.PricingByServerClock = server
	start := time.Now()
	text, _, code := askPool(t, s, openedPool, openForm())
	if took := time.Since(start); took > time.Second {
		t.Errorf("the page took %s", took)
	}
	if code != http.StatusOK || !strings.Contains(text, "gold ") || strings.Contains(text, "level-") {
		t.Errorf("%d, or a level that the site has not\n%.2000s", code, text)
	}
}
