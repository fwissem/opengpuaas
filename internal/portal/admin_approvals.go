package portal

import (
	"cmp"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The Approvals page and the direct Lifetime switch (docs/architecture.md,
// section 5). Only an administrator decides a Lifetime request: the portal's
// ServiceAccount writes spec.approval on an UPDATE only (gpureservation-policy
// rules f and f2), after the fresh administrator check and the fresh review of
// update on that reservation. The decision and its trail entry go in one
// Update whose resourceVersion is the one the page showed.
const (
	routeAdminApprovals = "/admin/approvals"
	routeAdminApprove   = "/admin/approvals/{namespace}/{name}/approve"
	routeAdminRefuse    = "/admin/approvals/{namespace}/{name}/refuse"
	routeAdminLifetime  = "/admin/assignments/{namespace}/{name}/lifetime"
	// approvalsCap bounds the rows of the queue.
	approvalsCap = 200
	// formReason is the refusal's reason, shown to the requester;
	// maxReasonChars its longest (the CRD's bound).
	formReason     = "reason"
	maxReasonChars = 200
	// The events of the decisions.
	reasonAdminLifetimeApproved = "AdminLifetimeApproved"
	reasonAdminLifetimeRefused  = "AdminLifetimeRefused"
	reasonAdminLifetimeSet      = "AdminLifetimeSet"
)

// waitingDecision tells whether ga is a Lifetime request no administrator
// decided yet.
func waitingDecision(ga *v1alpha1.GPUReservation) bool {
	return ga.Spec.Kind == v1alpha1.KindLifetime && ga.Spec.Approval == nil && ga.DeletionTimestamp == nil
}

// approvalRow is a reservation as the queue and the switch's confirmation show it.
type approvalRow struct {
	Namespace, Name, UID, Version string
	Team, Level, Pool, PoolTitle  string
	Memory, Requester, Since      string
	// Ends is the end date the reservation runs to as Timed.
	Ends string
	// Limit and Left are the team's lifetime limit in the pool and what is
	// left of it, in words; Percent is the share left. LimitZero tells that
	// no limit is chosen (0).
	Limit, Left string
	Percent     int
	LimitZero   bool
	// TeamLink is the team's page, where its own lifetime limit is set.
	TeamLink string
	// Blocked says why the decision cannot be taken now; empty when it can.
	// Own tells that the administrator requested it (no decision at all).
	Blocked string
	Own     bool
}

// adminApprovalsPage is the data of the Approvals page, or of the direct
// switch's confirmation (Switch set).
type adminApprovalsPage struct {
	Rows   []approvalRow
	Total  int
	Capped bool
	Cap    int
	Switch *approvalRow
}

// lifetimeFacts reads what the rows need once per request: the teams of the
// namespaces and the inventory's snapshot (the figures can trail the
// controller's by one status write; the controller decides at activation).
type lifetimeFacts struct {
	td    *teamData
	inv   *InventoryView
	memo  map[string][]poolStanding
	admin string
}

func (s *Server) lifetimeFacts(w http.ResponseWriter, r *http.Request, id auth.Identity) (*lifetimeFacts, bool) {
	td, err := s.readTeams(r.Context())
	if err != nil {
		s.log.Error("reading the teams failed", "error", err)
		s.refuseUnavailable(w, r)
		return nil, false
	}
	inv, ok := s.inventoryView(w, r)
	if !ok {
		return nil, false
	}
	return &lifetimeFacts{td: td, inv: inv, memo: map[string][]poolStanding{}, admin: id.User}, true
}

// row builds the row of ga, with the courtesy check of an activation: the
// team of its namespace now, and that team's lifetime limit in the pool
// against its active Lifetime reservations (quota.LifetimeCheck).
func (f *lifetimeFacts) row(ga *v1alpha1.GPUReservation) approvalRow {
	m, _ := f.td.snap.Of(ga.Namespace)
	row := approvalRow{
		Namespace: ga.Namespace, Name: ga.Name, UID: string(ga.UID), Version: ga.ResourceVersion,
		Team: m.Team, Level: m.Level, Pool: ga.Spec.Pool, PoolTitle: poolTitle(f.inv.catalog, ga.Spec.Pool),
		Memory: gbText(&ga.Spec.Memory), Requester: ga.Spec.Requester, Since: ga.CreationTimestamp.UTC().Format(timeFormat),
		Own:      ga.Spec.Requester != "" && ga.Spec.Requester == f.admin,
		TeamLink: routeAdminTeams + "/" + url.PathEscape(m.Team),
	}
	if ga.Status.ExpiresAt != nil {
		row.Ends = ga.Status.ExpiresAt.UTC().Format(timeFormat)
	}
	st, ok := f.standing(m.Team, ga.Spec.Pool)
	var allowed bool
	if ok {
		limit := st.Access.LifetimeLimit.DeepCopy()
		var used resource.Quantity
		for _, h := range st.Held {
			if h.Lifetime {
				used.Add(h.Memory)
			}
		}
		left := limit.DeepCopy()
		left.Sub(used)
		if left.Sign() < 0 {
			left = resource.Quantity{}
		}
		row.Limit, row.Left, row.LimitZero = gbText(&limit), gbText(&left), limit.IsZero()
		if !limit.IsZero() {
			row.Percent = int(left.Value() * 100 / limit.Value())
		}
		allowed = quota.LifetimeCheck(quota.Request{Team: m.Team, Pool: ga.Spec.Pool, Namespace: ga.Namespace, Memory: ga.Spec.Memory},
			limit, st.Held).Allowed
	}
	switch {
	case row.Own:
		row.Blocked = "You requested this reservation, so you cannot decide on it. Another administrator decides."
	case m.Team == "":
		row.Blocked = "Namespace " + ga.Namespace + " has no team now: no Lifetime can be activated in it."
	case !ok:
		row.Blocked = "Pool " + ga.Spec.Pool + " is not one of the portal's pools."
	case row.LimitZero:
		row.Blocked = "The lifetime limit of team " + m.Team + " on " + row.PoolTitle + " is 0: choose a lifetime limit on the Pools page, or an override for the team on the Teams page."
	case !allowed:
		row.Blocked = "Not enough lifetime limit: team " + m.Team + " has " + row.Left + " left of " + row.Limit + " on " + row.PoolTitle +
			", " + row.Memory + " needed. Raise it on the Pools or Teams page."
	}
	return row
}

// standing is the standing of team in pool, computed once per team.
func (f *lifetimeFacts) standing(team, pool string) (poolStanding, bool) {
	if team == "" {
		return poolStanding{}, false
	}
	st, ok := f.memo[team]
	if !ok {
		st = f.inv.standings(team, teams.Lookup(f.td.objs, team), f.td.snap.Namespaces(team))
		f.memo[team] = st
	}
	i := slices.IndexFunc(st, func(p poolStanding) bool { return p.Access.Pool == pool })
	if i < 0 {
		return poolStanding{}, false
	}
	return st[i], true
}

func (s *Server) handleAdminApprovalsPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	var list v1alpha1.GPUReservationList
	if err := s.kube.List(r.Context(), &list); err != nil {
		s.log.Error("listing the assignments failed", "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	var waiting []*v1alpha1.GPUReservation
	for i := range list.Items {
		if waitingDecision(&list.Items[i]) {
			waiting = append(waiting, &list.Items[i])
		}
	}
	// Oldest first: the requests that waited longest.
	slices.SortFunc(waiting, func(a, b *v1alpha1.GPUReservation) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name))
	})
	page := &adminApprovalsPage{Total: len(waiting), Cap: approvalsCap, Rows: []approvalRow{}}
	if len(waiting) > approvalsCap {
		waiting, page.Capped = waiting[:approvalsCap], true
	}
	facts, ok := s.lifetimeFacts(w, r, id)
	if !ok {
		return
	}
	for _, ga := range waiting {
		page.Rows = append(page.Rows, facts.row(ga))
	}
	data, ok := s.adminPage(w, r, id, "approvals")
	if !ok {
		return
	}
	data.ApprovalsWaiting = page.Total
	data.AdminL = page
	s.render(w, r, "admin_approvals", data)
}

