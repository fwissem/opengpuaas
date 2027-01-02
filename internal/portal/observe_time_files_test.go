package portal

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/controller"
)

const timeFiles = "/admin/observe/time/"

// TestObserveTimeFiles: the tables of Over time as files, with the page's
// figures as numbers; a gap is an empty cell with its reason, never 0; and no
// class name.
func TestObserveTimeFiles(t *testing.T) {
	t.Parallel()
	s := timeServer(t)
	hours := observeFile(t, s, timeFiles+"hours.csv")
	if len(hours) != 697 {
		t.Fatalf("%d lines, want the 696 hours of the window and a note", len(hours))
	}
	wantCells(t, "the first hour", hours[0], map[string]string{"pool": "SIM-A 80 GB", "hour": "2025-12-22T00:00:00Z", "capacity_gb": "80", "held_not_found_idle_gb": "10",
		"held_idle_gb": "10", "held_no_data_gb": "0", "unavailable_gb": "0", "free_gb": "60", "no_data_reason": ""})
	wantCells(t, "the last hour", hours[695], map[string]string{"hour": "2026-01-19T23:00:00Z", "held_not_found_idle_gb": "30", "held_idle_gb": "10", "unavailable_gb": "8", "free_gb": "32"})
	wantCells(t, "a gap", hours[76], map[string]string{"capacity_gb": "", "held_idle_gb": "", "free_gb": ""})
	containsAll(t, "the gap", hours[76]["no_data_reason"], "capacity_gb: no sample of this hour")
	if note := hours[696]["pool"]; !strings.HasSuffix(note, " 80 GB: no history yet") {
		t.Errorf("the note on the other pool: %q", note)
	}

	days := observeFile(t, s, timeFiles+"days.csv")
	if len(days) != 31 {
		t.Fatalf("%d lines, want 30 days and a note", len(days))
	}
	wantCells(t, "the first day", days[0], map[string]string{"pool": "SIM-A 80 GB", "day": "2025-12-22T00:00:00Z", "found_idle_percent": "50", "found_idle_or_no_data_percent": "50",
		"requests_refused": "8", "refused_by_reason": "OverQuota 4, PoolNotOpen 2, BelowLevel 1, TooManyCards 1", "median_wait_minutes": "0.8", "requests_reserved": "4"})
	wantCells(t, "the second day", days[1], map[string]string{"requests_refused": "4", "median_wait_minutes": "", "requests_reserved": "0", "no_data_reason": "median_wait_minutes: no request was reserved"})
	wantCells(t, "today", days[29], map[string]string{"found_idle_percent": "", "requests_refused": "", "requests_reserved": ""})
	containsAll(t, "today", days[29]["no_data_reason"], "found_idle_percent: no hour recorded", "requests_refused: not counted;")

	teams := observeFile(t, s, timeFiles+"teams.csv")
	if len(teams) != 3 {
		t.Fatalf("%d teams, want 3", len(teams))
	}
	wantCells(t, "the first team", teams[0], map[string]string{"pool": "SIM-A 80 GB", "team": "team-c", "gb_hours": "240.000000", "share_percent": "57.1"})
	one := observeFile(t, s, timeFiles+"teams.csv?team=team-a")
	if len(one) != 1 || one[0]["team"] != "team-a" || one[0]["share_percent"] != "19" {
		t.Errorf("the lines of one team: %v", one)
	}
	if n := len(observeFile(t, s, timeFiles+"hours.csv?team=team-a")); n != 696 {
		t.Errorf("the hours of team-a's pool: %d lines, want 696 and no note", n)
	}
	for _, f := range []string{"hours.csv", "days.csv", "teams.csv"} {
		if b := s.do(http.MethodGet, timeFiles+f, "root").Body.String(); strings.Contains(b, "pool-a") || strings.Contains(b, "pool-b") {
			t.Errorf("%s holds a class name", f)
		}
	}
}

