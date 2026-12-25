package controller

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// settlement is one branch of the rule by which the product settles two lists of
// prices, by two clocks that differed (internal/billing/tariff.go).
type settlement struct {
	name         string
	node, server []v1alpha1.AppliedPriceWeight
}

// settlements is every branch of that rule: a price by the GB, by the card or by
// both, each above 0 or 0; in two currencies, one, or cost units; the price of
// either clock older, or both as old; a price whose currency was not read; and
// prices to come.
func settlements() []settlement {
	at := func(clock, gb, card, currency string) v1alpha1.AppliedPriceWeight {
		return seenAt(clock, v1alpha1.PriceWeight{From: metav1.NewTime(autumn), CostPerGBHour: gb, CostPerCardHour: card}, currency)
	}
	later := func(clock, gb, card string) v1alpha1.AppliedPriceWeight { // it waits for its currency
		return seenAt(clock, v1alpha1.PriceWeight{From: metav1.NewTime(autumn.AddDate(0, 0, 7)), CostPerGBHour: gb, CostPerCardHour: card}, "?")
	}
	next := func(gb, currency string) v1alpha1.AppliedPriceWeight {
		a := seenAt("08:00", gbPrice(january, gb), currency)
		a.EffectiveFrom = a.From
		return a
	}
	type list = []v1alpha1.AppliedPriceWeight
	var all []settlement
	add := func(name string, node, server list) { all = append(all, settlement{name, node, server}) }
	// The restore can change only the order, so all amounts are with the older price by the other clock.
	for _, n := range [][2]string{{"2", ""}, {"0", ""}, {"", "7"}, {"0", "7"}, {"2", "0"}} {
		for _, s := range [][2]string{{"3", ""}, {"0", ""}, {"", "8"}, {"3", "8"}, {"3", "0"}} {
			add(fmt.Sprintf("node %q USD, server %q EUR and older", n, s), list{at("08:20", n[0], n[1], "USD")}, list{at("08:00", s[0], s[1], "EUR")})
		}
	}
	add("both 0 for a slice", list{at("08:20", "0", "7", "USD")}, list{at("08:00", "0", "8", "EUR")})
	add("one currency", list{at("08:20", "2", "", "EUR")}, list{at("08:00", "3", "", "EUR")})
	add("one currency, no slice price by the server", list{at("08:20", "2", "7", "EUR")}, list{at("08:00", "", "8", "EUR")})
	add("the node's older, no slice price by it", list{at("08:00", "", "7", "USD")}, list{at("08:20", "2", "", "EUR")})
	add("as old, both 0", list{at("08:20", "0", "", "USD")}, list{at("08:20", "0", "", "EUR")})
	add("one currency, the server's lower", list{at("08:20", "2", "7", "EUR")}, list{at("08:00", "1", "8", "EUR")})
	add("cost units, against a currency", list{at("08:20", "2", "", "")}, list{at("08:00", "3", "", "EUR")})
	add("a currency, against cost units", list{at("08:20", "3", "", "USD")}, list{at("08:00", "2", "", "")})
	add("cost units and 0", list{at("08:20", "0", "", "")}, list{at("08:00", "3", "", "EUR")})
	add("as old", list{at("08:20", "3", "", "USD")}, list{at("08:20", "2", "", "EUR")})
	add("the node's older", list{at("08:00", "3", "", "USD")}, list{at("08:20", "2", "", "EUR")})
	add("the node's older, the server's 0", list{at("08:00", "3", "", "USD")}, list{at("08:20", "0", "", "EUR")})
	add("to come too", list{at("08:20", "2", "", "USD"), next("9", "USD")}, list{at("08:00", "3", "", "EUR"), next("9", "EUR")})
	add("0, and to come too", list{at("08:20", "0", "", "USD"), next("9", "USD")}, list{at("08:00", "3", "", "EUR"), next("9", "EUR")})
	for _, u := range []struct{ name, node, nodeCard, server, serverCard, gb, card string }{
		{"a rise", "2", "", "3", "", "4", ""},
		{"a fall by the server only, so its price is the newer", "1", "", "3", "", "1", ""},
		{"a fall for cards by the server only", "2", "5", "3", "8", "4", "5"},
		{"cards by the GB", "2", "9", "3", "80", "3", ""},
		{"0", "2", "", "3", "", "0", ""},
	} {
		add("not read: "+u.name, list{at("08:20", u.node, u.nodeCard, "USD"), later("09:00", u.gb, u.card)}, list{at("08:00", u.server, u.serverCard, "EUR"), later("09:00", u.gb, u.card)})
	}
	add("not read: to come, in two currencies", list{at("08:20", "2", "", "USD"), next("9", "?")}, list{at("08:00", "3", "", "EUR"), next("9", "?")})
	add("not read: to come by the server only", list{at("08:00", "3", "", "USD")}, list{at("08:20", "2", "", "EUR"), next("9", "EUR")})
	add("not read: none in force by the server", list{at("08:20", "2", "", "USD")}, list{next("9", "EUR")})
	add("not read, the server's older", list{at("08:20", "2", "", "USD"), later("09:00", "1", "")}, list{at("08:30", "3", "", "EUR"), later("08:50", "1", "")})
	return all
}

