package billing

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/test/pagescript"
)

// Every combination of what each of the two lists of a lost pool can hold, and what
// the scripts of docs/admin/backup-and-restore.md make of it. No amount is written
// here by hand: PoolTariff and cost say what the pool charged, and the restored pool,
// what CHECK shows and what unpriced.sh tells to bill are compared with that.

// listStates is what one list of prices can hold.
var listStates = []string{
	"absent", "settings only", "0", "known", "known, then settings above", "known, then settings below",
	"known, then not read above", "known, then not read below", "known, then not read equal", "not read, none before", "not read, then known",
}

// generated is one combination: a pool as it was saved.
type generated struct {
	name         string
	node, server string // the states of the two lists; "": a random pool
	pool         v1alpha1.GPUPool
	// unclear: a price has no known currency, or was never applied: a restore may ask.
	unclear bool
}

// generatedPools are all combinations: the state of each list, the second list also
// absent as a whole; its prices older, as old, newer, or first there in the gap; in
// the same currency or another. Level gold pays twice the first price of a list, and a
// quarter of a later one: so a later one can be lower for one level only.
func generatedPools() []generated {
	const second = "none"
	var all []generated
	for _, node := range listStates {
		for _, server := range append([]string{second}, listStates...) {
			for _, age := range []time.Duration{-30 * time.Minute, 0, 30 * time.Minute, 3 * time.Hour} {
				for _, currency := range []string{"EUR", "USD"} {
					if server == second && (age != 0 || currency != "EUR") {
						continue
					}
					g := generated{name: fmt.Sprintf("node: %s; server: %s, %v later, in %s", node, server, age, currency), node: node, server: server}
					scale := big.NewRat(5, 4)
					if currency != "EUR" {
						scale = big.NewRat(1, 1) // two currencies, the same number
					}
					a, inA := g.list(node, 0, "EUR", big.NewRat(1, 1))
					g.pool.Status.AppliedPricing = a
					settings := inA
					if server != second {
						s, inS := g.list(server, age, currency, scale)
						g.pool.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: s}
						settings = append(settings, inS...)
					}
					for _, p := range settings {
						if !slices.ContainsFunc(g.pool.Spec.Pricing, func(w v1alpha1.PriceWeight) bool { return w.From.Equal(&p.From) }) {
							g.pool.Spec.Pricing = append(g.pool.Spec.Pricing, p)
						}
					}
					all = append(all, g)
				}
			}
		}
	}
	return all
}

// list is a list in the state state, its prices seen by its clock later than those of
// the node's, and those of its prices that only the settings have.
func (g *generated) list(state string, later time.Duration, currency string, scale *big.Rat) (applied []v1alpha1.AppliedPriceWeight, settings []v1alpha1.PriceWeight) {
	entry := func(from time.Time, factor int64) v1alpha1.PriceWeight {
		amount := func(n int64) string {
			return strings.TrimRight(strings.TrimRight(new(big.Rat).Mul(big.NewRat(n*factor, 4), scale).FloatString(6), "0"), ".")
		}
		p := v1alpha1.PriceWeight{From: metav1.NewTime(from), CostPerGBHour: amount(2), CostPerCardHour: amount(30),
			LevelFactors: []v1alpha1.LevelFactor{{Level: "gold", Factor: "2"}}}
		if from.Equal(restoreTime("07:00").Add(later)) {
			p.LevelFactors[0].Factor = "0.25"
		}
		if factor == 0 {
			p.CostPerGBHour, p.CostPerCardHour = "0", "0"
		}
		return p
	}
	see := func(clock string, p v1alpha1.PriceWeight, unit string) {
		a := v1alpha1.AppliedPriceWeight{PriceWeight: p, EffectiveFrom: metav1.NewTime(restoreTime(clock).Add(later)), Currency: unit}
		if unit == "?" {
			a.Currency, a.CurrencyUnread, g.unclear = "", true, true
		}
		applied = append(applied, a)
	}
	only := func(p v1alpha1.PriceWeight) { settings, g.unclear = append(settings, p), true }
	const known, above, below = 4, 6, 2
	old, dated := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC), restoreTime("07:00").Add(later)
	first, then, _ := strings.Cut(state, ", then ")
	switch first {
	case "settings only":
		only(entry(old, known))
	case "0":
		see("06:00", entry(old, 0), currency)
	case "known":
		see("06:00", entry(old, known), currency)
	case "not read, none before", "not read":
		see("06:00", entry(old, known), "?")
	}
	switch then {
	case "settings above":
		only(entry(dated, above))
	case "settings below":
		only(entry(dated, below))
	case "not read above":
		see("07:00", entry(dated, above), "?")
	case "not read below":
		see("07:00", entry(dated, below), "?")
	case "not read equal":
		see("07:00", entry(dated, known), "?")
	case "known":
		see("07:00", entry(dated, above), currency)
	}
	return applied, settings
}

