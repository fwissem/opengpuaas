package portal

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/internal/billing"
)

// TestBillingMoney: hours priced in a currency are not shown as unpriced, and
// every file has the currency and the amount at its end: when it holds any,
// or when the site has a currency. Another team's amounts stay a 404.
func TestBillingMoney(t *testing.T) {
	t.Parallel()
	files := []string{"/teams/team-b/report.csv", "/teams/team-b/intervals.csv", "/intervals.csv"}
	// header is the first line of a file, without the administrators' columns.
	header := func(s testServer, file string) string {
		t.Helper()
		rec := s.do("GET", "/api/v1/billing/2026-01"+file, "root")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", file, rec.Code)
		}
		line, _, _ := strings.Cut(rec.Body.String(), "\r\n")
		return strings.TrimSuffix(line, ",level_factor,discount_percent,discount_from")
	}

	s, _ := newBillingServer(t)
	for _, f := range files {
		if h := header(s, f); strings.Contains(h, "currency") {
			t.Errorf("no currency anywhere, %s: %s", f, h)
		}
	}
	s, _ = newBillingServer(t)
	s.kube.params.Data[billing.ParamCurrency] = "EUR"
	for _, f := range files {
		if h := header(s, f); !strings.HasSuffix(h, ",currency,amount") {
			t.Errorf("a site with a currency, %s: %s", f, h)
		}
	}

	s, mem := newBillingServer(t)
	tenth := billing.Weight(100_000)
	r := billed("m1", "team-b", "team-b", 20, time.Date(2026, 1, 11, 0, 0, 0, 0, time.UTC), 1, &tenth)
	r.Intervals[0].Weights.Currency = "EUR"
	if _, err := mem.Put(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if h := header(s, f); !strings.HasSuffix(h, ",currency,amount") {
			t.Errorf("a file with an amount, %s: %s", f, h)
		}
	}
	got := decodeBilling(t, s.do("GET", "/api/v1/billing/2026-01/teams/team-b", "alice").Body.String())
	found := false
	for _, row := range got.Rows {
		if row["namespace"] == "team-b" {
			found = row["cost_units"] == 10.0 && row["amount"] == 2.0 && row["currency"] == "EUR" && row["unpriced_gb_hours"] == 0.0
		}
	}
	if !found {
		t.Errorf("alice's report: %v, want 10 cost units and 2 EUR in team-b, nothing unpriced", got.Rows)
	}
	body := s.do("GET", "/billing?month=2026-01&team=team-b", "alice").Body.String()
	if !strings.Contains(body, "10.000000, 2.00 EUR") {
		t.Error("the page does not show the amounts of the namespace, each in its unit")
	}
	if code := s.do("GET", "/api/v1/billing/2026-01/teams/team-b/report.csv", "mallory").Code; code != http.StatusNotFound {
		t.Errorf("mallory reads team-b's amounts: %d, want 404", code)
	}
}

// TestBillingEffectivePrice: a user's file has what an hour costs him; the
// list price, the factor and the discount are for administrators, and
// nothing a user can open names the percent.
func TestBillingEffectivePrice(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	price, half := billing.Weight(160_000), billing.Weight(500_000)
	r := billed("f1", "team-b", "team-b", 20, time.Date(2026, 1, 11, 0, 0, 0, 0, time.UTC), 1, &price)
	percent := billing.Percent(3750)
	r.Intervals[0].Weights.Factor, r.Intervals[0].Weights.Discount, r.Intervals[0].Weights.DiscountFrom = &half, &percent, r.Intervals[0].Start
	if _, err := mem.Put(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	const path = "/api/v1/billing/2026-01/teams/team-b/intervals.json"
	row := func(user string) map[string]any {
		t.Helper()
		for _, row := range decodeBilling(t, s.do("GET", path, user).Body.String()).Rows {
			if row["reservation"] == "res-f1" {
				return row
			}
		}
		t.Fatalf("%s: no row of the reservation", user)
		return nil
	}
	alice, root := row("alice"), row("root")
	if _, told := alice["level_factor"]; told || alice["cost_per_gb_hour"] != 0.05 || alice["cost_units"] != 1.0 {
		t.Errorf("alice's row %v, want the price with its factor, and no factor", alice)
	}
	if root["level_factor"] != 0.5 || root["discount_percent"] != 37.5 || root["cost_per_gb_hour"] != 0.16 || root["cost_units"] != 1.0 {
		t.Errorf("the administrator's row %v, want the list price, the factor and the discount", root)
	}
	for _, p := range []string{path, "/api/v1/billing/2026-01/teams/team-b", "/api/v1/billing/2026-01/teams/team-b/report.csv",
		"/api/v1/billing/2026-01/teams/team-b/intervals.csv", "/billing?month=2026-01&team=team-b"} {
		rec := s.do("GET", p, "alice")
		if body := rec.Body.String(); rec.Code != http.StatusOK || strings.Contains(body, "37.5") || strings.Contains(body, "discount") || strings.Contains(body, "0.16") {
			t.Errorf("%s (%d) tells alice of the discount or the list price", p, rec.Code)
		}
	}
}

// TestReportLinesHaveNoSize: reservations of two sizes are one line of a
// team's report, as in every file so far.
func TestReportLinesHaveNoSize(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	const path = "/api/v1/billing/2026-01/teams/team-b/report.csv"
	lines := func() int { return strings.Count(s.do("GET", path, "root").Body.String(), "\r\n") }
	start := time.Date(2026, 1, 11, 0, 0, 0, 0, time.UTC)
	if _, err := mem.Put(t.Context(), billed("s1", "size-ns", "team-b", 20, start, 1, nil)); err != nil {
		t.Fatal(err)
	}
	before := lines()
	s, mem = newBillingServer(t)
	for i, gb := range []int64{20, 40} {
		if _, err := mem.Put(t.Context(), billed([]string{"s1", "s2"}[i], "size-ns", "team-b", gb, start, 1, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if n := lines(); n != before || before < 2 {
		t.Errorf("%d lines with a second size, %d without", n, before)
	}
}
