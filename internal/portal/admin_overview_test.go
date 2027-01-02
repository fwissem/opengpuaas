package portal

import (
	"errors"
	"html"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/history"
)

// poolHourly is 30 days by the hour of pool-a ending in the hour before
// now: 80 GB of cards; 20 GB held for the first 15 days, then 40 GB, 10 GB
// of it idle; 8 GB unavailable over the last day (so 32 GB free); no sample
// for a day.
func poolHourly(now time.Time) *v1alpha1.PoolHourly {
	n := v1alpha1.PoolHistoryHours
	h := &v1alpha1.PoolHourly{StepSeconds: 3600, End: metav1.NewTime(now.Add(-time.Hour)),
		CapacityMiB: repeat(n, 81920), HeldMiB: append(repeat(n/2, 20480), repeat(n/2, 40960)...),
		IdleMiB: repeat(n, 10240), UnavailableMiB: append(repeat(n-24, 0), repeat(24, 8192)...)}
	for i := 100; i < 124; i++ {
		h.CapacityMiB[i], h.HeldMiB[i], h.IdleMiB[i], h.UnavailableMiB[i] = -1, -1, -1, -1
	}
	return h
}

// poolDaily is 30 UTC days of pool-a's demand ending yesterday: refusals of
// four reasons, and waits from 30 seconds to a quarter of an hour.
func poolDaily(now time.Time) *v1alpha1.PoolDaily {
	days := v1alpha1.PoolHistoryDays
	count := func(every int, n int32) []int32 {
		out := make([]int32, days)
		for i := 1; i < days; i += every {
			out[i] = n
		}
		return out
	}
	waits := make([]v1alpha1.PoolDayCounts, len(v1alpha1.WaitBucketSeconds)+1)
	for b := range waits {
		waits[b].Counts = make([]int32, days)
	}
	for i := 1; i < days; i += 2 {
		waits[5].Counts[i] = 3 // 30 s to 1 min
		waits[8].Counts[i] = 1 // 5 to 10 min
	}
	return &v1alpha1.PoolDaily{End: metav1.NewTime(now.UTC().Truncate(day).Add(-day)), Waits: waits, Refused: []v1alpha1.PoolReasonDays{
		{Reason: v1alpha1.ReasonOverQuota, Counts: count(1, 4)},
		{Reason: v1alpha1.ReasonPoolNotOpen, Counts: count(3, 2)},
		{Reason: v1alpha1.ReasonBelowLevel, Counts: count(10, 1)},
		{Reason: v1alpha1.ReasonTooManyCards, Counts: count(15, 1)},
	}}
}

// overviewServer is an administrator's server at billingNow with the
// billing records of newBillingServer (20 GB-hours for team-a, 100 for
// team-b in pool-a, all on 10 Jan), a team quota of 40 GB in pool-a and
// pool-a's history; pool-b has none.
func overviewServer(t *testing.T) testServer {
	t.Helper()
	s, _ := newBillingServer(t)
	q := resource.MustParse("40Gi")
	s.invr.gpuPools[0].Spec.TeamQuota = &q
	now := s.clk.Now()
	s.kube.poolHistories = map[string]*v1alpha1.GPUPoolHistory{"pool-a": {ObjectMeta: metav1.ObjectMeta{Name: "pool-a"},
		Spec: v1alpha1.GPUPoolHistorySpec{Hourly: poolHourly(now), Daily: poolDaily(now)}}}
	return s
}

// tableRows are the cells of the rows of the first "Show as table" of body
// that holds marker, the row head (or From and To) first.
func tableRows(t *testing.T, body, marker string) [][]string {
	t.Helper()
	var table string
	for _, d := range regexp.MustCompile(`(?s)<details class="chart-table">.*?</details>`).FindAllString(body, -1) {
		if strings.Contains(d, marker) {
			table = d
			break
		}
	}
	if table == "" {
		t.Fatalf("no table holds %q", marker)
	}
	var rows [][]string
	for _, tr := range regexp.MustCompile(`(?s)<tr>(.*?)</tr>`).FindAllStringSubmatch(table, -1) {
		var cells []string
		for _, c := range regexp.MustCompile(`(?s)<t[hd][^>]*>(.*?)</t[hd]>`).FindAllStringSubmatch(tr[1], -1) {
			cells = append(cells, html.UnescapeString(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(c[1], "")))
		}
		rows = append(rows, cells)
	}
	return rows
}