// TestObserveTimeFilesSayWhy: each share that is missing says why, as the page
// does, and what the page says beside its tables ends the file.
func TestObserveTimeFilesSayWhy(t *testing.T) {
	t.Parallel()
	now := newFakeClock().Now()
	for _, tt := range []struct {
		name       string
		h          *v1alpha1.PoolHourly
		idle, most string
		why        string
	}{
		{"a part without data", withUnmeasured(oldPoolHours(now, 24, 81920, 40960, 8192), 24, 24, 10240), "20", "45", ""},
		{"older", oldPoolHours(now, 24, 81920, 40960, 8192), "20", "", "found_idle_or_no_data_percent: an hour does not say what was measured"},
		{"over half", withUnmeasured(oldPoolHours(now, 24, 81920, 40960, 0), 24, 24, 40960), "", "", "found_idle_percent: over half of the memory held has no data"},
		{"nothing held", poolHours(now, 24, 81920, 0, 0), "", "", "found_idle_percent: nothing was held"},
		{"cards lost", poolHours(now, 24, 81920, 102400, 0), "", "", "found_idle_percent: more was held than the cards had"},
	} {
		s := observeServer(t)
		putPoolHours(s, tt.h)
		row := observeFile(t, s, timeFiles+"days.csv?pool=pool-a")[28]
		wantCells(t, tt.name, row, map[string]string{"found_idle_percent": tt.idle, "found_idle_or_no_data_percent": tt.most})
		containsAll(t, tt.name, row["no_data_reason"], tt.why)
	}
	s := observeServer(t)
	putPoolHours(s, oldPoolHours(now, 24, 81920, 40960, 8192))
	hour := observeFile(t, s, timeFiles+"hours.csv?pool=pool-a")[0]
	wantCells(t, "an older hour", hour, map[string]string{"held_no_data_gb": "", "no_data_reason": "held_no_data_gb: the hour does not say what was measured"})

	s = timeServer(t)
	s.srv.billing = failingBilling{}
	s.kube.poolHistoryErr = errors.New("the API is down")
	for _, f := range []string{"hours.csv", "days.csv"} {
		if got := observeFile(t, s, timeFiles+f); len(got) != 2 || got[0]["pool"] != "SIM-A 80 GB: the history cannot be read now" {
			t.Errorf("%s of unread histories: %v", f, got)
		}
	}
	if got := observeFile(t, s, timeFiles+"teams.csv"); len(got) != 1 || got[0]["pool"] != billingUnreadText {
		t.Errorf("the teams of unread records: %v", got)
	}
}