// randomPools are pools of one or two lists of up to four prices each, from the backup
// or in the gap after it: the first one also not read, a size also without a price.
func randomPools(seed uint64, n int) []generated {
	rnd := rand.New(rand.NewPCG(seed, 1))
	one := func(of ...string) string { return of[rnd.IntN(len(of))] }
	all := make([]generated, 0, n)
	for i := range n {
		g := generated{name: fmt.Sprintf("seed %d, pool %d", seed, i)}
		list := func() (applied []v1alpha1.AppliedPriceWeight) {
			at := restoreTime("05:00")
			for j := range 1 + rnd.IntN(4) {
				p := v1alpha1.PriceWeight{From: metav1.NewTime(time.Date(2026, time.January, 1+j, 0, 0, 0, 0, time.UTC)), CostPerGBHour: one("", "0", "1", "1.5", "2", "3")}
				p.CostPerCardHour = one("", "0", "15", "20", "30", "45")
				if p.CostPerGBHour+p.CostPerCardHour == "" { // the API refuses it
					p.CostPerGBHour = "1"
				}
				if x := one("", "0", "0.25", "1", "3"); x != "" {
					p.LevelFactors = []v1alpha1.LevelFactor{{Level: "gold", Factor: x}}
				}
				a := v1alpha1.AppliedPriceWeight{PriceWeight: p, EffectiveFrom: metav1.NewTime(at), Currency: one("", "EUR", "USD")}
				if rnd.IntN(3) == 0 {
					a.Currency, a.CurrencyUnread, g.unclear = "", true, true
				}
				applied = append(applied, a)
				at = at.Add(time.Duration(rnd.IntN(11)) * 15 * time.Minute)
			}
			return applied
		}
		g.pool.Status.AppliedPricing = list()
		if rnd.IntN(4) > 0 {
			g.pool.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: list()}
		}
		if rnd.IntN(4) == 0 {
			g.unclear = true
			g.pool.Spec.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(restoreTime("09:00")), CostPerGBHour: one("0", "1", "4")}}
		}
		all = append(all, g)
	}
	return all
}

// comparedPools are the combinations and random pools to compare: one of every, from
// first on, since the scripts start many processes for each. The set has each state of
// each list, and with pairs each pair of states (checked). OPENGPUAAS_RESTORE_ALL=1 takes all.
func comparedPools(t *testing.T, first, every int, pairs bool) []generated {
	t.Helper()
	all := slices.Concat(generatedPools(), randomPools(1, 150), randomPools(2, 150), randomPools(3, 150))
	if os.Getenv("OPENGPUAAS_RESTORE_ALL") != "" {
		return all
	}
	states := func(pools []generated) map[string]bool {
		seen := map[string]bool{}
		for _, g := range pools {
			seen["node: "+g.node], seen["server: "+g.server] = true, true
			if pairs {
				seen[g.node+"; "+g.server] = true
			}
		}
		return seen
	}
	var some []generated
	for i, g := range all {
		if i%every == first || pairs && g.server == "none" { // one list: there is only one of each
			some = append(some, g)
		}
	}
	seen := states(some)
	for state := range states(all) {
		if !seen[state] {
			t.Errorf("no pool of the small set has %q", state)
		}
	}
	return some
}

