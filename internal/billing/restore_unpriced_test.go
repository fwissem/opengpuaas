package billing

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"text/template"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// stubOC answers the three calls of unpriced.sh from files of its folder.
const stubOC = `#!/bin/bash
case "$1 $2" in
"auth whoami") cat stub-now ;;
"get gpupools.opengpuaas.io") cat stub-pools ;;
"get gpuusagerecords.opengpuaas.io") [ ! -e stub-fail ] || { echo "injected" >&2; exit 1; }; cat stub-records ;;
*) echo "unexpected call: $*" >&2; exit 1 ;;
esac
`

// unpricedScript is unpriced.sh as docs/admin/backup-and-restore.md prints it.
func unpricedScript(t *testing.T) string {
	t.Helper()
	page, err := os.ReadFile(filepath.Join("..", "..", "docs", "admin", "backup-and-restore.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, script, found := strings.Cut(strings.ReplaceAll(string(page), "\r\n", "\n"), "cat > unpriced.sh <<'EOF'\n")
	script, _, ended := strings.Cut(script, "\n   EOF\n")
	if !found || !ended {
		t.Fatal("the page does not print unpriced.sh")
	}
	return strings.ReplaceAll("\n"+script+"\n", "\n   ", "\n")
}

// unpricedRun is one run of unpriced.sh: pools maps each lost pool to the
// settings saved for it, as JSON.
type unpricedRun struct {
	backup, now string
	pools       map[string]string
	records     []Record
	fail        bool // the read of the records fails
}

func (r unpricedRun) run(t *testing.T) (lines []string, failed bool) {
	t.Helper()
	script := unpricedScript(t)
	var items []any
	for _, rec := range r.records {
		b, err := json.Marshal((&CRStore{Namespace: "opengpuaas"}).toObject(rec))
		if err != nil {
			t.Fatal(err)
		}
		var o any
		if err := json.Unmarshal(b, &o); err != nil {
			t.Fatal(err)
		}
		items = append(items, o)
	}
	// oc renders the script's template with the same package.
	m := regexp.MustCompile(`gpuusagerecords.* -o go-template='([^']*)'`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("unpriced.sh reads the records without a go-template")
	}
	var rendered strings.Builder
	if err := template.Must(template.New("").Parse(m[1])).Execute(&rendered, map[string]any{"items": items}); err != nil {
		t.Fatal(err)
	}
	var saved, now strings.Builder
	for name, spec := range r.pools {
		saved.WriteString(name + "\told-" + name + "\t" + spec + "\n")
		now.WriteString(name + "\tnew-" + name + "\n")
	}
	saved.WriteString("kept\tuid\t" + `{"pricing":[{"costPerGBHour":"9","from":"2026-01-01T00:00:00Z"}]}` + "\n")
	now.WriteString("kept\tuid\n")
	files := map[string]string{
		"unpriced.sh": script, "oc": stubOC, "backup-time.txt": r.backup, "pools.txt": saved.String(),
		"stub-now": r.now, "stub-pools": now.String(), "stub-records": rendered.String(),
	}
	if r.fail {
		files["stub-fail"] = ""
	}
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil { //nolint:gosec // an executable stub of the test
			t.Fatal(err)
		}
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to run the page's script: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), bash, "unpriced.sh")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	return strings.Split(strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n")), "\n"), err != nil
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
	gap := unpricedPart("08:30", "10:00")
	undated, wrongEnd := gap, gap
	undated.Undated, wrongEnd.WrongEnd = true, true
	flagged := unpricedRecord("r", "lost", 0, gap)
	flagged.Overruns = []Overrun{{Start: gap.Start, PossibleEnd: restoreTime("08:31")}}
	line := func(start, end, hours, amount, price string) string {
		return "BY HAND  ns/r, team red: 2026-12-20T" + start + ":00Z to 2026-12-20T" + end + ":00Z, " + hours + " hours, " + amount + ", saved price " + price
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
		{"maintenance alone, still held", text(maintained(spec())), unpricedRecord("r", "lost", 0, unpricedPart("08:30", "")), []string{"DONE"}},
		{"whole cards pay the card price alone", text(spec(price(from, "0.5", "3"))), unpricedRecord("r", "lost", 2, gap),
			[]string{line("08:30", "10:00", "1.5000", "2 whole cards", "3 a card-hour"), "DONE"}},
		{"whole cards without a card price", text(spec(price(from, "0.5", ""))), unpricedRecord("r", "lost", 2, gap),
			[]string{line("08:30", "10:00", "1.5000", "memory 20Gi", "0.5 a GB-hour"), "DONE"}},
		{"a slice never pays a card price", text(spec(price(from, "", "3"))), unpricedRecord("r", "lost", 0, gap), []string{"DONE"}},
		{"still held without a price", text(spec(price(from, "0.5", ""))), unpricedRecord("r", "lost", 0, unpricedPart("08:30", "")),
			[]string{"NOT YET  ns/r: still without a price, pool lost", stopped}},
		{"a pool that was not lost", text(spec(price(from, "0.5", ""))), unpricedRecord("r", "kept", 0, gap), []string{"DONE"}},
		{"set aside: undated", text(spec(price(from, "0.5", ""))), unpricedRecord("r", "lost", 0, undated), []string{"DONE"}},
		{"set aside: wrong end", text(spec(price(from, "0.5", ""))), unpricedRecord("r", "lost", 0, wrongEnd), []string{"DONE"}},
		{"set aside: more hours than possible", text(spec(price(from, "0.5", ""))), flagged, []string{"DONE"}},
		{"a date with a time zone", `{"pricing":[{"costPerGBHour":"0.5","from":"2026-12-20T11:30:00+02:00"}]}`, unpricedRecord("r", "lost", 0, gap),
			[]string{"STOPPED: write these dates of pools.txt in UTC, as 2026-12-31T00:00:00Z, and run it again: lost 2026-12-20T11:30:00+02:00"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, failed := unpricedRun{
				backup: "2026-12-20T08:00:00Z", now: "2026-12-20T13:00:00Z", pools: map[string]string{"lost": tt.saved}, records: []Record{tt.record},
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

// TestUnpricedNeverDoneOnMissingData: without one of its inputs the script
// stops, since a missing hour would never be billed.
func TestUnpricedNeverDoneOnMissingData(t *testing.T) {
	good := unpricedRun{
		backup: "2026-12-20T08:00:00Z", now: "2026-12-20T13:00:00Z",
		pools:   map[string]string{"lost": `{"pricing":[{"costPerGBHour":"0.5","from":"2026-01-01T00:00:00Z"}]}`},
		records: []Record{unpricedRecord("r", "lost", 0, unpricedPart("08:30", "10:00"))},
	}
	noBackup, noNow, noRecords := good, good, good
	noBackup.backup, noNow.now, noRecords.fail = "", "", true
	for name, r := range map[string]unpricedRun{"no time of the backup": noBackup, "no time now": noNow, "records not read": noRecords} {
		t.Run(name, func(t *testing.T) {
			got, failed := r.run(t)
			if out := strings.Join(got, "\n"); !failed || strings.Contains(out, "DONE") || strings.Contains(out, "BY HAND") {
				t.Errorf("failed = %v, says:\n%s", failed, out)
			}
		})
	}
}
