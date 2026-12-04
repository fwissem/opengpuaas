package portal

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// pageFixture is an administrator's server holding a bit of everything the
// pages show: a reservation in each usage state, a Lifetime request, an
// expired one without team access, a team and a pool with a trail changed
// outside the portal, price entries and billing records.
func pageFixture(t *testing.T) testServer {
	t.Helper()
	s, _ := newBillingServer(t)
	now := s.clk.Now()
	usageFixture(s)
	withModels(s)
	setLifetimeLimit(s, "40Gi")
	waitingLifetimeRequest(s, "team-b", "wanted")
	gone := reservedAssignment("other", "opted-out", now.Add(-time.Hour), now.Add(-time.Minute))
	gone.Status.Phase = v1alpha1.PhaseExpired
	gone.Status.Team = "old-team"
	gone.Status.Conditions = append(gone.Status.Conditions,
		metav1.Condition{Type: v1alpha1.ConditionTeamAccess, Status: "False", Reason: v1alpha1.ReasonNoTeamLabel, Message: "no team"},
		metav1.Condition{Type: v1alpha1.ConditionWithinQuota, Status: "False", Reason: v1alpha1.ReasonOverQuota, Message: "over"})
	deleteAfter := metav1.NewTime(now.Add(time.Hour))
	gone.Status.DeleteAfter = &deleteAfter
	s.kube.put(gone)
	held := reservedAssignment("team-b", "held-back", now.Add(-time.Hour), now.Add(5*time.Hour))
	held.Status.Conditions = append(held.Status.Conditions,
		metav1.Condition{Type: v1alpha1.ConditionWithinQuota, Status: "False", Reason: v1alpha1.ReasonOverQuota, Message: "over"})
	s.kube.put(held)
	s.kube.events = append(s.kube.events, assignmentEvent("team-b", "active", "Reserved", "reserved", now.Add(-time.Minute)))

	written := trailEntry{At: now.Add(-3 * time.Hour).Format(time.RFC3339), By: "root", What: "Switched GPU on", Generation: 1}
	addTrail(s.kube.namespaces["team-b"], written)
	team := teamObject("team-b", "team-b")
	addTrail(&team, written)
	team.Generation = 2
	s.kube.gpuTeams = append(s.kube.gpuTeams, team)
	pool := poolObject("pool-a")
	addTrail(&pool, written)
	pool.Generation = 2
	pool.Spec.Pricing = []v1alpha1.PriceWeight{
		{From: metav1.NewTime(now.AddDate(0, 0, -5)), CostPerGBHour: "0.5"},
		{From: metav1.NewTime(now.AddDate(0, 0, 3)), CostPerGBHour: "0.75"},
	}
	pool.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{PriceWeight: pool.Spec.Pricing[0], EffectiveFrom: pool.Spec.Pricing[0].From}}
	s.kube.gpuPools = []v1alpha1.GPUPool{pool, poolObject("pool-b")}
	return s
}