// TestDemandOfADayNotCounted: a day of which no hour was recorded is not
// counted, never 0, on the page and in its file; one the history recorded and
// that nobody asked in is 0, also after the last count and with no count ever.
func TestDemandOfADayNotCounted(t *testing.T) {
	t.Parallel()
	s := timeServer(t)
	now := s.clk.Now() // 20 January, 00:00
	waits := make([]v1alpha1.PoolDayCounts, len(v1alpha1.WaitBucketSeconds)+1)
	for b := range waits {
		waits[b].Counts = []int32{0, 0, 0} // 16 January is stored as 0, without an hour
	}
	waits[5].Counts[1] = 3
	hist := &s.kube.poolHistories["pool-a"].Spec
	hist.Hourly = poolHours(now, 72, 81920, 40960, 0)
	hist.Daily = &v1alpha1.PoolDaily{End: metav1.NewTime(now.Add(-2 * day)), Waits: waits,
		Refused: []v1alpha1.PoolReasonDays{{Reason: v1alpha1.ReasonOverQuota, Counts: []int32{0, 1, 0}}}}
	// 18 January has one hour alone, which held more than the cards had.
	for i := 24; i < 48; i++ {
		if i != 30 {
			hist.Hourly.CapacityMiB[i] = -1
		}
	}
	hist.Hourly.CapacityMiB[30] = 1024
	const none = "not counted"
	page := func() string { return section(t, observe(t, s, routeObserveTime), "pool-0") }
	first := page()
	containsAll(t, "the page", textOf(first), "Only 49 h of the 696 h so far were counted: the others are not known, not 0.")
	rows := tableRows(t, first, "Requests refused per UTC day")
	if got := strings.Join(rows[0], "|"); got != "Day|OverQuota|Total|Hours counted of 24" {
		t.Errorf("columns %q", got)
	}
	for i, want := range map[int]string{26: none + "|" + none + "|0", 27: "1|1|24", 28: "0|0|1", 29: "0|0|24", 30: none + "|" + none + "|0"} {
		if got := strings.Join(rows[i][1:], "|"); got != want {
			t.Errorf("refusals, row %d: %s, want %s", i, got, want)
		}
	}
	var reserved []string
	for _, r := range tableRows(t, first, "Median wait, min")[1:] {
		reserved = append(reserved, r[3]+"/"+r[4])
	}
	if got := strings.Join(reserved, " "); got != "–/0 3/24 0/1 0/24 –/0" {
		t.Errorf("reserved with the hours counted %q", got)
	}
	days := observeFile(t, s, timeFiles+"days.csv?pool=pool-a")
	wantCells(t, "before the history", days[25], map[string]string{"hours_counted": "0", "requests_refused": "", "requests_reserved": ""})
	wantCells(t, "a day of one hour", days[27], map[string]string{"hours_counted": "1", "requests_refused": "0", "requests_reserved": "0"})
	wantCells(t, "a quiet day", days[28], map[string]string{"hours_counted": "24", "requests_refused": "0", "requests_reserved": "0"})

	hist.Daily = nil
	first = page()
	containsAll(t, "never asked", textOf(first), "No request was refused in the 49 h counted of the last 30 days.", "No request was reserved in the 49 h counted of the last 30 days.")
	if strings.Contains(first, "The counts of a day are stored") {
		t.Error("a pool nobody asked is said to have no history")
	}
	// Every hour that closed was counted; today has none yet, and is not said to be 0.
	hist.Hourly = poolHours(now, 720, 81920, 40960, 0)
	containsAll(t, "today not counted", textOf(page()), "No request was refused in the 696 h counted of the last 30 days.")
	hist.Daily = poolDaily(now)
	first = page()
	if strings.Contains(first, "so far were counted") {
		t.Error("a full history is said to lack hours")
	}
	if today := tableRows(t, first, "Requests refused per UTC day")[30]; today[1] != none || today[len(today)-1] != "0" {
		t.Errorf("today: %q", today)
	}

	// Hours older than the window, and a history without hours.
	hist.Daily, hist.Hourly.End = nil, metav1.NewTime(now.Add(-40*day))
	if n := strings.Count(page(), "No hour was recorded in the last 30 days."); n != 2 {
		t.Errorf("old hours: said %d times, want under the capacity and the demand", n)
	}
	for _, tt := range []struct {
		h    *v1alpha1.PoolHourly
		want string
	}{{hist.Hourly, "SIM-A 80 GB: no hour recorded in the last 30 days"}, {nil, "SIM-A 80 GB: no history yet"}} {
		hist.Hourly = tt.h
		if got := observeFile(t, s, timeFiles+"hours.csv?pool=pool-a"); len(got) != 1 || got[0]["pool"] != tt.want {
			t.Errorf("hours.csv without an hour: %v, want %q", got, tt.want)
		}
	}
}

// TestObserveTimeFilesOfABadDay: a small share is never 0; a pool no longer
// offered, a source that is off, a card in slices and its states are said.
func TestObserveTimeFilesOfABadDay(t *testing.T) {
	t.Parallel()
	s := timeServer(t)
	mem, _ := s.srv.billing.(*billing.Memory)
	start := time.Date(2026, 1, 11, 0, 0, 0, 0, time.UTC)
	big, gone := billed("x1", "ns", "team-big", 400000, start, 10, nil), billed("x2", "ns", "team-e", 10, start, 3, nil)
	gone.Pool = "pool-gone"
	putRecords(t, mem, big, gone)
	teams := observeFile(t, s, timeFiles+"teams.csv")
	for _, r := range teams[:len(teams)-1] {
		if v, err := strconv.ParseFloat(r["share_percent"], 64); err != nil || v <= 0 {
			t.Errorf("%s with %s GB-hours has a share of %q", r["team"], r["gb_hours"], r["share_percent"])
		}
	}
	if last := teams[len(teams)-1]["pool"]; last != "The hours of 1 pool no longer offered are not in this file" {
		t.Errorf("the last line %q", last)
	}

	s = observeServer(t)
	s.invr.assignments = s.invr.assignments[2:] // held for an hour, never measured
	putPoolHours(s, poolHours(s.clk.Now(), 24, 81920, 40960, 0))
	hours := observeFile(t, s, timeFiles+"hours.csv")
	if last := hours[len(hours)-1]["pool"]; !strings.HasPrefix(last, "The activity source is off now") {
		t.Errorf("the last line with the source off: %q", last)
	}

	s = observeServer(t)
	f := usageSeries(s.clk.Now().Add(-5*time.Minute), 5*time.Minute, repeat(4, 1024), repeat(4, 10))
	f.State = []int32{0, v1alpha1.CardStateUnhealthy, v1alpha1.CardStateMaintenance, v1alpha1.CardStateUnhealthy | v1alpha1.CardStateMaintenance}
	putCardHistory(t, s, "pool-a", poolCards(t, s, "pool-a")[0], f)
	use := observeFile(t, s, cardPath(t, s, "pool-a", 0)+"/usage.csv")
	var states []string
	for _, r := range use {
		if r["state"] != "" {
			states = append(states, r["state"])
		}
	}
	if got := strings.Join(states, "|"); got != "healthy|unhealthy|in maintenance|unhealthy, in maintenance" {
		t.Errorf("states %q", got)
	}
	if last := use[len(use)-1]["from"]; last != "The compute is that of the card's busiest slice" {
		t.Errorf("the last line of a card in slices: %q", last)
	}
}

