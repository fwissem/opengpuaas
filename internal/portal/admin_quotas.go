package portal

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/sysns"
)

// The GPU quotas the portal manages: one ResourceQuota per namespace and
// pool, named managedQuotaName(pool), labelled managed-by opengpuaas,
// with the pool's device count (quotaResourceName) as its only hard limit.
// Other quotas that name a pool are shown and never written. The admission
// policy portal-quota-protection (deploy/base/policies) holds the portal's
// ServiceAccount to these rules, on the old object as well as the new one;
// isManagedQuota checks the same rules first, for a clear message.
const (
	// AnnotationPool names the pool of a quota the portal manages.
	AnnotationPool = "opengpuaas.io/pool"
	// fieldDevices is the device count of a quota form, fieldResourceVersion
	// the version of the quota the page showed.
	fieldDevices         = "devices"
	fieldResourceVersion = "resourceVersion"
	// maxQuotaDevices bounds the device count an administrator may set.
	maxQuotaDevices = 10000
	queryAll        = "all"
	resourceQuotas  = "resourcequotas"
)

// resourceVersionPattern bounds the resourceVersion a form may carry (an
// opaque string to clients; digits on the API servers of today).
var resourceVersionPattern = regexp.MustCompile(`^[0-9A-Za-z._-]{1,64}$`).MatchString

// managedQuotaName is the name of the quota the portal manages for pool:
// gpu- and the pool's name as a DNS label (dots become dashes), shortened
// with a hash of the pool's name when too long.
func managedQuotaName(pool string) string {
	name := "gpu-" + strings.ReplaceAll(pool, ".", "-")
	if len(name) <= validation.DNS1123LabelMaxLength {
		return name
	}
	sum := sha256.Sum256([]byte(pool))
	return strings.TrimRight(name[:validation.DNS1123LabelMaxLength-9], "-") + "-" + hex.EncodeToString(sum[:4])
}

// isManagedQuota tells whether q is the quota the portal manages for pool.
func isManagedQuota(q *corev1.ResourceQuota, pool string) bool {
	_, has := q.Spec.Hard[quotaResourceName(pool)]
	return q.Name == managedQuotaName(pool) && q.Labels[LabelManagedBy] == ManagedByValue &&
		has && len(q.Spec.Scopes) == 0 && q.Spec.ScopeSelector == nil
}

// managedPool returns the pool whose managed quota q is, or "".
func (s *Server) managedPool(q *corev1.ResourceQuota) string {
	for _, p := range s.cfg.Pools {
		if isManagedQuota(q, p) {
			return p
		}
	}
	return ""
}

// quotaObject is a ResourceQuota as the quotas page shows it for one pool.
type quotaObject struct {
	Name, Hard, Used, UID, ResourceVersion string
	// Scoped quotas do not give access (the controller ignores them).
	Scoped bool
}

// adminPoolQuota is a namespace's quotas of one pool.
type adminPoolQuota struct {
	Pool string
	// ManagedName is the name of the quota the portal manages for the pool.
	ManagedName string
	Managed     *quotaObject
	// Others are the quotas that name the pool and are not the portal's:
	// shown read-only.
	Others    []quotaObject
	CanCreate bool
}

// adminNamespaceQuotas is a namespace on the quotas page.
type adminNamespaceQuotas struct {
	Name string
	// Team is the namespace's team under the keys in force; HasTeam that it
	// has one (a quota still needs the team label until step 6).
	Team    string
	HasTeam bool
	Pools   []adminPoolQuota
	// MaxDuration is the longest duration the portal asks for there, Limit
	// says where it comes from.
	MaxDuration, Limit string
	// System is a system namespace, which the portal never writes.
	System bool
}

// adminQuotasPage is the data of the quotas page.
type adminQuotasPage struct {
	// All shows every namespace; else those with a team and those that
	// hold a GPU quota.
	All        bool
	Hidden     int
	Namespaces []adminNamespaceQuotas
	// ClusterMax is --max-duration, ParamsMax the policy parameters'
	// maxDuration ("" when not set or unreadable).
	ClusterMax, ParamsMax string
	// WritesDisabled says why the quota writes are disabled (the quota fence
	// check, admin_fence.go); empty when they are enabled.
	WritesDisabled string
	// TeamLabel is the team label key a cluster administrator sets to give a
	// namespace its team (the portal writes no namespace); empty when it
	// cannot be read.
	TeamLabel string
	// Problem says why the page is incomplete (the team label key cannot be
	// read); empty when it is not.
	Problem string
}

