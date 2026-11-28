package portal

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/auth"
	"github.com/fwissem/dra-gpu-portal/internal/controller"
)

// Routes of the Admin view (docs/architecture.md, sections 5 and 6). Every
// one answers 404 to a user who is not an administrator (IsAdminFresh on
// every request, never a cached answer), so the surface is not advertised.
const (
	routeAdmin              = "/admin"
	routeAdminRenew         = "/admin/assignments/{namespace}/{name}/renew"
	routeAdminDelete        = "/admin/assignments/{namespace}/{name}/delete"
	routeAdminQuotas        = "/admin/quotas"
	routeAdminQuotaCreate   = "/admin/quotas/{namespace}/create"
	routeAdminQuotaUpdate   = "/admin/quotas/{namespace}/{name}/update"
	routeAdminQuotaDelete   = "/admin/quotas/{namespace}/{name}/delete"
	routeAdminFragmentation = "/admin/fragmentation"
	routeAdminPools         = "/admin/pools"
)

// Events the Admin view records, and what it reads of the history.
const (
	reasonAdminDeleted      = "AdminDeleted"
	reasonAdminRenewed      = "AdminRenewed"
	reasonAdminQuotaCreated = "AdminQuotaCreated"
	reasonAdminQuotaUpdated = "AdminQuotaUpdated"
	reasonAdminQuotaDeleted = "AdminQuotaDeleted"
	// reasonPortalRenewed and reasonPortalReleased record a user's renewal
	// and release through the portal.
	reasonPortalRenewed  = "PortalRenewed"
	reasonPortalReleased = "PortalReleased"
	// eventComponent is the source of the events the portal records.
	eventComponent = "dra-gpu-portal-portal"
	// kindGPUAssignment is the involvedObject.kind of an assignment's events.
	kindGPUAssignment = "GPUAssignment"
	// historySize is the number of events the history shows.
	historySize = 50
	// eventPageSize and eventMaxPages bound the events read for the
	// history: events live for an hour or a few by default, so the bound is
	// reached only on a very busy cluster, and the page then says so.
	eventPageSize = 500
	eventMaxPages = 10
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
		plain(w, http.StatusServiceUnavailable, "service unavailable")
		return false
	}
	if !ok {
		s.log.Info("admin route refused: not an administrator", "path", r.URL.Path, "user", id.User)
		plain(w, http.StatusNotFound, "not found")
		return false
	}
	return true
}

// adminAudit logs one line for an administrator's write and, when ref is
// set, records a Normal event on that object. A failed event is logged; the
// write stands.
func (s *Server) adminAudit(ctx context.Context, id auth.Identity, verb, resource, ns, name string, ref *corev1.ObjectReference, reason, msg string) {
	s.log.Info("admin write", "admin", id.User, "verb", verb, "resource", resource, "object", name, "namespace", ns)
	if ref == nil || ref.Namespace == "" {
		return
	}
	if err := s.recordEvent(ctx, ref, reason, msg); err != nil {
		s.log.Warn("recording an event failed", "namespace", ref.Namespace, "object", ref.Name, "reason", reason, "error", err)
	}
}

// recordEvent creates a Normal core event on the namespaced object ref.
func (s *Server) recordEvent(ctx context.Context, ref *corev1.ObjectReference, reason, msg string) error {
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
			Namespace: ref.Namespace,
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
	return s.kube.Create(ctx, ev)
}

// assignmentRef is the event reference of ga.
func assignmentRef(ga *v1alpha1.GPUAssignment) *corev1.ObjectReference {
	return &corev1.ObjectReference{
		Kind: kindGPUAssignment, APIVersion: v1alpha1.GroupVersion.String(),
		Namespace: ga.Namespace, Name: ga.Name, UID: ga.UID,
	}
}

// adminFlow is the flow of the Admin view's assignments page for ga.
func adminFlow(ga *v1alpha1.GPUAssignment) assignmentFlow {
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
		plain(w, http.StatusInternalServerError, "internal error")
		return pageData{}, false
	}
	return pageData{User: id.User, Admin: true, Active: "admin", AdminSection: section, CSRF: tok,
		CacheSeconds: int(InventoryCacheTTL.Seconds())}, true
}

