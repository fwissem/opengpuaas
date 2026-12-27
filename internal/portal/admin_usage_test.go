package portal

import (
	"net/http"
	"strings"
	"testing"
)

// TestOldFragmentationOverviewAndBillingRoutesRedirect: the old pages answer
// 303 to where their content is now, the billing one with the month it was
// asked for, so old links and bookmarks work; a user gets the refusal of every
// Admin route.
func TestOldFragmentationOverviewAndBillingRoutesRedirect(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	for old, want := range map[string]string{
		routeAdminFragmentation:                   routeObserveCards,
		routeAdminOverview:                        routeObserveTime,
		routeAdminBilling:                         routeAdminUsage + "#report",
		routeAdminBilling + "?month=2026-01":      routeAdminUsage + "?month=2026-01#report",
		routeAdminBilling + "?month=x&group=team": routeAdminUsage + "?month=x&group=team#report",
	} {
		rec := s.do(http.MethodGet, old, "root")
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != want {
			t.Errorf("GET %s: %d %q, want 303 to %s", old, rec.Code, rec.Header().Get("Location"), want)
		}
		path, _, _ := strings.Cut(old, "?")
		if rec := s.do(http.MethodGet, path, "alice"); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s as a user: %d, want 404", path, rec.Code)
		}
	}
}

// TestUsageAndBillingHoldsTheReportAndTheCharts: the report with its filter
// (posting nowhere: a GET form to the new address) and its export links, and
// the Overview's charts under it, under one h1.
func TestUsageAndBillingHoldsTheReportAndTheCharts(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	body := s.do(http.MethodGet, routeAdminUsage+"?month=2026-01", "root").Body.String()
	if strings.Count(body, "<h1") != 1 || !strings.Contains(body, "<h1>Usage and billing</h1>") {
		t.Errorf("want one h1 Usage and billing:\n%s", mainContent(body))
	}
	for _, want := range []string{`<section class="card" id="report">`, `<form method="get" action="/admin/usage" class="filters">`,
		`id="gb-hours"`, `id="started"`, "/api/v1/billing/2026-01/", `<a href="/admin/observe/time">Over time</a>`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if strings.Index(body, `id="report"`) > strings.Index(body, `id="gb-hours"`) {
		t.Error("the report is not above the charts")
	}
	// What the pools' histories say is on Observe, Over time.
	for _, moved := range []string{`<section class="card overview" id="capacity">`, `id="demand"`, "Capacity, GB", "Requests refused per day"} {
		if strings.Contains(body, moved) {
			t.Errorf("the page still has %s", moved)
		}
	}
}