// TestAdminOverviewCapacity (decision 38 (1), (4)): each pool's capacity over
// 30 days as a stacked area of held and not found idle, held and idle, unavailable
// and free memory that sums to the capacity in every row of its table; the
// idle share by day and over the last 24 hours, computed from the hours.
func TestAdminOverviewCapacity(t *testing.T) {
	t.Parallel()
	s := overviewServer(t)
	rec := s.do(http.MethodGet, routeObserveTime, "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d", routeObserveTime, rec.Code)
	}
	body := rec.Body.String()
	containsAll(t, "the page", html.UnescapeString(body),
		`<link rel="stylesheet" href="/static/charts.css">`,
		`<figcaption>Capacity, GB, last 30 days (UTC)</figcaption>`,
		`<path class="area-held"`, `<path class="area-idle"`, `<path class="area-unavailable"`, `<path class="area-free"`,
		// The latest hour in words: 30 held of which 10 idle, 8 unavailable, 42 free of 80.
		"Held, not found idle 30; Held and idle 10; Unavailable 8; Free 32; total 80.",
		// 29 UTC days to the 20th, 00:00: the chart starts at the first UTC day, like the idle share beside it.
		"No reading in 24 of 696 slots.",
		`<figcaption>Idle share of held memory, %, last 30 days (UTC days)</figcaption>`,
		"25 % of the memory held in the last 24 hours was found idle.",
		`href="/admin/pools"`,
	)
	rows := tableRows(t, body, "Held, not found idle, GB")
	if len(rows) < 4 || strings.Join(rows[0], "|") != "From|To|Capacity, GB|Held, not found idle, GB|Held and idle, GB|Unavailable, GB|Free, GB" {
		t.Fatalf("capacity table %q", rows)
	}
	for _, r := range rows[1:] {
		if r[2] == "–" {
			continue
		}
		total := 0.0
		for _, c := range r[3:] {
			v, err := strconv.ParseFloat(c, 64)
			if err != nil {
				t.Fatalf("cell %q: %v", c, err)
			}
			total += v
		}
		if strconv.FormatFloat(total, 'f', -1, 64) != r[2] {
			t.Errorf("row %q: the bands sum to %v, not the capacity", r, total)
		}
	}
	// The idle share, day by day: 10 of 20 GB, then 10 of 40.
	idle := tableRows(t, body, "Found idle, %")
	var shares []string
	for _, r := range idle[1:] {
		shares = append(shares, r[2])
	}
	if got := strings.Join(shares, " "); got != "50 25 –" {
		t.Errorf("idle shares %q, want 50 %% until 6 Jan, then 25 %%, nothing today", got)
	}
	// pool-b has no history yet: the next hourly point is said.
	containsAll(t, "the page", body, "No history yet. The first hourly point is expected at "+string(localTime(s.clk.Now().Add(time.Hour)))+".")
}

