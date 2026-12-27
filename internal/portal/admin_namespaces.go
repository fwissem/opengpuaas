package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/errgroup"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/sysns"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The Namespaces page (decision 24, docs/architecture.md sections 4 and 5):
// every namespace with its team, organisation and service level, and a form
// that sets them with the administrator's OWN rights. The portal's
// ServiceAccount writes no namespace: the patch goes out with the
// administrator's forwarded token, whose labeler role scope limits it to get
// and patch on namespaces within that user's RBAC, and the policy
// namespace-label-fence limits such a token to the three label keys and the
// trail annotation. A fresh access review as the user comes first, so an
// administrator who may not patch namespaces gets a plain 403 and nothing is
// sent.
const (
	routeAdminNamespaces = "/admin/namespaces"
	routeAdminNamespace  = "/admin/namespaces/{namespace}"
	// fencePolicy is the policy (and binding) that fences a labeler token;
	// the portal writes no label while it is missing.
	fencePolicy = "namespace-label-fence"
	// reasonAdminNamespaceLabelled records a label write of the page, on the
	// Namespace (cluster-scoped: the event lives in the default namespace).
	reasonAdminNamespaceLabelled = "AdminNamespaceLabelled"
	resourceNamespaces           = "namespaces"
	formTeam                     = "team"
	formOrganisation             = "organisation"
	formLevel                    = "level"
	formConfirmMove              = "confirmMove"
	backNamespacesText           = "Back to the namespaces"
	// patchTimeout bounds the label patch, within the request's own bound.
	patchTimeout = 15 * time.Second
)

// NamespacePatcher sends the merge patch of namespace name with token, the
// administrator's own access token.
type NamespacePatcher func(ctx context.Context, token, name string, patch []byte) error

// UserNamespacePatcher patches through a client made for each call from
// base without any of its credentials (rest.AnonymousClientConfig keeps the
// server and its CA; it drops the token, the token file, which would win
// over a token, the client certificate and any impersonation), carrying
// token only. The token is never kept.
func UserNamespacePatcher(base *rest.Config) NamespacePatcher {
	return func(ctx context.Context, token, name string, patch []byte) error {
		if token == "" {
			// The anonymous copy would send the patch unauthenticated.
			return errors.New("no token for the administrator's write")
		}
		ctx, cancel := context.WithTimeout(ctx, patchTimeout)
		defer cancel()
		cfg := rest.AnonymousClientConfig(base)
		cfg.BearerToken = token
		c, err := corev1client.NewForConfig(cfg)
		if err != nil {
			return fmt.Errorf("client for the administrator's token: %w", err)
		}
		_, err = c.Namespaces().Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: eventComponent})
		return err
	}
}

// SetNamespacePatcher sets how the Namespaces page writes labels; without
// one it writes none (503).
func (s *Server) SetNamespacePatcher(p NamespacePatcher) {
	if p == nil {
		s.patchNamespace = nil
		return
	}
	s.patchNamespace = func(ctx context.Context, token, name string, patch []byte) error {
		markWrite(ctx)
		return p(ctx, token, name, patch)
	}
}

// labelSettings reads the label keys and the levels from the policy
// parameters, on every call as admission does. The level key is required:
// without it the page has no level to set.
func (s *Server) labelSettings(ctx context.Context) (teams.Keys, teams.Levels, error) {
	data, err := s.readParams(ctx)
	keys, err := s.keysOf(data, err)
	if err != nil {
		return teams.Keys{}, nil, err
	}
	if keys.Level == "" {
		return teams.Keys{}, nil, fmt.Errorf("%s sets no %s", s.cfg.PolicyParams, teams.ParamLevelLabel)
	}
	if s.cfg.PolicyParams.Name == "" {
		return keys, teams.DefaultLevels(), nil
	}
	levels, err := teams.ParseLevels(data[teams.ParamLevels])
	if err != nil {
		return teams.Keys{}, nil, fmt.Errorf("the levels in %s: %w", s.cfg.PolicyParams, err)
	}
	return keys, levels, nil
}

// namespaceRow is a namespace on the page.
type namespaceRow struct {
	Name, Team, Org, Level string
	// Version is the resourceVersion the form was drawn from.
	Version string
	// Held is the number of its reservations that hold a GPU now.
	Held int
	// Last is the last change of its trail, in words; empty for none.
	// Outside is that change's time when a label no longer reads what the
	// change set (removed or changed with oc since, round 8); "" otherwise.
	Last, Outside string
	// Writable: the administrator may patch this namespace (a cached review)
	// and the fence is in place; otherwise its form is disabled.
	Writable bool
	// LevelUnknown: Level is set but not a configured level; the select
	// keeps it, so a save that leaves it sends no level.
	LevelUnknown bool
}

