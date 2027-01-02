//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/internal/billing"
)

// The billing report and its exports (decision 16, step 8e) through the
// portal's Route. Exact figures are the business of the unit tests; these
// check that the record reaches the files and that another team's figures
// are not found.

// TestBillingReportAndExport: a reservation held then deleted in alice's
// namespace still has its row in the month's JSON report of her team and a
// line in her CSV export of its intervals.
func TestBillingReportAndExport(t *testing.T) {
	ns, ga, _ := reservedFor(t, "billing-report")
	grantEdit(t, ns)
	waitForRecord(t, ga, "one open interval", func(r billing.Record) bool { return len(r.Intervals) == 1 && r.Intervals[0].Open() })
	holdGPU(t)
	if err := k8sClient.Delete(opContext(t), ga); err != nil {
		t.Fatalf("delete: %v", err)
	}
	rec := waitForRecord(t, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
	if iv := rec.Intervals[0]; !iv.End.After(iv.Start) {
		t.Fatalf("the GPU was held from %s to %s: no second to report", iv.Start, iv.End)
	}
	month := billing.MonthOf(rec.Intervals[0].Start).String()
	base := "/api/v1/billing/" + month + "/teams/" + url.PathEscape(testTeamOf(t, ns))

	host := portalHost(t)
	oauth := discoverOAuth(t)
	alice := portalLogin(t, host, ingressTransport(t, host, oauth), oauth, testUser, userPassword(t))
	// Once the access reviews and namespace lists cached before the role
	// binding have expired.
	poll(t, 3*time.Minute, "the report row of "+ns, func(context.Context) (bool, string) {
		var report struct {
			Rows []map[string]any `json:"rows"`
		}
		if err := portalJSON(alice, host, base+"/report.json", nil, &report); err != nil {
			return false, err.Error()
		}
		for _, row := range report.Rows {
			if row["namespace"] == ns {
				return true, ""
			}
		}
		return false, fmt.Sprintf("%d rows", len(report.Rows))
	})
	code, _, body, err := portalDo(alice, http.MethodGet, host, base+"/intervals.csv", nil)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), ","+string(ga.UID)+",") {
		t.Errorf("GET %s/intervals.csv: %d (%v), want a line of %s:\n%.500s", base, code, err, ga.UID, body)
	}
}

// TestBillingReportDenied: alice, who has no access to a namespace of another
// team, gets 404 for that team's report and files; an administrator gets the
// same paths (the positive control: the 404s are alice's refusal, not a bad
// path or month).
func TestBillingReportDenied(t *testing.T) {
	ns := newTestNamespace(t, "billing-denied")
	labelTeam(t, ns)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	password := userPassword(t)
	alice := portalLogin(t, host, tr, oauth, testUser, password)
	base := "/api/v1/billing/" + billing.MonthOf(time.Now()).String() + "/teams/" + url.PathEscape(testTeamOf(t, ns))
	paths := []string{base, base + "/report.csv", base + "/intervals.json"}
	for _, p := range paths {
		if code, _, _, err := portalDo(alice, http.MethodGet, host, p, nil); err != nil || code != http.StatusNotFound {
			t.Errorf("GET %s as %s: %d (%v), want 404", p, testUser, code, err)
		}
	}
	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)
	for _, p := range paths {
		poll(t, 2*time.Minute, "GET "+p+" as "+adminTestUser, func(context.Context) (bool, string) {
			code, _, _, err := portalDo(admin, http.MethodGet, host, p, nil)
			return err == nil && code == http.StatusOK, fmt.Sprintf("%d (%v)", code, err)
		})
	}
}
