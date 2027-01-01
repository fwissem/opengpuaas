package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// billingNow is the clock of the billing tests: 20 January 2026, so that
// 2026-01 is the current month.
var billingNow = time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)

// billed is the ended record of one reservation of gib GiB held in ns for
// team from start for hours, at perGB cost units per GB-hour (nil: unpriced).
func billed(uid, ns, team string, gib int64, start time.Time, hours int, perGB *billing.Weight) billing.Record {
	return billing.Record{
		UID: types.UID(uid), Namespace: ns, Name: "res-" + uid, Pool: "pool-a", Model: "A100", Memory: gib << 30,
		Intervals: []billing.Interval{{
			Attrs: billing.Attrs{Team: team, Organisation: "div-a", Level: "default", Kind: v1alpha1.KindTimed,
				Weights: billing.Weights{PerGBHour: perGB, From: start}},
			Start: start, End: start.Add(time.Duration(hours) * time.Hour), CloseReason: v1alpha1.UsageCloseReleased,
		}},
		EndReason: v1alpha1.UsageEndDeleted,
	}
}

// newBillingServer is an administrator's server at billingNow whose billing
// records are in memory: 20 GiB for an hour at 0.5 in team-a and in team-b,
// and 40 GiB for two hours, unpriced, in team-b-ml, a namespace of team-b
// that alice may not list (the namespace is gone; its record stays).
func newBillingServer(t *testing.T) (testServer, *billing.Memory) {
	t.Helper()
	s := newAdminServer(t)
	s.clk.Advance(billingNow.Sub(s.clk.Now()))
	mem := &billing.Memory{}
	s.srv.billing = mem
	half := billing.Weight(500_000)
	start := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	for _, r := range []billing.Record{
		billed("a1", "team-a", "team-a", 20, start, 1, &half),
		billed("b1", "team-b", "team-b", 20, start, 1, &half),
		billed("b2", "team-b-ml", "team-b", 40, start, 2, nil),
	} {
		if _, err := mem.Put(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	return s, mem
}

// billingJSON is a JSON report or export.
type billingJSON struct {
	Month       string           `json:"month"`
	GeneratedAt string           `json:"generatedAt"`
	Rows        []map[string]any `json:"rows"`
}

func decodeBilling(t *testing.T, body string) billingJSON {
	t.Helper()
	var out billingJSON
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	return out
}

// TestBillingTeamReportIsTheCallersOwn: a user gets the report of a team of
// their namespaces, with every namespace of that team, and 404 for any other
// team; an administrator gets any team.
func TestBillingTeamReportIsTheCallersOwn(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	rec := s.do("GET", "/api/v1/billing/2026-01/teams/team-b", "alice")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("alice, team-b: %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	got := decodeBilling(t, rec.Body.String())
	var namespaces []string
	for _, row := range got.Rows {
		namespaces = append(namespaces, fmt.Sprint(row["namespace"]))
		if row["team"] != "team-b" {
			t.Errorf("a row of another team: %v", row)
		}
	}
	if strings.Join(namespaces, ",") != "team-b,team-b-ml" {
		t.Errorf("namespaces %v, want team-b and the teammates' team-b-ml", namespaces)
	}
	for _, tc := range []struct{ user, path string }{
		{"alice", "/api/v1/billing/2026-01/teams/team-a"},
		{"alice", "/api/v1/billing/2026-01/teams/no-such-team"},
		{"alice", "/api/v1/billing/2026-01/teams/team-a/report.csv"},
		{"alice", "/api/v1/billing/2026-01/teams/team-a/intervals.json"},
		{"mallory", "/api/v1/billing/2026-01/teams/team-b"},
		{"alice", "/billing?team=team-a"},
		{"alice", "/api/v1/billing/2026-01/teams/" + url.PathEscape("not a label")},
	} {
		if rec := s.do("GET", tc.path, tc.user); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s as %s: %d, want 404", tc.path, tc.user, rec.Code)
		}
	}
	if rec := s.do("GET", "/api/v1/billing/2026-01/teams/team-a", "root"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"team-a"`) {
		t.Errorf("root, team-a: %d %s", rec.Code, rec.Body.String())
	}
}

// TestBillingOrganisationsAreAdminOnly: the organisations answer 404 to a
// user, and to everyone while the organisation key is off.
func TestBillingOrganisationsAreAdminOnly(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	const path = "/api/v1/billing/2026-01/organisations"
	if rec := s.do("GET", path, "root"); rec.Code != http.StatusNotFound {
		t.Errorf("root, key off: %d, want 404", rec.Code)
	}
	s.kube.mu.Lock()
	s.kube.params.Data[teams.ParamOrgLabel] = "opengpuaas.io/organisation"
	s.kube.mu.Unlock()
	if rec := s.do("GET", path, "alice"); rec.Code != http.StatusNotFound {
		t.Errorf("alice, key on: %d, want 404", rec.Code)
	}
	rec := s.do("GET", path, "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("root, key on: %d %s", rec.Code, rec.Body.String())
	}
	got := decodeBilling(t, rec.Body.String())
	if len(got.Rows) != 1 || got.Rows[0]["organisation"] != "div-a" || !strings.Contains(rec.Body.String(), `"gb_hours":120.000000`) {
		t.Errorf("organisations %s, want div-a with 20 + 20 + 80 GB-hours", rec.Body.String())
	}
}

// TestBillingIntervalExportIsLimitedToListableNamespaces: a user's interval
// export holds only the namespaces where they may list reservations; an
// administrator's holds every interval.
func TestBillingIntervalExportIsLimitedToListableNamespaces(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	lines := func(user, path string) []string {
		t.Helper()
		rec := s.do("GET", path, user)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s as %s: %d %s", path, user, rec.Code, rec.Body.String())
		}
		return strings.Split(strings.TrimSuffix(rec.Body.String(), "\r\n"), "\r\n")[1:]
	}
	alice := lines("alice", "/api/v1/billing/2026-01/teams/team-b/intervals.csv")
	if len(alice) != 1 || !strings.HasPrefix(alice[0], "2026-01,team-b,res-b1,b1,") {
		t.Errorf("alice's export %q, want team-b's interval only (not team-b-ml's)", alice)
	}
	if root := lines("root", "/api/v1/billing/2026-01/teams/team-b/intervals.csv"); len(root) != 2 {
		t.Errorf("root's export of team-b %q, want both namespaces", root)
	}
	if all := lines("root", "/api/v1/billing/2026-01/intervals.csv"); len(all) != 3 {
		t.Errorf("root's export of the month %q, want every interval", all)
	}
	for _, p := range []string{"/api/v1/billing/2026-01/intervals.csv", "/api/v1/billing/2026-01/intervals.json"} {
		if rec := s.do("GET", p, "alice"); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s as alice: %d, want 404", p, rec.Code)
		}
	}
	rec := s.do("GET", "/api/v1/billing/2026-01/teams/team-b/intervals.json", "alice")
	if got := decodeBilling(t, rec.Body.String()); len(got.Rows) != 1 || got.Rows[0]["namespace"] != "team-b" {
		t.Errorf("alice's JSON export %+v, want team-b's interval only", got.Rows)
	}
}

// TestBillingMonthValidation: a month that is not YYYY-MM, after the
// current one or before the retention is 404.
func TestBillingMonthValidation(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	code := func(month string) int {
		return s.do("GET", "/api/v1/billing/"+month+"/teams/team-b", "root").Code
	}
	for _, bad := range []string{"2026-1", "2026-13", "abcd-ef", "2026-02", "2027-01", "2024-11"} {
		if c := code(bad); c != http.StatusNotFound {
			t.Errorf("month %s: %d, want 404", bad, c)
		}
	}
	// 13 months of retention before 2026-01: from 2024-12.
	for _, good := range []string{"2026-01", "2025-06", "2024-12"} {
		if c := code(good); c != http.StatusOK {
			t.Errorf("month %s: %d, want 200", good, c)
		}
	}
	s.kube.mu.Lock()
	s.kube.params.Data[billing.ParamRetentionMonths] = "2"
	s.kube.mu.Unlock()
	if c := code("2025-10"); c != http.StatusNotFound {
		t.Errorf("month 2025-10 with 2 months of retention: %d, want 404", c)
	}
	if c := code("2025-11"); c != http.StatusOK {
		t.Errorf("month 2025-11 with 2 months of retention: %d, want 200", c)
	}
	for _, p := range []string{"/billing?month=2026-02", "/billing?month=x", "/admin/usage?month=2025-10"} {
		if rec := s.do("GET", p, "root"); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", p, rec.Code)
		}
	}
}

// TestBillingCSVHeaderAndFormulaGuard: the CSV files are RFC 4180 with a
// header row, no BOM, CRLF, as an attachment; a text cell that a spreadsheet
// would read as a formula is prefixed with a quote.
func TestBillingCSVHeaderAndFormulaGuard(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	r := billed("b3", "team-b", "team-b", 10, time.Date(2026, 1, 11, 0, 0, 0, 0, time.UTC), 1, nil)
	r.Model = "=HYPERLINK(\"http://x\")"
	if _, err := mem.Put(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	rec := s.do("GET", "/api/v1/billing/2026-01/teams/team-b/intervals.csv", "alice")
	h := rec.Header()
	if rec.Code != http.StatusOK || h.Get("Content-Type") != "text/csv; charset=utf-8" ||
		h.Get("Content-Disposition") != `attachment; filename="opengpuaas-billing-2026-01-team-b-intervals.csv"` {
		t.Fatalf("export: %d %v", rec.Code, h)
	}
	body := rec.Body.String()
	const header = "month,namespace,reservation,reservation_uid,pool,model,kind,level,team,start,end,hours,memory_bytes,cards," +
		"gb_hours,card_hours,cost_per_gb_hour,cost_per_card_hour,price_from,cost_units,used_gpu_hours,close_reason,end_reason,estimated,node," +
		"flag,recorded_hours,possible_hours\r\n"
	if !strings.HasPrefix(body, header) {
		t.Errorf("the export starts %q, want the header %q (no BOM)", body[:min(len(body), 200)], header)
	}
	if !strings.Contains(body, `"'=HYPERLINK(""http://x"")"`) {
		t.Errorf("the model is not guarded against a formula:\n%s", body)
	}
	rec = s.do("GET", "/api/v1/billing/2026-01/teams/team-b/report.csv", "alice")
	if rec.Code != http.StatusOK ||
		!strings.HasPrefix(rec.Body.String(), "month,team,namespace,pool,model,kind,level,gb_hours,card_hours,cost_units,unpriced_gb_hours,used_gpu_hours,used_measured,not_charged_gb_hours,not_charged_card_hours\r\n") ||
		rec.Header().Get("Content-Disposition") != `attachment; filename="opengpuaas-billing-2026-01-team-b-report.csv"` {
		t.Errorf("report: %d %v\n%s", rec.Code, rec.Header(), rec.Body.String())
	}
}

// TestBillingJSONShape: {"month", "generatedAt", "rows"}, numbers with 6
// decimals, an unpriced cost null, never 0.
func TestBillingJSONShape(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	rec := s.do("GET", "/api/v1/billing/2026-01/teams/team-b/report.json", "alice")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Disposition") != `attachment; filename="opengpuaas-billing-2026-01-team-b-report.json"` {
		t.Fatalf("report.json: %d %v", rec.Code, rec.Header())
	}
	if !strings.HasPrefix(rec.Body.String(), `{"month":"2026-01","generatedAt":"2026-01-20T00:00:00Z","rows":[`) {
		t.Errorf("shape: %s", rec.Body.String())
	}
	got := decodeBilling(t, rec.Body.String())
	if len(got.Rows) != 2 {
		t.Fatalf("rows %+v", got.Rows)
	}
	if got.Rows[0]["namespace"] != "team-b" || !strings.Contains(rec.Body.String(), `"gb_hours":20.000000`) {
		t.Errorf("rows %s, want team-b first with 20.000000 GB-hours", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"cost_units":10.000000`) || got.Rows[1]["cost_units"] != nil ||
		!strings.Contains(rec.Body.String(), `"unpriced_gb_hours":80.000000`) {
		t.Errorf("costs: %s", rec.Body.String())
	}
}

// TestBillingNoOrganisationColumnWithoutTheKey: the files carry the
// organisation for an administrator while the key is set, never otherwise.
func TestBillingNoOrganisationColumnWithoutTheKey(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	header := func(user string) string {
		t.Helper()
		body := s.do("GET", "/api/v1/billing/2026-01/teams/team-b/report.csv", user).Body.String()
		h, _, _ := strings.Cut(body, "\r\n")
		return h
	}
	if h := header("root"); strings.Contains(h, "organisation") {
		t.Errorf("key off, root: %q", h)
	}
	s.kube.mu.Lock()
	s.kube.params.Data[teams.ParamOrgLabel] = "opengpuaas.io/organisation"
	s.kube.mu.Unlock()
	if h := header("root"); !strings.Contains(h, ",organisation,") {
		t.Errorf("key on, root: %q, want the organisation", h)
	}
	if h := header("alice"); strings.Contains(h, "organisation") {
		t.Errorf("key on, alice: %q, want no organisation", h)
	}
	if body := s.do("GET", "/billing", "alice").Body.String(); strings.Contains(body, "div-a") {
		t.Error("alice's page shows an organisation")
	}
	// Decision 42: the Admin page says that organisations are on or off.
	if body := s.do("GET", "/admin/usage", "root").Body.String(); !strings.Contains(body, "Monthly reservations and costs by team and organisation from billing records.") || strings.Contains(body, "Organisations are off") {
		t.Error("the Admin page with the key set does not speak of organisations")
	}
	s.kube.mu.Lock()
	delete(s.kube.params.Data, teams.ParamOrgLabel)
	s.kube.mu.Unlock()
	if body := s.do("GET", "/admin/usage", "root").Body.String(); !strings.Contains(body, "Monthly reservations and costs by team from billing records.") || strings.Count(body, "Organisations are off (no organisation label key is set).") != 1 || strings.Contains(body, "team and organisation") {
		t.Errorf("the Admin page with the key off promises organisations:\n%s", textOf(mainContent(body)))
	}
}

// TestBillingPageCapsTheTable: the table shows 200 rows and says how many
// more the export holds; the total counts them all.
func TestBillingPageCapsTheTable(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	half := billing.Weight(500_000)
	for i := range 205 {
		r := billed(fmt.Sprintf("n%03d", i), fmt.Sprintf("ns-%03d", i), "team-b", 1, time.Date(2026, 1, 12, 0, 0, 0, 0, time.UTC), 1, &half)
		if _, err := mem.Put(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	rec := s.do("GET", "/billing?team=team-b&group=namespace", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("page: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// 207 namespace rows in all: the 205, team-b and team-b-ml; the first 200
	// in order are ns-000 to ns-199.
	if n := strings.Count(body, `<th scope="row">ns-`); n != 200 || strings.Contains(body, "ns-200") {
		t.Errorf("%d rows of ns-*, want ns-000 to ns-199", n)
	}
	if !strings.Contains(body, "Showing 200 of 207 rows.") || !strings.Contains(body, "Export for all rows.") {
		t.Errorf("no cap line:\n%s", body)
	}
	// Above the table, not under 200 rows (decision 42).
	if strings.Index(body, "Showing 200 of 207 rows.") > strings.Index(body, `<table class="table table-compact">`) {
		t.Error("the cap line sits under the table")
	}
	// The total: 20 + 80 + 205 GB-hours, every row.
	if !strings.Contains(body, "305.000000") {
		t.Error("the total does not count every row")
	}
}

// TestBillingExportCapIs413: a file holds at most 50 000 rows.
func TestBillingExportCapIs413(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	start := time.Date(2026, 1, 13, 0, 0, 0, 0, time.UTC)
	for i := range billingExportCap {
		if _, err := mem.Put(t.Context(), billed(fmt.Sprintf("x%05d", i), "team-c", "team-c", 1, start, 1, nil)); err != nil {
			t.Fatal(err)
		}
	}
	rec := s.do("GET", "/api/v1/billing/2026-01/intervals.csv", "root")
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "narrow it to one team") {
		t.Errorf("50 003 rows: %d %s, want 413", rec.Code, rec.Body.String())
	}
	if rec := s.do("GET", "/api/v1/billing/2026-01/teams/team-b/intervals.csv", "root"); rec.Code != http.StatusOK {
		t.Errorf("one team: %d, want 200", rec.Code)
	}
}

// TestBillingPages: the user's page shows the team's figures, an unpriced
// row as unpriced, a teammate's namespace as figures only, the exports; the
// navigation has Billing for everyone and Admin only for administrators.
func TestBillingPages(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	rec := s.do("GET", "/billing", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("/billing: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`href="/billing" aria-current="page"`, "team-b-ml", "Figures only", ">unpriced<", "not measured",
		// Decision 42: alice has two teams to choose from; the exports are told apart.
		"You see the figures of your teams only.",
		"The team report gives the month's totals per namespace, pool and kind.",
		"/api/v1/billing/2026-01/teams/team-b/intervals.csv", "/api/v1/billing/2026-01/teams/team-b/report.json",
		`<option value="team-c"`, timesMarked("Running month, as of 2026-01-20 00:00 UTC"), "80.000000 GB-hours have no price yet",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("alice's page lacks %q", want)
		}
	}
	if strings.Contains(body, `href="/admin"`) || strings.Contains(body, "team-a") {
		t.Error("alice's page shows the Admin link or another team")
	}
	if body := s.do("GET", "/billing?month=2025-12", "alice").Body.String(); !strings.Contains(body, "Month closed") {
		t.Error("a past month is not marked closed")
	}
	rec = s.do("GET", "/admin/usage", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("/admin/usage: %d %s", rec.Code, rec.Body.String())
	}
	body = rec.Body.String()
	for _, want := range []string{`<th scope="row">team-a</th>`, `<th scope="row">team-b</th>`, "/api/v1/billing/2026-01/intervals.csv"} {
		if !strings.Contains(body, want) {
			t.Errorf("the admin page lacks %q", want)
		}
	}
	if body := s.do("GET", "/billing", "root").Body.String(); !strings.Contains(body, `href="/admin/usage?month=2026-01"`) {
		t.Error("an administrator's /billing does not lead to every team's report")
	}
	if rec := s.do("GET", "/admin/usage", "alice"); rec.Code != http.StatusNotFound {
		t.Errorf("/admin/usage as alice: %d, want 404", rec.Code)
	}
}

// TestAdminPoolsPricingEditor: an entry is added at midnight UTC of a later
// day only, with a valid cost; only an entry not yet effective is removed;
// each write leaves the rest of the spec and adds a trail entry.
func TestAdminPoolsPricingEditor(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.clk.Advance(billingNow.Sub(s.clk.Now()))
	applied := v1alpha1.PriceWeight{From: metav1.NewTime(time.Date(2025, 7, 1, 0, 0, 0, 0, time.UTC)), CostPerGBHour: "0.4"}
	s.kube.mu.Lock()
	s.kube.gpuPools[0].Spec.DisplayName = "Big"
	s.kube.gpuPools[0].Spec.Pricing = []v1alpha1.PriceWeight{applied}
	s.kube.gpuPools[0].Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{PriceWeight: applied, EffectiveFrom: applied.From}}
	s.kube.mu.Unlock()
	post := func(kv ...string) int {
		t.Helper()
		rv := s.kube.pool("pool-a").ResourceVersion
		return s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(rv, kv...), true).Code
	}
	for _, tc := range [][]string{
		{"action", "add-price", "priceFrom", "2026-01-20", "costPerGBHour", "0.5"},
		{"action", "add-price", "priceFrom", "2025-12-31", "costPerGBHour", "0.5"},
		{"action", "add-price", "priceFrom", "2026-01-21"},
		{"action", "add-price", "priceFrom", "2026-01-21", "costPerGBHour", "1e3"},
		{"action", "add-price", "priceFrom", "21/01/2026", "costPerGBHour", "0.5"},
		{"action", "remove-price", "removePriceFrom", "2025-07-01T00:00:00Z"},
	} {
		if code := post(tc...); code != http.StatusUnprocessableEntity {
			t.Errorf("%v: %d, want 422", tc, code)
		}
	}
	if got := s.kube.pool("pool-a"); len(got.Spec.Pricing) != 1 || len(trailOf(got)) != 0 {
		t.Fatalf("a refusal wrote: %+v", got.Spec.Pricing)
	}

	if code := post("action", "add-price", "priceFrom", "2026-01-21", "costPerGBHour", "0.5"); code != http.StatusSeeOther {
		t.Fatalf("add: %d", code)
	}
	got := s.kube.pool("pool-a")
	if len(got.Spec.Pricing) != 2 || !got.Spec.Pricing[1].From.Equal(&metav1.Time{Time: time.Date(2026, 1, 21, 0, 0, 0, 0, time.UTC)}) ||
		got.Spec.Pricing[1].CostPerGBHour != "0.5" || got.Spec.Pricing[1].CostPerCardHour != "" || got.Spec.DisplayName != "Big" || !got.Spec.SwitchedOn(false) {
		t.Fatalf("after the add: %+v", got.Spec)
	}
	if tr := trailOf(got); len(tr) != 1 || tr[0].What != "Pool SIM-A 80 GB: pricing: from 2026-01-21, 0.5 per GB-hour" {
		t.Errorf("trail %+v", tr)
	}

	// The Remove button is named by its own text, the row's time and the pool's heading: every id it names exists.
	page := s.do("GET", "/admin/pools", "root").Body.String()
	labelled := regexp.MustCompile(`aria-labelledby="([^"]+)">Remove<`).FindStringSubmatch(page)
	if labelled == nil {
		t.Fatal("no Remove button with aria-labelledby on the pools page")
	}
	if ids := strings.Fields(labelled[1]); len(ids) != 3 {
		t.Errorf("aria-labelledby %q, want the button, the row time and the pool heading", labelled[1])
	} else {
		for _, id := range ids {
			if !strings.Contains(page, `id="`+id+`"`) {
				t.Errorf("aria-labelledby names %q, which no element has", id)
			}
		}
	}

	if code := removePlanned(t, s, "pool-a", time.Date(2026, 1, 21, 0, 0, 0, 0, time.UTC)).Code; code != http.StatusSeeOther {
		t.Fatalf("remove: %d", code)
	}
	got = s.kube.pool("pool-a")
	if len(got.Spec.Pricing) != 1 || !got.Spec.Pricing[0].From.Equal(&applied.From) {
		t.Errorf("after the removal: %+v", got.Spec.Pricing)
	}
	if tr := trailOf(got); len(tr) != 2 || tr[1].What != "Pool SIM-A 80 GB: pricing: entry from 2026-01-21 removed" {
		t.Errorf("trail %+v", tr)
	}

	body := s.do("GET", "/admin/pools", "root").Body.String()
	for _, want := range []string{"Price weights of", "Applied, in force", "2025-07-01T00:00:00Z", `name="priceFrom"`, `min="2026-01-21"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the pools page lacks %q", want)
		}
	}
}

// TestAdminSettingsShowsTheRetention: one read-only line with its commands.
func TestAdminSettingsShowsTheRetention(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	body := s.do("GET", "/admin/settings", "root").Body.String()
	for _, want := range []string{
		"Billing records are kept 13 months after they end",
		`oc patch opengpuaas cluster --type merge -p &#39;{&#34;spec&#34;:{&#34;billing&#34;:{&#34;retentionMonths&#34;:13}}}&#39;`,
		`billingRetentionMonths: &#34;13&#34;`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the settings page lacks %q", want)
		}
	}
}

// rowCount is the number of rows of the team-b JSON report of month, as root.
func rowCount(t *testing.T, s testServer, month string) int {
	t.Helper()
	rec := s.do("GET", "/api/v1/billing/"+month+"/teams/team-b", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("report %s: %d %s", month, rec.Code, rec.Body.String())
	}
	return len(decodeBilling(t, rec.Body.String()).Rows)
}

// TestBillingCacheExpiry: a month's records are reused 60 s while it is the
// current month and 10 minutes once past; the TTL is that of the month when
// the records were read, so the current month read just before its end is
// read again a minute later, not reused as a closed month.
func TestBillingCacheExpiry(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	put := func(uid, ns string, start time.Time) {
		t.Helper()
		if _, err := mem.Put(t.Context(), billed(uid, ns, "team-b", 1, start, 1, nil)); err != nil {
			t.Fatal(err)
		}
	}
	jan := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	dec := time.Date(2025, 12, 15, 0, 0, 0, 0, time.UTC)

	// The current month: 60 s.
	if n := rowCount(t, s, "2026-01"); n != 2 {
		t.Fatalf("rows %d, want 2", n)
	}
	put("c1", "team-b-c1", jan)
	if n := rowCount(t, s, "2026-01"); n != 2 {
		t.Errorf("within 60 s: %d rows, want the cached 2", n)
	}
	s.clk.Advance(61 * time.Second)
	if n := rowCount(t, s, "2026-01"); n != 3 {
		t.Errorf("after 60 s: %d rows, want 3 read again", n)
	}

	// A past month: 10 minutes.
	if n := rowCount(t, s, "2025-12"); n != 0 {
		t.Fatalf("2025-12: %d rows, want 0", n)
	}
	put("d1", "team-b-d1", dec)
	s.clk.Advance(61 * time.Second)
	if n := rowCount(t, s, "2025-12"); n != 0 {
		t.Errorf("a past month after 61 s: %d rows, want the cached 0", n)
	}
	s.clk.Advance(10 * time.Minute)
	if n := rowCount(t, s, "2025-12"); n != 1 {
		t.Errorf("a past month after 10 minutes: %d rows, want 1 read again", n)
	}

	// Read in its last minute, read again a minute later.
	s.clk.Advance(time.Date(2026, 1, 31, 23, 59, 30, 0, time.UTC).Sub(s.clk.Now()))
	before := rowCount(t, s, "2026-01")
	put("c2", "team-b-c2", jan)
	s.clk.Advance(70 * time.Second) // 2026-02-01 00:00:40: 2026-01 is a past month now
	if n := rowCount(t, s, "2026-01"); n != before+1 {
		t.Errorf("2026-01 read in its last minute: %d rows a minute later, want %d (not reused as a closed month)", n, before+1)
	}
}

// TestBillingFiguresComputedOncePerRecords (F11): while a month's records
// are cached, the report and the exports compute that month's figures and
// rows once, not on every request: the allocations of a request do not grow
// with the records of the month (20,000 here, of another team). Not
// parallel: it reads the process's allocation counter.
func TestBillingFiguresComputedOncePerRecords(t *testing.T) {
	s, mem := newBillingServer(t)
	start := time.Date(2026, 1, 12, 0, 0, 0, 0, time.UTC)
	half := billing.Weight(500_000)
	const n = 20_000
	for i := range n {
		if _, err := mem.Put(t.Context(), billed(fmt.Sprint("x", i), "team-a", "team-a", 20, start, 1, &half)); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"/billing?month=2026-01", "/billing?month=2026-01&group=pool",
		"/api/v1/billing/2026-01/teams/team-b/report.json", "/api/v1/billing/2026-01/teams/team-b/intervals.csv"} {
		code := 0
		allocs := testing.AllocsPerRun(3, func() { code = s.do("GET", path, "alice").Code })
		if code != http.StatusOK {
			t.Fatalf("%s: %d", path, code)
		}
		if allocs > n/2 {
			t.Errorf("%s: %.0f allocations a request with %d records cached, want under %d", path, allocs, n, n/2)
		}
	}
}

// TestBillingGeneratedAtIsTheComputationTime: figures reused from the cache
// say when they were computed, not when the request came.
func TestBillingGeneratedAtIsTheComputationTime(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	path := "/api/v1/billing/2026-01/teams/team-b/report.json"
	first := decodeBilling(t, s.do("GET", path, "alice").Body.String()).GeneratedAt
	s.clk.Advance(30 * time.Second)
	if got := decodeBilling(t, s.do("GET", path, "alice").Body.String()).GeneratedAt; got != first {
		t.Errorf("generatedAt of cached figures %s, want the computation's %s", got, first)
	}
	s.clk.Advance(31 * time.Second) // the records expire: computed again
	if got := decodeBilling(t, s.do("GET", path, "alice").Body.String()).GeneratedAt; got == first {
		t.Errorf("generatedAt after the records expired is still %s", got)
	}
	// A month without records is computed once too.
	empty := "/api/v1/billing/2025-12/teams/team-b/report.json"
	first = decodeBilling(t, s.do("GET", empty, "alice").Body.String()).GeneratedAt
	s.clk.Advance(30 * time.Second)
	if got := decodeBilling(t, s.do("GET", empty, "alice").Body.String()).GeneratedAt; got != first {
		t.Errorf("generatedAt of an empty month's cached figures %s, want the computation's %s", got, first)
	}
}

// TestBillingReadsAreRateLimited (F11): past BillingReadRateLimit billing
// requests in a minute, an identity gets 429, another identity does not, and
// the limit refills.
func TestBillingReadsAreRateLimited(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	for i := range BillingReadRateLimit {
		if rec := s.do("GET", "/api/v1/billing/2026-01/teams/team-b/report.json", "alice"); rec.Code != http.StatusOK {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
	if rec := s.do("GET", "/billing", "alice"); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("request %d: %d, want 429 with Retry-After", BillingReadRateLimit+1, rec.Code)
	}
	if rec := s.do("GET", "/billing", "root"); rec.Code != http.StatusOK {
		t.Errorf("another identity: %d", rec.Code)
	}
	s.clk.Advance(time.Minute)
	if rec := s.do("GET", "/billing", "alice"); rec.Code != http.StatusOK {
		t.Errorf("a minute later: %d", rec.Code)
	}
}

// TestBillingCacheIsolation: records an administrator's request cached serve
// a user only through the user's own checks: their team's listable rows, no
// organisation column, 404 for another team.
func TestBillingCacheIsolation(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	s.kube.mu.Lock()
	s.kube.params.Data[teams.ParamOrgLabel] = "opengpuaas.io/organisation"
	s.kube.mu.Unlock()
	if rec := s.do("GET", "/api/v1/billing/2026-01/intervals.csv", "root"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), ",organisation,") {
		t.Fatalf("root's export: %d %s", rec.Code, rec.Body.String())
	}
	rec := s.do("GET", "/api/v1/billing/2026-01/teams/team-b/intervals.csv", "alice")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, "organisation") || strings.Contains(body, "div-a") ||
		strings.Contains(body, "team-a") || strings.Contains(body, "team-b-ml") || strings.Count(body, "\r\n") != 2 {
		t.Errorf("alice's export from the cache: %d\n%s", rec.Code, body)
	}
	if rec := s.do("GET", "/api/v1/billing/2026-01/teams/team-a/report.json", "alice"); rec.Code != http.StatusNotFound {
		t.Errorf("alice, team-a, from the cache: %d, want 404", rec.Code)
	}
}

// failingStore fails every list.
type failingStore struct{ billing.Memory }

func (*failingStore) Get(context.Context, types.UID) (billing.Record, bool, error) {
	return billing.Record{}, false, errors.New("store down")
}

func (*failingStore) List(context.Context, billing.Query) ([]billing.Record, error) {
	return nil, errors.New("store down")
}

// TestBillingPageChecksBeforeReading: another team is 404, and a user without
// a team gets the page saying so, before any read of the records.
func TestBillingPageChecksBeforeReading(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	s.srv.billing = &failingStore{}
	if rec := s.do("GET", "/billing?team=team-a", "alice"); rec.Code != http.StatusNotFound {
		t.Errorf("alice, team-a: %d, want 404 before any read", rec.Code)
	}
	if rec := s.do("GET", "/billing", "mallory"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<h2 class="pf-v6-c-empty-state__title-text">No team of yours</h2>`) ||
		!strings.Contains(rec.Body.String(), `<a class="btn btn-primary" href="/help">Read how to get GPU access</a>`) {
		t.Errorf("mallory: %d, want the empty state of the page without a team", rec.Code)
	}
	if rec := s.do("GET", "/billing", "alice"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("alice, her team, store down: %d, want 503", rec.Code)
	}
}

// TestBillingEmptyMonth (decision 34): a month without a line is an empty
// state titled with the old sentence; a team's report offers to reserve a
// GPU, the Admin report no action.
func TestBillingEmptyMonth(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	const title = `<h3 class="pf-v6-c-empty-state__title-text">Nothing reserved this month.</h3>`
	const reserve = `<a class="btn btn-primary" href="/assign">Reserve a GPU</a>`
	body := s.do("GET", "/billing?month=2025-12", "alice").Body.String()
	wantInOrder(t, "alice's empty month", body, `<section class="card" id="report">`, title,
		`<p>Pick another month above, or reserve a GPU.</p>`, reserve, `<section class="card" id="export">`)
	body = s.do("GET", "/admin/usage?month=2025-12", "root").Body.String()
	wantInOrder(t, "the Admin report's empty month", body, title, `<p>Pick another month above, or reserve a GPU.</p>`)
	if strings.Contains(body, reserve) {
		t.Error("the Admin report's empty month offers to reserve a GPU")
	}
}

// TestBillingAdminNeverHasNoTeam: an administrator on /billing in a month
// without records gets the empty report, not "No team of yours"; the Admin
// view's page carries the Admin tabs, its Billing tab current.
func TestBillingAdminNeverHasNoTeam(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	body := s.do("GET", "/billing?month=2025-12", "root").Body.String()
	if strings.Contains(body, "No team of yours") || !strings.Contains(body, "Nothing reserved this month.") {
		t.Errorf("root, an empty month:\n%s", body)
	}
	body = s.do("GET", "/admin/usage", "root").Body.String()
	if !strings.Contains(body, `<a href="/admin/usage" aria-current="page" class="pf-v6-c-nav__link pf-m-current">`) {
		t.Error("/admin/usage does not show its Administration entry as current")
	}
}

// TestBillingExportRefusesAPartialFile: an access review that fails makes the
// user's interval export 503, never a file without that namespace.
func TestBillingExportRefusesAPartialFile(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	if rec := s.do("GET", "/billing?group=pool", "alice"); rec.Code != http.StatusOK { // caches the listing
		t.Fatalf("page: %d", rec.Code)
	}
	s.sar.mu.Lock()
	s.sar.failNamespaces = []string{"team-c"}
	s.sar.mu.Unlock()
	if rec := s.do("GET", "/api/v1/billing/2026-01/teams/team-b/intervals.csv", "alice"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a failed review: %d, want 503", rec.Code)
	}
}

// TestAdminPoolsCardWeightOnSlicedPool: a card-hour weight on a Sliced pool
// (set with oc) is shown, marked as not applying to sliced hours.
func TestAdminPoolsCardWeightOnSlicedPool(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	w := v1alpha1.PriceWeight{From: metav1.NewTime(time.Date(2025, 7, 1, 0, 0, 0, 0, time.UTC)), CostPerCardHour: "6"}
	s.kube.mu.Lock()
	s.kube.gpuPools[0].Spec.Pricing = []v1alpha1.PriceWeight{w}
	s.kube.gpuPools[0].Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{PriceWeight: w, EffectiveFrom: w.From}}
	s.kube.mu.Unlock()
	body := s.do("GET", "/admin/pools", "root").Body.String()
	for _, want := range []string{"6 cost units per card-hour: does not apply to sliced hours", "card-hour weight: does not apply to sliced hours"} {
		if !strings.Contains(body, want) {
			t.Errorf("the pools page lacks %q", want)
		}
	}
}

// Decision 42: a Pool row carries the pool's display name, and the total and
// the "As of" time come from the same computation as the rows, however the
// derived figures were cached before.
func TestBillingPoolTitlesAndTotalFromOneRead(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	body := s.do("GET", "/billing?group=pool", "alice").Body.String()
	if !strings.Contains(body, `<th scope="row">SIM-A 80`+nb+`GB</th>`) || strings.Contains(body, `<th scope="row">pool-a</th>`) {
		t.Errorf("the pool row is not the display name:\n%s", textOf(mainContent(body)))
	}
	s.do("GET", "/billing?group=namespace", "alice") // the rows and the team total, computed now
	s.clk.Advance(30 * time.Second)                  // within the records' TTL: the open intervals grew
	body = s.do("GET", "/billing?group=kind", "alice").Body.String()
	tbody := regexp.MustCompile(`(?s)<tbody>.*?</tbody>`).FindString(body)
	rows := regexp.MustCompile(`(?s)<tr><th scope="row">.*?</th><td class="num">([0-9.]+)</td>`).FindAllStringSubmatch(tbody, -1)
	total := regexp.MustCompile(`<tfoot><tr><th scope="row">Total, team team-b</th><td class="num">([0-9.]+)</td>`).FindStringSubmatch(body)
	if len(rows) == 0 || total == nil {
		t.Fatalf("no rows or no total:\n%s", textOf(mainContent(body)))
	}
	sum := new(big.Rat)
	for _, r := range rows {
		v, _ := new(big.Rat).SetString(r[1])
		sum.Add(sum, v)
	}
	got, _ := new(big.Rat).SetString(total[1])
	// Each row is rounded to 6 decimals: the sum can differ from the rounded
	// total by half a unit per row.
	if diff := new(big.Rat).Sub(sum, got); diff.Abs(diff).Cmp(big.NewRat(int64(len(rows)), 2_000_000)) > 0 {
		t.Errorf("the total %s is not the sum of the rows %s", total[1], sum.FloatString(6))
	}
	if asOf := "as of " + string(localTime(s.clk.Now())); !strings.Contains(body, asOf) {
		t.Errorf("the page is not as of the rows' computation:\n%s", textOf(mainContent(body)))
	}
}

// TestBillingCardHoursOnlyForWholeCards (lab finding F10): card-hours count
// the cards of a whole-card reservation; a slice, even one the size of a
// whole card, counts in GB-hours only, so its card-hours cell reads "none",
// never "0.000000", and the legend says so.
func TestBillingCardHoursOnlyForWholeCards(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	start := time.Date(2026, 1, 11, 0, 0, 0, 0, time.UTC)
	whole := billed("w1", "team-b", "team-b", 80, start, 1, nil)
	whole.Pool, whole.Cards = "pool-b", 1
	whole.Intervals[0].End = start.Add(90 * time.Minute)
	if _, err := mem.Put(t.Context(), whole); err != nil {
		t.Fatal(err)
	}
	body := s.do("GET", "/billing?group=pool", "alice").Body.String()
	cells := regexp.MustCompile(`<tr><th scope="row">([^<]*)</th><td class="num">[0-9.]+</td><td class="num">(.*?)</td>`).FindAllStringSubmatch(body, -1)
	got := map[string]string{}
	for _, c := range cells {
		got[c[1]] = c[2]
	}
	none := `<span class="muted">none</span>`
	if got["SIM-A 80"+nb+"GB"] != none || got["Total, team team-b"] != "1.500000" {
		t.Errorf("card-hours cells %q, want %s for the sliced pool and 1.500000 in the total", got, none)
	}
	if strings.Contains(body, `<td class="num">0.000000</td>`) {
		t.Error("a zero figure reads 0.000000")
	}
	// F9 wording B7, review M2: the pages call a card-sized slice "1 whole
	// card", so the legend names the pool, not the reservation.
	if want := "Reservations in a whole-card pool also count in card-hours; a slice the size of a card counts in GB-hours only."; !strings.Contains(body, want) {
		t.Errorf("the legend lacks %q", want)
	}
}

// TestBillingUnknownTeamIs404ForTheAdministratorToo (C3-13, decision 60): a
// team that does not exist and has no record in the month is 404 for an
// administrator, as for a user; a team that exists but used nothing still
// gets its empty report.
func TestBillingUnknownTeamIs404ForTheAdministratorToo(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	for _, path := range []string{
		"/api/v1/billing/2026-01/teams/nope",
		"/api/v1/billing/2026-01/teams/nope/report.csv",
		"/api/v1/billing/2026-01/teams/nope/intervals.csv",
	} {
		for _, user := range []string{"root", "alice"} {
			if rec := s.do("GET", path, user); rec.Code != http.StatusNotFound {
				t.Errorf("GET %s as %s: %d, want 404", path, user, rec.Code)
			}
		}
	}
	if rec := s.do("GET", "/api/v1/billing/2026-01/teams/team-c/report.csv", "root"); rec.Code != http.StatusOK {
		t.Errorf("root, team-c (exists, used nothing): %d, want 200", rec.Code)
	}
}

// TestBillingDeletedTeamKeepsItsReportInOtherMonths: a team no longer in the
// cluster that has rows in one month gets an empty report, not a 404, for
// another month, so an export walking its months meets no 404.
func TestBillingDeletedTeamKeepsItsReportInOtherMonths(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	dec := time.Date(2025, 12, 10, 0, 0, 0, 0, time.UTC)
	if _, err := mem.Put(t.Context(), billed("o1", "old-ns", "old-team", 20, dec, 1, nil)); err != nil {
		t.Fatal(err)
	}
	if rec := s.do("GET", "/api/v1/billing/2026-01/teams/old-team/report.csv", "root"); rec.Code != http.StatusOK {
		t.Errorf("root, deleted team with rows in 2025-12: %d, want 200", rec.Code)
	}
	if rec := s.do("GET", "/api/v1/billing/2026-01/teams/nope/report.csv", "root"); rec.Code != http.StatusNotFound {
		t.Errorf("root, team with no row anywhere: %d, want 404", rec.Code)
	}
}

// TestReleasedPageLeaksNothingAcrossNamespaces: a well-formed uid on a
// namespace the user has no right in, or one that does not exist, gets the
// very 404 page of a request with none.
func TestReleasedPageLeaksNothingAcrossNamespaces(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	idleAssignment(s, "team-a", "gpu-x")
	uid := "00000000-0000-4000-8000-000000000999"
	for _, ns := range []string{"team-a", "no-such-ns"} {
		path := "/namespaces/" + ns + "/assignments/gpu-x/release"
		with := s.do("GET", path+"?uid="+uid, "alice")
		without := s.do("GET", path, "alice")
		if !isNotFoundPage(with) || with.Body.String() != without.Body.String() {
			t.Errorf("%s: a uid changes the 404 (%d vs %d)", ns, with.Code, without.Code)
		}
		post := s.postForm(t, path, "alice", url.Values{fieldUID: {uid}}, true)
		if (post.Code != http.StatusNotFound && post.Code != http.StatusForbidden) || strings.Contains(post.Body.String(), "already released") {
			t.Errorf("%s: POST with a uid: %d", ns, post.Code)
		}
	}
}