// handleAdminLifetimeConfirm is GET on the direct switch's route: the
// confirmation for the version (uid) the table showed. It writes nothing.
func (s *Server) handleAdminLifetimeConfirm(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	ns, name := r.PathValue("namespace"), r.PathValue("name")
	if len(validation.IsDNS1123Label(ns)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		s.refuseNotFound(w, r)
		return
	}
	ga := s.getAssignment(w, r, ns, name)
	if ga == nil {
		return
	}
	if r.URL.Query().Get(fieldUID) != string(ga.UID) {
		s.adminRefuse(w, r, id, routeAdmin, "Back to the Admin view", http.StatusConflict, changedTitle, changedAdminText)
		return
	}
	facts, ok := s.lifetimeFacts(w, r, id)
	if !ok {
		return
	}
	row := facts.row(ga)
	if ga.Spec.Kind == v1alpha1.KindLifetime && row.Blocked == "" {
		row.Blocked = "It is not a Timed reservation: a Lifetime request is decided on the Approvals page."
	}
	data, ok := s.adminPage(w, r, id, "assignments")
	if !ok {
		return
	}
	data.AdminL = &adminApprovalsPage{Switch: &row}
	s.render(w, r, "admin_approvals", data)
}

// lifetimeTarget makes the checks every decision and switch shares: the
// fresh review of update on the reservation and its read
// (adminAssignmentTarget), then the version the page showed: another object
// of that name is 404, a moved one 409.
func (s *Server) lifetimeTarget(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) *v1alpha1.GPUReservation {
	ga := s.adminAssignmentTarget(w, r, id, fresh, verbUpdate)
	if ga == nil {
		return nil
	}
	if err := r.ParseForm(); err != nil {
		s.refuseBadForm(w, r)
		return nil
	}
	if r.PostForm.Get(fieldUID) != string(ga.UID) {
		s.refuseNotFound(w, r)
		return nil
	}
	if r.PostForm.Get(formVersion) != ga.ResourceVersion {
		s.adminRefuse(w, r, id, routeAdminApprovals, "Back to the approvals", http.StatusConflict, changedTitle, changedAdminText)
		return nil
	}
	return ga
}

