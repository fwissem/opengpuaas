package portal

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Routes of My namespaces, Assign and their writes.
const (
	routeNamespacesPage = "/namespaces"
	routeAssign         = "/assign"
	routeRelease        = "/namespaces/{namespace}/assignments/{name}/release"
	routeRenew          = "/namespaces/{namespace}/assignments/{name}/renew"
	routeAPIAssignments = "/api/v1/namespaces/{namespace}/assignments"
)

// What the portal writes on the GPUReservations it creates, and what it reads.
const (
	// LabelManagedBy and ManagedByValue mark the assignments the portal
	// created.
	LabelManagedBy = "app.kubernetes.io/managed-by"
	ManagedByValue = "opengpuaas"
	// AnnotationRequestedBy names the user the portal created the assignment
	// for, beside spec.requester.
	AnnotationRequestedBy = "opengpuaas.io/requested-by"
	// AnnotationMaxDuration on a namespace replaces the policy parameters'
	// maxDuration for it, as gpureservation-policy reads it.
	AnnotationMaxDuration = "opengpuaas.io/max-duration"
	// paramsMaxDuration is the policy parameters' default maximum.
	paramsMaxDuration = "maxDuration"
	// expiringWithin is when an assignment is badged "expiring".
	expiringWithin = time.Hour
	// maxMessageLength bounds a status or API message shown on a page.
	maxMessageLength = 1024
)

// QuotaView is a namespace's GPU quota of one pool.
type QuotaView struct {
	Pool string `json:"pool"`
	// Title is the pool's readable name, for the page.
	Title string `json:"-"`
	// Access tells whether a quota names the pool: no quota, no access.
	Access bool `json:"access"`
	// Used and Hard are those of the tightest quota; Used is empty while
	// the quota controller has not computed it.
	Used string `json:"used,omitempty"`
	Hard string `json:"hard,omitempty"`
}

