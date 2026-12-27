package portal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The Approvals page and the direct Lifetime switch (docs/architecture.md,
// section 5). Only an administrator decides a Lifetime request: the portal's
// ServiceAccount writes spec.approval on an UPDATE only (gpureservation-static-policy
// rules f to f3), after the fresh administrator check and the fresh review of
// update on that reservation. The decision and its trail entry go in one
// Update whose resourceVersion is the one the page showed.
const (
	routeAdminApprovals = "/admin/approvals"
	routeAdminApprove   = "/admin/approvals/{namespace}/{name}/approve"
	routeAdminRefuse    = "/admin/approvals/{namespace}/{name}/refuse"
	routeAdminLifetime  = "/admin/assignments/{namespace}/{name}/lifetime"
	// approvalsCap bounds the rows of the queue.
	approvalsCap = 200
	// approvalsStripCap bounds the rows of the strip "Waiting for you" on
	// Reservations (F9 Q5 answer B): the oldest; Approvals lists the others.
	approvalsStripCap = 5
	// formReason is the refusal's reason, shown to the requester;
	// maxReasonChars its longest (the CRD's bound).
	formReason     = "reason"
	maxReasonChars = 200
	// The events of the decisions.
	reasonAdminLifetimeApproved = "AdminLifetimeApproved"
	reasonAdminLifetimeRefused  = "AdminLifetimeRefused"
	reasonAdminLifetimeSet      = "AdminLifetimeSet"
	// The texts of the rules every page and write share.
	endedText    = "This reservation has ended. No decision is needed."
	notTimedText = "It is not a Timed reservation: a Lifetime request is decided on the Approvals page."
)

// endedPhases are the phases of a reservation that no longer runs. Expired
// is not one: in its grace an approval still activates it (decision 77).
var endedPhases = []v1alpha1.GPUReservationPhase{v1alpha1.PhaseReleasing, v1alpha1.PhaseFailed}

// decidable tells whether ga still runs at now, so that a decision on it
// means something: not being deleted, released or failed, and not released
// for inactivity or past its Expired grace, by the rule the controller
// closes a request with (reservation.LifetimeRequestClosed).
func decidable(ga *v1alpha1.GPUReservation, now time.Time) bool {
	return ga.DeletionTimestamp == nil && !slices.Contains(endedPhases, ga.Status.Phase) &&
		reservation.LifetimeRequestClosed(ga, now) == ""
}

// waitingDecision tells whether ga is a running Lifetime request no
// administrator decided yet at now.
func waitingDecision(ga *v1alpha1.GPUReservation, now time.Time) bool {
	return ga.Spec.Kind == v1alpha1.KindLifetime && ga.Spec.Approval == nil && decidable(ga, now)
}

// timedUndecided is the direct switch's rule on the spec: a Timed
// reservation with no decision.
func timedUndecided(ga *v1alpha1.GPUReservation) bool {
	return ga.Spec.Kind != v1alpha1.KindLifetime && ga.Spec.Approval == nil
}

// switchable tells whether the direct switch applies to ga at now.
func switchable(ga *v1alpha1.GPUReservation, now time.Time) bool {
	return timedUndecided(ga) && decidable(ga, now)
}

// ownRequest is O13: no administrator decides on his own request. A
// reservation that names no requester may be his own (whoever creates it with
// oc may leave the field empty), so it counts as his (security M1, decision a).
func ownRequest(ga *v1alpha1.GPUReservation, user string) bool {
	return ga.Spec.Requester == "" || ga.Spec.Requester == user
}

// ownText says why an administrator does not decide on ga, in the words of
// gpureservation-static-policy (rule f3), which refuses the same with oc.
func ownText(ga *v1alpha1.GPUReservation) string {
	if ga.Spec.Requester == "" {
		return "This reservation names no requester, so it may be your own request. Make it again in the portal, or with spec.requester set to the user name of who creates it, then an administrator decides."
	}
	return "You requested this reservation. Another administrator must decide."
}

// blockKind is why a decision cannot be taken now.
type blockKind int

const (
	blockNone blockKind = iota
	blockOwn
	blockNoTeam
	blockNotListed
	blockUnknown
	blockNoRoom
	blockDeviceGone
	blockMaintenance
	blockPoolRemoved
)

// blockTitles are the titles of the courtesy refusals (409).
var blockTitles = map[blockKind]string{
	blockNoTeam:      "No team",
	blockNotListed:   "Pool not listed",
	blockNoRoom:      "No room in the lifetime limit",
	blockDeviceGone:  "Slice no longer published",
	blockMaintenance: "Card in maintenance",
	blockPoolRemoved: "Pool being removed",
}

// approvalRow is a reservation as the queue and the switch's confirmation show it.
type approvalRow struct {
	Namespace, Name, UID, Version string
	Team, Level, Pool, PoolTitle  string
	Memory, Requester             string
	// Since is when it was requested; Ends the end date the reservation
	// runs to as Timed, nil when not set yet.
	Since time.Time
	Ends  *time.Time
	// Limit and Left are the team's lifetime limit in the pool and what is
	// left of it, in words; Percent is the share left. LimitZero tells that
	// no limit is chosen (0); Unknown that the limits cannot be read now.
	Limit, Left        string
	Percent            int
	LimitZero, Unknown bool
	// TeamLink is the team's page, where its own lifetime limit is set.
	TeamLink string
	// FixLink is the one-step fix of a limit of 0 (decision 41): the team's
	// form on the pool, the pool's form when the team has no GPUTeam, with
	// the request's size proposed and the save coming back to Approvals.
	FixLink string
	// Blocked says why the decision cannot be taken now; empty when it can.
	// Own tells that the administrator may have requested it (no decision at all).
	Blocked string
	Own     bool
	block   blockKind
}

// adminApprovalsPage is the data of the Approvals page, of the direct
// switch's confirmation (Switch set), or of the strip on Reservations.
type adminApprovalsPage struct {
	Rows   []approvalRow
	Total  int
	Capped bool
	Cap    int
	Switch *approvalRow
	// Problem says why the strip shows no row although Total wait.
	Problem string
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
// against its active Lifetime reservations (quota.LifetimeCheck). The limits
// come from the GPUPools: unreadable, they are not known, never 0.
func (f *lifetimeFacts) row(ga *v1alpha1.GPUReservation) approvalRow {
	m, _ := f.td.snap.Of(ga.Namespace)
	// What it counts against the limits, as every holding does
	// (quota.MemoryOf: N times the card memory on a whole-card pool).
	var card *resource.Quantity
	if i := slices.IndexFunc(f.inv.Pools, func(p PoolView) bool { return p.Name == ga.Spec.Pool }); i >= 0 {
		card = f.inv.Pools[i].cardMemory
	}
	memory, memoryKnown := quota.MemoryOf(ga, card)
	row := approvalRow{
		Namespace: ga.Namespace, Name: ga.Name, UID: string(ga.UID), Version: ga.ResourceVersion,
		Team: m.Team, Level: m.Level, Pool: ga.Spec.Pool, PoolTitle: poolTitle(f.inv.catalog, ga.Spec.Pool),
		Memory: gbText(&memory), Requester: ga.Spec.Requester, Since: ga.CreationTimestamp.UTC(),
		Own:      ownRequest(ga, f.admin),
		TeamLink: routeAdminTeams + "/" + url.PathEscape(m.Team),
		Unknown:  !f.inv.poolsKnown || !memoryKnown,
	}
	if n, whole := ga.Spec.WholeCards(); whole {
		row.Memory = fmt.Sprintf("%d whole card(s)", n)
		if memoryKnown {
			row.Memory += ", " + gbText(&memory)
		}
	}
	if ga.Status.ExpiresAt != nil {
		ends := ga.Status.ExpiresAt.UTC()
		row.Ends = &ends
	}
	st, listed := f.standing(m.Team, ga.Spec.Pool)
	var allowed bool
	var need resource.Quantity // the limit that would fit the request (round 5)
	if listed && !row.Unknown {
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
		need = limit.DeepCopy()
		need.Add(memory)
		need.Sub(left)
		if !limit.IsZero() {
			// In float: Value()*100 overflows int64 above 92 PB.
			row.Percent = min(100, int(float64(left.Value())/float64(limit.Value())*100))
		}
		allowed = quota.LifetimeCheck(quota.Request{Team: m.Team, Pool: ga.Spec.Pool, Namespace: ga.Namespace, Memory: memory},
			limit, st.Held).Allowed
	}
	maintenanceFrom, inMaintenance := cardMaintenance(f.inv.catalog, ga)
	switch {
	case row.Own:
		row.block, row.Blocked = blockOwn, ownText(ga)
	case poolRemovedHold(ga) != "":
		// Said first: no other cause can still end for it.
		row.block, row.Blocked = blockPoolRemoved, "No Lifetime can be activated: "+poolRemovedHold(ga)+"."
	case deviceGoneText(ga) != "":
		// A gone slice made Lifetime would count for ever (O8).
		row.block, row.Blocked = blockDeviceGone, "No Lifetime can be activated: "+deviceGoneText(ga)
	case inMaintenance:
		// An endless reservation runs past any maintenance date (Part B):
		// the controller holds its activation until the entry is cleared.
		row.block, row.Blocked = blockMaintenance, "No Lifetime can be activated while its card is in maintenance from "+
			maintenanceFrom.UTC().Format(maintenanceText)+": clear the maintenance on the Pools page first."
	case m.Team == "":
		row.block, row.Blocked = blockNoTeam, "Namespace "+ga.Namespace+" has no team now: no Lifetime can be activated in it."
	case !listed:
		row.block, row.Blocked = blockNotListed, "Pool "+ga.Spec.Pool+" is not one of the portal's pools: no Lifetime can be activated on it."
	case row.Unknown:
		row.block, row.Blocked = blockUnknown, "The lifetime limit cannot be read now: the GPUPools, or the card memory of a whole-card pool, cannot be read. Try again in a moment."
	case row.LimitZero:
		row.block = blockNoRoom
		row.Blocked = "The lifetime limit of team " + m.Team + " on " + row.PoolTitle + " is 0: choose a lifetime limit on the Pools page, or an override for the team on the Teams page."
		row.FixLink = limitPrefillLink(f.td, m.Team, ga.Spec.Pool, &memory)
	case !allowed:
		row.block = blockNoRoom
		row.Blocked = "Not enough lifetime limit: team " + m.Team + " has " + row.Left + " left of " + row.Limit + " on " + row.PoolTitle +
			", " + row.Memory + " needed. Raise it on the Pools or Teams page."
		row.FixLink = limitPrefillLink(f.td, m.Team, ga.Spec.Pool, &need)
	}
	return row
}

// The prefill of a lifetime-limit form opened from Approvals (decision 41),
// in the query of the form's page: the pool (queryPool), the size in whole GB
// and the return target, which is the one word backApprovals, never an
// address. The form sends the target back in formBack, and the save leads to
// Approvals.
const (
	queryLifetime = "lifetime"
	queryBack     = "back"
	formBack      = "back"
	backApprovals = "approvals"
)

// limitPrefillLink is the link of "Set a lifetime limit": the team's form
// when team has a GPUTeam, else the pool's (its limit applies to every team).
func limitPrefillLink(td *teamData, team, pool string, size *resource.Quantity) string {
	page := routeAdminPools
	if len(td.objectsOf(team)) > 0 {
		page = routeAdminTeams + "/" + url.PathEscape(team)
	}
	// The pool, the size, the target: in reading order, and the pool is a
	// listed pool (a plain name). A size that is not whole GB (set with oc)
	// proposes the next whole GB: the form reads whole GB, and a prefill
	// it cannot read would lose the return to Approvals with it.
	gb := strconv.FormatInt((size.Value()+(1<<30)-1)>>30, 10)
	return page + "?" + queryPool + "=" + url.QueryEscape(pool) + "&" + queryLifetime + "=" + gb +
		"&" + queryBack + "=" + backApprovals + "#" + formLifetimeLimit + "-" + url.QueryEscape(pool)
}

// limitPrefill reads the prefill of a form opened from Approvals: the pool,
// the limit and the return target are taken together or not at all, and only
// when the pool is listed, the limit is a positive whole number of GB (a
// lifetime limit is a quota, not a request size: any value the form reads)
// and the target is backApprovals. ok is false otherwise and the form shows
// what is set.
func limitPrefill(r *http.Request, cat *pools.Catalog) (pool, size string, ok bool) {
	q := r.URL.Query()
	pool, size = strings.TrimSpace(q.Get(queryPool)), strings.TrimSpace(q.Get(queryLifetime))
	if q.Get(queryBack) != backApprovals {
		return "", "", false
	}
	_, found := cat.Pool(pool)
	want, err := parseGB(size)
	if !found || err != nil || want == nil || want.Sign() <= 0 {
		return "", "", false
	}
	return pool, size, true
}

// doneTarget is where a save leads after it succeeded: Approvals when the
// form came from there (formBack is backApprovals), else def. Any other
// value of the field is def too: the target is never an address of the form.
func doneTarget(r *http.Request, def string) string {
	if r.PostForm.Get(formBack) == backApprovals {
		return routeAdminApprovals
	}
	return def
}

// standing is the standing of team in pool, computed once per team.
func (f *lifetimeFacts) standing(team, pool string) (poolStanding, bool) {
	if team == "" {
		return poolStanding{}, false
	}
	st, ok := f.memo[team]
	if !ok {
		// Team-wide, as the Admin Teams pages read it: the controller judges the level.
		st = f.inv.standings(team, teams.Lookup(f.td.objs, team), f.td.snap.Namespaces(team), pools.AnyLevel)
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
	waiting := waitingQueue(list.Items, s.now())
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
	data, ok := s.adminPage(w, r, id, "home")
	if !ok {
		return
	}
	s.setApprovalsWaiting(page.Total)
	data.AdminL, data.Live = page, s.pageVersion(r, id)
	s.render(w, r, "admin_approvals", data)
}

// waitingQueue is the reservations of items whose Lifetime request waits for
// a decision at now, the oldest first: the requests that waited longest.
func waitingQueue(items []v1alpha1.GPUReservation, now time.Time) []*v1alpha1.GPUReservation {
	var waiting []*v1alpha1.GPUReservation
	for i := range items {
		if waitingDecision(&items[i], now) {
			waiting = append(waiting, &items[i])
		}
	}
	slices.SortFunc(waiting, func(a, b *v1alpha1.GPUReservation) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name))
	})
	return waiting
}