// namespaceMove is the confirmation of a team change that moves running
// reservations: the form again, with the box to tick.
type namespaceMove struct {
	Namespace, Version, Team, Org, Level, From string
	OrgSent                                    bool
	// Held counts the reservations that hold a GPU, Waiting those that wait
	// for one.
	Held, Waiting int
}

// adminNamespacesPage is the data of the Namespaces page.
type adminNamespacesPage struct {
	TeamKey, OrgKey, LevelKey string
	Levels                    []string
	// Teams are the team values in use, offered to the team field.
	Teams []string
	Rows  bounded[namespaceRow]
	// CanWrite: some row is writable; otherwise the oc command is shown.
	CanWrite bool
	// FenceMissing: the policy Fence or its binding cannot be read, so no
	// label is written.
	FenceMissing bool
	Fence        string
	// Move, when set, is the confirmation page of a team change.
	Move *namespaceMove
}

// namespacesPage reads the namespaces with their labels and the reservations
// they hold, for the namespaces part of the Teams and namespaces page; the
// error is logged here and means the page is unavailable.
func (s *Server) namespacesPage(ctx context.Context, id auth.Identity) (*adminNamespacesPage, error) {
	keys, levels, err := s.labelSettings(ctx)
	if err != nil {
		s.log.Error("reading the label keys failed", "error", err)
		return nil, err
	}
	list := namespaceMetadata()
	if err := s.kube.List(ctx, list); err != nil {
		s.log.Error("listing the namespaces failed", "error", err)
		return nil, err
	}
	held, _, err := s.heldReservations(ctx, "")
	if err != nil {
		s.log.Error("listing the reservations failed", "error", err)
		return nil, err
	}
	canWrite, err := s.checker.Can(ctx, id, "patch", "", resourceNamespaces, "", "")
	if err != nil {
		s.log.Warn("access review failed: the forms are drawn disabled", "user", id.User, "error", err)
	}
	fenceMissing := false
	if err := s.fencePresent(ctx); err != nil {
		s.log.Error("the fence policy cannot be read: the forms are drawn disabled", "error", err)
		fenceMissing, canWrite = true, false
	}
	page := &adminNamespacesPage{TeamKey: keys.Team, OrgKey: keys.Org, LevelKey: keys.Level, Levels: levels, CanWrite: canWrite,
		FenceMissing: fenceMissing, Fence: fencePolicy}
	var rows []namespaceRow
	for _, n := range objectMetas(list.Items) {
		if sysns.IsSystem(n.Name) {
			continue
		}
		row := namespaceRow{Name: n.Name, Team: keys.TeamOf(n.Labels), Org: keys.OrgOf(n.Labels), Level: keys.LevelOf(n.Labels),
			Version: n.ResourceVersion, Held: held[n.Name]}
		row.LevelUnknown = row.Level != "" && levels.Rank(row.Level) == teams.NoRank
		if entries := trailOf(&n); len(entries) > 0 {
			e := entries[len(entries)-1]
			row.Last = e.What + ", by " + e.By + ", " + trailTime(e.At)
			if changedOutsidePortal(e.What, map[string]string{"team": row.Team, "organisation": row.Org, "level": row.Level}) {
				row.Outside = trailTime(e.At)
			}
		}
		if row.Team != "" {
			page.Teams = append(page.Teams, row.Team)
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b namespaceRow) int { return strings.Compare(a.Name, b.Name) })
	slices.Sort(page.Teams)
	page.Teams = slices.Compact(page.Teams)
	page.Rows = newBounded(rows)
	s.markWritable(ctx, id, page.Rows.Rows, page.CanWrite, fenceMissing)
	page.CanWrite = slices.ContainsFunc(page.Rows.Rows, func(r namespaceRow) bool { return r.Writable })
	return page, nil
}