// TestObserveTimeFilesAreThePage: a file holds the pools of its page and says
// so, reads what the page reads, and is refused for an address no page takes.
func TestObserveTimeFilesAreThePage(t *testing.T) {
	t.Parallel()
	s := manyPools(t, observePoolsPerPage+2)
	s.do(http.MethodGet, routeObserveTime, "root") // the approvals count is cached
	for query, want := range map[string]struct {
		pools int
		note  string
	}{"": {4, "Only pools 1 to 4 of 6 are in this file"}, "?page=2": {2, "Only pools 5 to 6 of 6 are in this file"}} {
		lists0, gets0 := s.kube.apiCalls()
		got := observeFile(t, s, timeFiles+"hours.csv"+query)
		lists1, gets1 := s.kube.apiCalls()
		if len(got) != want.pools*696+1 || got[len(got)-1]["pool"] != want.note || gets1-gets0 > want.pools || lists1-lists0 > 1 {
			t.Errorf("%q: %d lines, the last %q, %d gets, %d lists", query, len(got), got[len(got)-1]["pool"], gets1-gets0, lists1-lists0)
		}
	}
	body := observe(t, s, routeObserveTime+"?page=2&team=team-a")
	if strings.Contains(body, "hours.csv") {
		t.Error("a file of no pool is offered")
	}
	body = observe(t, s, routeObserveTime+"?page=2")
	for _, f := range []string{"hours.csv", "days.csv", "teams.csv"} {
		containsAll(t, f, body, `href="`+timeFiles+f+`?page=2" download aria-label="Download CSV of `)
		for _, q := range []string{"pool=zzz", "page=x"} {
			if rec := s.do(http.MethodGet, timeFiles+f+"?"+q, "root"); rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "zzz") {
				t.Errorf("%s?%s: %d, want 400 without the value", f, q, rec.Code)
			}
		}
	}
	s.logs.Reset()
	s.do(http.MethodGet, timeFiles+"teams.csv?team=team-a", "root")
	containsAll(t, "the log", s.logs.String(), `"admin CSV download"`, `"table":"pool-teams"`, `"filterTeam":"team-a"`)
}