// eventView is one event of the history.
type eventView struct {
	Type, Reason, Message, Namespace, Name, When string
	// Source is the reporting controller or source component the event
	// claims (the writer sets it, so it can be forged);
	// Unverified tells that it claims neither the portal nor the controller;
	// an unmarked row is not thereby authentic.
	// Best effort: whoever may create events in a namespace may name any
	// source.
	Source     string
	Unverified bool
	Count      int32
	when       time.Time
}

// adminAssignmentsPage is the data of the Admin view's assignments page.
type adminAssignmentsPage struct {
	// Namespace and Phase are the filters applied ("" for all).
	Namespace, Phase string
	Phases           []string
	// Namespaces are the namespaces that hold assignments, for the filter.
	Namespaces  []string
	Assignments []AssignmentView
	// Total is the number of assignments before the filters.
	Total   int
	Problem string
	// Events are the history, newest first.
	Events        []eventView
	EventsProblem string
	// EventsCapped tells that more events exist than were read.
	EventsCapped bool
}

func (s *Server) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	ctx := r.Context()
	q := r.URL.Query()
	page := &adminAssignmentsPage{Phases: adminPhases, Assignments: []AssignmentView{}, Events: []eventView{}}
	if ns := q.Get(queryNamespace); ns != "" {
		if len(validation.IsDNS1123Label(ns)) > 0 {
			page.Problem = "The namespace filter is not a namespace name; it is ignored."
		} else {
			page.Namespace = ns
		}
	}
	if ph := q.Get(queryPhase); ph != "" {
		if slices.Contains(adminPhases, ph) {
			page.Phase = ph
		} else {
			page.Problem = "The phase filter is not a phase; it is ignored."
		}
	}
	var list v1alpha1.GPUAssignmentList
	if err := s.kube.List(ctx, &list); err != nil {
		s.log.Error("listing the assignments failed", "error", err)
		plain(w, http.StatusServiceUnavailable, "service unavailable")
		return
	}
	params := s.policyParams(ctx)
	type nsInfo struct {
		optedIn bool
		maxD    time.Duration
	}
	infos := map[string]nsInfo{}
	now := s.now()
	for i := range list.Items {
		a := &list.Items[i]
		if !slices.Contains(page.Namespaces, a.Namespace) {
			page.Namespaces = append(page.Namespaces, a.Namespace)
		}
		page.Total++
		if (page.Namespace != "" && a.Namespace != page.Namespace) || (page.Phase != "" && string(a.Status.Phase) != page.Phase) {
			continue
		}
		info, ok := infos[a.Namespace]
		if !ok {
			info = nsInfo{maxD: s.maxDuration(ctx, a.Namespace, params)}
			var obj corev1.Namespace
			if err := s.kube.Get(ctx, client.ObjectKey{Name: a.Namespace}, &obj); err == nil {
				info.optedIn = obj.Labels[s.cfg.OptInLabel] == OptInValue
			}
			infos[a.Namespace] = info
		}
		v := s.assignmentView(a, true, info.maxD, now)
		// An opted-out namespace's assignments cannot be renewed; they
		// end at their expiry (section 5).
		v.CanRenew = v.CanRenew && info.optedIn
		page.Assignments = append(page.Assignments, v)
	}
	slices.Sort(page.Namespaces)
	slices.SortFunc(page.Assignments, func(a, b AssignmentView) int {
		return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
	})
	events, capped, err := s.assignmentEvents(ctx)
	if err != nil {
		s.log.Error("listing the assignment events failed", "error", err)
		page.EventsProblem = "The history cannot be read now."
	} else {
		page.Events, page.EventsCapped = events, capped
	}
	data, ok := s.adminPage(w, r, id, "assignments")
	if !ok {
		return
	}
	data.AdminA = page
	s.render(w, r, "admin", data)
}

