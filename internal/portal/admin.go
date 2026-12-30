package portal

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Routes of the Admin view (docs/architecture.md, sections 5 and 6). Every
// one answers 404 to a user who is not an administrator (IsAdminFresh on
// every request, never a cached answer), so the surface is not advertised.
const (
	routeAdmin              = "/admin"
	routeAdminRenew         = "/admin/assignments/{namespace}/{name}/renew"
	routeAdminDelete        = "/admin/assignments/{namespace}/{name}/delete"
	routeAdminFragmentation = "/admin/fragmentation"
	routeAdminPools         = "/admin/pools"
)

// Events the Admin view records, and what it reads of the history.
const (
	reasonAdminDeleted = "AdminDeleted"
	reasonAdminRenewed = "AdminRenewed"
	// reasonPortalRenewed and reasonPortalReleased record a user's renewal
	// and release through the portal.
	reasonPortalRenewed  = "PortalRenewed"
	reasonPortalReleased = "PortalReleased"
	// eventComponent is the source of the events the portal records.
	eventComponent = "opengpuaas-portal"
	// reasonAdminPoolSaved and reasonAdminTeamSaved record a write of the
	// Pools and Teams pages on the GPUPool or GPUTeam (cluster-scoped: the
	// event lives in the application's namespace).
	reasonAdminPoolSaved = "AdminPoolSaved"
	reasonAdminTeamSaved = "AdminTeamSaved"
	// reasonAdminPoolCreated records the creation of a managed pool on its
	// GPUPoolClass.
	reasonAdminPoolCreated = "AdminPoolCreated"
	// reasonAdminPoolNodes records a change of the nodes of a managed pool.
	reasonAdminPoolNodes = "AdminPoolNodesChanged"
	// reasonAdminPoolDeleted records that its deletion was asked.
	reasonAdminPoolDeleted = "AdminPoolDeleted"
	// kindGPUReservation is the involvedObject.kind of an assignment's events;
	// kindGPUPool and kindGPUTeam those of the Pools and Teams writes,
	// kindOpenGPUaaS that of the MIG switches (labelled Install, round 7).
	kindGPUReservation = "GPUReservation"
	kindGPUPool        = "GPUPool"
	kindGPUTeam        = "GPUTeam"
	kindOpenGPUaaS     = "OpenGPUaaS"
	// eventTimeout bounds the creation of an event once the write is made.
	eventTimeout = 10 * time.Second
	// historySize is the number of events the history shows.
	historySize = 50
	// maxHistoryEvents bounds the events read of one kind for the history,
	// ten at a time (eachEvent), and historyReadTime the time that takes, so
	// that the page's cost is bounded however busy the cluster is, or however
	// long the events a team writes. Events live for an hour or a few by
	// default, so a bound is reached only on a very busy cluster, and the page
	// then says so.
	maxHistoryEvents = 500
	historyReadTime  = 5 * time.Second
	// maxEventField bounds the texts kept of an event besides its message,
	// the longest an object's name has: the API bounds none of them.
	maxEventField = 253
	// historyCacheTTL is how long the history read is reused, for every
	// administrator (each still passes the fresh admin check first); an
	// event the portal records drops it at once.
	historyCacheTTL = 10 * time.Second
	// adminTableCap is the most assignments the table shows: the page stays
	// small and quick to render however many there are, and says how many
	// it leaves out (the filters narrow it).
	adminTableCap = 200
	// namespaceGetMax is the most namespaces read one by one for the
	// table's rows; above it, the namespaces are listed in one call.
	namespaceGetMax = 8
	// Query parameters of the assignments page.
	queryNamespace = "namespace"
	queryPhase     = "phase"
	timeFormat     = "2006-01-02 15:04 UTC"
)

// adminPhases are the phases the assignments page filters on.
var adminPhases = []string{
	string(v1alpha1.PhasePending), string(v1alpha1.PhaseReserved), string(v1alpha1.PhaseExpired),
	string(v1alpha1.PhaseReleasing), string(v1alpha1.PhaseFailed),
}

// phaseOption is a phase in the filter: the query value is the API's phase,
// the label the page's word for it.
type phaseOption struct{ Value, Label string }

// adminPhaseOptions are adminPhases with the words of the status chip.
func adminPhaseOptions() []phaseOption {
	out := make([]phaseOption, len(adminPhases))
	for i, ph := range adminPhases {
		word, _, _ := statusChip(v1alpha1.GPUReservationPhase(ph), "", ph == string(v1alpha1.PhaseExpired), false)
		if ph == string(v1alpha1.PhaseFailed) {
			// The filter knows no reason; its rows read Refused or Failed (review L1).
			word = statusRefused + " or " + strings.ToLower(statusFailed)
		}
		out[i] = phaseOption{Value: ph, Label: word}
	}
	return out
}