// begunTogether is p after a restore of both lists: all that has begun counts from
// one moment, so which price is older is lost, and nothing else.
func begunTogether(p *v1alpha1.GPUPool, now time.Time) *v1alpha1.GPUPool {
	p = p.DeepCopy()
	for _, list := range [][]v1alpha1.AppliedPriceWeight{p.Status.AppliedPricing, p.Status.PricingByServerClock.Applied} {
		for i := range list {
			if !list[i].EffectiveFrom.After(now) {
				list[i].EffectiveFrom = metav1.NewTime(now)
			}
		}
	}
	return p
}

// TestRestorePoolsSettlesAsTheProduct: for every branch of the settlement, the bill
// of the lost pool is the bill of the restored one, or the pool stays closed with a
// question. It is closed only where both lists cannot keep the bill. And whoever
// reads the prices that the script shows by the rule of the page finds what the
// product charged.
func TestRestorePoolsSettlesAsTheProduct(t *testing.T) {
	t.Parallel()
	const runs = 4 // at a time
	all := settlements()
	for run := range runs {
		t.Run(strconv.Itoa(run), func(t *testing.T) {
			t.Parallel()
			rows, pools := map[string]settlement{}, map[string][]v1alpha1.PriceWeight{}
			for i := run; i < len(all); i += runs {
				name := fmt.Sprintf("p%02d", i)
				rows[name], pools[name] = all[i], nil
			}
			l := newLostPools(t, "GBP", pools)
			for name, row := range rows {
				l.listsOf(name, row.node, row.server)
			}
			l.backup()
			for name := range rows { // something else gave them a price before the restore
				l.edit(name, gbPrice(autumn, "9"))
				l.asMade(name)
			}
			l.c.Now = poolTime("12:00")
			keeps, args := map[string]bool{}, []string(nil)
			for name, row := range rows {
				both, same := begunTogether(l.charged[name], l.c.Now), true
				for at := l.c.Now.Add(time.Minute); at.Before(l.c.Now.AddDate(0, 0, 40)); at = at.Add(12 * time.Hour) {
					same = same && charge(both, at) == charge(l.charged[name], at)
				}
				if same && !strings.HasPrefix(row.name, "not read") {
					keeps[name] = true
					args = append(args, name+"=EUR") // it needs no answer, so an answer must not lose a list
				}
			}
			out, open := l.restore(args...) // it compares the bill of every pool that is open
			for name, row := range rows {
				question := ""
				if _, after, found := strings.Cut(out, "STOPPED    pool "+name+" stays closed: "); found {
					question, _, _ = strings.Cut(after, "\n")
				}
				if isOpen := slices.Contains(open, name); isOpen != keeps[name] || isOpen != (question == "") {
					t.Errorf("%s: %s: open %v, want %v, the question is %q", name, row.name, isOpen, keeps[name], question)
				}
				slice, card := billedAt(l.charged[name], aSlice, l.c.Now), billedAt(l.charged[name], aCard, l.c.Now)
				if says := fmt.Sprintf("The product charged for a slice %s, and for a whole card %s.", asRead(slice, false), asRead(card, true)); strings.HasPrefix(question, "it had prices in two currencies") && !strings.Contains(question, says) {
					t.Errorf("%s: it asks %q, want %q", row.name, question, says)
				}
				if row.name == "not read: to come, in two currencies" && !strings.HasPrefix(question, "it had prices in two currencies") {
					t.Errorf("%s: one answer is taken for two questions: %q", row.name, question)
				}
				if strings.HasPrefix(question, "it had prices in two currencies") { // it names the list that alone charges the same now, when there is one
					alone := func(list []v1alpha1.AppliedPriceWeight) bool {
						p := &v1alpha1.GPUPool{Status: v1alpha1.GPUPoolStatus{AppliedPricing: list}}
						return free(asRead(billedAt(p, aSlice, l.c.Now), false)) == free(asRead(slice, false)) && free(asRead(billedAt(p, aCard, l.c.Now), true)) == free(asRead(card, true))
					}
					answer := "Neither currency alone"
					for _, list := range [][]v1alpha1.AppliedPriceWeight{row.node, row.server} {
						if alone(list) {
							answer = "their currency: bash restore-pools.sh " + name + "=" + cmp.Or(list[0].Currency, "none")
						}
					}
					if !strings.Contains(question, answer) {
						t.Errorf("%s: it asks %q, want %q", row.name, question, answer)
					}
				}
				shown := shownPrices(out, name)
				if got, want := readPrices(shown, false), asRead(slice, false); got != want {
					t.Errorf("%s: %s: for a slice the page's rule makes %q of %q, the product charged %q", name, row.name, got, shown, want)
				}
				if got, want := readPrices(shown, true), asRead(card, true); got != want {
					t.Errorf("%s: %s: for a card the page's rule makes %q of %q, the product charged %q", name, row.name, got, shown, want)
				}
			}
			if t.Failed() {
				t.Log(out)
			}
		})
	}
}