// waitingStrip is the strip "Waiting for you" on Reservations (F9 Q5 answer
// B): the oldest approvalsStripCap requests of items with Approvals' rows and
// forms, nil when none waits. The rows need the teams and inv (nil: the
// inventory cannot be read); without them the strip says so and leads to
// Approvals, and the page still shows the reservations.
func (s *Server) waitingStrip(ctx context.Context, admin string, items []v1alpha1.GPUReservation, inv *InventoryView) *adminApprovalsPage {
	waiting := waitingQueue(items, s.now())
	if len(waiting) == 0 {
		return nil
	}
	page := &adminApprovalsPage{Total: len(waiting), Cap: approvalsStripCap, Rows: []approvalRow{}}
	if len(waiting) > approvalsStripCap {
		waiting, page.Capped = waiting[:approvalsStripCap], true
	}
	td, err := s.readTeams(ctx)
	if err != nil {
		s.log.Warn("reading the teams failed; the strip shows no request", "error", err)
	}
	if err != nil || inv == nil {
		page.Problem = "The requests cannot be shown here now."
		return page
	}
	facts := &lifetimeFacts{td: td, inv: inv, memo: map[string][]poolStanding{}, admin: admin}
	for _, ga := range waiting {
		page.Rows = append(page.Rows, facts.row(ga))
	}
	return page
}

