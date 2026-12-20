package portal

import (
	"cmp"
	"fmt"
	"net/http"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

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
	data, ok := s.adminPage(w, r, id, "home")
	if !ok {
		return
	}
	page := &adminHomePage{Rows: []homeRow{}}
	var problems []string
	if n, known := s.approvalsCount(ctx); !known {
		problems = append(problems, "The Lifetime requests waiting cannot be counted now.")
	} else if n > 0 {
		page.Rows = append(page.Rows, homeRow{Count: n, Href: routeAdminApprovals, Action: "Review requests",
			Text: pick(n, "Lifetime request waiting for a decision", "Lifetime requests waiting for a decision")})
	}
	inv, err := s.inventory.View(ctx, false)
	if err != nil {
		s.log.Warn("inventory unavailable; the home lists only the Lifetime requests", "error", err)
		problems = append(problems, "The pools and reservations cannot be read now, so only the Lifetime requests are listed.")
	} else {
		if !inv.poolsKnown {
			problems = append(problems, "The pools' settings cannot be read now: the pools may be incompletely checked.")
		}
		page.Rows = append(page.Rows, inventoryRows(inv)...)
		page.Now = homeNow(inv)
	}
	page.Problem = strings.Join(problems, " ")
	data.AdminH, data.Live = page, s.pageVersion(r, id)
	s.render(w, r, "admin_home", data)
}

// inventoryRows are the rows the inventory view tells: the full pools with
// a waiting list, the unhealthy cards, the pools that cannot be checked, and
// the deleted reservations whose pods still run.
func inventoryRows(inv *InventoryView) []homeRow {
	var rows []homeRow
	var fullPools, badPools, unchecked []string
	badCards := 0
	for _, p := range inv.Pools {
		if p.Problem != "" {
			unchecked = append(unchecked, readableName(cmp.Or(p.ReadableName, p.Name)))
			continue
		}
		title := readableName(p.ReadableName)
		if waiting := starvedWaiters(p, inv.waiters[p.Name]); waiting > 0 {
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
	if n := len(unchecked); n > 0 {
		rows = append(rows, homeRow{Count: n, Text: "Pools that cannot be checked", Detail: strings.Join(unchecked, "; "),
			Href: routeAdminPools, Action: "Open pools"})
	}
	// F15 c, Q2: a pool with neither a display name nor a model is only
	// "GPU pool <n>" on every page until it is named. One with no inventory
	// (its class missing) is listed above: a name would fix nothing.
	var untitled []string
	if inv.catalog != nil {
		for _, p := range inv.catalog.Pools() {
			if p.Numbered && p.Inventory != nil {
				untitled = append(untitled, p.Title+" has no display name - name it")
			}
		}
	}
	if n := len(untitled); n > 0 {
		rows = append(rows, homeRow{Count: n, Text: pick(n, "Pool with no display name", "Pools with no display name"),
			Detail: strings.Join(untitled, "; "), Href: routeAdminPools, Action: "Open pools"})
	}
	return rows
}

// starvedWaiters counts the requests on the pool's waiting lists whose list
// has no free slice: a request for a size waits on a full pool only when that
// size has none free; a request for whole cards, when no whole card is free
// together. shortcut: whole cards use freeTogether (the most free whole cards
// on one node), and a size the pool does not publish counts as full; upgrade
// when the waiting list carries its own reason.
func starvedWaiters(p PoolView, ws []waiter) int {
	n := 0
	for _, w := range ws {
		free := p.freeTogether
		if !w.cards {
			free = 0
			for _, sz := range p.Sizes {
				if q, err := resource.ParseQuantity(sz.Memory); err == nil && q.Cmp(w.size) == 0 {
					free = sz.Free
					break
				}
			}
		}
		if free == 0 {
			n++
		}
	}
	return n
}

// homeNow is the line of figures of the moment: the reservations holding a
// GPU, the requests on a waiting list, and the memory in use as the
// Inventory's tile counts it.
func homeNow(inv *InventoryView) string {
	held, waiting, gone := 0, 0, 0
	for i := range inv.reservations {
		a := &inv.reservations[i]
		if holdsDevice(a) {
			held++
		}
		// Informational: a delete with pods still running is the normal path
		// (the pods stop at the stop date); Reclaim now stops them at once.
		if !a.DeletionTimestamp.IsZero() && len(a.Status.Consumers) > 0 {
			gone++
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
	if gone > 0 {
		now += fmt.Sprintf(", %d %s with pods still running", gone, pick(gone, "deleted reservation", "deleted reservations"))
	}
	return now
}