// TestObserveCardUsageFile: a card's table over the window of its page, with
// where its hourly means are.
func TestObserveCardUsageFile(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	path := cardPath(t, s, "pool-b", 0)
	none := observeFile(t, s, path+"/usage.csv")
	if len(none) != 1 || !strings.HasPrefix(none[0]["from"], "No measurements yet.") {
		t.Errorf("no history: %v", none)
	}
	if strings.Contains(observe(t, s, path), "/usage.csv") {
		t.Error("an empty file is offered")
	}
	putFigures(t, s, "pool-b", 0, 3*time.Minute, 40960, 88, 410, 70)
	now := s.clk.Now()
	name := controller.CardHistoryName("pool-b", poolCards(t, s, "pool-b")[0].card.ID)
	hist := &s.kube.histories["opengpuaas/"+name].Spec
	hist.Coarse = usageSeries(now.Add(-time.Hour), time.Hour, repeat(336, 20480), repeat(336, 40))
	hist.Coarse.UtilizationPercent[335] = -1

	short := observeFile(t, s, path+"/usage.csv")
	wantCells(t, "an hourly mean", short[0], map[string]string{"memory_used_gb": "20", "compute_percent": "40", "power_watts": "", "hourly_mean": "yes"})
	wantCells(t, "a reading", short[len(short)-2], map[string]string{"memory_used_gb": "40", "compute_percent": "88", "power_watts": "410", "temperature_celsius": "70", "hourly_mean": "no"})
	long := observeFile(t, s, path+"/usage.csv?range=14d")
	if len(long) != 336 {
		t.Fatalf("%d hours, want 336", len(long))
	}
	wantCells(t, "an hour", long[0], map[string]string{"from": now.Add(-336 * time.Hour).UTC().Format(time.RFC3339), "memory_used_gb": "20", "hourly_mean": "yes"})
	wantCells(t, "a gap", long[335], map[string]string{"memory_used_gb": "20", "compute_percent": ""})
	containsAll(t, "a gap", long[335]["no_data_reason"], "compute_percent: no reading")
	if rec := s.do(http.MethodGet, path+"/usage.csv?range=1y", "root"); rec.Code != http.StatusBadRequest {
		t.Errorf("range=1y: %d, want 400", rec.Code)
	}
	containsAll(t, "the page", observe(t, s, path+"?range=14d"), `href="`+path+`/usage.csv?range=14d" download aria-label="Download CSV of the use over time"`)
}

// TestObserveTimeDemandOfAllPools: the last 24 hours of every pool in one
// line, whatever the page and the filters show, from the pools' own status; a
// pool it leaves out, and counts that start later, are said.
func TestObserveTimeDemandOfAllPools(t *testing.T) {
	t.Parallel()
	s := timeServer(t)
	now := s.clk.Now()
	demand := func(since time.Duration, waiting int32, refused ...v1alpha1.DemandReasonCount) *v1alpha1.GPUPoolDemand {
		return &v1alpha1.GPUPoolDemand{Since: metav1.NewTime(now.Add(-since)), Waiting: waiting, Refused24h: refused}
	}
	a, b, other := poolObject("pool-a"), poolObject("pool-b"), poolObject("pool-other")
	a.Status.Demand = demand(48*time.Hour, 2, v1alpha1.DemandReasonCount{Reason: v1alpha1.ReasonOverQuota, Count: 4}, v1alpha1.DemandReasonCount{Reason: v1alpha1.ReasonPoolNotOpen, Count: 6})
	b.Status.Demand = demand(48*time.Hour, 1, v1alpha1.DemandReasonCount{Reason: v1alpha1.ReasonOverQuota, Count: 3})
	other.Status.Demand = demand(48*time.Hour, 50)
	set := func(ps ...v1alpha1.GPUPool) string {
		s.kube.gpuPools = ps
		return strings.ReplaceAll(textOf(observe(t, s, routeObserveTime+"?pool=pool-b")), nbsp, " ")
	}
	const start = "Demand of all pools, last 24 hours: "
	containsAll(t, "two pools", set(a, b, other), start+"13 requests refused (OverQuota 7, PoolNotOpen 6), 3 waiting now.")
	if strings.Contains(set(a, b), "Not counted") {
		t.Error("a pool is said to be left out")
	}
	b.Status.Demand = demand(time.Hour, 0)
	containsAll(t, "a young count", set(a, b), start+"10 requests refused (PoolNotOpen 6, OverQuota 4), 2 waiting now. The counts of 1 pool start only later in that time.")
	b.Status.Demand = nil
	containsAll(t, "a pool without", set(a, b), "2 waiting now. Not counted: 1 pool without figures yet.")
	a.Status.Demand = demand(48*time.Hour, 0)
	containsAll(t, "quiet", set(a, b), start+"none refused, none waiting now.")
	a.Status.Demand = nil
	containsAll(t, "none", set(a, b), start+"no figures from the controller yet.")
	s.kube.listErrs = map[string]error{fmt.Sprintf("%T", &v1alpha1.GPUPoolList{}): errors.New("the API is down")}
	containsAll(t, "unread", set(a, b), start+"the pools cannot be read now.")
}
