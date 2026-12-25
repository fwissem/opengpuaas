package portal

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// The MIG switch of the Settings page (decision 35, docs/architecture.md
// sections 4 and 9): a setting the portal writes, and only with the
// administrator's OWN rights, as the Namespaces page writes labels (decision
// 24). The switch is offered to a portal administrator who passes two fresh
// access reviews as himself, patch on the OpenGPUaaS cluster and escalate on
// ClusterRoles (what the write protection counts as a cluster
// administrator), and whose own token reads a trusted install object. The
// merge patch goes out with that token and writes spec.mig.mode,
// spec.mig.technologyPreviewAcknowledged and the trail annotation, nothing
// else; the policy guards the install object. The portal's ServiceAccount has no right on the install object.
const (
	routeAdminSettingsMIG = "/admin/settings/mig"
	// reasonAdminMIGModeChanged records a switch, on the OpenGPUaaS
	// (cluster-scoped: the event lives in the default namespace).
	reasonAdminMIGModeChanged = "AdminMIGModeChanged"
	// migTrailShown bounds the switches the card lists (round 7).
	migTrailShown      = 10
	resourceOpenGPUaaS = "opengpuaas"
	// writeProtectionPolicy is the operator's policy (and binding) that
	// limits a portal token to spec.mig and the trail; the portal switches
	// nothing while it is missing.
	writeProtectionPolicy = "opengpuaas-write-protection"
	formFrom              = "from"
	formAcknowledge       = "acknowledge"
	backSettingsText      = "Back to the settings"
	migCard               = routeAdminSettings + "#mig"

	textMIGOnlyClusterAdmin = "Only a cluster administrator who may patch the OpenGPUaaS changes the mode here."
	textMIGKustomize        = "This cluster was installed without the operator: change migMode in the overlay (below)."
	textMIGUntrusted        = "The operator reports this spec untrusted: review it with oc first."
)

var installObjectResource = schema.GroupVersionResource{Group: v1alpha1.GroupVersion.Group, Version: v1alpha1.GroupVersion.Version, Resource: resourceOpenGPUaaS}

// InstallObjectClient reads and merge-patches the OpenGPUaaS named cluster
// with token, the administrator's own access token.
type InstallObjectClient interface {
	Get(ctx context.Context, token string) (*unstructured.Unstructured, error)
	Patch(ctx context.Context, token string, patch []byte) error
}

// UserInstallObjectClient reads and patches through a dynamic client made for
// each call from base without any of its credentials, as
// UserNamespacePatcher does, carrying token only. The token is never kept.
// The dynamic client needs no discovery, which the token's scope would not
// allow.
func UserInstallObjectClient(base *rest.Config) InstallObjectClient {
	return userInstallObject{base: base}
}

type userInstallObject struct{ base *rest.Config }

func (c userInstallObject) resource(token string) (dynamic.ResourceInterface, error) {
	if token == "" {
		// The anonymous copy would send the request unauthenticated.
		return nil, errors.New("no token for the administrator's write")
	}
	cfg := rest.AnonymousClientConfig(c.base)
	cfg.BearerToken = token
	dc, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("client for the administrator's token: %w", err)
	}
	return dc.Resource(installObjectResource), nil
}

func (c userInstallObject) Get(ctx context.Context, token string) (*unstructured.Unstructured, error) {
	res, err := c.resource(token)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, patchTimeout)
	defer cancel()
	return res.Get(ctx, v1alpha1.OpenGPUaaSName, metav1.GetOptions{})
}

func (c userInstallObject) Patch(ctx context.Context, token string, patch []byte) error {
	res, err := c.resource(token)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, patchTimeout)
	defer cancel()
	_, err = res.Patch(ctx, v1alpha1.OpenGPUaaSName, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: eventComponent})
	return err
}