// shownPrices is what the script shows of the saved prices of the pool name in
// force: in CHECK, or for a pool that stays closed "at the backup".
func shownPrices(out, name string) string {
	_, of, _ := strings.Cut(out, "CHECK      pool "+name+" ")
	if _, closed, found := strings.Cut(out, "STOPPED    pool "+name+" "); found {
		var lists []string
		for line := range strings.Lines(closed[strings.Index(closed, "\n")+1:]) {
			if !strings.HasPrefix(line, "   ") {
				break
			}
			if _, price, found := strings.Cut(strings.TrimSpace(line), ": in force: "); found {
				lists = append(lists, price)
			}
		}
		return strings.Join(lists, ", or ")
	}
	_, of, _ = strings.Cut(of, "; at the backup ")
	of, _, _ = strings.Cut(of, "\n")
	return of
}

var shownPrice = regexp.MustCompile(`^(\S+) a GB-hour, (\S+) a card-hour(?:, in (.+?))?(?: since (\S+))?( where that costs less)?(?: by the other clock)?$`)

// readPrices reads shown by the rule of the page, for a whole card or a slice.
func readPrices(shown string, whole bool) string {
	type price struct {
		cost                  float64 // of one hour; -1: none
		text, currency, since string
	}
	var lists []price
	for _, part := range strings.Split(shown, ", or ") {
		m := shownPrice.FindStringSubmatch(part)
		if m == nil {
			return "cannot read " + part
		}
		p := price{-1, "no price", m[3], m[4]}
		if m[3] == "a currency that is not known" {
			m[1], m[2] = "none", "none"
		}
		amount, unit, size := m[1], " a GB-hour", 1.0
		if whole {
			size = 20
			if m[2] != "none" {
				amount, unit, size = m[2], " a card-hour", 1
			}
		}
		if amount != "none" {
			f, err := strconv.ParseFloat(amount, 64)
			if err != nil {
				return err.Error()
			}
			p.cost, p.text = f*size, amount+unit
		}
		if m[5] == "" {
			lists = append(lists, p)
			continue
		}
		if before := &lists[len(lists)-1]; p.cost < before.cost {
			p.currency = before.currency
			*before = p
		}
	}
	paid := lists[0]
	for _, other := range lists[1:] {
		if math.Min(paid.cost, other.cost) > 0 && paid.currency != other.currency {
			if other.since < paid.since {
				paid = other
			}
		} else if other.cost < paid.cost {
			paid = other
		}
	}
	if paid.cost < 0 {
		return paid.text
	}
	return paid.text + " in " + paid.currency
}

// free is price without the currency when it is 0: that is 0 in any.
func free(price string) string {
	if strings.HasPrefix(price, "0 ") {
		return "0"
	}
	return price
}

// asRead is the price w of a billing record as readPrices writes it.
func asRead(w billing.Weights, whole bool) string {
	currency := w.Currency
	if currency == "" {
		currency = "cost units"
	}
	switch {
	case whole && w.PerCardHour != nil:
		return w.PerCardHour.String() + " a card-hour in " + currency
	case w.PerGBHour != nil:
		return w.PerGBHour.String() + " a GB-hour in " + currency
	}
	return "no price"
}
