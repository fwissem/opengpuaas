package portal

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// The administrator's home (portal simplification, proposal 3): what needs
// an administrator's action, each as a row with its count and a link to the
// page that acts on it, and one line of figures of the moment. It reads
// nothing the other Admin pages do not: the cached inventory view (pools,
// cards, and the reservations of its build) and the cached count of the
// Lifetime requests waiting. It writes nothing and holds no form.

// routeAdminHome is the home; administrators only, like every Admin route.
const routeAdminHome = "/admin/home"

// homeRow is one thing that needs action: its count, what it is, a line of
// detail, and the page that acts on it.
type homeRow struct {
	Count        int
	Text, Detail string
	Href, Action string
}

// adminHomePage is the data of the home.
type adminHomePage struct {
	Rows []homeRow
	// Now is the line of figures; empty when the inventory cannot be read.
	Now string
	// Problem is said when the inventory cannot be read: the list must not
	// claim that nothing needs action.
	Problem string
}

// pick is one for n = 1, else many.
func pick(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func (s *Server) handleAdminHomePage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	ctx := r.Context()
	page := &adminHomePage{Rows: []homeRow{}}
	if n := s.approvalsWaiting(ctx); n > 0 {
		page.Rows = append(page.Rows, homeRow{Count: n, Href: routeAdminApprovals, Action: "Review requests",
			Text: pick(n, "Lifetime request waiting for a decision", "Lifetime requests waiting for a decision")})
	}
	inv, err := s.inventory.View(ctx, false)
	if err != nil {
		s.log.Warn("inventory unavailable; the home lists only the Lifetime requests", "error", err)
		page.Problem = "The pools and reservations cannot be read now, so only the Lifetime requests are listed."
	} else {
		page.Rows = append(page.Rows, inventoryRows(inv)...)
		page.Now = homeNow(inv)
	}
	data, ok := s.adminPage(w, r, id, "home")
	if !ok {
		return
	}
	data.AdminH, data.Live = page, s.pageVersion(r, id)
	s.render(w, r, "admin_home", data)
}

// inventoryRows are the rows the inventory view tells: the full pools with
// a waiting list, the unhealthy cards, and the reclaims due (a deleted
// reservation whose pods still run, which "Reclaim now" stops at once).
func inventoryRows(inv *InventoryView) []homeRow {
	var rows []homeRow
	var fullPools, badPools []string
	badCards := 0
	for _, p := range inv.Pools {
		if p.Problem != "" {
			continue
		}
		title := readableName(p.ReadableName)
		if waiting := len(inv.waiters[p.Name]); waiting > 0 && poolFull(p) {
			fullPools = append(fullPools, fmt.Sprintf("%s: %d waiting", title, waiting))
		}
		bad := 0
		for _, c := range p.Cards {
			if c.Health != "" {
				bad++
			}
		}
		if bad > 0 {
			badCards += bad
			badPools = append(badPools, fmt.Sprintf("%s: %d", title, bad))
		}
	}
	if n := len(fullPools); n > 0 {
		rows = append(rows, homeRow{Count: n, Text: pick(n, "Full pool with a waiting list", "Full pools with a waiting list"),
			Detail: strings.Join(fullPools, "; "), Href: routeAdminPools, Action: "Open pools"})
	}
	if badCards > 0 {
		rows = append(rows, homeRow{Count: badCards, Text: pick(badCards, "Unhealthy card", "Unhealthy cards"),
			Detail: strings.Join(badPools, "; "), Href: routeAdminPools, Action: "Open pools"})
	}
	due := 0
	for i := range inv.reservations {
		if a := &inv.reservations[i]; !a.DeletionTimestamp.IsZero() && len(a.Status.Consumers) > 0 {
			due++
		}
	}
	if due > 0 {
		rows = append(rows, homeRow{Count: due, Href: routeAdmin, Action: "Open reservations",
			Text:   pick(due, "Reclaim due: a deleted reservation still runs pods", "Reclaims due: deleted reservations still run pods"),
			Detail: "Reclaim now stops the pods at once, after a confirmation."})
	}
	return rows
}

// homeNow is the line of figures of the moment: the reservations holding a
// GPU, the requests on a waiting list, and the memory in use as the
// Inventory's tile counts it.
func homeNow(inv *InventoryView) string {
	held, waiting := 0, 0
	for i := range inv.reservations {
		if holdsDevice(&inv.reservations[i]) {
			held++
		}
	}
	for _, ws := range inv.waiters {
		waiting += len(ws)
	}
	now := fmt.Sprintf("%d %s held, %d waiting", held, pick(held, "reservation", "reservations"), waiting)
	for _, t := range inventoryTiles(inv) {
		if t.Label == "In use" {
			now += ", " + t.Figure + " of the GPU memory in use"
		}
	}
	return now
}