// TestTableHeaders (decision 33): the exact column headers of every table of
// the portal's pages, at most eight a table, none with a time zone in it.
func TestTableHeaders(t *testing.T) {
	t.Parallel()
	var (
		sizes   = []string{"Size", "Total", "Free", "Held"}
		cards   = []string{"Card", "Memory in use", "Devices busy", "Devices free", "Largest free", "Notes"}
		frag    = []string{"Card", "Devices in use", "Memory in use", "Shapes left (free devices)", "Held by"}
		poolCrd = []string{"Card", "Memory in use", "Devices busy", "Notes"}
		trail   = []string{"When", "Who", "What"}
		levels  = []string{"Level, lowest first", "Timed default", "Timed maximum", "Namespaces"}
		figures = []string{"Reserved GB-hours", "Reserved card-hours", "Used GPU-hours", "Cost units"}
	)
	want := map[string][][]string{
		"alice /inventory": {sizes, cards, sizes, cards},
		"alice /namespaces": {{"Pool", "Access", "Team used", "Limit", "Remaining", "Lifetime: used of limit"},
			{"Name", "Pool and size", "From", "To", "Ended"}},
		"alice /billing": {append([]string{"Namespace"}, figures...)},
		"root /admin": {
			{"Namespace / name", "Requester", "Pool and slice", "Status", "Usage", "Ends", "Actions"},
			{"When", "Object", "Reason", "Message", "Source"},
		},
		"root /admin/namespaces":   {{"Namespace", "Team", "Level", "Reservations held", "Change"}},
		"root /admin/teams":        {{"Team", "Namespaces", "Pools for the team", "Quota used of limit", "Status"}},
		"root /admin/teams/team-b": {trail},
		"root /admin/pools": {
			{"Pool", "Service level", "Enabled", "Quota per team", "Sizes", "Cards"},
			poolCrd, {"From", "Cost per GB-hour", "State", "Action"}, trail, poolCrd, trail,
		},
		"root /admin/settings": {levels},
		"root preview": {levels, {"Namespace", "Now", "Under these keys"}, {"GPUTeam", "Team", "Namespaces now"},
			{"Namespace", "Reservation", "Team at admission", "Team under these keys", "Reason"}},
		"root /admin/approvals": {{"Namespace / name", "Team", "Level", "Pool and size", "Requested by", "Runs as Timed until",
			"Lifetime limit", "Decision"}},
		"root /admin/fragmentation": {frag, frag},
		"root /admin/billing":       {append([]string{"Team"}, figures...)},
		"root /admin/past":          {{"Namespace / name", "Team", "Pool and size", "From", "To", "Ended", "Duration"}},
	}
	pages := renderedPages(t, pageFixture(t))
	for name, page := range pages {
		for i, heads := range tableHeaders(page) {
			if len(heads) > 8 {
				t.Errorf("%s: table %d has %d column headers, more than eight", name, i, len(heads))
			}
			for _, h := range heads {
				if strings.Contains(h, "UTC") {
					t.Errorf("%s: header %q names a time zone", name, h)
				}
			}
		}
	}
	for name, tables := range want {
		got := tableHeaders(pages[name])
		if fmt.Sprint(got) != fmt.Sprint(tables) {
			t.Errorf("%s: headers\n got %q\nwant %q", name, got, tables)
		}
	}
}

// TestPageTimes (decision 33): every absolute time of every page is a
// <time> with its RFC 3339 UTC value, which portal.js writes in the reader's
// zone; and no page says "assignment" where a person reads it.
func TestPageTimes(t *testing.T) {
	t.Parallel()
	s := pageFixture(t)
	pages := renderedPages(t, s)
	busy := s.kube.get("team-b", "held-back")
	pages["alice confirm"] = s.do(http.MethodGet, "/namespaces/team-b/assignments/held-back/release?uid="+string(busy.UID), "alice").Body.String()
	total := 0
	for name, page := range pages {
		total += checkTimes(t, name, mainContent(page))
		if text := textOf(mainContent(page)); strings.Contains(strings.ToLower(text), "assignment") && name != "alice /help" && name != "root /help" {
			t.Errorf("%s says assignment: %q", name, regexp.MustCompile(`(?i).{0,60}assignment.{0,60}`).FindString(text))
		}
	}
	for _, name := range []string{"alice /inventory", "alice /namespaces", "alice /billing", "root /admin/teams", "root /admin/teams/team-b",
		"root /admin/pools", "root /admin/approvals", "root /admin/fragmentation", "root /admin/namespaces", "root /admin/past"} {
		if !strings.Contains(pages[name], "<time datetime=") {
			t.Errorf("%s: no <time>", name)
		}
	}
	if total < 60 {
		t.Errorf("%d <time> on the pages", total)
	}
}