// assignmentEvents returns the last historySize events of GPUAssignments in
// every namespace, newest first, and whether more were left unread.
func (s *Server) assignmentEvents(ctx context.Context) ([]eventView, bool, error) {
	var out []eventView
	capped := false
	cont := ""
	for page := 0; ; page++ {
		var list corev1.EventList
		opts := []client.ListOption{client.MatchingFields{"involvedObject.kind": kindGPUAssignment}, client.Limit(eventPageSize)}
		if cont != "" {
			opts = append(opts, client.Continue(cont))
		}
		if err := s.kube.List(ctx, &list, opts...); err != nil {
			return nil, false, err
		}
		for i := range list.Items {
			e := &list.Items[i]
			if e.InvolvedObject.Kind != kindGPUAssignment || !strings.HasPrefix(e.InvolvedObject.APIVersion, v1alpha1.GroupVersion.Group+"/") {
				continue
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
			out = append(out, eventView{
				Type: e.Type, Reason: e.Reason, Message: truncateMessage(e.Message),
				Namespace: e.InvolvedObject.Namespace, Name: e.InvolvedObject.Name,
				When: when.UTC().Format("2006-01-02 15:04:05 UTC"), Count: max(e.Count, 1), when: when,
				Source: source, Unverified: source != eventComponent && source != controller.ControllerName,
			})
		}
		cont = list.Continue
		if cont == "" {
			break
		}
		if page+1 >= eventMaxPages {
			capped = true
			break
		}
	}
	slices.SortStableFunc(out, func(a, b eventView) int { return b.when.Compare(a.when) })
	if len(out) > historySize {
		out = out[:historySize]
	}
	return out, capped, nil
}

// adminAssignmentTarget reads the assignment an administrator's write names,
// after the fresh check of the exact right on that object (the gaas-admin
// role grants it everywhere): the portal makes no write the administrator
// could not make with oc. It writes the response and returns nil when it
// cannot go on.
func (s *Server) adminAssignmentTarget(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker, verb string) *v1alpha1.GPUAssignment {
	if !s.allowWrite(w, r, id) {
		return nil
	}
	ns, name := r.PathValue("namespace"), r.PathValue("name")
	if len(validation.IsDNS1123Label(ns)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		plain(w, http.StatusNotFound, "not found")
		return nil
	}
	ok, err := fresh.CanFresh(r.Context(), id, verb, auth.APIGroup, resourceAssignments, ns, name)
	if err != nil {
		s.log.Error("access review failed", "user", id.User, "namespace", ns, "error", err)
		plain(w, http.StatusServiceUnavailable, "service unavailable")
		return nil
	}
	if !ok {
		s.log.Info("admin write refused: the administrator lacks "+verb+" on the gpuassignment", "path", r.URL.Path, "user", id.User, "namespace", ns)
		plain(w, http.StatusForbidden, "forbidden")
		return nil
	}
	return s.getAssignment(w, r, ns, name)
}

func (s *Server) handleAdminRenew(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	ga := s.adminAssignmentTarget(w, r, id, fresh, verbPatch)
	if ga == nil {
		return
	}
	f := adminFlow(ga)
	var obj corev1.Namespace
	if err := s.kube.Get(r.Context(), client.ObjectKey{Name: ga.Namespace}, &obj); err != nil || obj.Labels[s.cfg.OptInLabel] != OptInValue {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Renewal refused",
			"Namespace "+ga.Namespace+" is not enabled for GPUs (any more): its assignments cannot be renewed and end at their expiry.")
		return
	}
	s.renewAssignment(w, r, id, f, ga)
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
	ns, name := r.PathValue("namespace"), r.PathValue("name")
	if len(validation.IsDNS1123Label(ns)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		plain(w, http.StatusNotFound, "not found")
		return
	}
	ga := s.getAssignment(w, r, ns, name)
	if ga == nil {
		return
	}
	f := adminFlow(ga)
	if uid := r.URL.Query().Get(fieldUID); uid != string(ga.UID) {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Changed since you looked", changedMessage)
		return
	}
	s.renderConfirmIn(w, r, id, f, ga)
}

// userEvent records a Normal event on ga for a user's write through the
// portal; a failure is logged, the write stands.
func (s *Server) userEvent(ctx context.Context, ga *v1alpha1.GPUAssignment, reason, msg string) {
	if err := s.recordEvent(ctx, assignmentRef(ga), reason, msg); err != nil {
		s.log.Warn("recording an event failed", "namespace", ga.Namespace, "object", ga.Name, "reason", reason, "error", err)
	}
}
