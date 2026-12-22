//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// xidSeries is the simulated last Xid code of a card, 0 for none.
func xidSeries(uuid string, code int) string {
	return fmt.Sprintf("DCGM_FI_DEV_XID_ERROR{UUID=%q} %d\n", uuid, code)
}

// TestObserveProblemRaisedAndGone (feature F3): a card in use whose last Xid
// is 79 is a problem of the Observe page, with what to do and a link to the
// card, whose own page names the code; once the source reports no error, the
// problem leaves the list. It starts from a reported 0, since the card's
// history may end with the code of an earlier scenario. About 4 minutes.
func TestObserveProblemRaisedAndGone(t *testing.T) {
	requireHistoryStep(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	ga, uuid, instance := reservedIdleable(t, "observe-problem")
	key, _ := cardHistoryOf(t, ga)
	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)

	list := "/admin/observe/problems?pool=" + url.QueryEscape(ga.Spec.Pool)
	card := "/admin/observe/cards/" + key.Name
	// problem is the row of the card's Xid, "" without one.
	problem := func() (row string, err error) {
		code, _, b, err := portalDo(admin, http.MethodGet, host, list, nil)
		if err != nil || code != http.StatusOK || !strings.Contains(string(b), "<h1>Problems</h1>") {
			return "", fmt.Errorf("GET %s: %d (%v)", list, code, err)
		}
		for _, row := range strings.Split(string(b), "<tr>") {
			if strings.Contains(row, `href="`+card+`"`) && strings.Contains(row, "Xid 79") {
				return row, nil
			}
		}
		return "", nil
	}
	report := func(code int) {
		setSimDevice(t, uuid, instance, simSeries(uuid, instance, 0.5, 1024)+xidSeries(uuid, code))
		waitForCardErrors(t, key, fmt.Sprintf("the newest slot with Xid %d", code), func(f *v1alpha1.UsageSeries) bool {
			return len(f.XidCode) > 0 && f.XidCode[len(f.XidCode)-1] == int32(code)
		})
	}
	gone := func(when string) {
		poll(t, usageWait, "no Xid problem of the card "+when, func(context.Context) (bool, string) {
			row, err := problem()
			return err == nil && row == "", fmt.Sprintf("row %.300q, %v", row, err)
		})
	}

	report(0)
	gone("before the error")
	report(79)
	poll(t, usageWait, "the card's Xid 79 in the Problems", func(context.Context) (bool, string) {
		row, err := problem()
		return strings.Contains(row, "The node lost contact with the card."), fmt.Sprintf("row %.300q, %v", row, err)
	})
	if code, _, b, err := portalDo(admin, http.MethodGet, host, card, nil); err != nil || code != http.StatusOK || !strings.Contains(string(b), "last error: 79") {
		t.Errorf("GET %s: %d (%v), want the page of the card with its last error", card, code, err)
	}
	report(0)
	gone("after the repair")
}