// countUndecided counts the Lifetime requests of items that wait for a
// decision at now.
func countUndecided(items []v1alpha1.GPUReservation, now time.Time) int {
	n := 0
	for i := range items {
		if waitingDecision(&items[i], now) {
			n++
		}
	}
	return n
}

// waitingCount is the count of the Lifetime requests waiting for a decision
// as every administrator page shows it (decision 41): one value for every
// administrator, kept for approvalsWaitingTTL.
type waitingCount struct {
	mu    sync.Mutex
	n     int
	until time.Time
	// unread tells that n is a 0 kept after a list that failed.
	unread bool
	// flight makes the pages that find the count stale at the same moment
	// share one list (audit review-portal-admin L5).
	flight singleflight.Group
}

// approvalsWaiting is the count for the badge and the bell of an
// administrator's page: the one kept while it is fresh, else one list of the
// reservations, whichever page asks first. The list is shared by the pages
// that ask together, so it runs on a context of its own (the first page may
// be closed) with a short timeout. A list that fails counts 0 for this page;
// the 0 is kept for the cache's lifetime unless the failure is a context
// error, which says nothing about the cluster.
func (s *Server) approvalsWaiting(ctx context.Context) int {
	n, _ := s.approvalsCount(ctx)
	return n
}

// approvalsCount is approvalsWaiting with whether the count could be read:
// false after a list that failed (the 0 is then not a count), which the
// home says instead of "Nothing needs your action".
func (s *Server) approvalsCount(ctx context.Context) (n int, ok bool) {
	s.waiting.mu.Lock()
	n, until, unread := s.waiting.n, s.waiting.until, s.waiting.unread
	s.waiting.mu.Unlock()
	if s.now().Before(until) {
		return n, !unread
	}
	type count struct {
		n  int
		ok bool
	}
	v, _, _ := s.waiting.flight.Do("count", func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), approvalsListTimeout)
		defer cancel()
		var list v1alpha1.GPUReservationList
		if err := s.kube.List(ctx, &list); err != nil {
			s.log.Debug("the Lifetime requests waiting cannot be counted; no badge for a while", "error", err)
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return count{}, nil
			}
			// Kept too: an outage costs one list and one line per lifetime,
			// not one per page.
			s.keepApprovals(0, true)
			return count{}, nil
		}
		return count{s.setApprovalsWaiting(countUndecided(list.Items, s.now())), true}, nil
	})
	c := v.(count)
	return c.n, c.ok
}