// isAdminPath tells whether path belongs to the Admin view.
func isAdminPath(path string) bool {
	return path == routeAdmin || strings.HasPrefix(path, routeAdmin+"/")
}

// requireAdmin asks, without the cache, whether id is an administrator. It
// writes 404 when not (503 when the review fails) and returns false.
func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request, id auth.Identity) bool {
	ok, err := s.checker.IsAdminFresh(r.Context(), id)
	if err != nil {
		s.log.Error("admin check failed", "path", r.URL.Path, "user", id.User, "error", err)
		s.refuseUnavailable(w, r)
		return false
	}
	if !ok {
		s.log.Info("admin route refused: not an administrator", "path", r.URL.Path, "user", id.User)
		s.refuseNotFound(w, r)
		return false
	}
	return true
}

// adminAudit logs one line for an administrator's write, with attrs (key,
// value pairs) after the fixed ones, and, when ref is set, records a Normal
// event on that object. A failed event is logged; the write stands.
func (s *Server) adminAudit(ctx context.Context, id auth.Identity, verb, resource, ns, name string, ref *corev1.ObjectReference, reason, msg string, attrs ...any) {
	ctx, cancel := s.auditContext(ctx, eventTimeout)
	defer cancel()
	s.auditWithin(ctx, id, verb, resource, ns, name, ref, reason, msg, attrs...)
}

// auditContext is the time for the record of a write that was made, at most
// within. The write stands whatever happens to the request: the event is
// recorded even when the browser went away, and before the listener stops
// writing: the page must still say so.
func (s *Server) auditContext(ctx context.Context, within time.Duration) (context.Context, context.CancelFunc) {
	end := time.Now().Add(within)
	if limit, ok := ctx.Deadline(); ok {
		// The request began RequestTimeout before its limit.
		if last := limit.Add(WriteTimeout - s.cfg.RequestTimeout - time.Second); last.Before(end) {
			end = last
		}
	}
	return context.WithDeadline(context.WithoutCancel(ctx), end)
}

// auditWithin is adminAudit in the time of ctx.
func (s *Server) auditWithin(ctx context.Context, id auth.Identity, verb, resource, ns, name string, ref *corev1.ObjectReference, reason, msg string, attrs ...any) {
	s.log.Info("admin write", append([]any{"admin", id.User, "verb", verb, "resource", resource, "object", name, "namespace", ns}, attrs...)...)
	if ref == nil {
		return
	}
	if err := s.recordEvent(ctx, ref, reason, msg); err != nil {
		s.log.Warn("recording an event failed", "namespace", ref.Namespace, "object", ref.Name, "reason", reason, "error", err)
	}
}

// eventNamespace is where the event on ref lives: the object's namespace, or,
// for a cluster-scoped object (GPUPool, GPUTeam), the default namespace, as
// client-go's event recorder does: the API server refuses an event whose
// involved object has no namespace anywhere else.
func eventNamespace(ref *corev1.ObjectReference) string {
	if ref.Namespace != "" {
		return ref.Namespace
	}
	return metav1.NamespaceDefault
}

// recordEvent creates a Normal core event on the object ref, in
// eventNamespace(ref).
func (s *Server) recordEvent(ctx context.Context, ref *corev1.ObjectReference, reason, msg string) error {
	ns := eventNamespace(ref)
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	now := metav1.NewTime(s.now())
	base := ref.Name
	if len(base) > 200 {
		base = base[:200]
	}
	ev := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Name:      base + "." + strconv.FormatInt(now.UnixNano(), 16) + hex.EncodeToString(suffix),
			Namespace: ns,
		},
		InvolvedObject: *ref,
		Reason:         reason,
		Message:        truncateMessage(msg),
		Type:           corev1.EventTypeNormal,
		Source:         corev1.EventSource{Component: eventComponent},
		FirstTimestamp: now,
		LastTimestamp:  now,
		Count:          1,
	}
	if err := s.kube.Create(ctx, ev); err != nil {
		return err
	}
	s.dropHistory()
	return nil
}

// assignmentRef is the event reference of ga.
func assignmentRef(ga *v1alpha1.GPUReservation) *corev1.ObjectReference {
	return &corev1.ObjectReference{
		Kind: kindGPUReservation, APIVersion: v1alpha1.GroupVersion.String(),
		Namespace: ga.Namespace, Name: ga.Name, UID: ga.UID,
	}
}