func (s *Server) handleAdminQuotasPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	ctx := r.Context()
	page := &adminQuotasPage{All: r.URL.Query().Get(queryAll) != "", Namespaces: []adminNamespaceQuotas{}, ClusterMax: formatDuration(s.cfg.MaxDuration)}
	page.WritesDisabled = s.quotaWritesDisabled()
	keys, err := s.teamKeys(ctx)
	if err != nil {
		// No namespace's team is known: every namespace is shown, none as
		// without a team.
		s.log.Warn("the team label key cannot be read", "error", err)
		page.Problem = "The team label key cannot be read now: the namespaces' teams are not known, every namespace is shown, and no quota can be created."
		page.All = true
	}
	page.TeamLabel = keys.Team
	var nsList corev1.NamespaceList
	if err := s.kube.List(ctx, &nsList); err != nil {
		s.log.Error("listing the namespaces failed", "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	var quotaList corev1.ResourceQuotaList
	if err := s.kube.List(ctx, &quotaList); err != nil {
		s.log.Error("listing the resource quotas failed", "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	params := s.policyParams(ctx)
	if d, err := time.ParseDuration(strings.TrimSpace(params[paramsMaxDuration])); err == nil && d > 0 {
		page.ParamsMax = formatDuration(d)
	}
	byNS := map[string][]*corev1.ResourceQuota{}
	for i := range quotaList.Items {
		q := &quotaList.Items[i]
		byNS[q.Namespace] = append(byNS[q.Namespace], q)
	}
	slices.SortFunc(nsList.Items, func(a, b corev1.Namespace) int { return strings.Compare(a.Name, b.Name) })
	for i := range nsList.Items {
		n := &nsList.Items[i]
		v := adminNamespaceQuotas{Name: n.Name, Team: keys.TeamOf(n.Labels), System: sysns.IsSystem(n.Name)}
		v.HasTeam = v.Team != ""
		anyGPU := false
		for _, pool := range s.cfg.Pools {
			pq := adminPoolQuota{Pool: pool, ManagedName: managedQuotaName(pool), Others: []quotaObject{}}
			res := quotaResourceName(pool)
			for _, q := range byNS[n.Name] {
				h, ok := q.Spec.Hard[res]
				if !ok {
					continue
				}
				anyGPU = true
				o := quotaObject{Name: q.Name, Hard: h.String(), UID: string(q.UID), ResourceVersion: q.ResourceVersion,
					Scoped: len(q.Spec.Scopes) > 0 || q.Spec.ScopeSelector != nil}
				if u, ok := q.Status.Used[res]; ok {
					o.Used = u.String()
				}
				if isManagedQuota(q, pool) {
					pq.Managed = &o
				} else {
					pq.Others = append(pq.Others, o)
				}
			}
			pq.CanCreate = pq.Managed == nil && v.HasTeam
			v.Pools = append(v.Pools, pq)
		}
		if !page.All && !v.HasTeam && !anyGPU {
			page.Hidden++
			continue
		}
		v.MaxDuration = formatDuration(s.maxDuration(ctx, n.Name, params))
		if a, ok := n.Annotations[AnnotationMaxDuration]; ok {
			v.Limit = "annotation " + AnnotationMaxDuration + "=" + truncateMessage(a)
		} else if page.ParamsMax != "" {
			v.Limit = "policy parameters (maxDuration)"
		} else {
			v.Limit = "--max-duration"
		}
		page.Namespaces = append(page.Namespaces, v)
	}
	data, ok := s.adminPage(w, r, id, "quotas")
	if !ok {
		return
	}
	data.AdminQ = page
	s.render(w, r, "admin_quotas", data)
}

// quotaFlow is the flow of the quotas page for namespace ns.
func quotaFlow(ns string) assignmentFlow {
	return assignmentFlow{back: routeAdminQuotas + "#" + ns, backText: "Back to namespaces and quotas", active: "admin", admin: true}
}

// parseDevices reads the device count of a quota form.
func parseDevices(s string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n, err == nil && n >= 0 && n <= maxQuotaDevices
}

// quotaRef is the event reference of q.
func quotaRef(q *corev1.ResourceQuota) *corev1.ObjectReference {
	return &corev1.ObjectReference{Kind: "ResourceQuota", APIVersion: "v1", Namespace: q.Namespace, Name: q.Name, UID: q.UID}
}

// quotaWriteRefused answers an API refusal of a quota write, or a failure.
func (s *Server) quotaWriteRefused(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow, what string, err error) {
	if apierrors.IsConflict(err) {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Changed since you looked",
			"The quota changed since you looked at it. Nothing was done; look at it again.")
		return
	}
	if code, msg, ok := apiRefusal(err); ok {
		s.writeRefusedIn(w, r, id, f, code, "Quota "+what+" refused", msg)
		return
	}
	if apierrors.IsNotFound(err) {
		s.refuseNotFound(w, r)
		return
	}
	s.log.Error("a quota write failed", "user", id.User, "write", what, "error", err)
	s.refuseWriteFailed(w, r, "the quota could not be written", err)
}

func (s *Server) handleAdminQuotaCreate(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	if !s.allowWrite(w, r, id) {
		return
	}
	ctx := r.Context()
	ns := r.PathValue("namespace")
	if len(validation.IsDNS1123Label(ns)) > 0 {
		s.refuseNotFound(w, r)
		return
	}
	f := quotaFlow(ns)
	if !s.quotaWritesEnabled(w, r, id, f) {
		return
	}
	pool := strings.TrimSpace(r.PostFormValue(fieldPool))
	if !slices.Contains(s.cfg.Pools, pool) {
		s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, "Quota refused", "Choose one of the pools: "+strings.Join(s.cfg.Pools, ", ")+".")
		return
	}
	n, ok := parseDevices(r.PostFormValue(fieldDevices))
	if !ok {
		s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, "Quota refused", fmt.Sprintf("Enter a number of devices from 0 to %d.", maxQuotaDevices))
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
	keys, err := s.teamKeys(ctx)
	if err != nil {
		s.log.Error("the team label key cannot be read", "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	if keys.TeamOf(obj.Labels) == "" {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Quota refused",
			"Namespace "+ns+" has no team: ask a cluster administrator to set the label "+keys.Team+" (oc label namespace "+ns+" "+keys.Team+"=<team>) before giving it a GPU quota.")
		return
	}
	q := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{
			Name: managedQuotaName(pool), Namespace: ns,
			Labels:      map[string]string{LabelManagedBy: ManagedByValue},
			Annotations: map[string]string{AnnotationPool: pool},
		},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{quotaResourceName(pool): *resource.NewQuantity(n, resource.DecimalSI)}},
	}
	if err := s.kube.Create(ctx, q); err != nil {
		if apierrors.IsAlreadyExists(err) {
			s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Quota refused",
				"Namespace "+ns+" already has a quota named "+q.Name+"; edit it instead.")
			return
		}
		s.quotaWriteRefused(w, r, id, f, "creation", err)
		return
	}
	s.adminAudit(ctx, id, verbCreate, resourceQuotas, ns, q.Name, quotaRef(q), reasonAdminQuotaCreated,
		fmt.Sprintf("GPU quota of pool %s set to %d devices by administrator %s through the portal", pool, n, id.User))
	redirectDone(w, r, f.back, "quota-saved")
}

