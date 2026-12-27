//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/internal/billing"
)

// TestPortalPastReservations (step 11g): a reservation held then deleted, as
// in TestBillingRecordLifecycle, is listed once its record has ended: on
// alice's My reservations under Past reservations of its namespace, as
// Released, and on the Admin view's Past reservations filtered by its team.
func TestPortalPastReservations(t *testing.T) {
	ns, ga, _ := reservedFor(t, "past")
	grantEdit(t, ns)
	waitForRecord(t, ga, "one open interval", func(r billing.Record) bool { return len(r.Intervals) == 1 && r.Intervals[0].Open() })
	if err := k8sClient.Delete(opContext(t), ga); err != nil {
		t.Fatalf("delete: %v", err)
	}
	rec := waitForRecord(t, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
	team := testTeamOf(t, ns)

	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	password := userPassword(t)
	alice := portalLogin(t, host, tr, oauth, testUser, password)
	row := regexp.MustCompile(`<th scope="row"><span class="nowrap">` + regexp.QuoteMeta(ga.Name) + `</span></th>.*?<td>Released</td>`)
	// Once the access reviews and namespace lists cached before the role
	// binding have expired, and the month's records are read again.
	poll(t, 3*time.Minute, "My reservations lists "+ga.Name+" under Past reservations", func(context.Context) (bool, string) {
		code, _, b, err := portalDo(alice, http.MethodGet, host, "/namespaces", nil)
		if err != nil || code != http.StatusOK {
			return false, fmt.Sprintf("%d (%v)", code, err)
		}
		section := regexp.MustCompile(`(?s)<section class="card" id="` + regexp.QuoteMeta(ns) + `">.*?</section>`).FindString(string(b))
		_, past, _ := strings.Cut(section, "<summary>Past reservations</summary>")
		return row.MatchString(past), fmt.Sprintf("%.300s", past)
	})

	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)
	path := "/admin/past?month=" + billing.MonthOf(rec.Intervals[0].End).String() + "&team=" + url.QueryEscape(team)
	want := `<th scope="row"><span class="nowrap">` + ns + "/" + ga.Name + `</span></th>`
	poll(t, 3*time.Minute, "the Admin Past view lists "+ga.Name+" for team "+team, func(context.Context) (bool, string) {
		code, _, b, err := portalDo(admin, http.MethodGet, host, path, nil)
		return err == nil && code == http.StatusOK && strings.Contains(string(b), want), fmt.Sprintf("%d (%v)", code, err)
	})
}