// adminFlow is the flow of the Admin view's assignments page for ga.
func adminFlow(ga *v1alpha1.GPUReservation) assignmentFlow {
	return assignmentFlow{
		back: routeAdmin + "#" + ga.Namespace + "/" + ga.Name, backText: "Back to the Admin view",
		action: "/admin/assignments/" + ga.Namespace + "/" + ga.Name + "/delete", verb: "Delete",
		active: "admin", admin: true,
	}
}

// adminPage is the page data of an Admin view page, for an administrator.
func (s *Server) adminPage(w http.ResponseWriter, r *http.Request, id auth.Identity, section string) (pageData, bool) {
	tok, err := s.csrf.Token(w, r, id)
	if err != nil {
		s.log.Error("issuing a CSRF token failed", "error", err)
		s.refuseInternal(w, r)
		return pageData{}, false
	}
	return pageData{User: id.User, Admin: true, Active: "admin", AdminSection: section, CSRF: tok,
		CacheSeconds: int(InventoryCacheTTL.Seconds())}, true
}

// eventView is one event of the history.
type eventView struct {
	Type, Reason, Message, Namespace, Name string
	// When is the event's last time, in UTC.
	When time.Time
	// Object names the object of the event: namespace/name for an
	// assignment, "GPUPool name" or "GPUTeam name" for the other kinds.
	Object string
	// Source is the reporting controller or source component the event
	// claims (the writer sets it, so it can be forged);
	// Unverified tells that it claims neither the portal nor the controller;
	// an unmarked row is not thereby authentic.
	// Best effort: whoever may create events in a namespace may name any
	// source.
	Source     string
	Unverified bool
	Count      int32
}

// adminAssignmentsPage is the data of the Admin view's assignments page.
type adminAssignmentsPage struct {
	// Namespace and Phase are the filters applied ("" for all).
	Namespace, Phase string
	Phases           []phaseOption
	// Namespaces are the namespaces that hold assignments, for the filter.
	Namespaces []string
	// Assignments are the rows shown: the first TableCap of those that
	// match the filters, by namespace and name, or by the usage sort of
	// Sort ("" for none, a leading "-" when reversed).
	Assignments []reservationRow
	Sort        string
	SortLabel   string
	// Total is the number of assignments before the filters, Matching the
	// number that match them; Capped tells that rows were left out.
	Total, Matching int
	Capped          bool
	TableCap        int
	Problem         string
	// Events are the history, newest first.
	Events        []eventView
	EventsProblem string
	// EventsCapped tells that more events exist than were read; EventsRead
	// is the most events read.
	EventsCapped bool
	EventsRead   int
	// HistorySeconds is the longest age of the history shown.
	HistorySeconds int
	// TeamLabel is the team label key in force, for the cluster
	// administrator's command that gives a namespace its team back; empty
	// when it cannot be read.
	TeamLabel string
	// SourceDown is since when the activity source is unavailable (every
	// measured reservation Unknown), for the line under the table; empty
	// while it is not.
	SourceDown string
	// Tiles are the figures over the table (adminTiles).
	Tiles []tile
}