// managedQuotaTarget reads the quota a write names, as the form showed it
// (uid and resourceVersion), and returns it with its pool if the portal
// manages it. It writes the response and returns nil otherwise.
func (s *Server) managedQuotaTarget(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow) (*corev1.ResourceQuota, string) {
	if !s.allowWrite(w, r, id) {
		return nil, ""
	}
	ns, name := r.PathValue("namespace"), r.PathValue("name")
	if len(validation.IsDNS1123Label(ns)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		s.refuseNotFound(w, r)
		return nil, ""
	}
	uid, rv := r.PostFormValue(fieldUID), r.PostFormValue(fieldResourceVersion)
	if !uidPattern.MatchString(uid) || !resourceVersionPattern(rv) {
		s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, "Quota refused", "The form does not say which version of the quota to change; open the page again.")
		return nil, ""
	}
	var q corev1.ResourceQuota
	if err := s.kube.Get(r.Context(), client.ObjectKey{Namespace: ns, Name: name}, &q); err != nil {
		if apierrors.IsNotFound(err) {
			s.refuseNotFound(w, r)
			return nil, ""
		}
		s.log.Error("reading a quota failed", "namespace", ns, "name", name, "error", err)
		s.refuseUnavailable(w, r)
		return nil, ""
	}
	pool := s.managedPool(&q)
	if pool == "" {
		s.log.Info("admin write refused: the quota is not managed by the portal", "user", id.User, "namespace", ns, "name", name)
		s.writeRefusedIn(w, r, id, f, http.StatusForbidden, "Quota refused", "The quota "+name+" is not one the portal manages: it is shown read-only.")
		return nil, ""
	}
	if types.UID(uid) != q.UID || rv != q.ResourceVersion {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Changed since you looked",
			"The quota changed since you looked at it. Nothing was done; look at it again.")
		return nil, ""
	}
	return &q, pool
}

