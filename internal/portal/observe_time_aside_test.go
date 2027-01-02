package portal

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/internal/billing"
)

// asideText is what Over time says of the bills of months set aside.
func asideText(months string) string {
	return "Bills of " + months + " with hours that cannot be right are not counted here: Usage and billing names them, month by month."
}

// TestObserveTimeBillsSetAside: bills with impossible hours (decision 103) are
// in no team's GB-hours, and Over time and its file say so with their months:
// never a silent gap, nor a pool nobody reserved. The bills are named where
// the report is.
func TestObserveTimeBillsSetAside(t *testing.T) {
	t.Parallel()
	s := timeServer(t)
	mem, _ := s.srv.billing.(*billing.Memory)
	put := func(uid, team, pool string, start time.Time) {
		t.Helper()
		bad := billed(uid, "ns", team, 20, start, 100, nil)
		bad.Pool, bad.Created, bad.Written = pool, start, start.Add(3*time.Hour)
		putRecords(t, mem, bad)
	}
	page := func(query string) string { return observe(t, s, routeObserveTime+query) }
	if strings.Contains(page(""), "cannot be right") {
		t.Error("bills are said to be set aside without one")
	}

	put("bad-a", "team-b", "pool-a", time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC))
	put("bad-b", "team-z", "pool-b", time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC))
	put("bad-c", "team-z", "pool-b", time.Date(2025, 12, 24, 0, 0, 0, 0, time.UTC))
	put("bad-gone", "team-gone", "pool-gone", time.Date(2026, 1, 7, 0, 0, 0, 0, time.UTC))
	s.clk.Advance(11 * time.Minute) // the months are read again
	body := page("")
	first, second := section(t, body, "pool-0"), section(t, body, "pool-1")
	containsAll(t, "pool-a", first, asideText("2026-01"))
	if rows := tableRows(t, first, "Share of the pool"); strings.Join(rows[2][:2], "|") != "team-b|100.000000" {
		t.Errorf("team-b's hours: %q, want those charged alone", rows[2])
	}
	const alone = " No other bill counts in the last 30 days."
	containsAll(t, "pool-b", second, asideText("2025-12 and 2026-01")+alone)
	if strings.Contains(second, "No team reserved this pool") {
		t.Error("a pool with bills set aside is said to be reserved by nobody")
	}
	containsAll(t, "the form and the pool that is gone", body, `<option value="team-z">`, "The hours of 1 pool no longer offered are not on this page")
	if strings.Contains(body, `<option value="team-gone">`) {
		t.Error("the team of a pool that is not on the page is offered")
	}
	if one := page("?team=team-z"); !strings.Contains(one, `id="pool-1"`) || strings.Contains(one, `id="pool-0"`) || !strings.Contains(one, asideText("2025-12 and 2026-01")+alone) {
		t.Error("a team with only such bills does not choose its pool")
	}
	if one := section(t, page("?team=team-c"), "pool-0"); strings.Contains(one, "cannot be right") {
		t.Error("another team's bills are said beside team-c alone")
	}

	teams := observeFile(t, s, timeFiles+"teams.csv")
	if n := len(teams); n != 6 || teams[3]["pool"] != "SIM-A 80 GB: "+asideText("2026-01") || !strings.HasSuffix(teams[4]["pool"], ": "+asideText("2025-12 and 2026-01")) {
		t.Errorf("teams.csv: %v", teams)
	}
	if one := observeFile(t, s, timeFiles+"teams.csv?team=team-c"); len(one) != 2 || strings.Contains(one[1]["pool"], "cannot be right") {
		t.Errorf("teams.csv of team-c: %v", one)
	}
	usage := s.do(http.MethodGet, routeAdminUsage+"?month=2026-01", "root").Body.String()
	containsAll(t, "Usage and billing", usage, `id="not-charged"`, "3 bills have hours that cannot be right.", "res-bad-a", "res-bad-b")
	if strings.Index(usage, `id="not-charged"`) > strings.Index(usage, `id="gb-hours"`) {
		t.Error("the warning is not in the report")
	}
}

// TestObserveTimeBillSetAsideWhateverItsDates (review of round 5): the dates of
// such a bill are the ones that are wrong, so the page goes by the months that
// name it, and never says that no such bill is there.
func TestObserveTimeBillSetAsideWhateverItsDates(t *testing.T) {
	t.Parallel()
	at := func(m time.Month, d int) time.Time { return time.Date(2025, m, d, 0, 0, 0, 0, time.UTC) }
	for _, tt := range []struct {
		name             string
		start            time.Time
		hours            int
		created, written time.Time
		open, wrongEnd   bool
	}{
		{name: "a wrong end, begun before the 30 days", start: at(12, 10), created: at(12, 10), written: at(12, 28), wrongEnd: true},
		{name: "held on 2 December, dated in October", start: at(10, 1), hours: 3, created: at(12, 2), written: at(12, 2).Add(3 * time.Hour)},
		{name: "held on 2 December, dated in February", start: at(14, 1), hours: 3, created: at(12, 2), written: at(12, 2).Add(3 * time.Hour)},
		{name: "still held, begun before its reservation", start: at(13, 10), created: at(13, 12), written: at(13, 12), open: true},
	} {
		month := "2025-12"
		if tt.open {
			month = "2026-01" // the month that runs: its row has no end
		}
		s := timeServer(t)
		mem, _ := s.srv.billing.(*billing.Memory)
		bad := billed("bad", "ns", "team-z", 20, tt.start, tt.hours, nil)
		bad.Pool, bad.Created, bad.Written, bad.Intervals[0].WrongEnd = "pool-b", tt.created, tt.written, tt.wrongEnd
		if tt.open {
			bad.EndReason, bad.Intervals[0].End, bad.Intervals[0].CloseReason = "", time.Time{}, ""
		}
		putRecords(t, mem, bad)
		body := observe(t, s, routeObserveTime)
		pool := section(t, body, "pool-1")
		containsAll(t, tt.name, pool, "Bills of "+month, "with hours that cannot be right are not counted here")
		if strings.Contains(pool, "No team reserved this pool") || strings.Contains(pool, "in these 30 days has hours") {
			t.Errorf("%s: %s", tt.name, textOf(pool))
		}
		containsAll(t, tt.name+", the form", body, `<option value="team-z">`)
		containsAll(t, tt.name+", in its month", s.do(http.MethodGet, routeAdminUsage+"?month="+month, "root").Body.String(), `id="not-charged"`, "res-bad")
	}
}