// generatedHolds are the reservations that each pool is billed for: they had no price
// from the backup, at 08:00, to 11:00. Of the cards of level gold one of two is paused;
// their team has 12.5 % off, and that of the last one everything.
func generatedHolds(pool string) []Record {
	hold := func(name string, cards int32) Record {
		return unpricedRecord(name+"-"+pool, pool, cards, unpricedPart("07:00", "11:00"))
	}
	gold := []Record{hold("gold-slice", 0), hold("gold-cards", 2)}
	gold[0].Intervals[0].Level, gold[1].Intervals[0].Level = "gold", "gold"
	gold[1].Intervals[0].PausedCards, gold[1].Memory = 1, 40<<30
	free := hold("free-card", 1)
	for percent, iv := range map[string]*Interval{"12.5": &gold[1].Intervals[0], "100": &free.Intervals[0]} {
		off, err := ParsePercent(percent)
		if err != nil {
			panic(err)
		}
		iv.Weights.setDiscount(Weights{Discount: &off, DiscountFrom: restoreTime("05:00")})
	}
	return append(gold, hold("slice", 0), hold("card", 1), free)
}

// hourAt is what an hour of rec costs on pool at the time at, by the billing code, and
// in which currency; nil: it has no price.
func hourAt(pool *v1alpha1.GPUPool, rec Record, at time.Time) (*big.Rat, string) {
	iv := rec.Intervals[0]
	w, _ := PoolTariff(pool).forHolding(rec).At(at, iv.Attrs)
	iv.Weights.setPrice(w)
	return cost(rec.billed(iv), iv, 3600), iv.Weights.Currency
}

const generatedRuns = 8 // at a time

// TestUnpricedBillsWhatTheProductCharged: unpriced.sh tells to bill an hour at what the
// product charged for it, and says NOT CHARGED of every other hour.
func TestUnpricedBillsWhatTheProductCharged(t *testing.T) {
	t.Parallel()
	all := comparedPools(t, 0, 5, true)
	t.Logf("%d pools, %d moments", len(all), len(all)*len(generatedHolds(""))*len(gapMoments()))
	for run := range generatedRuns {
		t.Run(strconv.Itoa(run), func(t *testing.T) {
			t.Parallel()
			var saved, now strings.Builder
			var records []Record
			for i := run; i < len(all); i += generatedRuns {
				spec, status := generatedJSON(t, all[i].pool)
				fmt.Fprintf(&saved, "p%d\told-%d\t%s\t%s\n", i, i, spec, status)
				fmt.Fprintf(&now, "p%d\tnew-%d\n", i, i)
				records = append(records, generatedHolds(fmt.Sprintf("p%d", i))...)
			}
			_, lines, failed := runPageScript(t, "unpriced.sh", map[string]string{
				"backup-time.txt": "2026-12-20T08:00:00Z", "pools.txt": saved.String(), "stub-now": "2026-12-20T13:00:00Z",
				"stub-pools": now.String(), "stub-records": recordList(t, records...),
			})
			if failed {
				t.Fatalf("it fails: %s", lines[len(lines)-1])
			}
			listed := map[string][]string{}
			for _, line := range lines {
				if m := listedHold.FindStringSubmatch(line); m != nil {
					listed[m[1]] = append(listed[m[1]], line)
				}
			}
			for i := run; i < len(all); i += generatedRuns {
				for _, rec := range generatedHolds(fmt.Sprintf("p%d", i)) {
					if wrong := wrongHours(&all[i].pool, rec, listed[rec.Name]); wrong != "" {
						t.Errorf("DIFFERS %s; %s: %s\n%s", all[i].name, strings.TrimSuffix(rec.Name, fmt.Sprintf("-p%d", i)), wrong, strings.Join(listed[rec.Name], "\n"))
					}
				}
			}
		})
	}
}

var (
	listedHold = regexp.MustCompile(`^(?:BY HAND |NOT CHARGED) +ns/([^,]+), team`)
	listedLine = regexp.MustCompile(`^(BY HAND |NOT CHARGED) +ns/[^,]+, team [^:]+: (\S+) to (\S+), (\S+) hours[,:] (?:(?:memory (\S+)Gi|(\d+) whole cards), saved price (\S+) a [^,]+(?:, x (\S+) for level gold)?(?:, (\S+) % off)?, in (.+))?`)
)

// gapMoments are one in each quarter of an hour of the gap.
func gapMoments() (all []time.Time) {
	for at := restoreTime("08:05"); at.Before(restoreTime("11:00")); at = at.Add(15 * time.Minute) {
		all = append(all, at)
	}
	return all
}