func (s *Server) handleAdminQuotaUpdate(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	f := quotaFlow(r.PathValue("namespace"))
	if !s.quotaWritesEnabled(w, r, id, f) {
		return
	}
	n, ok := parseDevices(r.PostFormValue(fieldDevices))
	if !ok {
		if s.allowWrite(w, r, id) {
			s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, "Quota refused", fmt.Sprintf("Enter a number of devices from 0 to %d.", maxQuotaDevices))
		}
		return
	}
	q, pool := s.managedQuotaTarget(w, r, id, f)
	if q == nil {
		return
	}
	before := q.DeepCopy()
	q.Spec.Hard[quotaResourceName(pool)] = *resource.NewQuantity(n, resource.DecimalSI)
	// The optimistic lock on the version the page showed.
	if err := s.kube.Patch(r.Context(), q, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		s.quotaWriteRefused(w, r, id, f, "change", err)
		return
	}
	s.adminAudit(r.Context(), id, verbPatch, resourceQuotas, q.Namespace, q.Name, quotaRef(q), reasonAdminQuotaUpdated,
		fmt.Sprintf("GPU quota of pool %s set to %d devices by administrator %s through the portal", pool, n, id.User))
	redirectDone(w, r, f.back, "quota-saved")
}

func (s *Server) handleAdminQuotaDelete(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	f := quotaFlow(r.PathValue("namespace"))
	if !s.quotaWritesEnabled(w, r, id, f) {
		return
	}
	q, pool := s.managedQuotaTarget(w, r, id, f)
	if q == nil {
		return
	}
	uid, rv := q.UID, q.ResourceVersion
	if err := s.kube.Delete(r.Context(), q, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil && !apierrors.IsNotFound(err) {
		s.quotaWriteRefused(w, r, id, f, "deletion", err)
		return
	}
	s.adminAudit(r.Context(), id, verbDelete, resourceQuotas, q.Namespace, q.Name, quotaRef(q), reasonAdminQuotaDeleted,
		fmt.Sprintf("GPU quota of pool %s deleted by administrator %s through the portal", pool, id.User))
	redirectDone(w, r, f.back, "quota-removed")
}

// quotaWritesEnabled answers 503 with the reason when the quota fence check
// has disabled the quota writes.
func (s *Server) quotaWritesEnabled(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow) bool {
	reason := s.quotaWritesDisabled()
	if reason == "" {
		return true
	}
	s.log.Info("admin quota write refused: quota writes are disabled", "user", id.User, "reason", reason)
	s.writeRefusedIn(w, r, id, f, http.StatusServiceUnavailable, "Quota writes disabled", reason)
	return false
}