func (s *Server) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	ctx := r.Context()
	q := r.URL.Query()
	page := &adminAssignmentsPage{Phases: adminPhaseOptions(), Assignments: []reservationRow{}, Events: []eventView{},
		TableCap: adminTableCap, EventsRead: maxHistoryEvents, HistorySeconds: int(historyCacheTTL.Seconds())}
	if ns := q.Get(queryNamespace); ns != "" {
		if len(validation.IsDNS1123Label(ns)) > 0 {
			page.Problem = "Invalid namespace name. Namespace filter ignored."
		} else {
			page.Namespace = ns
		}
	}
	if ph := q.Get(queryPhase); ph != "" {
		if slices.Contains(adminPhases, ph) {
			page.Phase = ph
		} else {
			page.Problem = "Invalid phase. Phase filter ignored."
		}
	}
	column, desc, serr := parseSort(q.Get(querySort))
	switch {
	case q.Get(querySort) == "":
	case serr != nil:
		page.Problem = strings.TrimSpace(page.Problem + " The sort is not a column; it is ignored.")
	default:
		page.Sort = q.Get(querySort)
		page.SortLabel = map[string]string{
			sortPeak: "Peak / reserved", sortUse: "GPU use", sortActivity: "Last activity",
			sortState: "State", sortSuggested: "Suggested size",
		}[column]
		if desc {
			page.SortLabel += " (descending)"
		}
	}
	var list v1alpha1.GPUReservationList
	if err := s.kube.List(ctx, &list); err != nil {
		s.log.Error("listing the assignments failed", "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	seen := map[string]bool{}
	var matching []*v1alpha1.GPUReservation
	for i := range list.Items {
		a := &list.Items[i]
		if !seen[a.Namespace] {
			seen[a.Namespace] = true
			page.Namespaces = append(page.Namespaces, a.Namespace)
		}
		if (page.Namespace != "" && a.Namespace != page.Namespace) || (page.Phase != "" && string(a.Status.Phase) != page.Phase) {
			continue
		}
		matching = append(matching, a)
	}
	page.Total, page.Matching = len(list.Items), len(matching)
	if since, down := sourceDownSince(list.Items); down {
		page.SourceDown = since.Format(timeFormat)
	}
	slices.Sort(page.Namespaces)
	slices.SortFunc(matching, func(a, b *v1alpha1.GPUReservation) int {
		if page.Sort != "" {
			return compareUsage(a, b, column, desc)
		}
		return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
	})
	// The sort comes before the cap: the rows shown are the first by it.
	if len(matching) > adminTableCap {
		matching, page.Capped = matching[:adminTableCap], true
	}
	// The policy parameters are read once: the keys and the maximum durations.
	params, perr := s.readParams(ctx)
	keys, err := s.keysOf(params, perr)
	if err != nil {
		s.log.Warn("the team label key cannot be read", "error", err)
		page.Problem = strings.TrimSpace(page.Problem + " The team label key cannot be read now: the namespaces' current teams are not shown.")
	}
	page.TeamLabel = keys.Team
	infos := s.adminNamespaceInfos(ctx, matching, keys, s.levelSettingsOf(params, perr))
	// The cached inventory: the pools' names for the rows, the cards for a tile.
	var cat *pools.Catalog
	inv, err := s.inventory.View(ctx, false)
	if err != nil {
		s.log.Warn("inventory unavailable; pools and devices are shown by their raw names", "error", err)
		inv = nil
	} else {
		cat = inv.catalog
	}
	now := s.now()
	titles := poolTitles(cat)
	for _, a := range matching {
		info := infos[a.Namespace]
		v := s.assignmentView(a, true, info.timed, now, cat)
		// An assignment that lost its team access cannot be renewed
		// (assignmentView); the reason names the namespace's team now.
		v.CanMakeLifetime = switchable(a, now)
		v.AccessWithdrawn = accessWithdrawn(a, info.team)
		if v.AccessWithdrawn != "" {
			v.AccessReason = meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionTeamAccess).Reason
		}
		// The panel shows the end date once, as a <time>: the sentences
		// shared with My reservations say "its end date" here.
		v.Notice, v.ChipNote = withoutDate(v.Notice, v.ExpiresText), withoutDate(v.ChipNote, v.ExpiresText)
		for i := range v.Holds {
			v.Holds[i] = withoutDate(v.Holds[i], v.ExpiresText)
		}
		// The maintenance sentence once, as the Problem (decision 42).
		v.MaintenanceHold = withoutDate(v.MaintenanceHold, v.ExpiresText)
		v.Holds = slices.DeleteFunc(v.Holds, func(h string) bool { return h != "" && h == v.MaintenanceHold })
		row := reservationRow{AssignmentView: v, PoolSlice: poolSlice(a, v.PoolTitle, v.WholeCard), Decide: waitingDecision(a, now)}
		row.HoldsDevice = holdsDevice(a)
		row.Problem, row.ProblemText = adminProblem(a, &v)
		if row.Problem == "Idle" {
			row.ProblemText = "" // the panel's Usage state says it (round 6)
		}
		// The controller's words, as assignmentView titles its own (F15 c);
		// the Status line here is the one page that shows the raw message.
		row.ProblemText, row.Message = titles.of(row.ProblemText), titles.of(row.Message)
		page.Assignments = append(page.Assignments, row)
	}
	events, capped, err := s.historyEvents(ctx)
	if err != nil {
		s.log.Error("listing the assignment events failed", "error", err)
		page.EventsProblem = "The history cannot be read now."
	} else {
		// The cache is shared: the titles go on a copy.
		page.Events, page.EventsCapped = slices.Clone(events), capped
		for i := range page.Events {
			e := &page.Events[i]
			e.Message = titles.of(e.Message)
			// Only a pool's own label: a team or a namespace may share a
			// pool's name.
			if name, ok := strings.CutPrefix(e.Object, kindGPUPool+" "); ok {
				e.Object = kindGPUPool + " " + titles.of(name)
			}
		}
	}
	data, ok := s.adminPage(w, r, id, "assignments")
	if !ok {
		return
	}
	// The requests waiting, from the list this page reads anyway; the badge
	// and the bell take the count from the cache render fills.
	page.Tiles = adminTiles(list.Items, s.setApprovalsWaiting(countUndecided(list.Items, s.now())), inv, page.SourceDown != "")
	data.AdminL = s.waitingStrip(ctx, id.User, list.Items, inv)
	data.AdminA, data.Live = page, s.pageVersion(r, id)
	s.render(w, r, "admin", data)
}

