package portal

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// pastNames are the names of the rows of the Admin Past table, in order.
func pastNames(body string) []string {
	var names []string
	for _, m := range regexp.MustCompile(`<th scope="row"><span class="nowrap">[^<]*/(res-[^<]*)</span></th>`).FindAllStringSubmatch(body, -1) {
		names = append(names, m[1])
	}
	return names
}

// TestAdminPast: the Admin view lists the reservations that ended, of a month
// within the retention, newest end first, in seven columns, filtered by
// namespace, team and pool, sorted by From on request; a month outside the
// retention is not found, and so is the page for a user.
func TestAdminPast(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	reclaimed := pastRecord("r1", "team-a", time.Date(2026, 1, 12, 0, 0, 0, 0, time.UTC), 5, v1alpha1.UsageEndReclaimed)
	reclaimed.Pool = "pool-b"
	// The team filter matches the team shown, the one billed at the end.
	reclaimed.QuotaTeam = "quota-x"
	putRecords(t, mem, reclaimed, pastRecord("live", "team-a", billingNow.Add(-time.Hour), 0, ""))
	rec := s.do("GET", "/admin/past", "root")
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/past: %d %s", rec.Code, body)
	}
	if got := fmt.Sprint(tableHeaders(body)); got != fmt.Sprint([][]string{{"Namespace / name", "Team", "Pool and slice", "From", "To", "Ended", "Duration"}}) {
		t.Errorf("headers %s", got)
	}
	// The record carries no reason: the row identifies the expiring event.
	containsAll(t, "the page", body, "Showing 4 of 4", `<td>Reclaimed <span class="muted">by an administrator. The reclaim event recorded the reason. Events expire.</span></td>`, "<td>5 h</td>", "<td>Released</td>",
		`<input type="text" id="past-namespace" name="namespace" list="past-namespaces"`, `<datalist id="past-namespaces">`,
		`<time datetime="2026-01-12T05:00:00Z"`, `<option value="2024-12">`, `<a href="/admin" aria-current="page" class="pf-v6-c-nav__link pf-m-current">`,
		"Retention / 13 months.", "The team filter uses the team billed at the end.")
	if got := strings.Join(pastNames(body), ","); got != "res-r1,res-b2,res-a1,res-b1" {
		t.Errorf("rows %s, want newest end first", got)
	}
	for _, tc := range []struct{ query, want string }{
		{"?team=team-b", "res-b2,res-b1"},
		{"?namespace=team-a", "res-r1,res-a1"},
		{"?pool=pool-b", "res-r1"},
		{"?pool=pool-b&team=team-b", ""},
		{"?team=quota-x", ""},
		{"?month=2025-12", ""},
		{"?sort=from", "res-a1,res-b1,res-b2,res-r1"},
		{"?sort=-from", "res-r1,res-a1,res-b1,res-b2"},
	} {
		rec := s.do("GET", "/admin/past"+tc.query, "root")
		if got := strings.Join(pastNames(rec.Body.String()), ","); rec.Code != http.StatusOK || got != tc.want {
			t.Errorf("%s: %d rows %s, want %s", tc.query, rec.Code, got, tc.want)
		}
	}
	if b := s.do("GET", "/admin/past?pool=pool-b&team=team-b", "root").Body.String(); !strings.Contains(b, "No reservation matches the filters.") {
		t.Errorf("no row: the page does not say so")
	}
	if b := s.do("GET", "/admin/past?team=team-b&sort=from", "root").Body.String(); !strings.Contains(b, `href="/admin/past?month=2026-01&amp;sort=-from&amp;team=team-b"`) {
		t.Errorf("the From header does not keep the filters:\n%s", b)
	}
	// Pools are offered by title, with the name as value; a filter value the
	// month does not offer stays shown as selected, never as "All".
	if b := s.do("GET", "/admin/past", "root").Body.String(); !regexp.MustCompile(`<option value="pool-b">[^<]+</option>`).MatchString(b) ||
		strings.Contains(b, `<option value="quota-x"`) {
		t.Errorf("the pool and team options:\n%s", b)
	}
	b := s.do("GET", "/admin/past?team=quota-x&pool=zz&namespace=nope", "root").Body.String()
	containsAll(t, "unknown filter values", b, `<option value="quota-x" selected>quota-x</option>`,
		`<option value="zz" selected>zz</option>`, `name="namespace" list="past-namespaces" value="nope"`)
	for _, q := range []string{"?month=2024-11", "?month=2026-02", "?month=nope"} {
		if rec := s.do("GET", "/admin/past"+q, "root"); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", q, rec.Code)
		}
	}
	if rec := s.do("GET", "/admin/past", "alice"); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "res-b1") {
		t.Errorf("alice: %d, want 404", rec.Code)
	}
	if !strings.Contains(s.do("GET", "/admin", "root").Body.String(), `<a href="/admin/past">Past reservations</a>`) {
		t.Errorf("the Reservations page does not link to the past reservations")
	}
}

// TestAdminPastCap: at most 200 rows, and the page says of how many.
func TestAdminPastCap(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	for i := range 202 {
		putRecords(t, mem, pastRecord(fmt.Sprintf("x%03d", i), "team-c", time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC), 1, v1alpha1.UsageEndExpired))
	}
	body := s.do("GET", "/admin/past", "root").Body.String()
	if n := len(pastNames(body)); n != 200 || !strings.Contains(body, "Showing 200 of 205") {
		t.Errorf("%d rows; want 200 and \"Showing 200 of 205\"", n)
	}
}

// TestAdminPastUnreadable: the records cannot be read: 503.
func TestAdminPastUnreadable(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	s.srv.billing = &failingStore{}
	if rec := s.do("GET", "/admin/past", "root"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("store down: %d, want 503", rec.Code)
	}
}