// wrongHours says from which quarter of an hour on the lines of rec are not what pool
// charged, for each other difference once, "" when they are all right.
func wrongHours(pool *v1alpha1.GPUPool, rec Record, lines []string) string {
	var wrong []string
	for _, at := range gapMoments() {
		want := "NOT CHARGED"
		if hour, currency := hourAt(pool, rec, at); hour != nil {
			if currency == "" {
				currency = "cost units"
			}
			want = hour.FloatString(6) + " an hour in " + currency
		}
		var got []string
		for _, line := range lines {
			m := listedLine.FindStringSubmatch(line)
			if m == nil {
				return "it cannot be read: " + line
			}
			if now := at.Format(time.RFC3339); now < m[2] || now >= m[3] {
				continue
			}
			if m[1] == "NOT CHARGED" {
				got = append(got, m[1])
				continue
			}
			amount, okAmount := new(big.Rat).SetString(m[7])
			size, okSize := new(big.Rat).SetString(m[5] + m[6])
			if !okAmount || !okSize {
				return "it cannot be read: " + line
			}
			if m[8] != "" {
				factor, ok := new(big.Rat).SetString(m[8])
				if !ok {
					return "it cannot be read: " + line
				}
				amount.Mul(amount, factor)
			}
			if m[9] != "" {
				off, ok := new(big.Rat).SetString(m[9])
				if !ok {
					return "it cannot be read: " + line
				}
				amount.Mul(amount, off.Quo(off.Sub(big.NewRat(100, 1), off), big.NewRat(100, 1)))
			}
			got = append(got, new(big.Rat).Mul(amount, size).FloatString(6)+" an hour in "+m[10])
		}
		if text := strings.Join(got, " and "); text != want {
			differs := fmt.Sprintf("it says %q, the product charged %q", text, want)
			if !slices.ContainsFunc(wrong, func(w string) bool { return strings.HasSuffix(w, differs) }) {
				wrong = append(wrong, "at "+at.Format("15:04")+" "+differs)
			}
		}
	}
	return strings.Join(wrong, "; ")
}

func generatedJSON(t *testing.T, pool v1alpha1.GPUPool) (spec, status string) {
	t.Helper()
	b, err := json.Marshal(pool.Spec)
	if err != nil {
		t.Fatal(err)
	}
	s, err := json.Marshal(pool.Status)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), string(s)
}