// tileWord is the status word of a phase in the Reservations tile's counts
// ("3 ready to use, 1 waiting"), the lower-case words of the status chip.
var tileWord = map[v1alpha1.GPUReservationPhase]string{
	v1alpha1.PhaseReserved:  "ready to use",
	v1alpha1.PhasePending:   "waiting",
	v1alpha1.PhaseExpired:   "ending",
	v1alpha1.PhaseReleasing: "freeing the GPU",
	v1alpha1.PhaseFailed:    "failed",
}

// adminTiles are the tiles of the Admin landing page (decision 34): counts
// over every reservation listed, before the filters, the requests waiting
// for a decision, and the cards of inv; nil inv (the inventory cannot be
// read) leaves the Cards tile out rather than show a figure it cannot know.
// sourceDown (the activity source is unavailable) makes the Idle tile say
// that nothing is measured instead of a count (decision 42).
func adminTiles(items []v1alpha1.GPUReservation, waiting int, inv *InventoryView, sourceDown bool) []tile {
	named := []v1alpha1.GPUReservationPhase{v1alpha1.PhaseReserved, v1alpha1.PhasePending, v1alpha1.PhaseExpired,
		v1alpha1.PhaseReleasing, v1alpha1.PhaseFailed}
	phases := map[v1alpha1.GPUReservationPhase]int{}
	idle, other, onList := 0, 0, 0
	for i := range items {
		a := &items[i]
		if waitingOf(a) != nil {
			onList++ // on a waiting list: "waiting", the chip's word, not its phase
			continue
		}
		if !slices.Contains(named, a.Status.Phase) {
			other++ // not reconciled yet, or a phase this page does not name
		}
		phases[a.Status.Phase]++
		// Idle means a running reservation: not one in its expiry grace,
		// being released, or deleted.
		if a.Status.Phase == v1alpha1.PhaseReserved && a.DeletionTimestamp == nil &&
			meta.IsStatusConditionTrue(a.Status.Conditions, v1alpha1.ConditionIdle) {
			idle++
		}
	}
	var counts []string
	for _, ph := range named {
		n := phases[ph]
		if ph == v1alpha1.PhasePending {
			n += onList // one word for the wait: a queued request is waiting too
		}
		if n > 0 {
			counts = append(counts, strconv.Itoa(n)+" "+tileWord[ph])
		}
	}
	if other > 0 {
		counts = append(counts, strconv.Itoa(other)+" other")
	}
	if len(counts) == 0 {
		counts = []string{"none yet"}
	}
	idleTile := tile{Label: "Idle", Figure: strconv.Itoa(idle), Note: "ready to use, no GPU activity"}
	if sourceDown {
		idleTile = tile{Label: "Idle", Figure: "not measured", Note: "no usage reading for any device"}
	}
	tiles := []tile{
		{Label: "Reservations", Figure: strconv.Itoa(len(items)), Note: strings.Join(counts, ", ")},
		{Label: "Waiting for approval", Figure: strconv.Itoa(waiting), Note: "Lifetime requests; see Approvals"},
		idleTile,
	}
	if inv != nil {
		tiles = append(tiles, cardsTile(inv))
	}
	return tiles
}

// adminNamespaceInfo is what the table needs of an assignment's namespace.
type adminNamespaceInfo struct {
	team  string            // its team now, under the keys in force; "" for none
	timed reservation.Timed // the Timed durations of its service level
}

// adminNamespaceInfos reads the namespaces of rows once each: a get per
// namespace when they are few, else one list of every namespace, so the API
// calls of the page do not grow with its rows. An unreadable namespace has
// no known team and no known Timed durations; admission still applies the
// real limit.
func (s *Server) adminNamespaceInfos(ctx context.Context, rows []*v1alpha1.GPUReservation, keys teams.Keys, levels levelSettings) map[string]adminNamespaceInfo {
	var names []string
	for _, a := range rows {
		if !slices.Contains(names, a.Namespace) {
			names = append(names, a.Namespace)
			if len(names) > namespaceGetMax {
				break
			}
		}
	}
	objs := map[string]*corev1.Namespace{}
	if len(names) > namespaceGetMax {
		var list corev1.NamespaceList
		if err := s.kube.List(ctx, &list); err != nil {
			s.log.Warn("listing the namespaces failed", "error", err)
		}
		for i := range list.Items {
			objs[list.Items[i].Name] = &list.Items[i]
		}
	} else {
		for _, n := range names {
			var obj corev1.Namespace
			if err := s.kube.Get(ctx, client.ObjectKey{Name: n}, &obj); err == nil {
				objs[n] = &obj
			}
		}
	}
	infos := map[string]adminNamespaceInfo{}
	for _, a := range rows {
		if _, ok := infos[a.Namespace]; ok {
			continue
		}
		obj := objs[a.Namespace]
		var info adminNamespaceInfo
		info.timed = levels.of(obj).timed
		if obj != nil {
			info.team = keys.TeamOf(obj.Labels)
		}
		infos[a.Namespace] = info
	}
	return infos
}

