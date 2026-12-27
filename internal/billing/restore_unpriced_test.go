package billing

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"text/template"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/test/pagescript"
)

// ocStub answers the calls of the page's scripts from the files of the folder
// dir, a go-template with the package that oc itself uses.
func ocStub(dir string, args []string, in []byte, out io.Writer) error {
	var words []string
	var file, output, selector string
	for i := 0; i < len(args); i++ {
		if a := args[i]; slices.Contains([]string{"-f", "-o", "-l", "-n"}, a) {
			i++
			switch a {
			case "-f":
				file = args[i]
			case "-o":
				output = args[i]
			case "-l":
				selector = args[i]
			}
		} else {
			words = append(words, a)
		}
	}
	var objects []any
	switch call := strings.Join(words, " "); {
	case call == "auth whoami":
		now, err := os.ReadFile(filepath.Join(dir, "stub-now"))
		if err != nil {
			return err
		}
		_, err = out.Write(now)
		return err
	case call == "get gpupools.opengpuaas.io":
		b, err := os.ReadFile(filepath.Join(dir, "stub-pools"))
		if err != nil {
			return err
		}
		_, err = out.Write(b)
		return err
	case call == "get gpuusagerecords.opengpuaas.io":
		if _, err := os.Stat(filepath.Join(dir, "stub-fail")); err == nil {
			return errors.New("injected")
		}
		list, err := readObjects(filepath.Join(dir, "stub-records"), nil)
		if err != nil {
			return err
		}
		objects = []any{map[string]any{"items": list}}
	case strings.HasPrefix(call, "get gpuusagerecords.opengpuaas.io ") && words[len(words)-1] == "--ignore-not-found":
		list, err := readObjects(filepath.Join(dir, "stub-records"), nil)
		if err != nil {
			return err
		}
		for _, o := range list {
			if name, _, _ := unstructured.NestedString(o.(map[string]any), "metadata", "name"); name == words[2] {
				objects = append(objects, o)
			}
		}
	case call == "create --dry-run=client":
		list, err := readObjects(filepath.Join(dir, file), in)
		if err != nil {
			return err
		}
		want, err := labels.Parse(selector)
		if err != nil {
			return err
		}
		for _, o := range list {
			if has, _, _ := unstructured.NestedStringMap(o.(map[string]any), "metadata", "labels"); want.Matches(labels.Set(has)) {
				objects = append(objects, o)
			}
		}
	default:
		return fmt.Errorf("unexpected call: %q", args)
	}
	kind, text, _ := strings.Cut(output, "=")
	for _, o := range objects {
		var err error
		switch kind {
		case "go-template":
			var tmpl *template.Template
			if tmpl, err = template.New("").Parse(text); err == nil {
				err = tmpl.Execute(out, o)
			}
		case "jsonpath":
			if text != `{@}{"\n"}` {
				return fmt.Errorf("unexpected output %q", output)
			}
			err = json.NewEncoder(out).Encode(o)
		default:
			err = fmt.Errorf("unexpected output %q", output)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// readObjects are the objects of a file, or of in when there is one: one
// object, or a List of them.
func readObjects(file string, in []byte) ([]any, error) {
	b := in
	if b == nil {
		var err error
		if b, err = os.ReadFile(file); err != nil {
			return nil, err
		}
	}
	var o map[string]any
	if err := yaml.Unmarshal(b, &o); err != nil {
		return nil, err
	}
	if items, ok := o["items"].([]any); ok {
		return items, nil
	}
	return []any{o}, nil
}

// runPageScript runs the script name of the page in a new folder with files,
// and with ocStub as oc.
func runPageScript(t *testing.T, name string, files map[string]string) (dir string, lines []string, failed bool) {
	t.Helper()
	dir = t.TempDir()
	files[name] = pagescript.Script(t, name)
	writeAll(t, dir, files)
	out, failed := pagescript.Run(t, dir, func(args []string, in []byte, out io.Writer) error { return ocStub(dir, args, in, out) }, name)
	return dir, strings.Split(strings.TrimSpace(out), "\n"), failed
}

func writeAll(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for file, body := range files {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// recordList is a List of records as oc saves it.
func recordList(t *testing.T, records ...Record) string {
	t.Helper()
	items := []any{}
	for _, rec := range records {
		items = append(items, (&CRStore{Namespace: "opengpuaas"}).toObject(rec))
	}
	b, err := yaml.Marshal(map[string]any{"items": items})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// unpricedRun is one run of unpriced.sh: pools maps each lost pool to the
// settings saved for it, as JSON.
type unpricedRun struct {
	backup, now string
	pools       map[string]string
	status      string // saved for each of them; "": the backup has none
	records     []Record
	fail        bool // the read of the records fails
}

func (r unpricedRun) run(t *testing.T) (lines []string, failed bool) {
	t.Helper()
	var saved, now strings.Builder
	for name, spec := range r.pools {
		saved.WriteString(name + "\told-" + name + "\t" + spec + "\t" + r.status + "\n")
		now.WriteString(name + "\tnew-" + name + "\n")
	}
	saved.WriteString("kept\tuid\t" + `{"pricing":[{"costPerGBHour":"9","from":"2026-01-01T00:00:00Z"}]}` + "\n")
	now.WriteString("kept\tuid\n")
	files := map[string]string{
		"backup-time.txt": r.backup, "pools.txt": saved.String(),
		"stub-now": r.now, "stub-pools": now.String(), "stub-records": recordList(t, r.records...),
	}
	if r.fail {
		files["stub-fail"] = ""
	}
	_, lines, failed = runPageScript(t, "unpriced.sh", files)
	return lines, failed
}

// unpricedPart is a part of a hold without a price; end "" is still open.
func unpricedPart(start, end string) Interval {
	iv := Interval{Attrs: Attrs{Team: "red"}, Start: restoreTime(start)}
	if end != "" {
		iv.End, iv.CloseReason = restoreTime(end), v1alpha1.UsageClosePriceChanged
	}
	return iv
}

func restoreTime(clock string) time.Time {
	at, err := time.Parse(time.RFC3339, "2026-12-20T"+clock+":00Z")
	if err != nil {
		panic(err)
	}
	return at
}

func unpricedRecord(name, pool string, cards int32, parts ...Interval) Record {
	return Record{UID: types.UID("u-" + name), Namespace: "ns", Name: name, Pool: pool, Memory: 20 << 30, Cards: cards, QuotaTeam: "red", Intervals: parts}
}

// TestUnpricedHoursOfARestore runs the page's script: it lists the hours that
// had no price because their pool was lost, each at the price the product
// would have charged, and says DONE only when it could judge all of them.
func TestUnpricedHoursOfARestore(t *testing.T) {
	t.Parallel()
	const from = "2026-01-01T00:00:00Z"
	spec := func(prices ...v1alpha1.PriceWeight) v1alpha1.GPUPoolSpec {
		return v1alpha1.GPUPoolSpec{Pricing: prices}
	}
	price := func(at, gb, card string) v1alpha1.PriceWeight {
		f, err := time.Parse(time.RFC3339, at)
		if err != nil {
			t.Fatal(err)
		}
		return v1alpha1.PriceWeight{From: metav1.NewTime(f), CostPerGBHour: gb, CostPerCardHour: card}
	}
	maintained := func(s v1alpha1.GPUPoolSpec) v1alpha1.GPUPoolSpec {
		s.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-1", From: metav1.NewTime(restoreTime("09:00"))}}
		return s
	}
	text := func(s v1alpha1.GPUPoolSpec) string {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	factors := func(p v1alpha1.PriceWeight, levelFactors ...v1alpha1.LevelFactor) v1alpha1.PriceWeight {
		p.LevelFactors = levelFactors
		return p
	}
	gold, free := v1alpha1.LevelFactor{Level: "gold", Factor: "0.1"}, v1alpha1.LevelFactor{Level: "free.tier", Factor: "0"}
	gap := unpricedPart("08:30", "10:00")
	atLevel := func(level string) Interval {
		iv := gap
		iv.Level = level
		return iv
	}
	paused := func(cards int32, start, end string) Interval {
		iv := unpricedPart(start, end)
		iv.PausedCards = cards
		return iv
	}
	undated, wrongEnd := gap, gap
	undated.Undated, wrongEnd.WrongEnd = true, true
	flagged := unpricedRecord("r", "lost", 0, gap)
	flagged.Overruns = []Overrun{{Start: gap.Start, PossibleEnd: restoreTime("08:31")}}
	percent, _ := ParsePercent("12.5")
	discounted := atLevel("gold")
	discounted.Weights = Weights{Discount: &percent, DiscountFrom: gap.Start}
	allThree := discounted
	allThree.PausedCards = 1
	line := func(start, end, hours, amount, price string) string {
		return "BY HAND  ns/r, team red: 2026-12-20T" + start + ":00Z to 2026-12-20T" + end + ":00Z, " + hours + " hours, " + amount + ", saved price " + price + ", in EUR"
	}
	noPrice := func(end, hours, why string) string {
		return "NOT CHARGED  ns/r, team red: 2026-12-20T08:30:00Z to 2026-12-20T" + end + ":00Z, " + hours + " hours: the pool had " + why
	}
	const stopped = "STOPPED: give these pools their price, or wait a minute, and run it again"
	tests := []struct {
		name   string
		saved  string
		record Record
		want   []string
	}{
		{"one price", text(spec(price(from, "0.5", ""))), unpricedRecord("r", "lost", 0, gap),
			[]string{line("08:30", "10:00", "1.5000", "memory 20Gi", "0.5 a GB-hour"), "DONE"}},
		{"cut at the backup", text(spec(price(from, "0.5", ""))), unpricedRecord("r", "lost", 0, unpricedPart("06:00", "09:00")),
			[]string{line("08:00", "09:00", "1.0000", "memory 20Gi", "0.5 a GB-hour"), "DONE"}},
		{"a price that changes in the gap", text(spec(price(from, "0.25", ""), price("2026-12-20T09:30:00Z", "0.5", ""))), unpricedRecord("r", "lost", 0, gap),
			[]string{line("08:30", "09:30", "1.0000", "memory 20Gi", "0.25 a GB-hour"), line("09:30", "10:00", "0.5000", "memory 20Gi", "0.5 a GB-hour"), "DONE"}},
		{"a card in maintenance is no price", text(maintained(spec(price(from, "0.5", "")))), unpricedRecord("r", "lost", 0, gap),
			[]string{line("08:30", "10:00", "1.5000", "memory 20Gi", "0.5 a GB-hour"), "DONE"}},
		{"maintenance alone, still held", text(maintained(spec())), unpricedRecord("r", "lost", 0, unpricedPart("08:30", "")),
			[]string{noPrice("13:00", "4.5000", "no price"), "DONE"}},
		{"whole cards pay the card price alone", text(spec(price(from, "0.5", "3"))), unpricedRecord("r", "lost", 2, gap),
			[]string{line("08:30", "10:00", "1.5000", "2 whole cards", "3 a card-hour"), "DONE"}},
		{"whole cards without a card price", text(spec(price(from, "0.5", ""))), unpricedRecord("r", "lost", 2, gap),
			[]string{line("08:30", "10:00", "1.5000", "memory 20Gi", "0.5 a GB-hour"), "DONE"}},
		{"a slice never pays a card price", text(spec(price(from, "", "3"))), unpricedRecord("r", "lost", 0, gap),
			[]string{noPrice("10:00", "1.5000", "no price for this size"), "DONE"}},
		{"still held, and never to be priced", text(spec(price(from, "", "3"))), unpricedRecord("r", "lost", 0, unpricedPart("08:30", "")),
			[]string{noPrice("13:00", "4.5000", "no price for this size"), "DONE"}},
		{"still held without a price", text(spec(price(from, "0.5", ""))), unpricedRecord("r", "lost", 0, unpricedPart("08:30", "")),
			[]string{"NOT YET  ns/r: still without a price, pool lost", stopped}},
		{"a pool that was not lost", text(spec(price(from, "0.5", ""))), unpricedRecord("r", "kept", 0, gap), []string{"DONE"}},
		{"set aside: undated", text(spec(price(from, "0.5", ""))), unpricedRecord("r", "lost", 0, undated), []string{"DONE"}},
		{"set aside: wrong end", text(spec(price(from, "0.5", ""))), unpricedRecord("r", "lost", 0, wrongEnd), []string{"DONE"}},
		{"set aside: more hours than possible", text(spec(price(from, "0.5", ""))), flagged, []string{"DONE"}},
		{"a price with factors alone", text(spec(factors(price(from, "0.5", ""), free, gold))), unpricedRecord("r", "lost", 0, atLevel("gold")),
			[]string{line("08:30", "10:00", "1.5000", "memory 20Gi", "0.5 a GB-hour, x 0.1 for level gold"), "DONE"}},
		{"a level that is free", text(spec(factors(price(from, "0.5", ""), free, gold))), unpricedRecord("r", "lost", 0, atLevel("free.tier")),
			[]string{line("08:30", "10:00", "1.5000", "memory 20Gi", "0.5 a GB-hour, x 0 for level free.tier"), "DONE"}},
		{"a level without a factor", text(spec(factors(price(from, "0.5", ""), free, gold))), unpricedRecord("r", "lost", 0, atLevel("golden")),
			[]string{line("08:30", "10:00", "1.5000", "memory 20Gi", "0.5 a GB-hour"), "DONE"}},
		{"no level", text(spec(factors(price(from, "0.5", ""), free, gold))), unpricedRecord("r", "lost", 0, gap),
			[]string{line("08:30", "10:00", "1.5000", "memory 20Gi", "0.5 a GB-hour"), "DONE"}},
		{"a price with factors after one without", text(spec(price(from, "5", ""), factors(price("2026-02-01T00:00:00Z", "0.5", ""), gold))), unpricedRecord("r", "lost", 0, atLevel("gold")),
			[]string{line("08:30", "10:00", "1.5000", "memory 20Gi", "0.5 a GB-hour, x 0.1 for level gold"), "DONE"}},
		{"factors that end in the gap, whole cards", text(spec(factors(price(from, "0.5", "3"), gold), price("2026-12-20T09:30:00Z", "0.5", "4"))), unpricedRecord("r", "lost", 2, atLevel("gold")),
			[]string{line("08:30", "09:30", "1.0000", "2 whole cards", "3 a card-hour, x 0.1 for level gold"), line("09:30", "10:00", "0.5000", "2 whole cards", "4 a card-hour"), "DONE"}},
		{"a team with a discount", text(spec(factors(price(from, "0.5", ""), gold))), unpricedRecord("r", "lost", 0, discounted),
			[]string{line("08:30", "10:00", "1.5000", "memory 20Gi", "0.5 a GB-hour, x 0.1 for level gold, 12.5 % off"), "DONE"}},
		{"one of two cards paused, card price", text(spec(price(from, "0.5", "3"))), unpricedRecord("r", "lost", 2, paused(1, "08:30", "10:00")),
			[]string{line("08:30", "10:00", "1.5000", "1 whole cards", "3 a card-hour"), "DONE"}},
		{"one of two cards paused, GB price", text(spec(price(from, "0.5", ""))), unpricedRecord("r", "lost", 2, paused(1, "08:30", "10:00")),
			[]string{line("08:30", "10:00", "1.5000", "memory 10Gi", "0.5 a GB-hour"), "DONE"}},
		{"paused for a part of the hold", text(spec(price(from, "0.5", "3"))), unpricedRecord("r", "lost", 2, unpricedPart("08:30", "09:00"), paused(1, "09:00", "09:30"), unpricedPart("09:30", "10:00")),
			[]string{line("08:30", "09:00", "0.5000", "2 whole cards", "3 a card-hour"), line("09:00", "09:30", "0.5000", "1 whole cards", "3 a card-hour"),
				line("09:30", "10:00", "0.5000", "2 whole cards", "3 a card-hour"), "DONE"}},
		{"a level, a discount and a paused card, card price", text(spec(factors(price(from, "0.5", "3"), gold))), unpricedRecord("r", "lost", 2, allThree),
			[]string{line("08:30", "10:00", "1.5000", "1 whole cards", "3 a card-hour, x 0.1 for level gold, 12.5 % off"), "DONE"}},
		{"a level, a discount and a paused card, GB price", text(spec(factors(price(from, "0.5", ""), gold))), unpricedRecord("r", "lost", 2, allThree),
			[]string{line("08:30", "10:00", "1.5000", "memory 10Gi", "0.5 a GB-hour, x 0.1 for level gold, 12.5 % off"), "DONE"}},
		{"every card paused", text(spec(price(from, "0.5", "3"))), unpricedRecord("r", "lost", 2, paused(2, "08:30", "10:00")), []string{"DONE"}},
		{"a date with a time zone", `{"pricing":[{"costPerGBHour":"0.5","from":"2026-12-20T11:30:00+02:00"}]}`, unpricedRecord("r", "lost", 0, gap),
			[]string{"STOPPED: write these dates of pools.txt in UTC, as 2026-12-31T00:00:00Z, and run it again: lost 2026-12-20T11:30:00+02:00"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var saved v1alpha1.GPUPoolSpec
			if err := json.Unmarshal([]byte(tt.saved), &saved); err != nil {
				t.Fatal(err)
			}
			var status v1alpha1.GPUPoolStatus // the controller had applied every price
			for _, p := range saved.Pricing {
				status.AppliedPricing = append(status.AppliedPricing, v1alpha1.AppliedPriceWeight{PriceWeight: p, EffectiveFrom: p.From, Currency: "EUR"})
			}
			applied, err := json.Marshal(status)
			if err != nil {
				t.Fatal(err)
			}
			got, failed := unpricedRun{
				backup: "2026-12-20T08:00:00Z", now: "2026-12-20T13:00:00Z", pools: map[string]string{"lost": tt.saved}, status: string(applied), records: []Record{tt.record},
			}.run(t)
			if strings.Join(got, "\n") != strings.Join(tt.want, "\n") {
				t.Errorf("unpriced.sh says:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
			if done := got[len(got)-1] == "DONE"; failed == done {
				t.Errorf("failed = %v with the last line %q", failed, got[len(got)-1])
			}
		})
	}
}

// TestUnpricedCurrency: the hours are at the prices that the controller had
// applied, each with its own currency, whatever the settings said since. The three
// "NOT CHARGED" cases of a price not read or not applied wanted an amount to bill, or
// nothing said, until 0.3: 0.5 x 20 GB x 1.5 hours = 15 units. That was written by hand and
// wrong: the product charges nothing (Tariff.settled, Tariff.forHolding). For the
// amounts of every such combination see TestUnpricedBillsWhatTheProductCharged.
func TestUnpricedCurrency(t *testing.T) {
	t.Parallel()
	const spec = `{"pricing":[{"costPerGBHour":"0.5","from":"2026-01-01T00:00:00Z"}]}`
	applied := func(from, effective, gb, unit string) string {
		return `{"costPerGBHour":"` + gb + `","from":"` + from + `","effectiveFrom":"` + effective + `"` + unit + `}`
	}
	const january, june, today = "2026-01-01T00:00:00Z", "2026-06-01T00:00:00Z", "2026-12-20T09:30:00Z"
	held := unpricedPart("08:30", "10:00")
	held.Level = "gold"
	const eur, usd = `,"currency":"EUR"`, `,"currency":"USD"`
	whole := func(price string) string {
		return "BY HAND  ns/r, team red: 2026-12-20T08:30:00Z to 2026-12-20T10:00:00Z, 1.5000 hours, memory 20Gi, saved price " + price + "\n"
	}
	notCharged := func(why string) string {
		return "NOT CHARGED  ns/r, team red: 2026-12-20T08:30:00Z to 2026-12-20T10:00:00Z, 1.5000 hours: the pool had " + why + "\n"
	}
	const notUsed = "NOT USED  pool lost: the price from 2026-01-01T00:00:00Z, because the controller had not applied it at the backup"
	tests := []struct{ name, spec, applied, other, want string }{
		{"in a currency", spec, applied(january, january, "0.5", eur), "", whole("0.5 a GB-hour, in EUR")},
		{"with a factor", spec, applied(january, january, "0.5", eur+`,"levelFactors":[{"level":"free","factor":"0"},{"level":"gold","factor":"0.1"}]`), "", whole("0.5 a GB-hour, x 0.1 for level gold, in EUR")},
		{"in cost units", spec, applied(january, january, "0.5", ""), "", whole("0.5 a GB-hour, in cost units")},
		{"not read", spec, applied(january, january, "0.5", `,"currencyUnread":true`), "", notCharged("a price whose currency was not read, and none before it")},
		{"only in the settings", spec, "", "", notCharged("no price") + notUsed + "\n"},
		{"an ignored edit", `{"pricing":[{"costPerGBHour":"9","from":"2026-01-01T00:00:00Z"}]}`, applied(january, january, "0.5", eur), "", whole("0.5 a GB-hour, in EUR")},
		{"taken out of the settings", `{}`, applied(january, january, "0.5", eur), "", whole("0.5 a GB-hour, in EUR")},
		{"an older date, seen later", spec, applied(june, june, "9", usd) + "," + applied(january, "2026-07-01T00:00:00Z", "0.5", eur), "", whole("0.5 a GB-hour, in EUR")},
		{"the currency changes in the gap", spec, applied(january, january, "0.5", eur) + "," + applied(today, today, "0.7", usd), "",
			"BY HAND  ns/r, team red: 2026-12-20T08:30:00Z to 2026-12-20T09:30:00Z, 1.0000 hours, memory 20Gi, saved price 0.5 a GB-hour, in EUR\n" +
				"BY HAND  ns/r, team red: 2026-12-20T09:30:00Z to 2026-12-20T10:00:00Z, 0.5000 hours, memory 20Gi, saved price 0.7 a GB-hour, in USD\n"},
		{"two clocks", spec, applied(january, january, "0.5", eur), applied(january, june, "0.5", eur),
			whole("0.5 a GB-hour, in EUR")},
		{"two clocks, neither with a currency", spec, applied(january, january, "0.5", `,"currencyUnread":true`), applied(january, june, "0.4", `,"currencyUnread":true`),
			notCharged("a price whose currency was not read, and none before it, by one of the two clocks at least")},
		{"two clocks, a price in the settings that one had not seen", spec, applied(january, january, "0.5", eur), "",
			notCharged("no price, by one of the two clocks at least") + notUsed + " by one of its two clocks\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			status := `{"appliedPricing":[` + tt.applied + `]`
			if strings.HasPrefix(tt.name, "two clocks") {
				status += `,"pricingByServerClock":{"applied":[` + tt.other + `]}`
			}
			got, failed := unpricedRun{
				backup: "2026-12-20T08:00:00Z", now: "2026-12-20T13:00:00Z", pools: map[string]string{"lost": tt.spec}, status: status + "}",
				records: []Record{unpricedRecord("r", "lost", 0, held)},
			}.run(t)
			if out := strings.Join(got, "\n"); failed || out != tt.want+"DONE" {
				t.Errorf("failed = %v, unpriced.sh says:\n%s\nwant:\n%sDONE", failed, out, tt.want)
			}
		})
	}
}

// TestUnpricedWaitingPrice: a price whose currency was not known costs an hour
// only where that is less than by the price before. Every hour that the script
// lists has the price and the currency that the product itself would bill.
func TestUnpricedWaitingPrice(t *testing.T) {
	t.Parallel()
	gb, both, cardless := func(cost string) v1alpha1.PriceWeight { return v1alpha1.PriceWeight{CostPerGBHour: cost} },
		v1alpha1.PriceWeight{CostPerGBHour: "1", CostPerCardHour: "30"}, v1alpha1.PriceWeight{CostPerCardHour: "25"}
	factor := func(p v1alpha1.PriceWeight, x string) v1alpha1.PriceWeight { // for level gold
		p.LevelFactors = []v1alpha1.LevelFactor{{Level: "gold", Factor: x}}
		return p
	}
	golden := unpricedPart("08:00", "10:00")
	golden.Level = "gold"
	percent, err := ParsePercent("12.5")
	if err != nil {
		t.Fatal(err)
	}
	off := golden
	off.Weights = Weights{Discount: &percent, DiscountFrom: off.Start}
	all, err := ParsePercent("100")
	if err != nil {
		t.Fatal(err)
	}
	allOff := golden // the price is chosen without the discount
	allOff.Weights = Weights{Discount: &all, DiscountFrom: off.Start}
	at := func(clock string, p v1alpha1.PriceWeight, currency string) v1alpha1.AppliedPriceWeight {
		p.From = metav1.NewTime(restoreTime(clock))
		return v1alpha1.AppliedPriceWeight{PriceWeight: p, EffectiveFrom: p.From, Currency: strings.Trim(currency, "?"), CurrencyUnread: currency == "?"}
	}
	seenLater := at("07:00", gb("3"), "EUR") // the same price when its currency was read
	seenLater.EffectiveFrom = metav1.NewTime(restoreTime("09:30"))
	type list = []v1alpha1.AppliedPriceWeight
	byServer := map[string]list{ // the second list of those that are by two clocks
		"no slice price by the server": {at("05:00", cardless, "EUR")}, "no slice price by the node": {at("05:00", both, "EUR")},
		"the server's not read, none before": {at("06:00", gb("2"), "?")},
		"the node's 0":                       {at("05:00", gb("2"), "EUR")}, "the server's 0": {at("05:00", gb("0"), "EUR")}, "the older by the server": {at("05:00", gb("3"), "EUR")},
		"as old": {at("06:00", gb("1"), "EUR")}, "one currency": {at("05:00", gb("3"), "EUR"), at("09:30", gb("1"), "EUR")},
		"not read, and lower by the server only":  {at("05:00", gb("3"), "EUR"), at("09:00", gb("1"), "?")},
		"a price that begins later by the server": {at("09:15", gb("1"), "EUR")}, "currencies in turn": {at("08:30", gb("3"), "EUR"), at("09:30", gb("0"), "USD")},
	}
	for name, prices := range map[string]list{
		"no slice price by the server": {at("06:00", gb("2"), "EUR")}, "no slice price by the node": {at("06:00", cardless, "USD")},
		"the server's not read, none before": {at("06:00", gb("2"), "EUR")},
		"the node's 0":                       {at("06:00", gb("0"), "USD")}, "the server's 0": {at("06:00", gb("2"), "USD")}, "the older by the server": {at("06:00", gb("2"), "USD")},
		"as old": {at("06:00", gb("2"), "USD")}, "one currency": {at("06:00", gb("2"), "EUR")},
		"not read, and lower by the server only":  {at("06:00", gb("1"), "USD"), at("09:00", gb("1"), "?")},
		"a price that begins later by the server": {at("06:00", gb("2"), "EUR")}, "currencies in turn": {at("06:00", gb("2"), "USD"), at("09:00", gb("4"), "EUR")},
		"a rise":                           {at("06:00", gb("1"), "EUR"), at("07:00", gb("3"), "?")},
		"a rise after the backup":          {at("06:00", gb("1"), "EUR"), at("09:00", gb("3"), "?")},
		"a fall":                           {at("06:00", gb("3"), "EUR"), at("09:00", gb("1"), "?")},
		"a fall in cost units":             {at("06:00", gb("3"), ""), at("09:00", gb("1"), "?")},
		"several in a row":                 {at("06:00", gb("2"), "EUR"), at("07:00", gb("1"), "?"), at("09:00", gb("1.5"), "?"), at("09:15", gb("0.5"), "?")},
		"a known one follows":              {at("06:00", gb("1"), "EUR"), at("07:00", gb("3"), "?"), at("09:00", gb("4"), "USD"), at("09:15", gb("5"), "?")},
		"read since":                       {at("06:00", gb("1"), "EUR"), at("07:00", gb("3"), "?"), seenLater},
		"cards by the memory, then not":    {at("06:00", both, "EUR"), at("09:00", gb("1.2"), "?")},
		"no price for a slice":             {at("06:00", both, "EUR"), at("09:00", cardless, "?"), at("09:30", gb("0.1"), "?")},
		"only the level pays less":         {at("06:00", factor(gb("2"), "3"), "EUR"), at("09:00", factor(gb("3"), "1"), "?")},
		"only the level pays more":         {at("06:00", factor(gb("3"), "1"), "EUR"), at("09:00", factor(gb("2"), "3"), "?"), at("09:30", gb("2.5"), "?")},
		"free for the level":               {at("06:00", factor(gb("3"), "0"), "EUR"), at("09:00", gb("1"), "?")},
		"the same amount in another place": {at("06:00", gb("1.0"), "EUR"), at("09:00", gb("1"), "?")},
	} {
		for kind, rec := range map[string]Record{
			"a slice": unpricedRecord("r", "lost", 0, unpricedPart("08:00", "10:00")), "a card": unpricedRecord("r", "lost", 1, unpricedPart("08:00", "10:00")),
			"a slice of level gold": unpricedRecord("r", "lost", 0, golden), "a card of level gold with a discount": unpricedRecord("r", "lost", 1, off),
			"a slice of level gold with all off": unpricedRecord("r", "lost", 0, allOff),
		} {
			t.Run(name+", "+kind, func(t *testing.T) {
				t.Parallel()
				pool := &v1alpha1.GPUPool{Status: v1alpha1.GPUPoolStatus{AppliedPricing: prices}}
				if server := byServer[name]; server != nil {
					pool.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: server}
				}
				status, err := json.Marshal(pool.Status)
				if err != nil {
					t.Fatal(err)
				}
				got, failed := unpricedRun{
					backup: "2026-12-20T08:00:00Z", now: "2026-12-20T13:00:00Z", pools: map[string]string{"lost": "{}"}, status: string(status), records: []Record{rec},
				}.run(t)
				if failed {
					t.Fatalf("it fails:\n%s", strings.Join(got, "\n"))
				}
				for now := restoreTime("08:05"); now.Before(restoreTime("10:00")); now = now.Add(15 * time.Minute) {
					w, _ := PoolTariff(pool).forHolding(rec).At(now, rec.Intervals[0].Attrs)
					want := "no price"
					currency := w.Currency
					if currency == "" {
						currency = "cost units"
					}
					level := ""
					if w.Factor != nil {
						level = fmt.Sprintf(", x %v for level gold", w.Factor)
					}
					if rec.Cards > 0 && w.PerCardHour != nil {
						want = fmt.Sprintf("saved price %v a card-hour%s, in %s", w.PerCardHour, level, currency)
					} else if w.PerGBHour != nil {
						want = fmt.Sprintf("saved price %v a GB-hour%s, in %s", w.PerGBHour, level, currency)
					}
					listed := "no price"
					for _, line := range got {
						if f := strings.Fields(line); f[0] == "BY" && f[5] <= now.Format(time.RFC3339) && now.Format(time.RFC3339) < strings.TrimSuffix(f[7], ",") {
							listed = strings.TrimSuffix(line[strings.Index(line, "saved price"):], "\n")
						}
					}
					if d := rec.Intervals[0].Weights.Discount; want != "no price" && d != nil {
						want = strings.Replace(want, ", in ", ", "+d.String()+" % off, in ", 1)
					}
					if strings.NewReplacer("1.0 a", "1 a", ", x 1 for level gold", "").Replace(listed) != want {
						t.Errorf("at %s it lists %q, the product bills %q:\n%s", now.Format("15:04"), listed, want, strings.Join(got, "\n"))
					}
				}
			})
		}
	}
}

// TestUnpricedNeverDoneOnMissingData: without one of its inputs the script
// stops, since a missing hour would never be billed.
func TestUnpricedNeverDoneOnMissingData(t *testing.T) {
	t.Parallel()
	good := unpricedRun{
		backup: "2026-12-20T08:00:00Z", now: "2026-12-20T13:00:00Z",
		pools:   map[string]string{"lost": `{"pricing":[{"costPerGBHour":"0.5","from":"2026-01-01T00:00:00Z"}]}`},
		records: []Record{unpricedRecord("r", "lost", 0, unpricedPart("08:30", "10:00"))},
	}
	noBackup, noNow, noRecords, damaged := good, good, good, good
	damaged.pools = map[string]string{"lost": `{"pricing":[{"costPerGBHour":"0.5",`}
	noBackup.backup, noNow.now, noRecords.fail = "", "", true
	for name, r := range map[string]unpricedRun{"no time of the backup": noBackup, "no time now": noNow, "records not read": noRecords, "settings of the pool cut off": damaged} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, failed := r.run(t)
			if out := strings.Join(got, "\n"); !failed || strings.Contains(out, "DONE") || strings.Contains(out, "BY HAND") {
				t.Errorf("failed = %v, says:\n%s", failed, out)
			}
		})
	}
}

// TestRestoreOpenComparesTheFactor runs the page's restore-open.sh on a record
// that is in the cluster again: it is kept only when its hours cost the same,
// and by-hand.txt has everything that an hour's cost comes from.
func TestRestoreOpenComparesTheFactor(t *testing.T) {
	t.Parallel()
	weight, _ := ParseWeight("2")
	factor, _ := ParseFactor("0.1")
	other, _ := ParseFactor("1.5")
	percent, _ := ParsePercent("12.5")
	more, _ := ParsePercent("20")
	saved := unpricedPart("06:00", "")
	saved.Level = "gold"
	saved.Weights = Weights{PerGBHour: &weight, From: restoreTime("05:00"), Currency: "EUR", Factor: &factor, Discount: &percent, DiscountFrom: restoreTime("05:00")}
	tests := []struct {
		name   string
		change func(*Weights)
		kept   bool
	}{
		{"the same", func(*Weights) {}, true},
		{"another factor", func(w *Weights) { w.Factor = &other }, false},
		{"no factor", func(w *Weights) { w.Factor = nil }, false},
		{"another discount", func(w *Weights) { w.Discount = &more }, false},
		{"no discount", func(w *Weights) { w.setDiscount(Weights{}) }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			now := saved
			tt.change(&now.Weights)
			dir, lines, failed := runPageScript(t, "restore-open.sh", map[string]string{
				"backup-time.txt": "2026-12-20T08:00:00Z", "stub-now": "2026-12-20T13:00:00Z",
				"billing-records.yaml": recordList(t, unpricedRecord("r", "p", 0, saved)), "stub-records": recordList(t, unpricedRecord("r", "p", 0, now)),
			})
			want, wantFile := "kept     ns/r\nDONE", ""
			if !tt.kept {
				want = "BY HAND  ns/r: its record was written again and lacks hours of the backup, or has them with another price or size\nDONE"
				wantFile = "ns/r: memory 20Gi\n  2026-12-20T06:00:00Z to the backup, team red, price 2 a GB-hour, none a card-hour, in EUR, x 0.1 for level gold, 12.5 % off\n"
			}
			if got := strings.Join(lines, "\n"); failed || got != want {
				t.Errorf("failed = %v, restore-open.sh says:\n%s\nwant:\n%s", failed, got, want)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "by-hand.txt")); err != nil || string(got) != wantFile {
				t.Errorf("by-hand.txt (err %v):\n%s\nwant:\n%s", err, got, wantFile)
			}
		})
	}
}

// TestRestoreOpenShowsAllOfAnHour: one hour with a currency, a level, a
// discount and a paused card has all of them in by-hand.txt, the size last.
func TestRestoreOpenShowsAllOfAnHour(t *testing.T) {
	weight, _ := ParseWeight("2")
	factor, _ := ParseFactor("0.1")
	percent, _ := ParsePercent("12.5")
	saved := unpricedPart("06:00", "")
	saved.Level, saved.PausedCards = "gold", 1
	saved.Weights = Weights{PerCardHour: &weight, From: restoreTime("05:00"), Currency: "EUR", Factor: &factor, Discount: &percent, DiscountFrom: restoreTime("05:00")}
	now := saved
	now.PausedCards = 0
	dir, lines, failed := runPageScript(t, "restore-open.sh", map[string]string{
		"backup-time.txt": "2026-12-20T08:00:00Z", "stub-now": "2026-12-20T13:00:00Z",
		"billing-records.yaml": recordList(t, unpricedRecord("r", "p", 2, saved)), "stub-records": recordList(t, unpricedRecord("r", "p", 2, now)),
	})
	if want := "BY HAND  ns/r: its record was written again and lacks hours of the backup, or has them with another price or size\nDONE"; failed || strings.Join(lines, "\n") != want {
		t.Errorf("failed = %v, restore-open.sh says:\n%s\nwant:\n%s", failed, strings.Join(lines, "\n"), want)
	}
	want := "ns/r: memory 20Gi, 2 whole cards\n  2026-12-20T06:00:00Z to the backup, team red, price none a GB-hour, 2 a card-hour, " +
		"in EUR, x 0.1 for level gold, 12.5 % off, ONLY FOR memory 10Gi, 1 whole cards\n"
	if got, err := os.ReadFile(filepath.Join(dir, "by-hand.txt")); err != nil || string(got) != want {
		t.Errorf("by-hand.txt (err %v):\n%s\nwant:\n%s", err, got, want)
	}
}

// TestRestoreOpenPausedCards runs the page's restore-open.sh on a record that
// is in the cluster again: it is kept only when as many cards were paused, and
// by-hand.txt has the size that each of its hours is billed for.
func TestRestoreOpenPausedCards(t *testing.T) {
	t.Parallel()
	weight, _ := ParseWeight("2")
	// A hold of two cards of which paused[i] were not billed in part i.
	hold := func(paused ...int32) Record {
		var parts []Interval
		for i, clock := range []string{"05:00", "06:00", "07:00"} {
			end := ""
			if i < 2 {
				end = []string{"06:00", "07:00"}[i]
			}
			iv := unpricedPart(clock, end)
			iv.Weights, iv.PausedCards = Weights{PerCardHour: &weight, From: restoreTime("04:00")}, paused[i]
			parts = append(parts, iv)
		}
		return unpricedRecord("r", "p", 2, parts...)
	}
	const part = ":00Z, team red, price none a GB-hour, 2 a card-hour, in cost units"
	tests := []struct {
		name string
		now  Record
		kept bool
	}{
		{"the same", hold(0, 1, 0), true},
		{"the pause is missing", hold(0, 0, 0), false},
		{"another number of cards", hold(0, 2, 0), false},
		{"a pause that the backup has not", hold(0, 1, 1), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir, lines, failed := runPageScript(t, "restore-open.sh", map[string]string{
				"backup-time.txt": "2026-12-20T08:00:00Z", "stub-now": "2026-12-20T13:00:00Z",
				"billing-records.yaml": recordList(t, hold(0, 1, 0)), "stub-records": recordList(t, tt.now),
			})
			want, wantFile := "kept     ns/r\nDONE", ""
			if !tt.kept {
				want = "BY HAND  ns/r: its record was written again and lacks hours of the backup, or has them with another price or size\nDONE"
				wantFile = "ns/r: memory 20Gi, 2 whole cards\n" +
					"  2026-12-20T05:00:00Z to 2026-12-20T06:00" + part + "\n" +
					"  2026-12-20T06:00:00Z to 2026-12-20T07:00" + part + ", ONLY FOR memory 10Gi, 1 whole cards\n" +
					"  2026-12-20T07:00:00Z to the backup, team red, price none a GB-hour, 2 a card-hour, in cost units\n"
			}
			if got := strings.Join(lines, "\n"); failed || got != want {
				t.Errorf("failed = %v, restore-open.sh says:\n%s\nwant:\n%s", failed, got, want)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "by-hand.txt")); err != nil || string(got) != wantFile {
				t.Errorf("by-hand.txt (err %v):\n%s\nwant:\n%s", err, got, wantFile)
			}
		})
	}
}