// SetInstallObjectClient sets how the MIG switch reads and writes the install
// object; without one the card stays read-only and the switch answers 503.
func (s *Server) SetInstallObjectClient(c InstallObjectClient) {
	if c == nil {
		s.installObject = nil
		return
	}
	s.installObject = markingInstallObject{InstallObjectClient: c}
}

// ClusterVersion returns the cluster's Kubernetes version, the gitVersion of
// GET /version.
type ClusterVersion func(ctx context.Context) (string, error)

// SetClusterVersion sets how the switch to Dynamic reads the cluster's
// version; without one Dynamic is refused as not confirmed.
func (s *Server) SetClusterVersion(v ClusterVersion) { s.clusterVersion = v }

// DiscoveryClusterVersion reads /version with base, the portal's own
// identity: /version is open to every caller (system:public-info-viewer), so
// it needs no right. discovery takes no context: the read is bound by
// patchTimeout instead.
func DiscoveryClusterVersion(base *rest.Config) ClusterVersion {
	return func(context.Context) (string, error) {
		cfg := rest.CopyConfig(base)
		cfg.Timeout = patchTimeout
		dc, err := discovery.NewDiscoveryClientForConfig(cfg)
		if err != nil {
			return "", err
		}
		info, err := dc.ServerVersion()
		if err != nil {
			return "", err
		}
		return info.GitVersion, nil
	}
}

// dynamicVersionProblem is why Dynamic is refused on a cluster that runs
// gitVersion (read with err), "" when it is not: the preflight's rule
// (check 18). The portal reads the Kubernetes version only; OpenShift 5.0
// ships Kubernetes 1.36 and OpenShift 4.22 Kubernetes 1.35, so the threshold
// gives the preflight's answer on every OpenShift release in scope. A
// version that cannot be read refuses, as the preflight does.
func dynamicVersionProblem(gitVersion string, err error) string {
	const need = "Dynamic MIG needs OpenShift 5.0 or Kubernetes 1.36 or later"
	v, perr := version.ParseGeneric(gitVersion)
	if err != nil || perr != nil {
		return need + ", and the cluster's version cannot be read now, so this cannot be confirmed. Nothing was changed."
	}
	if !v.AtLeast(version.MajorMinor(1, 36)) {
		return need + "; this cluster runs Kubernetes " + shorten(gitVersion, 64) +
			" (on OpenShift 4.22 partitionable devices are a Technology Preview behind an unsupported feature set). Nothing was changed."
	}
	return ""
}

// dynamicProblem reads the cluster's version and says why Dynamic is refused.
func (s *Server) dynamicProblem(ctx context.Context) string {
	if s.clusterVersion == nil {
		return dynamicVersionProblem("", errors.New("no version reader"))
	}
	v, err := s.clusterVersion(ctx)
	if err != nil {
		s.log.Warn("reading the cluster's version failed", "error", err)
	}
	return dynamicVersionProblem(v, err)
}

// accessReview is an access review of id: the checker's cached Can on the
// Settings page, CanFresh on the confirmation and the write.
type accessReview func(ctx context.Context, id auth.Identity, verb, group, resource, namespace, name string) (bool, error)

// mayPatchInstallObject asks both rights the switch needs: patch on the
// OpenGPUaaS cluster (RBAC) and escalate on ClusterRoles (the write
// protection's cluster administrator).
func mayPatchInstallObject(ctx context.Context, can accessReview, id auth.Identity) (bool, error) {
	ok, err := can(ctx, id, verbPatch, v1alpha1.GroupVersion.Group, resourceOpenGPUaaS, "", v1alpha1.OpenGPUaaSName)
	if err != nil || !ok {
		return false, err
	}
	return can(ctx, id, "escalate", "rbac.authorization.k8s.io", "clusterroles", "", "")
}

// noInstallObject tells a cluster without the install object or its CRD
// (a Kustomize install).
func noInstallObject(err error) bool { return apierrors.IsNotFound(err) || meta.IsNoMatchError(err) }