// historyCache holds the last history read, shared by the administrators'
// requests (each passes its own fresh admin check first): a burst of loads
// of /admin costs one read, and a cold cache is filled by one request at a
// time, the one that holds turn. mu guards the rest and is never held during
// a call.
type historyCache struct {
	turn   chan struct{}
	mu     sync.Mutex
	at     time.Time
	valid  bool
	events []eventView
	capped bool
	drops  int // how often it was dropped
}

// dropHistory forgets the cached history, after the portal recorded an
// event, so the next page shows it. It does not wait for a read under way,
// whose result is then not kept.
func (s *Server) dropHistory() {
	s.history.mu.Lock()
	s.history.valid = false
	s.history.drops++
	s.history.mu.Unlock()
}

// cached is the history while it is young enough, and how often it was
// dropped so far.
func (c *historyCache) cached(now time.Time) (events []eventView, capped, ok bool, drops int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.events, c.capped, c.valid && !now.Before(c.at) && now.Sub(c.at) < historyCacheTTL, c.drops
}

// historyEvents returns the last historySize events of GPUReservations (in
// every namespace), GPUPools and GPUTeams (in the default namespace), newest
// first, and whether more were left unread of any kind: maxHistoryEvents of
// each at most, reused for historyCacheTTL. Past historyTime, its wait for
// another load's read included, it is what was read until then. A failed read
// is not cached.
func (s *Server) historyEvents(request context.Context) ([]eventView, bool, error) {
	ctx, cancel := context.WithTimeout(request, s.historyTime)
	defer cancel()
	c := &s.history
	select {
	case c.turn <- struct{}{}:
		defer func() { <-c.turn }()
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil { // also when both were ready
		return nil, false, err
	}
	events, capped, ok, drops := c.cached(s.now())
	if ok {
		return events, capped, nil
	}
	// The assignments' events in every namespace, and those of the Pools and
	// Teams writes, which live in the default namespace (GPUPool and GPUTeam
	// are cluster-scoped). Whoever may create events
	// there may write one that names any object: the row shows the source the
	// writer claims and marks a source that is neither the portal nor the
	// controller, which is a hint, not proof (the writer chooses the source).
	sources := []struct{ kind, ns string }{
		{kindGPUReservation, ""},
		{kindGPUPool, metav1.NamespaceDefault},
		{kindGPUTeam, metav1.NamespaceDefault},
		{kindOpenGPUaaS, metav1.NamespaceDefault},
	}
	// The kinds take turns, a page of events each: a flood of one, which a
	// team can write, does not keep the others from being read.
	type result struct {
		views  []eventView
		capped bool
	}
	results := make([]result, len(sources))
	var g errgroup.Group
	for n, src := range sources {
		g.Go(func() error {
			r := &results[n]
			var err error
			r.capped, err = s.eachEvent(ctx, maxHistoryEvents, func(e *corev1.Event) {
				if v, ok := eventViewOf(e, src.kind); ok {
					r.views = append(r.views, v)
				}
			}, client.MatchingFields{"involvedObject.kind": src.kind}, client.InNamespace(src.ns))
			if err != nil && ctx.Err() != nil && request.Err() == nil {
				r.capped = true // the time is over: what was read counts
				return nil
			}
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, false, err
	}
	var out []eventView
	capped = false
	for _, r := range results {
		out = append(out, r.views...)
		capped = capped || r.capped
	}
	if err := ctx.Err(); err != nil && len(out) == 0 {
		return nil, false, err // nothing in time is no empty history
	}
	slices.SortStableFunc(out, func(a, b eventView) int { return b.When.Compare(a.When) })
	if len(out) > historySize {
		out = slices.Clip(out[:historySize])
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at, c.valid, c.events, c.capped = s.now(), c.drops == drops, out, capped
	return out, capped, nil
}

// adminAssignmentTarget reads the assignment an administrator's write names,
// after the fresh check of the exact right on that object (the opengpuaas-admin
// role grants it everywhere): the portal makes no write the administrator
// could not make with oc. It writes the response and returns nil when it
// cannot go on.
func (s *Server) adminAssignmentTarget(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker, verb string) *v1alpha1.GPUReservation {
	if !s.allowWrite(w, r, id) {
		return nil
	}
	ns, name := r.PathValue("namespace"), r.PathValue("name")
	if len(validation.IsDNS1123Label(ns)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		s.refuseNotFound(w, r)
		return nil
	}
	ok, err := fresh.CanFresh(r.Context(), id, verb, auth.APIGroup, resourceAssignments, ns, name)
	if err != nil {
		s.log.Error("access review failed", "user", id.User, "namespace", ns, "error", err)
		s.refuseUnavailable(w, r)
		return nil
	}
	if !ok {
		s.log.Info("admin write refused: the administrator lacks "+verb+" on the gpureservation", "path", r.URL.Path, "user", id.User, "namespace", ns)
		s.refuseNotAllowed(w, r, ns)
		return nil
	}
	return s.getAssignment(w, r, ns, name)
}

func (s *Server) handleAdminRenew(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	ga := s.adminAssignmentTarget(w, r, id, fresh, verbPatch)
	if ga == nil {
		return
	}
	if !s.checkTeam(w, r, id, ga.Namespace) {
		return
	}
	s.renewAssignment(w, r, id, adminFlow(ga), ga)
}

func (s *Server) handleAdminDelete(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	ga := s.adminAssignmentTarget(w, r, id, fresh, verbDelete)
	if ga == nil {
		return
	}
	s.releaseAssignment(w, r, id, adminFlow(ga), ga)
}

// handleAdminDeleteConfirm is GET on the delete route: the confirmation of
// the delete of an assignment pods use, for the version (uid) the page
// showed. It writes nothing.
func (s *Server) handleAdminDeleteConfirm(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	ga := s.confirmTarget(w, r, id)
	if ga == nil {
		return
	}
	s.renderConfirmIn(w, r, id, adminFlow(ga), ga)
}

// userEvent records a Normal event on ga for a user's write through the
// portal; a failure is logged, the write stands.
func (s *Server) userEvent(ctx context.Context, ga *v1alpha1.GPUReservation, reason, msg string) {
	if err := s.recordEvent(ctx, assignmentRef(ga), reason, msg); err != nil {
		s.log.Warn("recording an event failed", "namespace", ga.Namespace, "object", ga.Name, "reason", reason, "error", err)
	}
}

// eventViewOf is the row of event e for the history of kind, false when e is
// not an event of that kind of this API. Whoever may create events in a
// namespace may write one that names the controller, and the API server
// accepts there one whose object is of another namespace, or a pool given that
// namespace. So an event must be where the controller writes it: the object's
// namespace, the default one for a cluster-scoped object.
func eventViewOf(e *corev1.Event, kind string) (eventView, bool) {
	ours := strings.HasPrefix(e.InvolvedObject.APIVersion, v1alpha1.GroupVersion.Group+"/")
	if e.InvolvedObject.Kind != kind || !ours {
		return eventView{}, false
	}
	home := e.InvolvedObject.Namespace
	if kind != kindGPUReservation { // cluster-scoped
		home = eventNamespace(&e.InvolvedObject)
		if home != metav1.NamespaceDefault {
			return eventView{}, false
		}
	}
	if e.Namespace != home {
		return eventView{}, false
	}
	when := e.LastTimestamp.Time
	if when.IsZero() {
		when = e.EventTime.Time
	}
	if when.IsZero() {
		when = e.CreationTimestamp.Time
	}
	source := e.ReportingController
	if source == "" {
		source = e.Source.Component
	}
	name := truncateText(e.InvolvedObject.Name, maxEventField)
	label := e.InvolvedObject.Namespace + "/" + name
	switch kind {
	case kindOpenGPUaaS:
		label = "Install"
	case kindGPUPool, kindGPUTeam:
		label = kind + " " + name
	}
	return eventView{
		Type: truncateText(e.Type, maxEventField), Reason: truncateText(e.Reason, maxEventField), Message: truncateMessage(e.Message),
		Namespace: e.InvolvedObject.Namespace, Name: name, Object: label,
		When: when.UTC(), Count: max(e.Count, 1),
		Source: truncateText(source, maxEventField), Unverified: source != eventComponent && source != controller.ControllerName,
	}, true
}

// reservationRow is one row of the Admin reservations table (decision 33):
// the reservation and what its seven columns and its detail panel add.
type reservationRow struct {
	AssignmentView
	// PoolSlice is the pool and the size in readable words, once: "A100
	// 80 GB, 20 GB slice", "A100 80 GB, 2 cards".
	PoolSlice string
	// Problem is the warning chip of the worst problem, ProblemText its
	// explanation in the panel; "" when none.
	Problem, ProblemText string
	HoldsDevice          bool
	// Decide links a Lifetime request waiting for a decision to its row on
	// the Approvals page.
	Decide bool
}

// poolSlice writes the pool and the size of ga in readable words; wholeCard
// tells that its sized device is a whole card (round 5: "1 card").
func poolSlice(ga *v1alpha1.GPUReservation, title string, wholeCard bool) string {
	if n, whole := ga.Spec.WholeCards(); whole {
		if n == 1 {
			return title + ", 1 card"
		}
		return title + ", " + strconv.Itoa(int(n)) + " cards"
	}
	if wholeCard {
		return title + ", 1 card"
	}
	if ga.Spec.Memory != nil {
		return title + ", " + pools.MemoryLabel(*ga.Spec.Memory) + " slice"
	}
	return title
}

// adminProblem is the warning chip of the worst problem of ga, in this order
// (decision 33): no team label (or another loss of team access), no level,
// card unhealthy (Part B), in maintenance, maintenance scheduled (Part B),
// mode mismatch, team over quota, release scheduled, idle, waiting for
// capacity (Part B); why explains it
// for the panel. "" when there is none.
func adminProblem(ga *v1alpha1.GPUReservation, v *AssignmentView) (word, why string) {
	conds := ga.Status.Conditions
	failing := func(typ string, reasons ...string) *metav1.Condition {
		c := meta.FindStatusCondition(conds, typ)
		if c == nil || c.Status != metav1.ConditionFalse || (len(reasons) > 0 && !slices.Contains(reasons, c.Reason)) {
			return nil
		}
		return c
	}
	words := func(c *metav1.Condition, fallback string) string {
		return cmp.Or(strings.TrimSuffix(truncateMessage(c.Message), "."), fallback) + "."
	}
	if v.AccessWithdrawn != "" {
		word = "No team access"
		if v.AccessReason == v1alpha1.ReasonNoTeamLabel {
			word = "No team label"
		}
		return word, "GPU access withdrawn: " + v.AccessWithdrawn + ". It runs until its end date and cannot be renewed."
	}
	if c := cmp.Or(failing(v1alpha1.ConditionReserved, v1alpha1.ReasonNoLevel), failing(v1alpha1.ConditionPoolAccess, v1alpha1.ReasonNoLevel)); c != nil {
		return "No level", words(c, "The namespace has no GPU service level")
	}
	explain := func(summary, detail string) string {
		if detail == "" {
			return summary
		}
		return summary + " " + strings.TrimSuffix(detail, ".") + "."
	}
	if c := failing(v1alpha1.ConditionCardHealthy); c != nil {
		return "Card unhealthy", explain("The driver reports an unhealthy card.", truncateMessage(c.Message))
	}
	if c := meta.FindStatusCondition(conds, v1alpha1.ConditionMaintenance); c != nil && c.Status == metav1.ConditionTrue {
		if c.Reason == v1alpha1.ReasonMaintenanceInProgress {
			return "In maintenance", explain("Still running on a card under maintenance.", cmp.Or(v.MaintenanceHold, truncateMessage(c.Message)))
		}
		return "Maintenance scheduled", explain("Card maintenance starts before this reservation ends.", cmp.Or(v.MaintenanceHold, truncateMessage(c.Message)))
	}
	if c := failing(v1alpha1.ConditionReserved, v1alpha1.ReasonMIGModeMismatch, v1alpha1.ReasonPoolModeMismatch); c != nil {
		return "Mode mismatch", words(c, "The pool's mode and the request disagree")
	}
	if c := failing(v1alpha1.ConditionWithinQuota); c != nil {
		why = "Renewal blocked. The team exceeds its quota in this pool."
		if c.Reason == v1alpha1.ReasonOverNamespaceCap {
			why = "Renewal blocked. The namespace exceeds its limit in this pool."
		}
		return "Over quota", why
	}
	switch u := v.Usage; {
	case u == nil, v.Deleting, ga.Status.Phase == v1alpha1.PhaseReleasing:
		// A releasing reservation is idle no more (round 6).
	case u.ReleaseIn != "":
		return "Release scheduled", "No GPU activity. Using the GPU cancels the release scheduled under Usage state."
	case u.State == usageIdle:
		return "Idle", u.Label + "."
	}
	if w := v.Waiting; w != nil {
		// The status chip already reads Waiting (decision 42): the panel
		// says the place, the cell adds no second word.
		return "", fmt.Sprintf("Estimated place in line / %d / This pool and size", w.Position)
	}
	return "", ""
}

// withoutDate puts "its end date" in place of the expiry date in a sentence
// shared with My reservations: the panel shows the date once, as a <time>.
func withoutDate(s, date string) string {
	if date == "" {
		return s
	}
	return strings.ReplaceAll(s, date, "its end date")
}