// setApprovalsWaiting keeps n, counted by a page that listed the
// reservations anyway, for approvalsWaitingTTL, and returns it.
func (s *Server) setApprovalsWaiting(n int) int { return s.keepApprovals(n, false) }

// keepApprovals keeps n and whether it is a 0 kept after a failed list, under
// one lock.
func (s *Server) keepApprovals(n int, unread bool) int {
	s.waiting.mu.Lock()
	defer s.waiting.mu.Unlock()
	s.waiting.n, s.waiting.unread, s.waiting.until = n, unread, s.now().Add(approvalsWaitingTTL)
	return n
}

// adminBack is the Admin view's row of the reservation the path names.
func adminBack(r *http.Request) (string, string) {
	return routeAdmin + "#" + r.PathValue("namespace") + "/" + r.PathValue("name"), "Back to the Admin view"
}

// confirmTarget reads the reservation a confirmation page of the Admin view
// is for: a valid name, the object, and the version (uid) the table showed (409
// otherwise). It writes the response and returns nil when it cannot go on.
func (s *Server) confirmTarget(w http.ResponseWriter, r *http.Request, id auth.Identity) *v1alpha1.GPUReservation {
	ns, name := r.PathValue("namespace"), r.PathValue("name")
	if len(validation.IsDNS1123Label(ns)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		s.refuseNotFound(w, r)
		return nil
	}
	ga := s.getAssignment(w, r, ns, name)
	if ga == nil {
		return nil
	}
	if uid := r.URL.Query().Get(fieldUID); uid != "" && uid != string(ga.UID) {
		back, backText := adminBack(r)
		s.adminRefuse(w, r, id, back, backText, http.StatusConflict, changedTitle, changedMessage)
		return nil
	}
	return ga
}