// specMIGMode is spec.mig.mode, Static when unset (the CRD's default).
func specMIGMode(obj *unstructured.Unstructured) string {
	mode, _, _ := unstructured.NestedString(obj.Object, "spec", "mig", "mode")
	return cmp.Or(mode, v1alpha1.MIGModeStatic)
}

// untrustedSpec tells whether the operator reports the spec untrusted: a
// switch would raise the generation and so re-trust a spec someone else
// wrote.
func untrustedSpec(obj *unstructured.Unstructured) bool {
	g, found, _ := unstructured.NestedInt64(obj.Object, "status", "untrustedGeneration")
	return found && g >= obj.GetGeneration()
}

func otherMIGMode(mode string) string {
	if mode == v1alpha1.MIGModeDynamic {
		return v1alpha1.MIGModeStatic
	}
	return v1alpha1.MIGModeDynamic
}

// migSwitch fills the switch of the MIG card for id: offered when both
// reviews pass and the administrator's token reads a trusted install object,
// which also gives the mode set on it and its last change. Otherwise Why
// says why the card stays read-only. The token is read only after both
// reviews pass; the reviews are the cached ones of a read page, the
// confirmation and the write ask afresh.
func (s *Server) migSwitch(r *http.Request, id auth.Identity, v *migSettingView) *unstructured.Unstructured {
	if !v.Known || s.installObject == nil {
		return nil
	}
	ctx := r.Context()
	ok, err := mayPatchInstallObject(ctx, s.checker.Can, id)
	if err != nil {
		s.log.Warn("access review failed: the MIG card is drawn read-only", "user", id.User, "error", err)
		v.Why = "Your rights cannot be checked now, so the switch is not shown."
		return nil
	}
	if !ok {
		v.Why = textMIGOnlyClusterAdmin
		return nil
	}
	token, err := s.authn.Token(r)
	if err != nil {
		s.log.Warn("the request's token cannot be read: the MIG card is drawn read-only", "user", id.User, "error", err)
		v.Why = "Your session's token cannot be read now, so the switch is not shown."
		return nil
	}
	obj, err := s.installObject.Get(ctx, token)
	switch {
	case noInstallObject(err):
		v.Why = textMIGKustomize
		return nil
	case err != nil:
		s.log.Warn("reading the OpenGPUaaS with the administrator's token failed: the MIG card is drawn read-only", "user", id.User,
			"reason", apierrors.ReasonForError(err), "message", apiMessage(err))
		v.Why = "The OpenGPUaaS cannot be read with your rights now, so the switch is not shown."
		return nil
	case untrustedSpec(obj):
		v.Why = textMIGUntrusted
		return nil
	}
	set := specMIGMode(obj)
	if set != v.Mode {
		v.Requested = set
	}
	// The trail is an annotation whoever passes the write protection may
	// write: bounded on read as on write. The event and the API audit log are
	// the record.
	for _, row := range trailRows(obj) {
		if len(v.Trail) == migTrailShown {
			break
		}
		v.Trail = append(v.Trail, shorten(row.What, trailWhatMax)+", by "+shorten(row.By, trailByMax)+", "+shorten(row.When, 40))
	}
	v.CanSwitch, v.Target = true, otherMIGMode(set)
	return obj
}

// migPoolRow is a pool of the confirmation: its readable title, the mode its
// driver publishes, whether it is held now (MIGModeMismatch) and its
// reservations that hold a GPU (Reserved) and wait (Pending).
type migPoolRow struct {
	Name, Title, Detected, DetectedClass string
	Mismatch                             bool
	Active, Waiting                      int
}

// migSwitchPage is the confirmation of a switch to To from From (spec.mig.mode
// at resourceVersion Version).
type migSwitchPage struct {
	To, From, Version string
	Tiles             []tile
	Pools             []migPoolRow
	// Active is the reservations that hold a GPU in the listed pools.
	Active int
	// Refusal replaces the form: why Dynamic is refused on this cluster.
	Refusal string
	// Note is the Technology Preview wording, for Dynamic.
	Note string
}