// markWritable sets Writable on the rows the page shows: none while the
// fence is missing; all when the administrator may patch namespaces
// cluster-wide; otherwise each by its own cached review, since the right
// may come from a RoleBinding in that namespace. The save checks afresh.
func (s *Server) markWritable(ctx context.Context, id auth.Identity, rows []namespaceRow, clusterWide, fenceMissing bool) {
	if fenceMissing {
		return
	}
	if clusterWide {
		for i := range rows {
			rows[i].Writable = true
		}
		return
	}
	var g errgroup.Group
	g.SetLimit(max(1, s.cfg.NamespaceConcurrency))
	for i := range rows {
		g.Go(func() error {
			ok, err := s.checker.Can(ctx, id, "patch", "", resourceNamespaces, rows[i].Name, rows[i].Name)
			if err != nil {
				s.log.Warn("access review failed: the form is drawn disabled", "user", id.User, "namespace", rows[i].Name, "error", err)
			}
			rows[i].Writable = ok
			return nil
		})
	}
	_ = g.Wait() // the reviews return no error: a failed one leaves its form disabled
}

func (s *Server) renderNamespaces(w http.ResponseWriter, r *http.Request, id auth.Identity, page *adminNamespacesPage) {
	s.renderTeamsNamespaces(w, r, id, &adminTeamsNamespacesPage{NS: page})
}

// heldReservations counts the reservations that hold a GPU now (Reserved) and
// those that wait for one (Pending), by namespace, in ns ("" for every
// namespace).
func (s *Server) heldReservations(ctx context.Context, ns string) (held, waiting map[string]int, err error) {
	var list v1alpha1.GPUReservationList
	if err := s.kube.List(ctx, &list, client.InNamespace(ns)); err != nil {
		return nil, nil, err
	}
	held, waiting = map[string]int{}, map[string]int{}
	for i := range list.Items {
		switch list.Items[i].Status.Phase {
		case v1alpha1.PhaseReserved:
			held[list.Items[i].Namespace]++
		case v1alpha1.PhasePending:
			waiting[list.Items[i].Namespace]++
		}
	}
	return held, waiting, nil
}

// fenceGauge says whether namespace-label-fence and its binding were found at
// the portal's last read of them (WatchFence's, the Namespaces page and every
// label save). It serves no series until it is set, so a portal that has not
// read the fence yet exports nothing, never a 0.
//
// PromQL: max(opengpuaas_namespace_label_fence_present) == 0
// Alert idea: that for 5 minutes means the fence was deleted: a stolen
// administrator token could then change any field of a namespace its user
// may patch. max: with several replicas, only when none of them sees it.
var fenceGauge = &readGauge{Gauge: prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "opengpuaas_namespace_label_fence_present",
	Help: "1 when namespace-label-fence and its binding were found at the portal's last read of them, 0 when either was missing. No series before the first read.",
})}

// readGauge serves no series before its first Set. A GaugeVec without labels
// does not do: it creates its series at 0 and sets it in a second step, and a
// scrape in between reads that 0.
type readGauge struct {
	prometheus.Gauge
	read atomic.Bool
}

func (g *readGauge) Set(v float64) {
	g.Gauge.Set(v)
	g.read.Store(true)
}

func (g *readGauge) Collect(ch chan<- prometheus.Metric) {
	if g.read.Load() {
		g.Gauge.Collect(ch)
	}
}

// WatchFence reads the fence at start and then every interval until ctx
// ends, so the gauge is current whether or not anybody opens the Namespaces
// page. A failed read is logged and leaves the gauge as it was.
func (s *Server) WatchFence(ctx context.Context, every time.Duration) {
	read := func() {
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := s.fencePresent(rctx); err != nil && ctx.Err() == nil &&
			!apierrors.IsNotFound(err) && !errors.Is(err, errPolicyUnfit) {
			s.log.Warn("could not read the namespace label fence", "error", err)
		}
	}
	read()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			read()
		}
	}
}

// errPolicyUnfit is a policy that exists but does not guard: its binding
// names another policy or does not deny, or the policy no longer matches the
// updates it guards.
var errPolicyUnfit = errors.New("does not guard the updates it should")

// fencePresent reads namespace-label-fence and its binding by name and
// checks that they still fence (policyGuards). Without that a labeler token
// is not fenced, so the portal sends none. It sets fenceGauge: 0 when one is
// missing or unfit, 1 when both fence; a failed read leaves it as it was.
func (s *Server) fencePresent(ctx context.Context) error {
	err := s.policyGuards(ctx, fencePolicy, "", "v1", resourceNamespaces)
	switch {
	case err == nil:
		fenceGauge.Set(1)
	case apierrors.IsNotFound(err) || errors.Is(err, errPolicyUnfit):
		fenceGauge.Set(0)
	}
	return err
}

