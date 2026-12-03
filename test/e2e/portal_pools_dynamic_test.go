//go:build e2e && dynamic

package e2e

import (
	"html"
	"net/http"
	"strings"
	"testing"
)

// TestPortalPoolsShowsDynamicBadge (decision 26): on dynamic MIG the Admin
// view's Pools page marks the pools "Dynamic MIG: Technology Preview" and
// draws no fixed layout.
func TestPortalPoolsShowsDynamicBadge(t *testing.T) {
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)
	code, _, body, err := portalDo(admin, http.MethodGet, host, "/admin/pools", nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /admin/pools: %d (%v)", code, err)
	}
	page := html.UnescapeString(string(body))
	if !strings.Contains(page, "Dynamic MIG: Technology Preview") {
		t.Error("/admin/pools does not mark the pools Dynamic MIG: Technology Preview")
	}
	for _, bad := range []string{"Static MIG", "In Static MIG the slice layout is fixed"} {
		if strings.Contains(page, bad) {
			t.Errorf("/admin/pools shows %q on the dynamic cluster", bad)
		}
	}
}