// AssignmentView is one GPUReservation as the pages and the API show it.
type AssignmentView struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Pool      string `json:"pool"`
	Memory    string `json:"memory"`
	Duration  string `json:"duration"`
	Phase     string `json:"phase,omitempty"`
	// Reason and Message are those of the condition that explains the
	// phase: Expired when expired, else Reserved.
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	Device  string `json:"device,omitempty"`
	// ReadableDevice names the device as the inventory page does (card
	// number and size), from the pool's current catalog, else from
	// status.readableDevice.
	ReadableDevice string     `json:"readableDevice,omitempty"`
	Card           string     `json:"card,omitempty"`
	Model          string     `json:"model,omitempty"`
	Consumers      int        `json:"consumers"`
	Requester      string     `json:"requester,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	ExpiresAt      *time.Time `json:"expiresAt,omitempty"`
	// DeleteAfter is status.deleteAfter: for an expired assignment its
	// deletion date, when the controller stops the pods that still use the
	// claim and deletes the assignment; for one being released while pods
	// use its claim, when the controller stops those pods.
	DeleteAfter *time.Time `json:"deleteAfter,omitempty"`
	Expiring    bool       `json:"expiring"`
	Expired     bool       `json:"expired"`
	Deleting    bool       `json:"deleting"`
	ClaimName   string     `json:"claimName,omitempty"`
	// Notice says, while the assignment has lost its team access (condition
	// TeamAccess False), why, until when it runs and that it cannot be
	// renewed.
	Notice string `json:"notice,omitempty"`
	// AccessWithdrawn is why the assignment lost its team access, in a few
	// words, and Team the team it was admitted in (status.team).
	AccessWithdrawn string `json:"accessWithdrawn,omitempty"`
	Team            string `json:"team,omitempty"`
	// AccessReason is the reason of TeamAccess False, for the Admin view's
	// hint.
	AccessReason string `json:"-"`
	// UID and Generation are the object and the spec shown: Release
	// applies to that object only, Renew to that object and spec only.
	UID        string `json:"uid"`
	Generation int64  `json:"generation"`

	// For the page only. ResourcePool names the node for a node-local
	// driver: the Admin page shows it, My namespaces does not.
	PoolTitle    string `json:"-"`
	ResourcePool string `json:"-"`
	Anchor       string `json:"-"`
	ExpiresText  string `json:"-"`
	DeleteText   string `json:"-"`
	StopText     string `json:"-"`
	CreatedText  string `json:"-"`
	Manifest     string `json:"-"`
	CanRenew     bool   `json:"-"`
	CanRelease   bool   `json:"-"`
	RenewDefault string `json:"-"`
}

// NamespaceView is one of the user's namespaces on My namespaces.
type NamespaceView struct {
	Name     string `json:"name"`
	Writable bool   `json:"writable"`
	// Problem is set when the namespace's assignments or quota could not be
	// read.
	Problem string `json:"problem,omitempty"`
	// AssignmentsHidden tells that the user may not list the namespace's
	// GPUReservations: only the quota is shown.
	AssignmentsHidden bool             `json:"assignmentsHidden"`
	Quotas            []QuotaView      `json:"quotas"`
	Assignments       []AssignmentView `json:"assignments"`
	MaxDuration       string           `json:"maxDuration"`

	// Team and Organisation are the namespace's, for My namespaces only (not
	// in the API): the organisation only when the organisation key is set.
	// NoTeam is the text for a namespace that has none. Teammates are the
	// team's other namespaces, by name and the GPU they hold, set only for a
	// namespace the user may write.
	Team, Organisation, NoTeam string         `json:"-"`
	Teammates                  []TeammateView `json:"-"`
	// OthersHere tells that the team has other namespaces, all on the page.
	OthersHere       bool   `json:"-"`
	TeammatesProblem string `json:"-"`
}

// TeammateView is a namespace of the user's team that they do not see
// otherwise: its name and the GPU it holds, nothing about the reservations.
type TeammateView struct {
	Namespace string
	// Devices is the number of reservations that hold a device, Memory their
	// total memory.
	Devices int
	Memory  string
}

// catalog is the names of the pools and devices as the cached inventory last
// built them; nil when it cannot be built now, and the pages then show the
// raw names.
func (s *Server) catalog(ctx context.Context) *pools.Catalog {
	v, err := s.inventory.View(ctx, false)
	if err != nil {
		s.log.Warn("inventory unavailable; pools and devices are shown by their raw names", "error", err)
		return nil
	}
	return v.catalog
}

// poolTitle is the readable name of a pool, its own name when unknown.
func poolTitle(cat *pools.Catalog, pool string) string {
	if p, ok := cat.Pool(pool); ok {
		return p.Title
	}
	return pool
}

// quotaResourceName is the name under which a ResourceQuota counts the
// devices of a pool's DeviceClass, as the controller and the quota
// controller use it.
func quotaResourceName(pool string) corev1.ResourceName {
	return corev1.ResourceName(pool + ".deviceclass.resource.k8s.io/devices")
}

// quotas returns the namespace's GPU quota of every pool. As the controller
// decides access: a ResourceQuota without scopes whose spec or status hard
// limits name the pool's resource gives access.
func (s *Server) quotas(ctx context.Context, ns string, cat *pools.Catalog) ([]QuotaView, error) {
	var list corev1.ResourceQuotaList
	if err := s.kube.List(ctx, &list, client.InNamespace(ns)); err != nil {
		return nil, fmt.Errorf("list resource quotas of %s: %w", ns, err)
	}
	out := make([]QuotaView, 0, len(s.cfg.Pools))
	for _, pool := range s.cfg.Pools {
		name := quotaResourceName(pool)
		v := QuotaView{Pool: pool, Title: poolTitle(cat, pool)}
		var hard *resource.Quantity
		for i := range list.Items {
			q := &list.Items[i]
			if len(q.Spec.Scopes) > 0 || q.Spec.ScopeSelector != nil {
				continue
			}
			h, ok := q.Status.Hard[name]
			if !ok {
				if h, ok = q.Spec.Hard[name]; !ok {
					continue
				}
			}
			v.Access = true
			if hard == nil || h.Cmp(*hard) < 0 {
				hard = &h
				v.Hard = h.String()
				v.Used = ""
				if u, ok := q.Status.Used[name]; ok {
					v.Used = u.String()
				}
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// policyParams returns the data of the policy parameters, nil when they are
// not configured, missing or unreadable (admission still applies them).
func (s *Server) policyParams(ctx context.Context) map[string]string {
	return s.paramsOrNil(s.readParams(ctx))
}

// readParams reads the data of the policy parameters: nil, and no error,
// when they are not configured.
func (s *Server) readParams(ctx context.Context) (map[string]string, error) {
	if s.cfg.PolicyParams.Name == "" {
		return nil, nil
	}
	var cm corev1.ConfigMap
	if err := s.kube.Get(ctx, s.cfg.PolicyParams, &cm); err != nil {
		return nil, err
	}
	return cm.Data, nil
}

// paramsOrNil is the data readParams returned, nil on an error, which it
// logs unless the ConfigMap does not exist.
func (s *Server) paramsOrNil(data map[string]string, err error) map[string]string {
	if err != nil {
		if !apierrors.IsNotFound(err) {
			s.log.Warn("the policy parameters cannot be read; the default maximum duration is not known", "error", err)
		}
		return nil
	}
	return data
}

// maxDuration is the longest duration the portal asks for in ns: the
// --max-duration, or the namespace's own maximum when shorter (its
// annotation, else the policy parameters' maxDuration, as admission reads
// them). An unreadable namespace or maximum leaves --max-duration; admission
// still refuses what is above the real limit, with its message.
func (s *Server) maxDuration(ctx context.Context, ns string, params map[string]string) time.Duration {
	var obj corev1.Namespace
	if err := s.kube.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
		return s.maxDurationOf(nil, params)
	}
	return s.maxDurationOf(&obj, params)
}

// maxDurationOf is maxDuration for the namespace obj already read (nil when
// it cannot be read).
func (s *Server) maxDurationOf(obj *corev1.Namespace, params map[string]string) time.Duration {
	limit := params[paramsMaxDuration]
	if obj != nil {
		if v, ok := obj.Annotations[AnnotationMaxDuration]; ok {
			limit = v
		}
	}
	maxD := s.cfg.MaxDuration
	if d, err := time.ParseDuration(strings.TrimSpace(limit)); err == nil && d > 0 && d < maxD {
		maxD = d
	}
	return maxD
}

// formatDuration writes a duration as a user types it: 24h, 90m, 1h30m.
func formatDuration(d time.Duration) string {
	switch {
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		if d < time.Hour {
			return fmt.Sprintf("%dm", d/time.Minute)
		}
		return fmt.Sprintf("%dh%dm", d/time.Hour, (d%time.Hour)/time.Minute)
	}
	return d.String()
}

// parseDuration reads a duration typed in a form: positive, whole seconds.
func parseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 32 {
		return 0, fmt.Errorf("enter a duration such as 24h or 90m")
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("enter a positive duration such as 24h or 90m")
	}
	if d%time.Second != 0 {
		return 0, fmt.Errorf("enter a duration in whole seconds")
	}
	return d, nil
}

func truncateMessage(s string) string {
	if len(s) <= maxMessageLength {
		return s
	}
	// Cut on a rune boundary.
	cut := maxMessageLength
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// assignmentView builds the view of a; writable tells whether the user may
// act on the namespace's assignments.
func (s *Server) assignmentView(a *v1alpha1.GPUReservation, writable bool, maxD time.Duration, now time.Time, cat *pools.Catalog) AssignmentView {
	st := &a.Status
	v := AssignmentView{
		Name:           a.Name,
		Namespace:      a.Namespace,
		Pool:           a.Spec.Pool,
		Memory:         a.Spec.Memory.String(),
		Duration:       formatDuration(a.Spec.Duration.Duration),
		Phase:          string(st.Phase),
		Device:         st.Device,
		PoolTitle:      poolTitle(cat, a.Spec.Pool),
		ResourcePool:   st.ResourcePool,
		ReadableDevice: st.ReadableDevice,
		Card:           st.Card,
		Model:          st.Model,
		Consumers:      len(st.Consumers),
		Requester:      a.Spec.Requester,
		CreatedAt:      a.CreationTimestamp.UTC(),
		Deleting:       !a.DeletionTimestamp.IsZero(),
		ClaimName:      st.ClaimName,
		Anchor:         a.Namespace + "/" + a.Name,
		UID:            string(a.UID),

		Generation: a.Generation,
	}
	if name, ok := cat.DeviceName(a.Spec.Pool, st.ResourcePool, st.Device); ok {
		v.ReadableDevice = name
	}
	v.CreatedText = v.CreatedAt.Format("2006-01-02 15:04 UTC")
	cond := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionReserved)
	if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionExpired); c != nil && c.Status == "True" {
		cond = c
	}
	if cond != nil {
		v.Reason, v.Message = cond.Reason, truncateMessage(cond.Message)
	}
	if st.ExpiresAt != nil {
		t := st.ExpiresAt.UTC()
		v.ExpiresAt = &t
		v.ExpiresText = t.Format("2006-01-02 15:04 UTC")
		v.Expired = !now.Before(t)
		v.Expiring = !v.Expired && t.Sub(now) < expiringWithin
	}
	if st.Phase == v1alpha1.PhaseExpired {
		v.Expired, v.Expiring = true, false
	}
	if st.DeleteAfter != nil && (v.Expired || v.Deleting) {
		t := st.DeleteAfter.UTC()
		v.DeleteAfter = &t
		if v.Deleting {
			// Released: the date is when the pods still using the claim
			// are stopped.
			v.StopText = t.Format("2006-01-02 15:04 UTC")
		} else {
			v.DeleteText = t.Format("2006-01-02 15:04 UTC")
		}
	}
	if v.ClaimName != "" {
		v.Manifest = podManifest(a.Namespace, v.ClaimName)
	}
	v.Team = st.Team
	if v.AccessWithdrawn = accessWithdrawn(a, ""); v.AccessWithdrawn != "" {
		v.Notice = "GPU access withdrawn: " + v.AccessWithdrawn + "; runs until " + cmp.Or(v.ExpiresText, "its expiry") + ", cannot be renewed"
	} else if c := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionTeamAccess); c != nil && c.Status == "Unknown" {
		// renewableByTeam hides Renew; say why.
		v.Notice = "The team access cannot be checked now; renewal held"
	}
	v.CanRelease = writable && !v.Deleting
	// A refused assignment is never admitted, so a renewal changes nothing;
	// an expired one may be renewed (the flag is cleared).
	v.CanRenew = writable && !v.Deleting && st.Phase != v1alpha1.PhaseFailed && renewableByTeam(a)
	// The proposal: the default duration from now, as a duration counted
	// from creation, rounded up to the hour, within the maximum.
	proposal := now.Sub(a.CreationTimestamp.Time) + s.cfg.DefaultDuration
	if r := proposal % time.Hour; r != 0 {
		proposal += time.Hour - r
	}
	v.RenewDefault = formatDuration(min(max(proposal, time.Hour), maxD))
	return v
}

// podManifest is the snippet of a Pod that uses the claim: the claim is
// referenced by name, as every consumer must.
func podManifest(ns, claim string) string {
	return `apiVersion: v1
