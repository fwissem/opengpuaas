package portal

import (
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// beforeDiscount ends what is said of a price: the bill of a team takes off its
// discount too.
const beforeDiscount = " Prices are before a team's discount."

// poolPriceInWords is what an hour in the pool costs now, once the controller
// has applied the settings when that is another price, and from each day on
// which a price starts. levels are those of the site; nil: not known.
func poolPriceInWords(gp *v1alpha1.GPUPool, levels teams.Levels, unit siteUnit, now time.Time) string {
	applied := unit.applied(gp, now)
	in, later := pricesOf(gp, levels).at(now), pricesOf(applied, levels)
	line := "Price now: " + in + "."
	if soon := later.at(onceApplied(now)); soon != in {
		line += " Once the controller has applied the settings: " + soon + "."
	}
	for _, day := range priceDays(now, applied) {
		line += " From " + day.UTC().Format(time.RFC3339) + ": " + later.at(day) + "."
	}
	return line + beforeDiscount
}

// poolPrices says what an hour in a pool costs at any instant.
type poolPrices struct {
	gp     *v1alpha1.GPUPool
	levels teams.Levels
	// unread: a price has factors, and which levels the site has is not known.
	unread bool
	// least is the least that the pool gives, bill its bill: made once, since
	// that is the work with long lists.
	least billing.Holding
	bill  *billing.Tariff
}

// pricesOf are the applied prices of gp for the levels of the site.
func pricesOf(gp *v1alpha1.GPUPool, levels teams.Levels) poolPrices {
	p := poolPrices{gp: withFactorsOf(gp, levels), levels: levels, least: pools.LeastHolding(gp.Spec.Mode)}
	p.unread = levels == nil && slices.ContainsFunc(slices.Concat(priceLists(gp)...), func(a v1alpha1.AppliedPriceWeight) bool { return len(a.LevelFactors) > 0 })
	p.bill = billing.PoolTariff(p.gp).For(p.least, levels...)
	return p
}

// priceLists are the applied prices of gp: by the clock of the controller's
// node, and while the two differ by that of the API server.
func priceLists(gp *v1alpha1.GPUPool) [][]v1alpha1.AppliedPriceWeight {
	lists := [][]v1alpha1.AppliedPriceWeight{gp.Status.AppliedPricing}
	if other := gp.Status.PricingByServerClock; other != nil {
		lists = append(lists, other.Applied)
	}
	return lists
}

// priceIn is the entry of list in force at the instant at; nil: none. With
// known one whose currency is not known does not count.
func priceIn(list []v1alpha1.AppliedPriceWeight, at time.Time, known bool) *v1alpha1.AppliedPriceWeight {
	var in *v1alpha1.AppliedPriceWeight
	for i := range list {
		a := &list[i]
		if !a.EffectiveFrom.After(at) && !(known && a.CurrencyUnread) && (in == nil || !a.EffectiveFrom.Before(&in.EffectiveFrom)) {
			in = a
		}
	}
	return in
}

// at is what the bill charges at the instant at. One price in one
// list is said as it was entered. With two lists, or a price whose currency is
// not known, the bill is asked (billedAt), and the prices it chose from are
// said with it.
func (p poolPrices) at(at time.Time) string {
	line := p.words(at)
	if p.unread {
		line += ". Some service levels can pay another price: the levels cannot be read now"
	}
	return line
}

func (p poolPrices) words(at time.Time) string {
	lists, whole := priceLists(p.gp), p.gp.Spec.IsWholeCard()
	node := priceIn(lists[0], at, false)
	if len(lists) == 1 && (node == nil || !node.CurrencyUnread) {
		return entryInWords(node, whole)
	}
	if p.mixed(at) {
		return p.mixedInWords(at)
	}
	line := p.billedAt(at)
	if len(lists) == 1 {
		if priceIn(lists[0], at, true) == nil {
			return line + ". The price, " + entryInWords(node, whole) + ", counts once its currency is known"
		}
		return line + ". A newer price, " + entryInWords(node, whole) + ", costs an hour only where it is less than the price before"
	}
	server := priceIn(lists[1], at, false)
	by := func(a *v1alpha1.AppliedPriceWeight, clock string) string {
		words := entryInWords(a, whole)
		if a != nil && a.CurrencyUnread {
			words += ","
		}
		return words + clock
	}
	line += twoClocks + by(node, byNodeClock) + "; " + by(server, byServerClock)
	switch {
	case node == nil || server == nil:
		line += ". While one of the two has no price, an hour has none"
	case !node.CurrencyUnread && !server.CurrencyUnread && node.Currency != server.Currency:
		line += twoCurrencies
	}
	return line
}

// How the prices of two lists are said.
const (
	twoClocks     = ". Two clocks differed when the prices were changed, so an hour costs the lower of two prices: "
	byNodeClock   = " by the clock of the controller's node"
	byServerClock = " by the clock of the API server"
	twoCurrencies = ". Two currencies are not compared: the older price counts, unless one is 0"
)

// mixedInWords says every price that an hour can cost while which one is lower
// depends on the cards (mixed): the amount alone would hide the others.
func (p poolPrices) mixedInWords(at time.Time) string {
	lists, whole := priceLists(p.gp), p.gp.Spec.IsWholeCard()
	node := rivals(lists[0], at)
	if len(lists) == 1 {
		line := "the lower of two prices"
		if len(node) > 2 {
			line = "the lowest of " + strconv.Itoa(len(node)) + " prices"
		}
		return line + ", for each reservation: " + rivalsInWords(node, whole, false)
	}
	server := rivals(lists[1], at)
	// The first is known, and the others are counted in its currency. Of two
	// currencies the older price counts, so each has its start.
	two := node[0].Currency != server[0].Currency
	by := func(prices []v1alpha1.AppliedPriceWeight, clock string) string {
		if len(prices) == 1 {
			return rivalsInWords(prices, whole, two) + clock
		}
		return "the lowest of " + rivalsInWords(prices, whole, two) + "," + clock
	}
	line := "the lower of two prices, for each reservation" + twoClocks + by(node, byNodeClock) + "; " + by(server, byServerClock)
	if two {
		line += twoCurrencies
	}
	return line
}

// rivals are the prices of list of which an hour at the instant at costs the
// lowest: the last one whose currency is known, which ends all before it, and
// those since, in time order. Without a known one an hour has no price.
func rivals(list []v1alpha1.AppliedPriceWeight, at time.Time) []v1alpha1.AppliedPriceWeight {
	list = slices.DeleteFunc(slices.Clone(list), func(a v1alpha1.AppliedPriceWeight) bool { return a.EffectiveFrom.After(at) })
	slices.SortStableFunc(list, func(a, b v1alpha1.AppliedPriceWeight) int { return a.EffectiveFrom.Compare(b.EffectiveFrom.Time) })
	for i := len(list) - 1; i > 0; i-- {
		if !list[i].CurrencyUnread {
			return list[i:]
		}
	}
	return list
}

// rivalsInWords are prices, as rivals gives them: the first one's currency
// counts for all; with since each says when it started.
func rivalsInWords(prices []v1alpha1.AppliedPriceWeight, whole, since bool) string {
	said := make([]string, 0, len(prices))
	for _, a := range prices {
		words := rivalInWords(a, prices[0].Currency, whole)
		if since {
			words += " since " + dateInWords(a.EffectiveFrom.Time)
		}
		said = append(said, words)
	}
	return strings.Join(said, ", or ")
}

// rivalInWords is a, counted in currency while its own is not known.
func rivalInWords(a v1alpha1.AppliedPriceWeight, currency string, whole bool) string {
	perGB, perCard := costsOf(&a, whole)
	line := costsInWords(perGB, perCard, priceUnit(currency))
	if a.CurrencyUnread {
		line = costsInWords(perGB, perCard, "") + " counted in " + priceUnit(currency) + " while its currency is not known"
	}
	if factors := factorsInWords(a.LevelFactors); len(factors) > 0 {
		line += " (" + strings.Join(factors, ", ") + ")"
	}
	return line
}

// mixed tells whether some of the prices that the bill chooses from at the instant
// at are by the card and others by the GB: which is lower depends on the cards.
func (p poolPrices) mixed(at time.Time) bool {
	byCard, byGB := false, false
	for _, list := range priceLists(p.gp) {
		for _, a := range rivals(list, at) {
			card := p.gp.Spec.IsWholeCard() && a.CostPerCardHour != ""
			byCard, byGB = byCard || card, byGB || !card
		}
	}
	return byCard && byGB && p.bill.Priced(p.least, "", at).Now
}

// billedAt is what the bill charges an hour at the instant at, for each service
// level that pays something else as well, when its prices are not mixed.
func (p poolPrices) billedAt(at time.Time) string {
	byCard := p.gp.Spec.IsWholeCard() && slices.ContainsFunc(priceLists(p.gp), func(list []v1alpha1.AppliedPriceWeight) bool {
		return slices.ContainsFunc(rivals(list, at), func(a v1alpha1.AppliedPriceWeight) bool { return a.CostPerCardHour != "" })
	})
	hour := func(level string) string {
		for currency, day := range p.bill.Day(p.least, billing.Attrs{Level: level}, at).Amounts {
			amount := day.Quo(day, big.NewRat(24, 1))
			digits, _ := amount.FloatPrec() // exact: a cost and a factor are decimals
			if byCard {
				return costsInWords("", amount.FloatString(digits), priceUnit(currency))
			}
			return costsInWords(amount.FloatString(digits), "", priceUnit(currency))
		}
		return "none"
	}
	line := hour("")
	var others []string
	for _, level := range p.levels {
		if cost := hour(level); cost != line {
			others = append(others, level+" "+cost)
		}
	}
	return line + levelPrices(others)
}

// entryInWords is the price of a that counts in a pool of slices or of whole
// cards, as it was entered.
func entryInWords(a *v1alpha1.AppliedPriceWeight, whole bool) string {
	if a == nil {
		return "none"
	}
	perGB, perCard := costsOf(a, whole)
	return allInWords(a, perGB, perCard)
}

// costsOf is the cost of a that counts in a pool of slices or of whole cards.
func costsOf(a *v1alpha1.AppliedPriceWeight, whole bool) (perGB, perCard string) {
	switch {
	case !whole:
		return a.CostPerGBHour, ""
	case a.CostPerCardHour != "":
		return "", a.CostPerCardHour
	}
	return a.CostPerGBHour, ""
}

// allInWords are the costs perGB and perCard of a, with its currency and the
// service levels that pay a multiple of them.
func allInWords(a *v1alpha1.AppliedPriceWeight, perGB, perCard string) string {
	if perGB == "" && perCard == "" {
		return "none"
	}
	unit, after := priceUnit(a.Currency), ""
	if a.CurrencyUnread {
		unit, after = "", ", in a currency not known yet"
	}
	return costsInWords(perGB, perCard, unit) + after + levelPrices(factorsInWords(a.LevelFactors))
}

// factorsInWords are the factors, each with its service level, in order.
func factorsInWords(factors []v1alpha1.LevelFactor) []string {
	out := make([]string, 0, len(factors))
	for _, f := range factors {
		out = append(out, f.Level+" x "+f.Factor)
	}
	slices.Sort(out)
	return out
}

// costsInWords are the costs that are not empty; unit "": not known.
func costsInWords(perGB, perCard, unit string) string {
	if unit != "" {
		unit = " " + unit
	}
	var out []string
	if perGB != "" {
		out = append(out, perGB+unit+" per GB-hour")
	}
	if perCard != "" {
		out = append(out, perCard+unit+" per card-hour")
	}
	return strings.Join(out, ", ")
}

// levelPrices adds to a price the service levels that pay another one.
func levelPrices(levels []string) string {
	if len(levels) == 0 {
		return ""
	}
	slices.Sort(levels)
	return ". Some service levels pay another price: " + strings.Join(levels, ", ")
}