// newMIGSwitchPage reads what the confirmation shows: the mode in force and
// the detected one (migSetting), each listed pool and its reservations.
func (s *Server) newMIGSwitchPage(ctx context.Context, to, from, rv string) (*migSwitchPage, error) {
	var pools v1alpha1.GPUPoolList
	if err := s.kube.List(ctx, &pools); err != nil {
		return nil, fmt.Errorf("list GPUPools: %w", err)
	}
	params, perr := s.readParams(ctx)
	var settings adminSettingsPage
	s.migSetting(s.paramsOrNil(params, perr), &pools, &settings)
	var gas v1alpha1.GPUReservationList
	if err := s.kube.List(ctx, &gas); err != nil {
		return nil, fmt.Errorf("list GPUReservations: %w", err)
	}
	active, waiting := map[string]int{}, map[string]int{}
	for i := range gas.Items {
		switch gas.Items[i].Status.Phase {
		case v1alpha1.PhaseReserved:
			active[gas.Items[i].Spec.Pool]++
		case v1alpha1.PhasePending:
			waiting[gas.Items[i].Spec.Pool]++
		}
	}
	page := &migSwitchPage{To: to, From: from, Version: rv}
	cat := s.catalog(ctx)
	held := 0
	for i := range pools.Items {
		p := &pools.Items[i]
		if !slices.Contains(s.cfg.Pools, p.Name) {
			continue
		}
		row := migPoolRow{Name: p.Name, Title: poolTitle(cat, p.Name), Detected: cmp.Or(p.Status.MIGMode, "not reported"),
			Mismatch: migMismatch(p) != "", Active: active[p.Name], Waiting: waiting[p.Name]}
		_, row.DetectedClass = migBadge(inventory.Mode(p.Status.MIGMode))
		if p.Status.MIGMode != "" && p.Status.MIGMode != v1alpha1.MIGModeNone && p.Status.MIGMode != to {
			held++
		}
		page.Active += row.Active
		page.Pools = append(page.Pools, row)
	}
	slices.SortFunc(page.Pools, func(a, b migPoolRow) int { return strings.Compare(a.Name, b.Name) })
	inForce := settings.MIG.Mode
	if !settings.MIG.Known {
		inForce = "not known now"
	}
	page.Tiles = []tile{
		{Label: "Set now", Figure: inForce},
		{Label: "Detected", Figure: settings.MIG.Detected, Note: "what the pools' drivers publish"},
		{Label: "Active reservations", Figure: strconv.Itoa(page.Active), Note: "they keep their slices"},
		{Label: "Pools that will take no new reservations", Figure: strconv.Itoa(held), Note: "until the driver and the setting agree"},
	}
	if to == v1alpha1.MIGModeDynamic {
		page.Note = v1alpha1.MIGTechnologyPreviewNote
		page.Refusal = s.dynamicProblem(ctx)
	}
	return page, nil
}

// migRights writes the refusal unless id passes both fresh reviews.
func (s *Server) migRights(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh accessReview) bool {
	ok, err := mayPatchInstallObject(r.Context(), fresh, id)
	if err != nil {
		s.log.Error("access review failed", "user", id.User, "error", err)
		s.refuseUnavailable(w, r)
		return false
	}
	if !ok {
		s.log.Info("MIG switch refused: the administrator may not patch the OpenGPUaaS as a cluster administrator", "user", id.User)
		s.adminRefuse(w, r, id, migCard, backSettingsText, http.StatusForbidden, "Not allowed",
			"You cannot change the MIG mode. The portal uses your own rights, and this needs a cluster administrator who may patch the OpenGPUaaS. Nothing was changed.")
		return false
	}
	return true
}