// TestSortControls (decision 33): PatternFly's sort control is on the
// sortable header alone (Usage on Admin > Reservations and From on its Past
// reservations, which sort by GET parameter); every other header of every
// page is plain.
func TestSortControls(t *testing.T) {
	t.Parallel()
	for name, page := range renderedPages(t, pageFixture(t)) {
		want := 0
		if name == "root /admin" || name == "root /admin/past" {
			want = 1
		}
		if n := strings.Count(page, "pf-v6-c-table__sort"); n != 2*want {
			t.Errorf("%s: %d sort classes, want the header and its indicator %d times", name, n, want)
		}
		for _, th := range regexp.MustCompile(`<th scope="col"[^>]*>`).FindAllString(page, -1) {
			if th != `<th scope="col">` && th != `<th scope="col" class="num">` && !strings.Contains(th, "pf-v6-c-table__sort") {
				t.Errorf("%s: a header styled apart: %s", name, th)
			}
		}
	}
}

// TestNamesDoNotWrap (decision 33): a row's name, and the names and sizes of
// the cells that hold one, never break one word per line.
func TestNamesDoNotWrap(t *testing.T) {
	t.Parallel()
	css, err := os.ReadFile("ui/static/portal.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{
		`.table tbody th[scope="row"], .table .num { white-space: nowrap; }`,
		// The notes under a name and the labels beside a figure still wrap.
		`.table tbody th[scope="row"] > :is(p, div, details), .table .num > :is(.label, .muted) { white-space: normal; }`,
	} {
		if !strings.Contains(string(css), rule) {
			t.Errorf("portal.css lacks %s", rule)
		}
	}
	pages := renderedPages(t, pageFixture(t))
	for name, cells := range map[string][]string{
		// The label goes under the name, and a name longer than the card
		// scrolls inside it.
		"root /admin/approvals": {`<div class="table-scroll">`,
			`<th scope="row"><span class="nowrap">team-b/wanted</span><div><span class="label label-blue">Lifetime requested</span></div></th>`,
			`<td class="nowrap">team-b</td>`},
		"root /admin/namespaces":    {`<td class="nowrap">team-b</td>`},
		"root /admin/teams":         {`<div class="nowrap">team-b</div>`},
		"root /admin/pools":         {`<span class="nowrap">20Gi</span>, <span class="nowrap">80Gi</span>`},
		"root /admin/fragmentation": {`<code class="nowrap">team-b/active</code>`},
		"alice /inventory":          {`<td class="nowrap">`},
	} {
		containsAll(t, name, pages[name], cells...)
	}
}

// timesMarked is s with each absolute time written as the pages write it, a
// <time> (localTime): a pinned sentence keeps its words and its time.
func timesMarked(s string) string {
	return textTime.ReplaceAllStringFunc(s, func(m string) string {
		at, err := parseTextTime(m)
		if err != nil {
			return m
		}
		return string(localTime(at))
	})
}

// TestWithLocalTimes: a sentence keeps its words, escaped, and each time in
// it, as the portal writes one or as RFC 3339, becomes a <time>.
func TestWithLocalTimes(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	stamp := string(localTime(at))
	stampSeconds := string(localTime(at.Add(5 * time.Second)))
	for _, tt := range []struct{ name, in, want string }{
		{name: "no time", in: "nothing <b>here</b>", want: "nothing &lt;b&gt;here&lt;/b&gt;"},
		{name: "portal format", in: "runs until 2026-01-02 03:04 UTC, <i>held</i>", want: "runs until " + stamp + ", &lt;i&gt;held&lt;/i&gt;"},
		{name: "with seconds", in: "as of 2026-01-02 03:04:05 UTC", want: "as of " + stampSeconds},
		{name: "rfc 3339", in: "expired at 2026-01-02T03:04:00Z and 2026-01-02 03:04 UTC", want: "expired at " + stamp + " and " + stamp},
		{name: "not a time", in: "2026-13-45 99:99 UTC", want: "2026-13-45 99:99 UTC"},
		{name: "a date", in: "from 2026-01-02 on", want: "from 2026-01-02 on"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := string(withLocalTimes(tt.in)); got != tt.want {
				t.Errorf("withLocalTimes(%q)\n got %q\nwant %q", tt.in, got, tt.want)
			}
		})
	}
	if stamp != `<time datetime="2026-01-02T03:04:00Z" title="2026-01-02 03:04 UTC">2 Jan 03:04 UTC</time>` {
		t.Errorf("localTime = %s", stamp)
	}
}