kind: Pod
metadata:
  name: gpu-workload
  namespace: ` + ns + `
spec:
  resourceClaims:
    - name: gpu
      resourceClaimName: ` + claim + `
  containers:
    - name: main
      image: <your image>
      resources:
        claims:
          - name: gpu
`
}

// namespaceView reads the quota of one of the user's namespaces (one
// UserNamespaces lists, so the user may at least list pods there) and,
// when canList (the user may list GPUReservations there), its assignments.
// cat names the pools and devices; the caller builds it once per request.
func (s *Server) namespaceView(ctx context.Context, n Namespace, canList bool, params map[string]string, cat *pools.Catalog) NamespaceView {
	maxD := s.maxDuration(ctx, n.Name, params)
	v := NamespaceView{Name: n.Name, Writable: n.Writable, Quotas: []QuotaView{}, Assignments: []AssignmentView{}, MaxDuration: formatDuration(maxD)}
	q, err := s.quotas(ctx, n.Name, cat)
	if err != nil {
		s.log.Error("reading a namespace's quota failed", "namespace", n.Name, "error", err)
		v.Problem = "The GPU quota of this namespace cannot be read now."
	} else {
		v.Quotas = q
	}
	if !canList {
		v.AssignmentsHidden = true
		return v
	}
	var list v1alpha1.GPUReservationList
	if err := s.kube.List(ctx, &list, client.InNamespace(n.Name)); err != nil {
		s.log.Error("listing a namespace's assignments failed", "namespace", n.Name, "error", err)
		v.Problem = "The assignments of this namespace cannot be read now."
		return v
	}
	now := s.now()
	for i := range list.Items {
		if list.Items[i].Namespace != n.Name {
			continue // a reader that ignores the namespace
		}
		v.Assignments = append(v.Assignments, s.assignmentView(&list.Items[i], n.Writable, maxD, now, cat))
	}
	slices.SortFunc(v.Assignments, func(a, b AssignmentView) int { return strings.Compare(a.Name, b.Name) })
	return v
}

// userNamespaces returns the user's namespaces for a read page, or writes
// the error response.
func (s *Server) userNamespaces(w http.ResponseWriter, r *http.Request, id auth.Identity) ([]Namespace, bool) {
	list, err := s.namespaces.UserNamespaces(r.Context(), id)
	if err != nil {
		s.log.Error("namespace listing failed", "user", id.User, "error", err)
		s.refuseUnavailable(w, r)
		return nil, false
	}
	return list, true
}

// namespacesPage is the data of My namespaces.
type namespacesPage struct {
	Namespaces []NamespaceView
	// AnyWritable tells whether the user may request a GPU somewhere.
	AnyWritable bool
}

func (s *Server) handleNamespacesPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	list, ok := s.userNamespaces(w, r, id)
	if !ok {
		return
	}
	params := s.policyParams(r.Context())
	cat := s.catalog(r.Context())
	page := &namespacesPage{Namespaces: []NamespaceView{}}
	for _, n := range list {
		page.Namespaces = append(page.Namespaces, s.namespaceView(r.Context(), n, s.canListAssignments(r, id, n.Name), params, cat))
		page.AnyWritable = page.AnyWritable || n.Writable
	}
	if page.AnyWritable {
		s.addTeams(r.Context(), page.Namespaces)
	}
	data := s.basePage(r, id, "namespaces")
	if page.AnyWritable {
		tok, err := s.csrf.Token(w, r, id)
		if err != nil {
			s.log.Error("issuing a CSRF token failed", "error", err)
			s.refuseInternal(w, r)
			return
		}
		data.CSRF = tok
	}
	data.NS = page
	s.render(w, r, "namespaces", data)
}

// holding is the GPU a namespace holds: the reservations that hold a device
// and their total memory.
type holding struct {
	devices int
	memory  resource.Quantity
}

// holdings sums, per namespace, the reservations that hold a device, from
// the cluster-wide list the portal's own ServiceAccount may read.
func (s *Server) holdings(ctx context.Context) (map[string]*holding, error) {
	var list v1alpha1.GPUReservationList
	if err := s.kube.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("list GPUReservations: %w", err)
	}
	held := map[string]*holding{}
	for i := range list.Items {
		a := &list.Items[i]
		if !holdsDevice(a) {
			continue
		}
		h := held[a.Namespace]
		if h == nil {
			h = &holding{}
			held[a.Namespace] = h
		}
		h.devices++
		h.memory.Add(a.Spec.Memory)
	}
	return held, nil
}

// addTeams sets the team of each namespace the user may write and, for that
// team's other namespaces (those the user does not see otherwise), the name
// and the GPU held: no reservation name, requester or size. Membership is
// "may write" (the user may act there); a read-only namespace gets no team
// view. It makes no access review of the other namespaces and discloses only
// what is stated above. A failure leaves the views without it.
func (s *Server) addTeams(ctx context.Context, views []NamespaceView) {
	keys, err := s.teamKeys(ctx)
	if err != nil {
		s.log.Warn("the team label key cannot be read; the team view is not shown", "error", err)
		return
	}
	var nss corev1.NamespaceList
	if err := s.kube.List(ctx, &nss, client.HasLabels{keys.Team}); err != nil {
		s.log.Warn("listing the namespaces failed; the team view is not shown", "error", err)
		return
	}
	metas := make([]metav1.ObjectMeta, len(nss.Items))
	for i := range nss.Items {
		metas[i] = nss.Items[i].ObjectMeta
	}
	snap := teams.Resolve(keys, metas)
	seen := make(map[string]bool, len(views))
	for _, v := range views {
		seen[v.Name] = true
	}
	var held map[string]*holding
	var heldErr error
	loaded := false
	for i := range views {
		v := &views[i]
		if !v.Writable {
			continue
		}
		m, ok := snap.Of(v.Name)
		if !ok {
			v.NoTeam = textNoTeam(v.Name, keys.Team)
			continue
		}
		v.Team, v.Organisation = m.Team, m.Org
		v.OthersHere = slices.ContainsFunc(snap.Namespaces(m.Team), func(ns string) bool { return ns != v.Name })
		for _, ns := range snap.Namespaces(m.Team) {
			if seen[ns] {
				continue
			}
			if !loaded {
				held, heldErr = s.holdings(ctx)
				loaded = true
				if heldErr != nil {
					s.log.Warn("the GPU held by teammates cannot be read", "error", heldErr)
				}
			}
			if heldErr != nil {
				v.Teammates, v.TeammatesProblem = nil, "The GPU held by the team's other namespaces cannot be read now."
				break
			}
			t := TeammateView{Namespace: ns, Memory: "0"}
			if h := held[ns]; h != nil {
				t.Devices, t.Memory = h.devices, h.memory.String()
			}
			v.Teammates = append(v.Teammates, t)
		}
	}
}

// assignmentsResponse is GET /api/v1/namespaces/{namespace}/assignments.
type assignmentsResponse = NamespaceView

func (s *Server) handleAssignmentsAPI(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	ns := r.PathValue("namespace")
	list, ok := s.userNamespaces(w, r, id)
	if !ok {
		return
	}
	// A namespace the user has no access to is not found: its name is not
	// confirmed.
	i := slices.IndexFunc(list, func(n Namespace) bool { return n.Name == ns })
	if len(validation.IsDNS1123Label(ns)) > 0 || i < 0 {
		s.refuseNotFound(w, r)
		return
	}
	v := s.namespaceView(r.Context(), list[i], s.canListAssignments(r, id, ns), s.policyParams(r.Context()), s.catalog(r.Context()))
	writeJSON(w, assignmentsResponse(v))
}

// canListAssignments reports whether the user may list the GPUReservations
// of ns (cached access review: a read page). A failed review counts as no.
func (s *Server) canListAssignments(r *http.Request, id auth.Identity, ns string) bool {
	ok, err := s.checker.Can(r.Context(), id, verbList, auth.APIGroup, resourceAssignments, ns, "")
	if err != nil {
		s.log.Warn("access review failed; the assignments are not shown", "user", id.User, "namespace", ns, "error", err)
		return false
	}
	return ok
}

// basePage is the page data every page shares.
func (s *Server) basePage(r *http.Request, id auth.Identity, active string) pageData {
	admin, err := s.checker.IsAdmin(r.Context(), id)
	if err != nil {
		// Treated as not an administrator.
		s.log.Warn("admin check failed", "user", id.User, "error", err)
	}
	return pageData{User: id.User, Admin: admin, Active: active, CacheSeconds: int(InventoryCacheTTL.Seconds())}
}