// migInstall reads the install object with the administrator's token, or
// writes the refusal: none (a Kustomize install), unreadable, or untrusted.
// The token stays inside: the write reads it again (migWrite).
func (s *Server) migInstall(w http.ResponseWriter, r *http.Request, id auth.Identity) (*unstructured.Unstructured, bool) {
	if s.installObject == nil {
		s.log.Error("MIG switch refused: no install object client configured")
		s.refuseUnavailable(w, r)
		return nil, false
	}
	token, err := s.authn.Token(r)
	if err != nil {
		s.refuseAuth(w, r, err)
		return nil, false
	}
	obj, err := s.installObject.Get(r.Context(), token)
	switch {
	case noInstallObject(err):
		s.adminRefuse(w, r, id, migCard, backSettingsText, http.StatusNotFound, "No install object",
			"This cluster was installed without the operator: change migMode in the overlay. Nothing was changed.")
		return nil, false
	case apierrors.IsUnauthorized(err):
		s.log.Info("reading the OpenGPUaaS was refused: the session's token is not valid", "user", id.User)
		s.refuseAuth(w, r, fmt.Errorf("%w: the cluster refused the token", auth.ErrUnauthenticated))
		return nil, false
	case apierrors.IsForbidden(err):
		s.log.Warn("reading the OpenGPUaaS with the administrator's token was refused", "user", id.User, "message", apiMessage(err))
		s.adminRefuse(w, r, id, migCard, backSettingsText, http.StatusForbidden, "Not allowed",
			"The cluster refused to show you the OpenGPUaaS: "+apiMessage(err)+". Nothing was changed.")
		return nil, false
	case err != nil:
		s.log.Error("reading the OpenGPUaaS with the administrator's token failed", "user", id.User,
			"reason", apierrors.ReasonForError(err), "message", apiMessage(err))
		s.refuseUnavailable(w, r)
		return nil, false
	case untrustedSpec(obj):
		s.adminRefuse(w, r, id, migCard, backSettingsText, http.StatusConflict, "Spec untrusted",
			"The operator reports this spec untrusted: a cluster administrator reviews it with oc first (spec.reviewed). Nothing was changed.")
		return nil, false
	}
	return obj, true
}

// migWrite sends the switch's patch with the administrator's token, read
// here, just before the write, and answers its refusal.
func (s *Server) migWrite(w http.ResponseWriter, r *http.Request, id auth.Identity, body []byte) bool {
	token, err := s.authn.Token(r)
	if err != nil {
		s.refuseAuth(w, r, err)
		return false
	}
	return s.adminWritten(w, r, id, s.installObject.Patch(r.Context(), token, body), nil, true, migCard, backSettingsText)
}

func validMIGMode(mode string) bool {
	return mode == v1alpha1.MIGModeStatic || mode == v1alpha1.MIGModeDynamic
}