// TestRestoredPoolChargesWhatTheProductCharged runs the functions of restore-pools.sh
// that decide: the pool comes back with prices that charge what it charged, or with a
// question; and what CHECK shows of the saved prices, read by the rule of the page, is
// what it charged. A question is allowed only where both lists cannot keep the bill, or
// a price is not clear. The tests of internal/controller run the whole script.
//
// Each pool needs dozens of processes, so the small set is smaller here.
func TestRestoredPoolChargesWhatTheProductCharged(t *testing.T) {
	t.Parallel()
	functions, _, found := strings.Cut(pagescript.Script(t, "restore-pools.sh"), "\nstay() {")
	if !found {
		t.Fatal("the script has no function stay")
	}
	const loop = `
while IFS=$'\t' read -r name at saved status; do
  BACK=$(saved "$name" "$saved" "$status" "$PRICES")
  wanted "$name" "$BACK"
  asks=$(question "$name")
  printf '%s\t%s\t%s' "$name" "$(restored)" "${asks:0:60}"
  printf '\t%s\n' "$(billed "$name" "$BACK" "A $at 2026-01-01T00:00:00Z 9 none - XXX" | grep "$at to")"
done < generated.txt
`
	all := comparedPools(t, 14, 25, false)
	t.Logf("%d pools", len(all))
	for run := range generatedRuns {
		t.Run(strconv.Itoa(run), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var pools strings.Builder
			for i := run; i < len(all); i += generatedRuns {
				spec, status := generatedJSON(t, all[i].pool)
				fmt.Fprintf(&pools, "p%d\t%s\t%s\t%s\n", i, checkedAt(i).Format(time.RFC3339), spec, status)
			}
			writeAll(t, dir, map[string]string{"backup-time.txt": "2026-12-20T08:00:00Z", "stub-now": "2026-12-20T13:00:00Z", "generated.txt": pools.String(), "decide.sh": functions + loop})
			out, failed := pagescript.Run(t, dir, func(args []string, in []byte, out io.Writer) error { return ocStub(dir, args, in, out) }, "decide.sh")
			if failed {
				t.Fatalf("it fails:\n%.2000s", out)
			}
			seen := 0
			lines := bufio.NewScanner(strings.NewReader(out))
			lines.Buffer(nil, 1<<20)
			for lines.Scan() {
				f := strings.Split(lines.Text(), "\t")
				i, err := strconv.Atoi(strings.TrimPrefix(f[0], "p"))
				if err != nil || len(f) != 4 {
					t.Fatalf("not a line of the loop: %q", lines.Text())
				}
				seen++
				g := all[i]
				back := v1alpha1.GPUPool{Spec: g.pool.Spec}
				if err := json.Unmarshal([]byte(f[1]), &back.Status); err != nil {
					t.Fatal(err)
				}
				now, together := restoreTime("13:01"), begunTogether(g.pool)
				for _, rec := range generatedHolds(f[0]) {
					size := strings.TrimSuffix(rec.Name, "-"+f[0])
					want := hourText(&g.pool, rec, now)
					if got := hourText(&back, rec, now); f[2] == "" && got != want {
						t.Errorf("DIFFERS %s; %s: the restored pool charges %s, the lost one charged %s", g.name, size, got, want)
					}
					_, shown, _ := strings.Cut(f[3], "; at the backup ")
					if got, want := pagescript.ReadPrices(shown, rec.Intervals[0].Level, rec.Cards > 0), shownHour(&g.pool, rec, checkedAt(i)); got != want {
						t.Errorf("DIFFERS %s; %s: CHECK shows %q at %s, which is %q; the product charged %q", g.name, size, shown, checkedAt(i).Format("15:04"), got, want)
					}
				}
				keeps := !slices.ContainsFunc(generatedHolds(f[0]), func(rec Record) bool { return hourText(&together, rec, now) != hourText(&g.pool, rec, now) })
				if asks := f[2] != ""; asks && keeps && !g.unclear || !asks && !keeps {
					t.Errorf("DIFFERS %s: the question is %q, and both lists together keep the bill: %v", g.name, f[2], keeps)
				}
			}
			if want := (len(all) - run + generatedRuns - 1) / generatedRuns; seen != want {
				t.Errorf("%d pools, want %d", seen, want)
			}
		})
	}
}

// checkedAt is when CHECK is read for the combination i: each fourth before the prices
// that come in the gap.
func checkedAt(i int) time.Time {
	if i/8%4 == 0 {
		return restoreTime("08:05")
	}
	return restoreTime("10:50")
}

// begunTogether is pool with every price in force since one moment.
func begunTogether(pool v1alpha1.GPUPool) v1alpha1.GPUPool {
	p := *pool.DeepCopy()
	for i := range p.Status.AppliedPricing {
		p.Status.AppliedPricing[i].EffectiveFrom = metav1.NewTime(restoreTime("13:00"))
	}
	if other := p.Status.PricingByServerClock; other != nil {
		for i := range other.Applied {
			other.Applied[i].EffectiveFrom = metav1.NewTime(restoreTime("13:00"))
		}
	}
	return p
}

func hourText(pool *v1alpha1.GPUPool, rec Record, at time.Time) string {
	hour, currency := hourAt(pool, rec, at)
	if hour == nil {
		return "nothing"
	}
	return hour.FloatString(6) + " " + currency
}

// shownHour is the price of an hour as ReadPrices gives it.
func shownHour(pool *v1alpha1.GPUPool, rec Record, at time.Time) string {
	w, _ := PoolTariff(pool).forHolding(rec).At(at, rec.Intervals[0].Attrs)
	in := " in " + w.Currency
	if w.Currency == "" {
		in = " in cost units"
	}
	if w.Factor != nil {
		in = " x " + w.Factor.String() + in
	}
	switch {
	case rec.Cards > 0 && w.PerCardHour != nil:
		return w.PerCardHour.String() + " a card-hour" + in
	case w.PerGBHour != nil:
		return w.PerGBHour.String() + " a GB-hour" + in
	}
	return "no price"
}