// TestAdminOverviewDemand (decision 38 (3)): the refusals per day by reason
// are the pool histories' counts, the two most frequent reasons named and
// the others together; the median wait per day is the buckets' median. Each
// pool of Over time has its own, from the history its page reads.
func TestAdminOverviewDemand(t *testing.T) {
	t.Parallel()
	s := overviewServer(t)
	page := s.do(http.MethodGet, routeObserveTime, "root").Body.String()
	body := section(t, page, "pool-0")
	containsAll(t, "a pool without a history", section(t, page, "pool-1"), "The counts of a day are stored with the next hourly point")
	now := s.clk.Now()
	d := poolDaily(now)
	first := now.UTC().Truncate(day).Add(-(overviewDays - 1) * day)
	total, byReason := 0, map[string]int{}
	for _, r := range d.Refused {
		for i, n := range r.Counts {
			if !d.End.Add(-time.Duration(len(r.Counts)-1-i) * day).Before(first) {
				total += int(n)
				byReason[r.Reason] += int(n)
			}
		}
	}
	other := byReason[v1alpha1.ReasonBelowLevel] + byReason[v1alpha1.ReasonTooManyCards]
	containsAll(t, "the page", html.UnescapeString(body),
		`<figcaption>Requests refused per day, by reason (UTC days)</figcaption>`,
		"requests per day, 22 Dec to 20 Jan (UTC): total "+strconv.Itoa(total)+"; "+
			v1alpha1.ReasonOverQuota+" "+strconv.Itoa(byReason[v1alpha1.ReasonOverQuota])+"; "+
			v1alpha1.ReasonPoolNotOpen+" "+strconv.Itoa(byReason[v1alpha1.ReasonPoolNotOpen])+"; Other reasons "+strconv.Itoa(other),
		`<li><span class="key key-series-3"></span>Other reasons</li>`,
		`<figcaption>Median wait before reserved, min, last 30 days (UTC days)</figcaption>`,
	)
	// The table of the refusals: a row per day, the same counts.
	rows := tableRows(t, body, "Requests refused per UTC day")
	if strings.Join(rows[0], "|") != "Day|"+v1alpha1.ReasonOverQuota+"|"+v1alpha1.ReasonPoolNotOpen+"|Other reasons|Total|Hours counted of 24" || len(rows) != overviewDays+1 {
		t.Fatalf("refusals table %q", rows)
	}
	sum := 0
	for _, r := range rows[1:] {
		n, _ := strconv.Atoi(r[len(r)-2])
		sum += n
	}
	if sum != total {
		t.Errorf("the table's refusals sum to %d, the history's to %d", sum, total)
	}
	// The median of a day with waits: 3 between 30 s and 1 min, 1 between 5 and 10.
	buckets := make([]int32, len(d.Waits))
	for b := range d.Waits {
		buckets[b] = d.Waits[b].Counts[1]
	}
	median, _ := history.MedianWait(buckets)
	want := strconv.FormatFloat(float64(median.Round(time.Second)/time.Second)/60, 'f', 1, 64)
	want = strings.TrimSuffix(want, ".0")
	if wait := tableRows(t, body, "Median wait, min"); !strings.Contains(strings.Join(wait[1], "|"), "|"+want+"|4") {
		t.Errorf("median wait row %q, want %s min over 4 reserved", wait[1], want)
	}
}

// TestDemandOfEachPool: two pools with a history have each their own charts, no
// id twice, and a history that cannot be read is not one still to come.
func TestDemandOfEachPool(t *testing.T) {
	t.Parallel()
	s := overviewServer(t)
	s.kube.poolHistories["pool-b"] = s.kube.poolHistories["pool-a"].DeepCopy()
	page := s.do(http.MethodGet, routeObserveTime, "root").Body.String()
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(` id="([^"]+)"`).FindAllStringSubmatch(page, -1) {
		if seen[m[1]] {
			t.Errorf("id %q twice", m[1])
		}
		seen[m[1]] = true
	}
	for _, id := range []string{"pool-0", "pool-1"} {
		pool := section(t, page, id)
		_, rest, _ := strings.Cut(pool, "<h2>")
		title, _, _ := strings.Cut(rest, "</h2>")
		containsAll(t, id, pool, "<h3>Demand</h3>", "Requests refused per day, by reason", "Median wait before reserved",
			"Requests refused per day in "+title+", by reason", "Median wait from request to reserved per day in "+title,
			"Show refusals of "+title+" as table", "Show waits of "+title+" as table")
	}

	s.kube.poolHistoryErr = errors.New("the API is down")
	unread := section(t, s.do(http.MethodGet, routeObserveTime, "root").Body.String(), "pool-0")
	if strings.Count(unread, "The history of this pool cannot be read now.") != 2 || strings.Contains(unread, "The counts of a day are stored") {
		t.Errorf("an unread history: %s", textOf(unread))
	}
}

// TestAdminOverviewBilling (decision 38 (2), (5)): the GB-hours per team of
// the month are the Billing page's, by pool, with the team's quota times the
// hours so far; the reservations started and ended per day are the billing
// records'.
func TestAdminOverviewBilling(t *testing.T) {
	t.Parallel()
	s := overviewServer(t)
	body := s.do(http.MethodGet, routeAdminUsage, "root").Body.String()
	billingPage := s.do(http.MethodGet, "/admin/usage?month=2026-01", "root").Body.String()
	for _, gbh := range []string{"20.000000", "100.000000"} {
		if !strings.Contains(billingPage, gbh) {
			t.Fatalf("the Billing page lacks %s", gbh)
		}
	}
	// 40 GB times the 456 hours from 1 Jan to 20 Jan.
	containsAll(t, "the page", html.UnescapeString(body),
		`<figcaption>GB-hours this month per team, `,
		"GB-hours: team-b 100, Quota × hours so far 18240; team-a 20, Quota × hours so far 18240.",
		`<li><span class="key key-ref"></span>Quota × hours so far</li>`,
		`href="#report"`,
		`<figcaption>Reservations started and ended per day (UTC days)</figcaption>`,
		`<li><span class="key key-line-2"></span>Ended</li>`,
		`href="/admin"`,
	)
	rows := tableRows(t, body, "times the hours since the month began")
	if got := strings.Join([]string{strings.Join(rows[1], "|"), strings.Join(rows[2], "|")}, ","); got != "team-b|100.000000|18240,team-a|20.000000|18240" {
		t.Errorf("GB-hours table %q", rows)
	}
	started := tableRows(t, body, "Started, reservations")
	found := false
	for _, r := range started {
		found = found || strings.Join(r, "|") == "10 Jan 00:00 UTC|11 Jan 00:00 UTC|3|3"
	}
	if !found {
		t.Errorf("started and ended %q, want 3 and 3 on 10 Jan", started)
	}
}