// handleAdminSettingsMIGConfirm is GET on the switch's route: the
// confirmation of ?mode=, after the same checks as the write. It writes
// nothing.
func (s *Server) handleAdminSettingsMIGConfirm(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	to := r.URL.Query().Get(formMode)
	if !validMIGMode(to) {
		s.adminRefuse(w, r, id, migCard, backSettingsText, http.StatusBadRequest, invalidTitle, "The MIG mode is Static or Dynamic.")
		return
	}
	if !s.migRights(w, r, id, s.checker.CanFresh) {
		return
	}
	obj, ok := s.migInstall(w, r, id)
	if !ok {
		return
	}
	from := specMIGMode(obj)
	if from == to {
		redirectDone(w, r, migCard, "no-change")
		return
	}
	page, err := s.newMIGSwitchPage(r.Context(), to, from, obj.GetResourceVersion())
	if err != nil {
		s.log.Error("reading the MIG switch's confirmation failed", "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	data, ok := s.adminPage(w, r, id, "settings")
	if !ok {
		return
	}
	data.AdminM = page
	s.render(w, r, "admin_settings_mig", data)
}

// handleAdminSettingsMIG switches the MIG mode with the administrator's own
// token, after the fresh reviews, the tick and the version for Dynamic, and
// the optimistic lock on what the confirmation showed (resourceVersion and
// the mode set then).
func (s *Server) handleAdminSettingsMIG(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	if !s.allowWrite(w, r, id) {
		return
	}
	if !s.migRights(w, r, id, fresh.CanFresh) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.refuseBadForm(w, r)
		return
	}
	ctx := r.Context()
	to := r.PostForm.Get(formMode)
	refuse := func(msg string) {
		s.adminRefuse(w, r, id, migCard, backSettingsText, http.StatusUnprocessableEntity, invalidTitle, msg)
	}
	switch {
	case !validMIGMode(to):
		refuse("The MIG mode is Static or Dynamic. Nothing was changed.")
		return
	case to == v1alpha1.MIGModeDynamic && r.PostForm.Get(formAcknowledge) != confirmYes:
		refuse("Tick \"I understand Dynamic MIG is a Technology Preview, not for production\" to switch to Dynamic. Nothing was changed.")
		return
	case to == v1alpha1.MIGModeDynamic:
		if problem := s.dynamicProblem(ctx); problem != "" {
			refuse(problem)
			return
		}
	}
	obj, ok := s.migInstall(w, r, id)
	if !ok {
		return
	}
	from := specMIGMode(obj)
	if r.PostForm.Get(formVersion) != obj.GetResourceVersion() || r.PostForm.Get(formFrom) != from {
		s.adminRefuse(w, r, id, migCard, backSettingsText, http.StatusConflict, changedTitle, changedAdminText)
		return
	}
	if to == from {
		redirectDone(w, r, migCard, "no-change")
		return
	}
	what := "MIG mode " + from + " → " + to
	if to == v1alpha1.MIGModeDynamic {
		what += " (Technology Preview acknowledged)"
	}
	body, err := migPatch(obj, to, s.newTrailEntry(id, what, obj.GetGeneration()+1))
	if err != nil {
		s.log.Error("building the MIG patch failed", "error", err)
		s.refuseInternal(w, r)
		return
	}
	// Without its write protection, the operator would mark a spec written on
	// RBAC alone untrusted: the portal sends nothing then.
	if err := s.policyGuards(ctx, writeProtectionPolicy, v1alpha1.GroupVersion.Group, v1alpha1.GroupVersion.Version, resourceOpenGPUaaS); err != nil {
		s.log.Error("MIG switch refused: the write protection of the OpenGPUaaS cannot be read or does not guard", "user", id.User, "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	if !s.migWrite(w, r, id, body) {
		return
	}
	ref := &corev1.ObjectReference{Kind: "OpenGPUaaS", APIVersion: v1alpha1.GroupVersion.String(), Name: obj.GetName(), UID: obj.GetUID()}
	s.adminAudit(ctx, id, verbPatch, resourceOpenGPUaaS, "", obj.GetName(), ref, reasonAdminMIGModeChanged,
		what+" (by "+id.User+")", "from", from, "to", to)
	redirectDone(w, r, migCard, "mig-"+strings.ToLower(to))
}

// migPatch is the merge patch of a switch to to: spec.mig.mode, the
// acknowledgment (true for Dynamic; JSON null for Static, which removes the
// key, as a fresh Static install reads), the trail with entry appended, and
// the resourceVersion read, which makes the API refuse it (409) when the
// object changed since.
func migPatch(obj *unstructured.Unstructured, to string, entry trailEntry) ([]byte, error) {
	trail := obj.DeepCopy()
	addTrail(trail, entry)
	var ack any
	if to == v1alpha1.MIGModeDynamic {
		ack = true
	}
	return json.Marshal(map[string]any{
		"metadata": map[string]any{
			"resourceVersion": obj.GetResourceVersion(),
			"annotations":     map[string]string{annotationTrail: trail.GetAnnotations()[annotationTrail]},
		},
		"spec": map[string]any{"mig": map[string]any{"mode": to, "technologyPreviewAcknowledged": ack}},
	})
}