// TestRestoreOpenComparesTheBill runs restore-open.sh on a record that the
// controller wrote again: it is kept only when every hour of the backup is in it
// with all that decides its amount. A record that only went on since is kept.
func TestRestoreOpenComparesTheBill(t *testing.T) {
	t.Parallel()
	weight, _ := ParseWeight("2")
	other, _ := ParseWeight("3")
	hold := func(edit func(*Record)) Record {
		closed, open := unpricedPart("05:00", "06:00"), unpricedPart("06:00", "")
		for _, iv := range []*Interval{&closed, &open} {
			iv.Weights = Weights{PerGBHour: &weight, From: restoreTime("04:00"), Currency: "EUR"}
		}
		r := unpricedRecord("r", "p", 0, closed, open)
		if edit != nil {
			edit(&r)
		}
		return r
	}
	flag := func(r *Record) {
		r.Overruns = []Overrun{{Start: restoreTime("05:00"), PossibleEnd: restoreTime("05:30")}}
	}
	for _, tt := range []struct {
		name       string
		saved, now func(*Record)
		kept       bool
	}{
		{"the same", nil, nil, true},
		{"it ended since", nil, func(r *Record) {
			r.Intervals[1].End, r.Intervals[1].CloseReason = restoreTime("09:00"), v1alpha1.UsageCloseReleased
		}, true},
		{"it went on since", nil, func(r *Record) {
			next := r.Intervals[1]
			next.Start = restoreTime("09:00")
			r.Intervals[1].End, r.Intervals[1].CloseReason = next.Start, v1alpha1.UsageClosePriceChanged
			r.Intervals = append(r.Intervals, next)
		}, true},
		{"another currency", nil, func(r *Record) { r.Intervals[1].Weights.Currency = "USD" }, false},
		{"no currency", nil, func(r *Record) { r.Intervals[0].Weights.Currency = "" }, false},
		{"a currency that the backup has not", func(r *Record) { r.Intervals[0].Weights.Currency = "" }, nil, false},
		{"set aside at the backup: undated", func(r *Record) { r.Intervals[0].Undated = true }, nil, false},
		{"set aside at the backup: undated, still open", func(r *Record) { r.Intervals[1].Undated = true }, nil, false},
		{"set aside at the backup: wrong end", func(r *Record) { r.Intervals[0].WrongEnd = true }, nil, false},
		{"set aside at the backup: more hours than possible", flag, nil, false},
		{"set aside in both", flag, flag, true},
		{"set aside now only", nil, func(r *Record) { r.Intervals[0].Undated = true }, false},
		{"another end", nil, func(r *Record) { r.Intervals[0].End = restoreTime("05:45") }, false},
		{"another GB price", nil, func(r *Record) { r.Intervals[1].Weights.PerGBHour = &other }, false},
		{"no GB price", nil, func(r *Record) { r.Intervals[1].Weights.PerGBHour = nil }, false},
		{"a card price", nil, func(r *Record) { r.Intervals[1].Weights.PerCardHour = &other }, false},
		{"another team", nil, func(r *Record) { r.Intervals[1].Team = "blue" }, false},
		{"another organisation", nil, func(r *Record) { r.Intervals[1].Organisation = "south" }, false},
		{"another level", nil, func(r *Record) { r.Intervals[1].Level = "gold" }, false},
		{"another kind", nil, func(r *Record) { r.Intervals[1].Kind = v1alpha1.KindLifetime }, false},
		{"another number of paused cards", nil, func(r *Record) { r.Intervals[1].PausedCards = 1 }, false},
		{"another time of the claim", nil, func(r *Record) { r.Intervals[0].ClaimCreated = restoreTime("05:10") }, false},
		{"another size", nil, func(r *Record) { r.Memory = 10 << 30 }, false},
		{"another number of cards", func(r *Record) { r.Cards = 2 }, func(r *Record) { r.Cards = 1 }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir, lines, failed := runPageScript(t, "restore-open.sh", map[string]string{
				"backup-time.txt": "2026-12-20T08:00:00Z", "stub-now": "2026-12-20T13:00:00Z",
				"billing-records.yaml": recordList(t, hold(tt.saved)), "stub-records": recordList(t, hold(tt.now)),
			})
			want := "kept     ns/r\nDONE"
			if !tt.kept {
				want = "BY HAND  ns/r: its record was written again and lacks hours of the backup, or has them with another price or size\nDONE"
			}
			if got := strings.Join(lines, "\n"); failed || got != want {
				t.Errorf("failed = %v, restore-open.sh says:\n%s\nwant:\n%s", failed, got, want)
			}
			b, err := os.ReadFile(filepath.Join(dir, "by-hand.txt"))
			if err != nil {
				t.Fatal(err)
			}
			unit := ", in EUR"
			if hold(tt.saved).Intervals[0].Weights.Currency == "" {
				unit = ", in cost units"
			}
			if line := "06:00:00Z, team red, price 2 a GB-hour, none a card-hour" + unit; !tt.kept && !strings.Contains(string(b), line) {
				t.Errorf("by-hand.txt does not say %q:\n%s", line, b)
			}
		})
	}
}

// TestRestoreOpenNoPrice: hours without a price have no currency in by-hand.txt.
func TestRestoreOpenNoPrice(t *testing.T) {
	t.Parallel()
	saved, now := unpricedRecord("r", "p", 0, unpricedPart("05:00", "")), unpricedRecord("r", "p", 0, unpricedPart("09:00", ""))
	dir, _, failed := runPageScript(t, "restore-open.sh", map[string]string{
		"backup-time.txt": "2026-12-20T08:00:00Z", "stub-now": "2026-12-20T13:00:00Z",
		"billing-records.yaml": recordList(t, saved), "stub-records": recordList(t, now),
	})
	b, err := os.ReadFile(filepath.Join(dir, "by-hand.txt"))
	if want := "ns/r: memory 20Gi\n  2026-12-20T05:00:00Z to the backup, team red, price none a GB-hour, none a card-hour\n"; err != nil || failed || string(b) != want {
		t.Errorf("failed = %v, err = %v, by-hand.txt:\n%s\nwant:\n%s", failed, err, b, want)
	}
}