// TestAdminOverviewEveryChartHasItsTable: every chart is an SVG drawn by the
// server with its table, and the page works without a script.
func TestAdminOverviewEveryChartHasItsTable(t *testing.T) {
	t.Parallel()
	s := overviewServer(t)
	body := s.do(http.MethodGet, routeAdminUsage, "root").Body.String()
	charts, tables := strings.Count(body, `<figure class="chart">`), strings.Count(body, `<details class="chart-table">`)
	// pool-a's GB-hours, the reservations started and ended.
	if charts != 2 || tables != charts {
		t.Errorf("%d charts and %d tables, want 2 each", charts, tables)
	}
	if strings.Contains(mainContent(body), "<script") {
		t.Error("the Overview has a script")
	}
}

// TestAdminOverviewEmpty: without history or records each chart says so,
// with the time of the first expected point.
func TestAdminOverviewEmpty(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	body := s.do(http.MethodGet, routeAdminUsage, "root").Body.String() + s.do(http.MethodGet, routeObserveTime, "root").Body.String()
	next := string(localTime(s.clk.Now().Truncate(time.Hour).Add(time.Hour)))
	containsAll(t, "the page", body,
		"No history yet. The first hourly point is expected at "+next+".",
		"No history yet. The counts of a day are stored with the next hourly point, expected at "+next+".",
		"No GB-hours this month yet: they appear once a reservation holds a GPU.",
		"No reservation started or ended in the last 30 days.",
	)
	if n := strings.Count(body, `<figure class="chart">`); n != 0 {
		t.Errorf("%d charts without data", n)
	}
}

// TestAdminOverviewIsAdministratorsOnly: a user gets 404 and no Overview
// entry; the administrator's menu has it first in Administration, current
// on its page.
func TestAdminOverviewIsAdministratorsOnly(t *testing.T) {
	t.Parallel()
	s := overviewServer(t)
	if rec := s.do(http.MethodGet, routeAdminUsage, "alice"); rec.Code != http.StatusNotFound {
		t.Errorf("alice: %d, want 404", rec.Code)
	}
	if body := s.do(http.MethodGet, "/help", "alice").Body.String(); strings.Contains(body, routeAdminUsage) || strings.Contains(body, "nav-icon-overview") {
		t.Error("a user's menu has the Overview")
	}
	if len(s.kube.poolHistoryGets) != 0 {
		t.Errorf("a user's request read %d pool histories", len(s.kube.poolHistoryGets))
	}
	body := s.do(http.MethodGet, routeAdminUsage, "root").Body.String()
	if !strings.Contains(body, currentEntry(routeAdminUsage, "overview", "Usage and billing")) {
		t.Error("Overview is not the current entry")
	}
}

// TestAdminOverviewReadBounds: no history of a pool or of a use, no list of
// histories, and the billing months of the window.
func TestAdminOverviewReadBounds(t *testing.T) {
	t.Parallel()
	s := overviewServer(t)
	lists0 := len(s.kube.listOpts)
	s.do(http.MethodGet, routeAdminUsage, "root")
	if got := s.kube.poolHistoryGets; len(got) != 0 {
		t.Errorf("pool history gets %q", got)
	}
	if len(s.kube.historyGets) != 0 {
		t.Errorf("usage history gets %q", s.kube.historyGets)
	}
	for k := range s.kube.listKinds {
		if strings.Contains(k, "History") {
			t.Errorf("a list of histories: %s", k)
		}
	}
	if lists := len(s.kube.listOpts) - lists0; lists > 3 {
		t.Errorf("%d lists", lists)
	}
}

