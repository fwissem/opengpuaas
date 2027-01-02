//go:build e2e && !dynamic

package e2e

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestPortalPoolsShowsLayout (decision 26, design section 5): on static MIG
// the Admin view's Pools page shows each pool's MIG mode (pools A and B
// "Static MIG", pool C "Whole cards (no MIG)"), each card's fixed layout slice
// by slice with the reservation that holds a slice by its name, the line that
// the layout changes only outside the portal, and the whole-card marking
// disabled on a MIG card. The page generates no command (decision 27).
func TestPortalPoolsShowsLayout(t *testing.T) {
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	alice := userClient(t)

	ns := newTestNamespace(t, "e2e-pools-layout")
	labelTeam(t, ns)
	grantEdit(t, ns)
	ga := newAssignment(ns, "layout")
	ga.Spec.Pool, ga.Spec.Memory = secondPool, sliceOf(card.second.slice)
	createAs(t, alice, ga)
	waitForAssignment(t, ga, 3*time.Minute, "the "+card.second.slice+" slice of "+secondPool+" Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})

	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)
	// The block names its holder's team (decision 37): labelTeam gives the
	// namespace its own name as team, so the block is that reservation's.
	holder := "<strong>" + noBreak(gbLabel(card.second.slice)) + "</strong>, " + ns + "</li>"
	var page string
	poll(t, 2*time.Minute, "/admin/pools shows the slice "+holder, func(context.Context) (bool, string) {
		code, _, body, err := portalDo(admin, http.MethodGet, host, "/admin/pools", nil)
		page = html.UnescapeString(string(body))
		return err == nil && code == http.StatusOK && strings.Contains(page, holder), fmt.Sprintf("GET /admin/pools: %d (%v)", code, err)
	})
	wants := []string{
		"Static MIG", "free",
		"In Static MIG the slice layout is fixed. An administrator changes it outside the portal " +
			"(the administrator's MIG tooling, then a restart of the driver's plugin).",
		"a MIG card is never taken whole",
	}
	if !card.real { // pool C; the one real card is cut here
		wants = append(wants, "Whole cards (no MIG)")
	}
	for _, want := range wants {
		if !strings.Contains(page, want) {
			t.Errorf("/admin/pools lacks %q", want)
		}
	}
	for _, bad := range []string{"Dynamic MIG", "nvidia-smi mig -cgi", "Closed to new reservations"} {
		if strings.Contains(page, bad) {
			t.Errorf("/admin/pools shows %q on the static cluster", bad)
		}
	}
}