// policyGuards reads the ValidatingAdmissionPolicy name and its binding of
// the same name and checks that they still guard: the binding names the
// policy and denies, and the policy matches UPDATE of group/version/resource.
func (s *Server) policyGuards(ctx context.Context, name, group, version, resource string) error {
	var p admissionregistrationv1.ValidatingAdmissionPolicy
	var b admissionregistrationv1.ValidatingAdmissionPolicyBinding
	for _, obj := range []client.Object{&p, &b} {
		if err := s.kube.Get(ctx, client.ObjectKey{Name: name}, obj); err != nil {
			return fmt.Errorf("read %T %s: %w", obj, name, err)
		}
	}
	if b.Spec.PolicyName != name || !slices.Contains(b.Spec.ValidationActions, admissionregistrationv1.Deny) ||
		!matchesUpdates(p.Spec.MatchConstraints, group, version, resource) {
		return fmt.Errorf("%s %w", name, errPolicyUnfit)
	}
	return nil
}

// matchesUpdates tells whether m matches UPDATE of group/version/resource.
func matchesUpdates(m *admissionregistrationv1.MatchResources, group, version, resource string) bool {
	if m == nil {
		return false
	}
	has := func(list []string, v string) bool { return slices.Contains(list, v) || slices.Contains(list, "*") }
	for _, r := range m.ResourceRules {
		ops := slices.ContainsFunc(r.Operations, func(o admissionregistrationv1.OperationType) bool {
			return o == admissionregistrationv1.Update || o == admissionregistrationv1.OperationAll
		})
		if ops && has(r.APIGroups, group) && has(r.APIVersions, version) && has(r.Resources, resource) {
			return true
		}
	}
	return false
}

// labelEdit is what a save changes: the label values to set (nil removes
// the label), in words, and whether the team moves or the level is lowered.
type labelEdit struct {
	set          map[string]*string
	what         []string
	teamMoved    bool
	levelLowered bool
}

// readLabelEdit compares the form with the namespace's labels and returns
// the changes, or the reason they are refused. Only a value that changes is
// checked and sent: the team and the level must be label values, the level
// a configured one, and neither is removed here (a cluster administrator
// does that with oc); the organisation may be cleared, and is refused when
// its key is not configured.
func readLabelEdit(keys teams.Keys, levels teams.Levels, labels map[string]string, form url.Values) (labelEdit, string) {
	e := labelEdit{set: map[string]*string{}}
	_, orgSent := form[formOrganisation]
	if orgSent && keys.Org == "" {
		return e, "No organisation label key is configured on this cluster, so the form cannot set an organisation."
	}
	change := func(name, key, from, to string) {
		e.set[key] = &to
		if to == "" {
			e.set[key] = nil
		}
		e.what = append(e.what, name+" "+orNone(from)+" → "+orNone(to))
	}
	// A field the form does not carry leaves its label as it is; only an
	// empty field sent asks for a removal.
	_, teamSent := form[formTeam]
	_, levelSent := form[formLevel]
	if team := strings.TrimSpace(form.Get(formTeam)); teamSent && team != keys.TeamOf(labels) {
		switch {
		case team == "":
			return e, "Removing a namespace's team is done with oc by a cluster administrator (oc label namespace NAME KEY-); the portal sets or changes it."
		case len(validation.IsValidLabelValue(team)) > 0:
			return e, fmt.Sprintf("The team %q is not a label value: %s.", shorten(team, 63), strings.Join(validation.IsValidLabelValue(team), "; "))
		}
		change("team", keys.Team, keys.TeamOf(labels), team)
		e.teamMoved = true
	}
	if org := strings.TrimSpace(form.Get(formOrganisation)); orgSent && org != keys.OrgOf(labels) {
		if msgs := validation.IsValidLabelValue(org); org != "" && len(msgs) > 0 {
			return e, fmt.Sprintf("The organisation %q is not a label value: %s.", shorten(org, 63), strings.Join(msgs, "; "))
		}
		change("organisation", keys.Org, keys.OrgOf(labels), org)
	}
	if level := form.Get(formLevel); levelSent && level != keys.LevelOf(labels) {
		switch {
		case level == "":
			return e, "Removing a namespace's level is done with oc by a cluster administrator (oc label namespace NAME KEY-); the portal sets or changes it."
		case levels.Rank(level) == teams.NoRank:
			return e, fmt.Sprintf("The level %q is not one of the configured levels (%s).", shorten(level, 63), orNone(strings.Join(levels, ", ")))
		}
		change("level", keys.Level, keys.LevelOf(labels), level)
		e.levelLowered = levels.Rank(level) < levels.Rank(keys.LevelOf(labels))
	}
	return e, ""
}