// handleAdminLifetimeConfirm is GET on the direct switch's route: the
// confirmation for the version (uid) the table showed. It writes nothing.
func (s *Server) handleAdminLifetimeConfirm(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	ga := s.confirmTarget(w, r, id)
	if ga == nil {
		return
	}
	facts, ok := s.lifetimeFacts(w, r, id)
	if !ok {
		return
	}
	row := facts.row(ga)
	switch {
	case !decidable(ga, s.now()):
		row.Blocked = endedText
	case !timedUndecided(ga):
		row.Blocked = notTimedText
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
// of that name or a moved one is 409 leading back, as release and reclaim
// answer; an object that is gone stays 404.
func (s *Server) lifetimeTarget(
	w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker, back, backText string,
) *v1alpha1.GPUReservation {
	ga := s.adminAssignmentTarget(w, r, id, fresh, verbUpdate)
	if ga == nil {
		return nil
	}
	if err := r.ParseForm(); err != nil {
		s.refuseBadForm(w, r)
		return nil
	}
	if r.PostForm.Get(fieldUID) != string(ga.UID) || r.PostForm.Get(formVersion) != ga.ResourceVersion {
		s.adminRefuse(w, r, id, back, backText, http.StatusConflict, changedTitle, changedAdminText)
		return nil
	}
	return ga
}

// lifetimeWrite is one administrator's write on a reservation's Lifetime,
// after lifetimeTarget.
type lifetimeWrite struct {
	s              *Server
	w              http.ResponseWriter
	r              *http.Request
	id             auth.Identity
	ga             *v1alpha1.GPUReservation
	back, backText string
}

func (lw *lifetimeWrite) refuse(code int, title, msg string) {
	lw.s.adminRefuse(lw.w, lw.r, lw.id, lw.back, lw.backText, code, title, msg)
}

// decidable refuses a reservation that ended (409) or that the administrator
// may have requested (403), and tells whether the write goes on.
func (lw *lifetimeWrite) decidable() bool {
	switch {
	case !decidable(lw.ga, lw.s.now()):
		lw.refuse(http.StatusConflict, "Ended", endedText)
		return false
	case ownRequest(lw.ga, lw.id.User):
		lw.s.log.Info("admin write refused: own request", "path", lw.r.URL.Path, "user", lw.id.User, "namespace", lw.ga.Namespace)
		lw.refuse(http.StatusForbidden, "Your own request", ownText(lw.ga))
		return false
	}
	return true
}

// roomFor is the courtesy check of an activation (the controller decides when
// it activates): 409 with its reason when the portal's figure says no, 503
// when the figure cannot be read.
func (lw *lifetimeWrite) roomFor() bool {
	facts, ok := lw.s.lifetimeFacts(lw.w, lw.r, lw.id)
	if !ok {
		return false
	}
	row := facts.row(lw.ga)
	switch row.block {
	case blockNone:
		return true
	case blockUnknown:
		lw.s.log.Warn("an approval waits: the lifetime limits cannot be read", "user", lw.id.User, "namespace", lw.ga.Namespace)
		lw.s.refuseUnavailable(lw.w, lw.r)
		return false
	}
	lw.refuse(http.StatusConflict, blockTitles[row.block], "Nothing was done. "+row.Blocked)
	return false
}

// commit writes next, the decision (and, for the switch, the kind) with the
// trail entry what in one Update, records the event and leads back.
func (lw *lifetimeWrite) commit(next *v1alpha1.GPUReservation, what, event, flash string) {
	s, ga := lw.s, lw.ga
	addTrail(next, s.newTrailEntry(lw.id, what, ga.Generation+1))
	if !s.commitAdmin(lw.w, lw.r, lw.id, next, false, lw.back, lw.backText) {
		return
	}
	s.adminAudit(lw.r.Context(), lw.id, verbUpdate, resourceAssignments, ga.Namespace, ga.Name, assignmentRef(next),
		event, what+" (by "+lw.id.User+")", "what", what)
	redirectDone(lw.w, lw.r, lw.back, flash)
}

func (s *Server) handleAdminApprove(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	s.decideRequest(w, r, id, fresh, v1alpha1.DecisionApproved)
}

func (s *Server) handleAdminRefuse(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	s.decideRequest(w, r, id, fresh, v1alpha1.DecisionRefused)
}

// decideRequest approves or refuses a Lifetime request.
func (s *Server) decideRequest(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker, decision v1alpha1.ApprovalDecision) {
	lw := &lifetimeWrite{s: s, w: w, r: r, id: id, back: routeAdminApprovals, backText: "Back to the approvals"}
	if lw.ga = s.lifetimeTarget(w, r, id, fresh, lw.back, lw.backText); lw.ga == nil {
		return
	}
	ga := lw.ga
	switch {
	case ga.Spec.Approval != nil:
		lw.refuse(http.StatusConflict, "A decision has already been made.", "It is final. Undoing it requires deleting the reservation.")
		return
	case ga.Spec.Kind != v1alpha1.KindLifetime:
		lw.refuse(http.StatusConflict, "Not a Lifetime request", "The reservation is not a Lifetime request (its user may have withdrawn it): there is nothing to decide.")
		return
	case !lw.decidable():
		return
	}
	next := ga.DeepCopy()
	name := ga.Namespace + "/" + ga.Name
	if decision == v1alpha1.DecisionApproved {
		if !lw.roomFor() {
			return
		}
		next.Spec.Approval = &v1alpha1.Approval{Decision: decision, By: id.User}
		lw.commit(next, "Approved Lifetime for "+name+" (requested by "+ga.Spec.Requester+")", reasonAdminLifetimeApproved, "lifetime-approved")
		return
	}
	reason := strings.TrimSpace(r.PostForm.Get(formReason))
	if reason == "" || !plainText(reason, maxReasonChars) {
		lw.refuse(http.StatusUnprocessableEntity, invalidTitle, fmt.Sprintf(
			"A refusal needs a reason of at most %d characters, without control or invisible formatting characters: the requester reads it.", maxReasonChars))
		return
	}
	next.Spec.Approval = &v1alpha1.Approval{Decision: decision, By: id.User, Reason: reason}
	// The typed reason in the trail (decision 42); it stays whole in
	// spec.approval, the trail entry being bounded (addTrail).
	lw.commit(next, "Refused Lifetime for "+name+": "+reason, reasonAdminLifetimeRefused, "lifetime-refused")
}

// handleAdminMakeLifetime is the direct switch: a Timed reservation becomes
// an approved Lifetime.
func (s *Server) handleAdminMakeLifetime(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	lw := &lifetimeWrite{s: s, w: w, r: r, id: id}
	lw.back, lw.backText = adminBack(r)
	if lw.ga = s.lifetimeTarget(w, r, id, fresh, lw.back, lw.backText); lw.ga == nil {
		return
	}
	ga := lw.ga
	if !timedUndecided(ga) {
		lw.refuse(http.StatusConflict, "Not a Timed reservation", notTimedText)
		return
	}
	if !lw.decidable() || !lw.roomFor() {
		return
	}
	next := ga.DeepCopy()
	next.Spec.Kind = v1alpha1.KindLifetime
	next.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: id.User}
	lw.commit(next, "Approved Lifetime for "+ga.Namespace+"/"+ga.Name+" (set directly, no request)", reasonAdminLifetimeSet, "lifetime-set")
}

// approvalsWaitingTTL is how long the count of the Lifetime requests waiting
// for a decision (the badge and the bell of every administrator page,
// decision 41) is reused before the reservations are listed again.
const approvalsWaitingTTL = 10 * time.Second

// approvalsListTimeout bounds the shared list of the count.
const approvalsListTimeout = 5 * time.Second