// lifetimeDecision is one administrator's write on a reservation's Lifetime.
type lifetimeDecision struct {
	// switchKind makes it the direct switch: a Timed reservation becomes an
	// approved Lifetime.
	switchKind bool
	decision   v1alpha1.ApprovalDecision
	reason     string
	event      string
	flash      string
}

func (s *Server) handleAdminApprove(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	s.decideLifetime(w, r, id, fresh, lifetimeDecision{decision: v1alpha1.DecisionApproved,
		event: reasonAdminLifetimeApproved, flash: "lifetime-approved"})
}

func (s *Server) handleAdminRefuse(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	s.decideLifetime(w, r, id, fresh, lifetimeDecision{decision: v1alpha1.DecisionRefused,
		event: reasonAdminLifetimeRefused, flash: "lifetime-refused"})
}

func (s *Server) handleAdminMakeLifetime(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	s.decideLifetime(w, r, id, fresh, lifetimeDecision{switchKind: true, decision: v1alpha1.DecisionApproved,
		event: reasonAdminLifetimeSet, flash: "lifetime-set"})
}

// decideLifetime makes the checks of d, in order, and writes it: the
// decision (and, for the switch, the kind) and the trail entry in one Update.
func (s *Server) decideLifetime(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker, d lifetimeDecision) {
	ga := s.lifetimeTarget(w, r, id, fresh)
	if ga == nil {
		return
	}
	back, backText := routeAdminApprovals, "Back to the approvals"
	if d.switchKind {
		back, backText = routeAdmin+"#"+ga.Namespace+"/"+ga.Name, "Back to the Admin view"
	}
	refuse := func(code int, title, msg string) { s.adminRefuse(w, r, id, back, backText, code, title, msg) }
	switch {
	case d.switchKind && (ga.Spec.Kind == v1alpha1.KindLifetime || ga.Spec.Approval != nil):
		refuse(http.StatusConflict, "Not a Timed reservation", "It is not a Timed reservation: a Lifetime request is decided on the Approvals page.")
		return
	case !d.switchKind && ga.Spec.Approval != nil:
		refuse(http.StatusConflict, "Decided already", "The request was already decided: a decision is final. Delete the reservation to undo it.")
		return
	case !d.switchKind && ga.Spec.Kind != v1alpha1.KindLifetime:
		refuse(http.StatusConflict, "Not a Lifetime request", "The reservation is not a Lifetime request (its user may have withdrawn it): there is nothing to decide.")
		return
	case ga.Spec.Requester != "" && ga.Spec.Requester == id.User:
		// O13: no administrator decides on his own request.
		s.log.Info("admin write refused: own request", "path", r.URL.Path, "user", id.User, "namespace", ga.Namespace)
		refuse(http.StatusForbidden, "Your own request", "You cannot decide on this reservation because you requested it: another administrator decides.")
		return
	}
	if d.decision == v1alpha1.DecisionRefused {
		d.reason = strings.TrimSpace(r.PostForm.Get(formReason))
		if d.reason == "" || !plainText(d.reason, maxReasonChars) {
			refuse(http.StatusUnprocessableEntity, invalidTitle, fmt.Sprintf(
				"A refusal needs a reason of at most %d characters, without control or invisible formatting characters: the requester reads it.", maxReasonChars))
			return
		}
	} else {
		facts, ok := s.lifetimeFacts(w, r, id)
		if !ok {
			return
		}
		// A courtesy check: the controller decides when it activates.
		if row := facts.row(ga); row.Blocked != "" {
			refuse(http.StatusConflict, "No room in the lifetime limit", "Nothing was done: the team's lifetime limit has no room. "+row.Blocked)
			return
		}
	}
	next := ga.DeepCopy()
	next.Spec.Approval = &v1alpha1.Approval{Decision: d.decision, By: id.User, Reason: d.reason}
	what := ""
	switch {
	case d.switchKind:
		next.Spec.Kind = v1alpha1.KindLifetime
		what = "Approved Lifetime for " + ga.Namespace + "/" + ga.Name + " (set directly, no request)"
	case d.decision == v1alpha1.DecisionApproved:
		what = "Approved Lifetime for " + ga.Namespace + "/" + ga.Name + " (requested by " + cmp.Or(ga.Spec.Requester, "unknown") + ")"
	default:
		what = "Refused Lifetime for " + ga.Namespace + "/" + ga.Name + ": " + d.reason
	}
	addTrail(next, s.newTrailEntry(id, what, ga.Generation+1))
	if !s.commitAdmin(w, r, id, next, false, back, backText) {
		return
	}
	s.adminAudit(r.Context(), id, verbUpdate, resourceAssignments, ga.Namespace, ga.Name, assignmentRef(next),
		d.event, what+" (by "+id.User+")", "what", what)
	redirectDone(w, r, back, d.flash)
}