func orNone(v string) string {
	if v == "" {
		return "none"
	}
	return v
}

// labelPatch is the merge patch of a save: the changed labels, the trail
// annotation with the entry appended, and the resourceVersion the form was
// drawn from, which makes the API refuse it (409) when the namespace changed
// since.
func labelPatch(ns *corev1.Namespace, e labelEdit, entry trailEntry) ([]byte, error) {
	trail := ns.DeepCopy()
	addTrail(trail, entry)
	return json.Marshal(map[string]any{"metadata": map[string]any{
		"resourceVersion": ns.ResourceVersion,
		"labels":          e.set,
		"annotations":     map[string]string{annotationTrail: trail.Annotations[annotationTrail]},
	}})
}

func (s *Server) handleAdminNamespaceSave(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	if !s.allowWrite(w, r, id) {
		return
	}
	ctx := r.Context()
	ns := r.PathValue("namespace")
	if len(validation.IsDNS1123Label(ns)) > 0 || sysns.IsSystem(ns) {
		s.refuseNotFound(w, r)
		return
	}
	// The administrator's own right, without the cache: the namespace and
	// the name are both ns, as for the API's request (a RoleBinding in ns may
	// grant patch on the Namespace ns).
	ok, err := fresh.CanFresh(ctx, id, "patch", "", resourceNamespaces, ns, ns)
	if err != nil {
		s.log.Error("access review failed", "user", id.User, "namespace", ns, "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	if !ok {
		s.log.Info("namespace label write refused: the administrator may not patch the namespace", "user", id.User, "namespace", ns)
		s.adminRefuse(w, r, id, routeAdminNamespaces, backNamespacesText, http.StatusForbidden, "Not allowed",
			"You cannot change the labels of namespace "+ns+". The portal uses your own rights, and this needs patch on "+
				"namespaces, which a cluster administrator has. Nothing was changed.")
		return
	}
	if err := r.ParseForm(); err != nil {
		s.refuseBadForm(w, r)
		return
	}
	keys, levels, err := s.labelSettings(ctx)
	if err != nil {
		s.log.Error("reading the label keys failed", "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	if err := s.fencePresent(ctx); err != nil {
		s.log.Error("namespace label write refused: the fence policy cannot be read", "user", id.User, "namespace", ns, "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	if s.patchNamespace == nil {
		s.log.Error("namespace label write refused: no namespace patcher configured")
		s.refuseUnavailable(w, r)
		return
	}
	var obj corev1.Namespace
	if err := s.kube.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
		if apierrors.IsNotFound(err) {
			s.refuseNotFound(w, r)
			return
		}
		s.log.Error("reading a namespace failed", "namespace", ns, "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	if r.PostForm.Get(formVersion) != obj.ResourceVersion {
		s.adminRefuse(w, r, id, routeAdminNamespaces, backNamespacesText, http.StatusConflict, changedTitle, changedAdminText)
		return
	}
	edit, refused := readLabelEdit(keys, levels, obj.Labels, r.PostForm)
	if refused != "" {
		s.adminRefuse(w, r, id, routeAdminNamespaces, backNamespacesText, http.StatusUnprocessableEntity, invalidTitle, refused)
		return
	}
	if len(edit.set) == 0 {
		redirectDone(w, r, routeAdminNamespaces, "no-change")
		return
	}
	if edit.teamMoved && r.PostForm.Get(formConfirmMove) != confirmYes {
		held, waiting, err := s.heldReservations(ctx, ns)
		if err != nil {
			s.log.Error("listing the reservations failed", "namespace", ns, "error", err)
			s.refuseUnavailable(w, r)
			return
		}
		if held[ns]+waiting[ns] > 0 {
			_, orgSent := r.PostForm[formOrganisation]
			s.renderNamespaces(w, r, id, &adminNamespacesPage{OrgKey: keys.Org, Move: &namespaceMove{
				Namespace: ns, Version: obj.ResourceVersion, From: keys.TeamOf(obj.Labels),
				Team: strings.TrimSpace(r.PostForm.Get(formTeam)), Org: strings.TrimSpace(r.PostForm.Get(formOrganisation)),
				Level: r.PostForm.Get(formLevel), OrgSent: orgSent, Held: held[ns], Waiting: waiting[ns],
			}})
			return
		}
	}
	// A lowered level takes the pool access from what the namespace holds
	// (PoolAccess=False/BelowLevel): the rule of 5 Dec 2026 asks first.
	if edit.levelLowered {
		held, _, err := s.heldReservations(ctx, ns)
		if err != nil {
			s.log.Error("listing the reservations failed", "namespace", ns, "error", err)
			s.refuseUnavailable(w, r)
			return
		}
		var effects []string
		if held[ns] > 0 {
			effects = []string{"Namespace " + ns + " goes from level " + keys.LevelOf(obj.Labels) + " to level " + strings.TrimSpace(r.PostForm.Get(formLevel)) + ". Its " +
				(namespaceMove{Held: held[ns]}).HeldText() + " lose access to the pools that open above that level: they keep running to their end and cannot be renewed."}
		}
		if !s.confirmChange(w, r, id, change{title: "Lower the level of namespace " + ns + "?", verb: "Lower the level", undo: undoBySettingBack, back: routeAdminNamespaces, effects: effects}) {
			return
		}
	}
	// The trail keeps at most trailWhatMax characters of it (addTrail); the
	// event and the log line keep it whole.
	what := strings.Join(edit.what, "; ")
	body, err := labelPatch(&obj, edit, s.newTrailEntry(id, what, 0))
	if err != nil {
		s.log.Error("building a namespace patch failed", "error", err)
		s.refuseInternal(w, r)
		return
	}
	token, err := s.authn.Token(r)
	if err != nil {
		s.refuseAuth(w, r, err)
		return
	}
	if !s.adminWritten(w, r, id, s.patchNamespace(ctx, token, ns, body), nil, true, routeAdminNamespaces, backNamespacesText) {
		return
	}
	ref := &corev1.ObjectReference{Kind: "Namespace", APIVersion: "v1", Name: ns, UID: obj.UID}
	s.adminAudit(ctx, id, verbPatch, resourceNamespaces, "", ns, ref, reasonAdminNamespaceLabelled,
		"Namespace "+ns+": "+what+" (by "+id.User+")", "what", what)
	redirectDone(w, r, routeAdminNamespaces, "namespace-saved")
}

// HeldText is "1 running reservation" or "N running reservations", then
// "and 1 waiting request" or "and N waiting requests" when some wait.
func (m namespaceMove) HeldText() string {
	var parts []string
	switch {
	case m.Held == 1:
		parts = append(parts, "1 running reservation")
	case m.Held > 1:
		parts = append(parts, strconv.Itoa(m.Held)+" running reservations")
	}
	switch {
	case m.Waiting == 1:
		parts = append(parts, "1 waiting request")
	case m.Waiting > 1:
		parts = append(parts, strconv.Itoa(m.Waiting)+" waiting requests")
	}
	return strings.Join(parts, " and ")
}

// changedOutsidePortal tells whether a label differs from what the trail's
// last entry set: what is the entry's text ("team none → team-a; level none
// → gold", readLabelEdit's words) and now the labels by name, "" for none.
func changedOutsidePortal(what string, now map[string]string) bool {
	for _, change := range strings.Split(what, "; ") {
		name, rest, ok := strings.Cut(change, " ")
		_, to, arrow := strings.Cut(rest, " → ")
		current, known := now[name]
		if !ok || !arrow || !known {
			continue
		}
		if to == "none" {
			to = ""
		}
		if to != current {
			return true
		}
	}
	return false
}

// unknownPostOnlyObject tells whether r, a GET of a POST-only Admin route
// that names one pool or namespace, names one that does not exist: that is
// 404 (like an unknown team), not 405. Any other route, or a read that
// fails, is not judged here.
func (s *Server) unknownPostOnlyObject(r *http.Request) bool {
	_, pattern, vals, ok := lookupRoute(s.writes, http.MethodPost+" ", r.URL.Path)
	if !ok {
		return false
	}
	setPathValues(r, vals)
	switch pattern {
	case routeAdminPool:
		return !slices.Contains(s.cfg.Pools, r.PathValue("pool"))
	case routeAdminNamespace:
		ns := r.PathValue("namespace")
		if len(validation.IsDNS1123Label(ns)) > 0 || sysns.IsSystem(ns) {
			return true
		}
		return apierrors.IsNotFound(s.kube.Get(r.Context(), client.ObjectKey{Name: ns}, &corev1.Namespace{}))
	}
	return false
}