// Decision 42: when the history is younger than the window, the capacity
// chart says since when it exists; the GB-hours table carries the full team
// names while the bars' labels are cut.
func TestAdminOverviewHistorySinceAndFullTeamNames(t *testing.T) {
	t.Parallel()
	s := overviewServer(t)
	h := s.kube.poolHistories["pool-a"].Spec.Hourly
	n := len(h.CapacityMiB)
	for i := 0; i < n-48; i++ {
		h.CapacityMiB[i], h.HeldMiB[i], h.IdleMiB[i], h.UnavailableMiB[i] = -1, -1, -1, -1
	}
	since := h.End.UTC().Add(-47 * time.Hour)
	mem, _ := s.srv.billing.(*billing.Memory)
	putRecords(t, mem, billed("z1", "ns-z", "history-restart-long-team-name-x", 20, time.Date(2026, 1, 12, 0, 0, 0, 0, time.UTC), 1, nil))
	body := s.do(http.MethodGet, routeAdminUsage, "root").Body.String() + s.do(http.MethodGet, routeObserveTime, "root").Body.String()
	if want := timesMarked("History since " + since.Format(timeFormat) + ": the earlier days of the chart are empty."); !strings.Contains(body, want) {
		t.Errorf("the capacity chart does not say %q:\n%s", want, textOf(mainContent(body)))
	}
	if !strings.Contains(body, `<th scope="row">history-restart-long-team-name-x</th>`) || !strings.Contains(body, "history-restart…") {
		t.Errorf("the GB-hours table lacks the full team name, or the bar its cut label:\n%s", textOf(mainContent(body)))
	}
}

// Code review of decision 42: "History since" is for a history younger than
// the window, not for a gap: with readings before the first blank days, the
// note is not said.
func TestAdminOverviewDoesNotCallAGapAYoungHistory(t *testing.T) {
	t.Parallel()
	s := overviewServer(t)
	h := s.kube.poolHistories["pool-a"].Spec.Hourly
	n := len(h.CapacityMiB)
	// The series ends two days ago, so its first 48 slots lie before the
	// window; they keep their readings, the next days are blank.
	h.End = metav1.NewTime(h.End.Add(-48 * time.Hour))
	for i := 48; i < n-48; i++ {
		h.CapacityMiB[i], h.HeldMiB[i], h.IdleMiB[i], h.UnavailableMiB[i] = -1, -1, -1, -1
	}
	body := s.do(http.MethodGet, routeObserveTime, "root").Body.String()
	if !strings.Contains(body, `id="capacity-0-t"`) || strings.Contains(body, "History since") {
		t.Errorf("a gap is called a young history:\n%s", textOf(mainContent(body)))
	}
}

// TestAdminOverviewPairedChartsShareTheirRange (F21): a pool's capacity
// chart and its idle-share chart show the same x range, so the same tick is
// the same day at the same place.
func TestAdminOverviewPairedChartsShareTheirRange(t *testing.T) {
	t.Parallel()
	body := overviewServer(t).do(http.MethodGet, routeObserveTime, "root").Body.String()
	window := func(id string) string {
		m := regexp.MustCompile(`<desc id="` + id + `-[^"]*-d">[^<]*?(\d+ \w+, \d\d:\d\d UTC to \d+ \w+, \d\d:\d\d UTC)`).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("no %s chart with a window in its description", id)
		}
		return m[1]
	}
	if capacity, idle := window("capacity"), window("idle"); capacity != idle {
		t.Errorf("capacity chart shows %s, the idle-share chart %s", capacity, idle)
	}
}

// TestAdminOverviewCapacityTableCoversTheChartsSpan (review of F21): the
// capacity table starts where the chart's window starts and holds the rows
// of the same slots the chart's description counts.
func TestAdminOverviewCapacityTableCoversTheChartsSpan(t *testing.T) {
	t.Parallel()
	body := overviewServer(t).do(http.MethodGet, routeObserveTime, "root").Body.String()
	m := regexp.MustCompile(`<desc id="capacity-[^"]*-d">[^<]*?(\d+ \w+), 00:00 UTC to`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no capacity chart window in its description")
	}
	rows := tableRows(t, body, "Held, not found idle, GB")
	if len(rows) < 2 || !strings.HasPrefix(rows[1][0], m[1]+" 00:00") {
		t.Errorf("the chart starts %s, the table's first row %q", m[1], rows[1])
	}
}
