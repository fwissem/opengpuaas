package portal

import (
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
// costs no call to the API while they are fresh (the inventory for
// InventoryCacheTTL, the cluster-wide reservation list and the user's
// namespaces for SARCacheTTL, the approvals count for approvalsWaitingTTL).
const routeVersion = "/api/v1/version"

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

// handleVersionAPI answers the poll. A cache that cannot be filled is 503,
// plain, and the script stops polling until the page is opened again.
func (s *Server) handleVersionAPI(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := auth.FromContext(ctx)
	admin, err := s.checker.IsAdmin(ctx, id)
	if err != nil {
		// Treated as not an administrator.
		s.log.Warn("admin check failed", "user", id.User, "error", err)
	}
	inv, err := s.inventory.View(ctx, false)
	if err != nil {
		s.log.Debug("version poll: the inventory cannot be read", "user", id.User, "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	all := s.clusterListings(ctx)
	if all.reservationsErr != nil {
		s.refuseUnavailable(w, r)
		return
	}
	mine := map[string]bool{}
	if !admin {
		list, err := s.namespaces.UserNamespaces(ctx, id)
		if err != nil {
			s.log.Debug("version poll: the namespaces cannot be listed", "user", id.User, "error", err)
			s.refuseUnavailable(w, r)
			return
		}
		for _, n := range list {
			mine[n.Name] = s.canListAssignments(r, id, n.Name)
		}
	}
	// One 64-bit sum over the reservations the user may see, independent of
	// the list's order: a change of what the pages show of one of them
	// moves it.
	var sum uint64
	for i := range all.reservations {
		ga := &all.reservations[i]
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
	writeJSON(w, resp)
}

// reservationKey is what the pages show of a reservation as a state: its
// spec (the generation), phase, device, deletion, waiting place, usage
// state (unknown, idle since, release scheduled), Lifetime approval and
// condition. Not its resourceVersion nor the usage figures (peak, average,
// seconds, sampledAt): the controller writes those every activity interval
// for every measured reservation, and a version that followed them would
// reload every page of figures each interval.
func reservationKey(ga *v1alpha1.GPUReservation) string {
	var b strings.Builder
	b.WriteString(ga.Namespace + "/" + ga.Name + "@" + strconv.FormatInt(ga.Generation, 10) + " " + string(ga.Status.Phase) + " " + ga.Status.Device)
	if !ga.DeletionTimestamp.IsZero() {
		b.WriteString(" deleting")
	}
	if w := ga.Status.Waiting; w != nil {
		b.WriteString(" waiting " + strconv.Itoa(int(w.Position)) + "/" + strconv.Itoa(int(w.Length)))
	}
	if u := ga.Status.Usage; u != nil {
		switch {
		case u.UnknownSince != nil:
			b.WriteString(" unknown")
		case u.IdleSince != nil:
			b.WriteString(" idle " + u.IdleSince.UTC().Format(time.RFC3339))
		default:
			b.WriteString(" active")
		}
		if u.ReleaseAt != nil {
			b.WriteString(" release " + u.ReleaseAt.UTC().Format(time.RFC3339))
		}
	}
	if a := ga.Spec.Approval; a != nil {
		b.WriteString(" " + string(a.Decision))
	}
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionLifetime); c != nil {
		b.WriteString(" lifetime " + string(c.Status) + " " + c.Reason)
	}
	return b.String()
}
