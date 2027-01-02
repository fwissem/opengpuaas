package portal

import (
	"context"
	"hash/fnv"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

// routeVersion is the endpoint portal.js polls every 10 s on the pages of
// figures (decision 45, "pages update without a reload"): the version of
// what its user may see, from the caches the pages already keep, so a poll
// costs no call to the API while they are fresh (the inventory view, with
// its reservations, for InventoryCacheTTL, expired by a write through the
// portal; the approvals count for approvalsWaitingTTL) and never fills a
// per-user one (liveSet).
const routeVersion = "/api/v1/version"

// liveSetTTL is how long the poll remembers a user's last warm answer
// (liveSet): the script's own idle bound, after which it stops polling. The
// administrator reading is not part of what is remembered as an answer: a
// remembered administrator is confirmed by one access review per cache window.
const liveSetTTL = 30 * time.Minute

// liveSet is what the last warm answer knew of a user: whether he is an
// administrator and, if not, the namespaces whose reservations he may see.
// The poll never fills a per-user cache (a namespace listing is up to 100
// namespaces and 200 access reviews wide, security review M1): the pages
// fill them, and between two page loads the poll follows the namespaces it
// last knew.
type liveSet struct {
	admin bool
	mine  map[string]bool
}

// versionResponse is the answer of GET /api/v1/version.
type versionResponse struct {
	// V is opaque: it changes when the figures the user may see change, and
	// only then. The Inventory shows every slice's use, so its part is the
	// same for every signed-in user; the reservations' part covers only the
	// namespaces whose reservations the user may list (every namespace for
	// an administrator), so a user learns nothing of another team's
	// reservations through it.
	V string `json:"v"`
	// Approvals is the count of the Lifetime requests waiting, for the bell;
	// only on an administrator's answer (F6).
	Approvals *int `json:"approvals,omitempty"`
}

// handleVersionAPI answers the poll. A shared cache that cannot be filled
// is 503, plain, and the script stops polling until the page is opened again.
func (s *Server) handleVersionAPI(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	inv, err := s.inventory.View(r.Context(), false)
	if err != nil {
		s.log.Debug("version poll: the inventory cannot be built", "user", id.User, "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	writeJSON(w, s.liveVersion(r.Context(), id, inv))
}

// pageVersion is the version a page of figures carries as its body's
// data-live, the baseline of the script's poll: a change between the render
// and the first poll reloads the page. From the view the page was drawn
// from, with no build; empty, and the page polls nothing, while there is
// no view.
func (s *Server) pageVersion(r *http.Request, id auth.Identity) string {
	inv := s.inventory.Current()
	if inv == nil {
		return ""
	}
	return s.liveVersion(r.Context(), id, inv).V
}

// liveVersion is the version of what id may see in inv. The shared caches
// (the inventory view, whose build lists every reservation, and an
// administrator's approvals count) are filled once for everyone, as the
// pages fill them; the per-user ones (the admin review, the namespace
// listing, the access reviews) are only read, a cold one bridged by the
// user's liveSet, else that part is empty.
func (s *Server) liveVersion(ctx context.Context, id auth.Identity, inv *InventoryView) versionResponse {
	known, hasKnown := s.liveSets.Get(id.Key())
	admin, adminFresh := s.checker.Cached(id, auth.AdminVerb, auth.APIGroup, auth.AdminResource, "", "")
	if !adminFresh && hasKnown && known.admin {
		// Never the remembered answer (R6 L3): a withdrawn right ends at the
		// next poll. One cached review per window, only for a known admin;
		// an error reads as not an administrator.
		var err error
		admin, err = s.checker.IsAdmin(ctx, id)
		adminFresh = err == nil
	}
	// An answer taken from the remembered namespaces is not remembered
	// again: only a fresh one renews it, so a withdrawn right ends after
	// liveSetTTL.
	var mine map[string]bool
	switch l, ok := s.namespaces.Cached(id); {
	case admin:
		if adminFresh {
			s.liveSets.Set(id.Key(), &liveSet{admin: true})
		}
	case ok:
		fresh := true
		mine = make(map[string]bool, len(l.Namespaces))
		for _, n := range l.Namespaces {
			// A namespace without a team shows no reservation (N1).
			if n.NoTeam {
				continue
			}
			if can, ok := s.checker.Cached(id, verbList, auth.APIGroup, resourceAssignments, n.Name, ""); ok {
				mine[n.Name] = can
			} else if hasKnown {
				mine[n.Name] = known.mine[n.Name]
				fresh = false
			}
		}
		if fresh {
			s.liveSets.Set(id.Key(), &liveSet{mine: mine})
		}
	case hasKnown:
		mine = known.mine
	}
	// One 64-bit sum over the reservations the user may see, independent of
	// the list's order: a change of what the pages show of one of them
	// moves it.
	var sum uint64
	for i := range inv.reservations {
		ga := &inv.reservations[i]
		if admin || mine[ga.Namespace] {
			h := fnv.New64a()
			_, _ = io.WriteString(h, reservationKey(ga))
			sum ^= h.Sum64()
		}
	}
	resp := versionResponse{V: inv.version + "." + strconv.FormatUint(sum, 16)}
	if admin {
		n := s.approvalsWaiting(ctx)
		resp.Approvals = &n
		resp.V += "." + strconv.Itoa(n)
	}
	return resp
}

// reservationKey is what the pages show of a reservation as a state: its
// spec (the generation), phase, device, deletion, waiting place, pods
// (events, not a periodic write), usage state (unknown, idle since, the
// Idle condition, which turns while idle since stands still),
// Lifetime approval and condition. Not its resourceVersion nor
// the usage figures (peak, average, seconds, sampledAt): the controller
// writes those every activity interval for every measured reservation, and
// a version that followed them would reload every page of figures each
// interval.
func reservationKey(ga *v1alpha1.GPUReservation) string {
	var b strings.Builder
	b.WriteString(ga.Namespace + "/" + ga.Name + "@" + strconv.FormatInt(ga.Generation, 10) + " " + string(ga.Status.Phase) + " " + ga.Status.Device)
	if !ga.DeletionTimestamp.IsZero() {
		b.WriteString(" deleting")
	}
	if w := ga.Status.Waiting; w != nil {
		b.WriteString(" waiting " + strconv.Itoa(int(w.Position)))
	}
	b.WriteString(" pods " + strconv.Itoa(len(ga.Status.Consumers)))
	if u := ga.Status.Usage; u != nil {
		switch {
		case u.UnknownSince != nil:
			b.WriteString(" unknown")
		case u.IdleSince != nil:
			b.WriteString(" idle " + u.IdleSince.UTC().Format(time.RFC3339))
		default:
			b.WriteString(" active")
		}
	}
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdle); c != nil {
		b.WriteString(" flagged " + string(c.Status))
	}
	if a := ga.Spec.Approval; a != nil {
		b.WriteString(" " + string(a.Decision))
	}
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionLifetime); c != nil {
		b.WriteString(" lifetime " + string(c.Status) + " " + c.Reason)
	}
	return b.String()
}
