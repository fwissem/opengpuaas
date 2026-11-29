package operator

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// Finalizer holds the DRAGPUPortal until the application is removed in the
// order of docs/architecture.md, section 9.
const Finalizer = "gaas.dra-gpu-portal.io/uninstall"

// Condition types besides the <Part>Ready conditions.
const (
	ConditionWriteProtection = "WriteProtectionReady"
	ConditionSpecValid       = "SpecValid"
	ConditionPermissions     = "PermissionsReady"
	ConditionPoolsAvailable  = "PoolsAvailable"
	ConditionReady           = "Ready"
	ConditionDeleting        = "Deleting"
)

// Reasons of the SpecValid condition that leave the application running
// with the last valid spec.
const (
	ReasonInvalidSpec      = "InvalidSpec"
	ReasonNamespaceChanged = "NamespaceChanged"
)

// ConditionFor is the condition type that reports a part.
func ConditionFor(p Part) string { return string(p) + "Ready" }

// Requeue intervals.
const (
	resyncPeriod   = 10 * time.Minute
	waitShort      = 5 * time.Second
	waitRollout    = 10 * time.Second
	waitAssignment = 30 * time.Second
)

var (
	routeGVK   = schema.GroupVersionKind{Group: "route.openshift.io", Version: "v1", Kind: "Route"}
	ingressGVK = schema.GroupVersionKind{Group: "config.openshift.io", Version: "v1", Kind: "Ingress"}
	vapGVK     = schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1", Kind: "ValidatingAdmissionPolicy"}
)

// IngressConfigName is the cluster's ingress configuration, whose
// spec.domain bounds the route host.
const IngressConfigName = "cluster"

// Reconciler reconciles the DRAGPUPortal named cluster into the application.
type Reconciler struct {
	// Client reads the DRAGPUPortal from the cache and writes it.
	Client client.Client
	// Kube applies and reads the application's objects.
	Kube Kube
	// Images are the default images.
	Images Images
	// OperatorNamespace is the operator's own namespace; with
	// OperatorServiceAccountName it gives the user name the write
	// protection admits.
	OperatorNamespace string
}

// SetupWithManager registers the reconciler. Only the DRAGPUPortal is
// watched; the application's objects are repaired on every resync.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("dragpuportal").
		// Deletion bumps the generation too; the operator's own status
		// writes do not trigger a reconcile.
		For(&v1alpha1.DRAGPUPortal{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

// Reconcile implements reconcile.Reconciler.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var cr v1alpha1.DRAGPUPortal
	if err := r.Client.Get(ctx, req.NamespacedName, &cr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if cr.Name != v1alpha1.DRAGPUPortalName {
		// The CRD refuses any other name; nothing to do.
		return ctrl.Result{}, nil
	}
	// Nothing is done while the DRAGPUPortal is not protected: whoever
	// could write it could choose what the operator runs and removes.
	if err := r.ensureWriteProtection(ctx); err != nil {
		msg := "the operator does not reconcile until the ValidatingAdmissionPolicy and binding " + WriteProtectionPolicy + " guard this resource: " + err.Error()
		setCondition(&cr, ConditionWriteProtection, false, "NotInPlace", msg)
		notReady(&cr, "WriteProtectionNotInPlace", msg)
		return ctrl.Result{RequeueAfter: waitAssignment}, r.updateStatus(ctx, &cr)
	}
	setCondition(&cr, ConditionWriteProtection, true, "InPlace", "only cluster administrators and the operator may write this resource")
	if !cr.DeletionTimestamp.IsZero() {
		res, err := r.uninstall(ctx, &cr)
		if errors.Is(err, errFinalizerRemoved) {
			return ctrl.Result{}, nil
		}
		return res, errors.Join(err, r.updateStatus(ctx, &cr))
	}
	if !controllerutil.ContainsFinalizer(&cr, Finalizer) {
		controllerutil.AddFinalizer(&cr, Finalizer)
		if err := r.Client.Update(ctx, &cr); err != nil {
			return ctrl.Result{}, err
		}
	}
	res, err := r.install(ctx, &cr)
	cr.Status.ObservedGeneration = cr.Generation
	return res, errors.Join(err, r.updateStatus(ctx, &cr))
}

// ensureWriteProtection checks the policy guarding the DRAGPUPortal and
// applies it again when it is missing or differs.
func (r *Reconciler) ensureWriteProtection(ctx context.Context) error {
	user := OperatorUser(r.OperatorNamespace)
	err := CheckWriteProtection(ctx, r.Kube, user)
	if err == nil {
		return nil
	}
	ctrl.LoggerFrom(ctx).Info("repairing the write protection of the DRAGPUPortal", "problem", err.Error())
	return EnsureWriteProtection(ctx, r.Kube, user)
}

func (r *Reconciler) updateStatus(ctx context.Context, cr *v1alpha1.DRAGPUPortal) error {
	err := r.Client.Status().Update(ctx, cr)
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		return nil // reconciled again on the next event or resync
	}
	return err
}

func setCondition(cr *v1alpha1.DRAGPUPortal, typ string, ok bool, reason, msg string) {
	status := metav1.ConditionFalse
	if ok {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
		Type: typ, Status: status, Reason: reason, Message: msg, ObservedGeneration: cr.Generation,
	})
}

func notReady(cr *v1alpha1.DRAGPUPortal, reason, msg string) {
	setCondition(cr, ConditionReady, false, reason, msg)
}

// applyPart applies objects in order and reports the part.
func (r *Reconciler) applyPart(ctx context.Context, cr *v1alpha1.DRAGPUPortal, p Part, objs []*unstructured.Unstructured) error {
	for _, u := range objs {
		if err := r.Kube.Apply(ctx, u); err != nil {
			msg := fmt.Sprintf("%s %s: %v", u.GetKind(), u.GetName(), err)
			if u.GetKind() == "OAuthClient" {
				// The object carries the client secret: report the reason only.
				msg = fmt.Sprintf("OAuthClient %s: %s", u.GetName(), apierrors.ReasonForError(err))
			}
			setCondition(cr, ConditionFor(p), false, "ApplyFailed", msg)
			notReady(cr, "ApplyFailed", string(p)+": "+msg)
			return errors.New(msg)
		}
	}
	setCondition(cr, ConditionFor(p), true, "Applied", fmt.Sprintf("%d objects applied", len(objs)))
	return nil
}

// install validates the spec and applies it. An invalid spec, or one that
// names another namespace than the one installed into, is not applied:
// the operator keeps repairing drift with the last valid spec
// (status.appliedSpec) on every resync and reports why the current one is
// refused.
func (r *Reconciler) install(ctx context.Context, cr *v1alpha1.DRAGPUPortal) (ctrl.Result, error) {
	st := &cr.Status
	domain, domainErr := r.ingressDomain(ctx)
	check := func(s Settings) (string, string) {
		if err := s.Validate(r.OperatorNamespace, domain); err != nil {
			msg := err.Error()
			if domainErr != nil && s.RouteHost != "" {
				msg += " (reading ingresses.config.openshift.io/" + IngressConfigName + ": " + string(apierrors.ReasonForError(domainErr)) + ")"
			}
			return ReasonInvalidSpec, msg
		}
		if st.Namespace != "" && st.Namespace != s.Namespace {
			return ReasonNamespaceChanged, fmt.Sprintf("the application is installed in %s; delete this DRAGPUPortal and create it again to move it", st.Namespace)
		}
		return "", ""
	}
	s := FromSpec(cr.Spec, r.Images)
	refused, refusal := check(s)
	if refused == "" {
		setCondition(cr, ConditionSpecValid, true, "Valid", "the spec is valid")
		st.AppliedSpec = cr.Spec.DeepCopy()
		return r.apply(ctx, cr, s)
	}
	setCondition(cr, ConditionSpecValid, false, refused, refusal)
	if st.AppliedSpec == nil {
		notReady(cr, refused, "the spec is refused and no earlier spec was applied; nothing was applied")
		return ctrl.Result{RequeueAfter: resyncPeriod}, nil
	}
	last := FromSpec(*st.AppliedSpec, r.Images)
	if again, why := check(last); again != "" {
		notReady(cr, refused, "the spec is refused and the last applied spec is no longer valid ("+why+"); nothing was applied")
		return ctrl.Result{RequeueAfter: resyncPeriod}, nil
	}
	res, err := r.apply(ctx, cr, last)
	notReady(cr, refused, "the spec is refused; the application is kept in step with the last valid spec")
	if err == nil && (res.RequeueAfter == 0 || res.RequeueAfter > resyncPeriod) {
		res = ctrl.Result{RequeueAfter: resyncPeriod}
	}
	return res, err
}

// apply applies valid settings, in the order of InstallOrder.
func (r *Reconciler) apply(ctx context.Context, cr *v1alpha1.DRAGPUPortal, s Settings) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	st := &cr.Status

	host := st.RouteHost
	if s.RouteHost != "" {
		host = s.RouteHost
	}
	if host != "" {
		s.PublicURL = "https://" + host
	}
	want, err := Render(s)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Before anything is written: the rights uninstall will need, and a
	// namespace the application may take.
	if ok, err := r.preflight(ctx, cr, s); !ok || err != nil {
		return ctrl.Result{RequeueAfter: waitAssignment}, err
	}
	if ok, res, err := r.acceptNamespace(ctx, cr, s.Namespace, want); !ok || err != nil {
		return res, err
	}

	// The settings the policies carry are read from the live policies.
	desired := s.PolicySettings()
	live, err := r.livePolicies(ctx, want)
	if err != nil {
		return ctrl.Result{}, err
	}
	transitional := TransitionalPolicySettings(CarriedPolicySettings(live), desired)
	inTransition := !SamePolicySettings(transitional, desired)
	trans, err := Render(s.WithPolicySettings(transitional))
	if err != nil {
		return ctrl.Result{}, err
	}

	// 1. The namespace and the ServiceAccounts.
	if err := r.applyPart(ctx, cr, PartNamespace, want[PartNamespace]); err != nil {
		return ctrl.Result{}, err
	}
	st.Namespace = s.Namespace
	// 2. The policies and their bindings, loosened first: they carry the
	// transitional settings until the Deployments carry the new ones. No
	// role or binding of the application exists before them.
	if err := r.applyPart(ctx, cr, PartPolicies, trans[PartPolicies]); err != nil {
		return ctrl.Result{}, err
	}
	carried := transitional
	st.PolicySettings = &carried
	if inTransition {
		setCondition(cr, ConditionFor(PartPolicies), false, "Transitional",
			fmt.Sprintf("the policies carry pools %s and opt-in label %s until the Deployments are rolled out", strings.Join(transitional.Pools, ","), transitional.OptInLabel))
	}
	// 3. Roles, ClusterRoles and their bindings.
	if err := r.applyPart(ctx, cr, PartRBAC, want[PartRBAC]); err != nil {
		return ctrl.Result{}, err
	}
	// 4. The parameter ConfigMap, with the transitional settings.
	if err := r.applyPart(ctx, cr, PartConfiguration, trans[PartConfiguration]); err != nil {
		return ctrl.Result{}, err
	}
	// 5. Services, NetworkPolicies, ServiceMonitors.
	if err := r.applyPart(ctx, cr, PartNetwork, want[PartNetwork]); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.applyPart(ctx, cr, PartMonitoring, want[PartMonitoring]); err != nil {
		return ctrl.Result{}, err
	}
	// 6. The Route, and its host.
	if err := r.applyPart(ctx, cr, PartRoute, want[PartRoute]); err != nil {
		return ctrl.Result{}, err
	}
	actual, err := r.routeHost(ctx, s.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if actual == "" {
		setCondition(cr, ConditionFor(PartRoute), false, "WaitingForHost", "the Route has no host yet")
		notReady(cr, "WaitingForHost", "the Route has no host yet")
		return ctrl.Result{RequeueAfter: waitShort}, nil
	}
	if actual != host {
		// Render again with the host the router assigned.
		st.RouteHost = actual
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	st.RouteHost = actual
	// 7. The public URL ConfigMap.
	if err := r.applyPart(ctx, cr, PartConfiguration, append(trans[PartConfiguration], PublicURLConfig(s.Namespace, s.PublicURL))); err != nil {
		return ctrl.Result{}, err
	}
	// 8. The OAuthClient with the client secret.
	oauthOK := r.applyOAuthClient(ctx, cr, s, want)
	// 9. The Deployments, with the new settings.
	if err := r.applyPart(ctx, cr, PartDeployments, want[PartDeployments]); err != nil {
		return ctrl.Result{}, err
	}
	// 10. Wait for the rollout before tightening the policies.
	if msg, err := r.rolledOut(ctx, s.Namespace); err != nil {
		return ctrl.Result{}, err
	} else if msg != "" {
		setCondition(cr, ConditionFor(PartDeployments), false, "RollingOut", msg)
		notReady(cr, "RollingOut", msg)
		return ctrl.Result{RequeueAfter: waitRollout}, nil
	}
	st.ObservedPools = slices.Clone(s.Pools)
	setCondition(cr, ConditionFor(PartDeployments), true, "Available", "the three Deployments are rolled out")
	// 11. Tighten: the policies and the ConfigMap take the new settings.
	if inTransition {
		if err := r.applyPart(ctx, cr, PartPolicies, want[PartPolicies]); err != nil {
			return ctrl.Result{}, err
		}
		carried = desired
		st.PolicySettings = &carried
		if err := r.applyPart(ctx, cr, PartConfiguration, append(want[PartConfiguration], PublicURLConfig(s.Namespace, s.PublicURL))); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("policy settings changed", "pools", desired.Pools, "optInLabel", desired.OptInLabel)
	}
	// 12. Report pools without a DeviceClass.
	r.checkPools(ctx, cr, s.Pools)
	if !oauthOK {
		return ctrl.Result{RequeueAfter: waitAssignment}, nil
	}
	setCondition(cr, ConditionReady, true, "Ready", "the application is installed and rolled out")
	return ctrl.Result{RequeueAfter: resyncPeriod}, nil
}

// ingressDomain returns spec.domain of the cluster's ingress configuration.
func (r *Reconciler) ingressDomain(ctx context.Context) (string, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(ingressGVK)
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: IngressConfigName}, u); err != nil {
		return "", err
	}
	domain, _, _ := unstructured.NestedString(u.Object, "spec", "domain")
	if domain == "" {
		return "", errors.New("spec.domain is empty")
	}
	return domain, nil
}

// preflight asks the API server, before anything is written, whether the
// operator may do what uninstall will need: delete the namespace and read
// the OAuth client Secret. Its ClusterRole names the default namespace and
// Secret only; a site that chooses others grants those rights by hand.
func (r *Reconciler) preflight(ctx context.Context, cr *v1alpha1.DRAGPUPortal, s Settings) (bool, error) {
	checks := []struct {
		what  string
		attrs authorizationv1.ResourceAttributes
	}{
		{"delete the namespace " + s.Namespace, authorizationv1.ResourceAttributes{Verb: "delete", Version: "v1", Resource: "namespaces", Namespace: s.Namespace, Name: s.Namespace}},
		{"get the Secret " + s.Namespace + "/" + s.OAuthClientSecret, authorizationv1.ResourceAttributes{Verb: "get", Version: "v1", Resource: "secrets", Namespace: s.Namespace, Name: s.OAuthClientSecret}},
	}
	var missing []string
	for _, c := range checks {
		attrs := c.attrs
		review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attrs}}
		if err := r.Kube.Create(ctx, review); err != nil {
			setCondition(cr, ConditionPermissions, false, "ReviewFailed", "cannot ask the API server for the operator's rights: "+string(apierrors.ReasonForError(err)))
			notReady(cr, "PermissionsUnknown", "cannot ask the API server for the operator's rights")
			return false, err
		}
		if !review.Status.Allowed {
			missing = append(missing, c.what)
		}
	}
	if len(missing) > 0 {
		msg := "the operator may not " + strings.Join(missing, " nor ") + ": grant these rights to its ServiceAccount (docs/install.md, \"Another namespace or Secret name\"); nothing is installed until then"
		setCondition(cr, ConditionPermissions, false, "Forbidden", msg)
		notReady(cr, "PermissionsMissing", msg)
		return false, nil
	}
	setCondition(cr, ConditionPermissions, true, "Granted", "the operator may delete the namespace and read the OAuth client Secret")
	return true, nil
}

// acceptNamespace makes sure the application may take its namespace: one
// that does not exist yet is created by the operator; one that exists must
// carry ApplicationNamespaceLabel=true, which only a cluster administrator
// can set, and hold no RoleBinding the operator did not render but
// OpenShift's defaults. Otherwise the operator would take over a namespace
// whose administrators could mint tokens of the controller's ServiceAccount.
func (r *Reconciler) acceptNamespace(ctx context.Context, cr *v1alpha1.DRAGPUPortal, ns string, want Rendered) (bool, ctrl.Result, error) {
	cond := ConditionFor(PartNamespace)
	var cur corev1.Namespace
	err := r.Kube.Get(ctx, client.ObjectKey{Name: ns}, &cur)
	if apierrors.IsNotFound(err) {
		obj := want.Find("Namespace", ns)
		if obj == nil {
			return false, ctrl.Result{}, fmt.Errorf("the render has no namespace %s", ns)
		}
		if err := r.Kube.Create(ctx, obj.DeepCopy()); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return false, ctrl.Result{RequeueAfter: time.Second}, nil // check it again
			}
			setCondition(cr, cond, false, "CreateFailed", fmt.Sprintf("cannot create the namespace %s: %s", ns, apierrors.ReasonForError(err)))
			return false, ctrl.Result{}, err
		}
		cr.Status.UnexpectedRoleBindings = nil
		return true, ctrl.Result{}, nil
	}
	if err != nil {
		return false, ctrl.Result{}, err
	}
	if !cur.DeletionTimestamp.IsZero() {
		msg := "the namespace " + ns + " is being deleted"
		setCondition(cr, cond, false, "NamespaceTerminating", msg)
		notReady(cr, "NamespaceTerminating", msg)
		return false, ctrl.Result{RequeueAfter: waitShort}, nil
	}
	if cur.Labels[ApplicationNamespaceLabel] != "true" {
		msg := fmt.Sprintf("the namespace %s exists and is not marked for the application: a cluster administrator labels it %s=true, or the spec names a namespace that does not exist yet", ns, ApplicationNamespaceLabel)
		setCondition(cr, cond, false, "NamespaceNotAccepted", msg)
		notReady(cr, "NamespaceNotAccepted", msg)
		return false, ctrl.Result{RequeueAfter: waitAssignment}, nil
	}
	unexpected, err := r.unexpectedRoleBindings(ctx, ns, want)
	if err != nil {
		setCondition(cr, cond, false, "ListFailed", "cannot list the RoleBindings of "+ns+": "+string(apierrors.ReasonForError(err)))
		return false, ctrl.Result{}, err
	}
	cr.Status.UnexpectedRoleBindings = unexpected
	if len(unexpected) > 0 {
		msg := fmt.Sprintf("the namespace %s holds RoleBindings the operator did not render: %s. Only cluster administrators may hold rights in the application namespace: remove them", ns, strings.Join(unexpected, ", "))
		setCondition(cr, cond, false, "UnexpectedRoleBindings", msg)
		notReady(cr, "UnexpectedRoleBindings", msg)
		return false, ctrl.Result{RequeueAfter: waitAssignment}, nil
	}
	return true, ctrl.Result{}, nil
}

// unexpectedRoleBindings returns the names of the RoleBindings of ns that
// are neither rendered by the operator (same role and subjects) nor one of
// the bindings OpenShift creates in every namespace.
func (r *Reconciler) unexpectedRoleBindings(ctx context.Context, ns string, want Rendered) ([]string, error) {
	var list rbacv1.RoleBindingList
	if err := r.Kube.List(ctx, &list, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	rendered := map[string]rbacv1.RoleBinding{}
	for _, u := range want[PartRBAC] {
		if u.GetKind() != "RoleBinding" {
			continue
		}
		var rb rbacv1.RoleBinding
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &rb); err != nil {
			return nil, err
		}
		rendered[rb.Name] = rb
	}
	var out []string
	for _, rb := range list.Items {
		if w, ok := rendered[rb.Name]; ok && w.RoleRef == rb.RoleRef && reflect.DeepEqual(w.Subjects, rb.Subjects) {
			continue
		}
		if IsOpenShiftDefaultRoleBinding(rb) {
			continue
		}
		out = append(out, rb.Name)
	}
	slices.Sort(out)
	return out, nil
}

// IsOpenShiftDefaultRoleBinding tells whether rb is one of the bindings
// OpenShift's controllers create in every namespace, unchanged: the
// deployer and builder ServiceAccounts' and the image pullers' (older
// releases). Their subjects are identities of the namespace itself.
func IsOpenShiftDefaultRoleBinding(rb rbacv1.RoleBinding) bool {
	ns := rb.Namespace
	defaults := map[string]struct {
		role    string
		subject rbacv1.Subject
	}{
		"system:deployers":      {"system:deployer", rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "deployer", Namespace: ns}},
		"system:image-builders": {"system:image-builder", rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "builder", Namespace: ns}},
		"system:image-pullers":  {"system:image-puller", rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:serviceaccounts:" + ns}},
	}
	d, ok := defaults[rb.Name]
	if !ok || rb.RoleRef != (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: d.role}) {
		return false
	}
	for _, sub := range rb.Subjects {
		if sub != d.subject {
			return false
		}
	}
	return true
}

// livePolicies returns the application's admission policies that exist, in
// render order.
func (r *Reconciler) livePolicies(ctx context.Context, want Rendered) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for _, name := range want.Names("ValidatingAdmissionPolicy") {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(vapGVK)
		if err := r.Kube.Get(ctx, client.ObjectKey{Name: name}, u); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("get ValidatingAdmissionPolicy %s: %w", name, err)
		}
		out = append(out, u)
	}
	return out, nil
}

func (r *Reconciler) routeHost(ctx context.Context, ns string) (string, error) {
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(routeGVK)
	if err := r.Kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: RouteName}, route); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if h, _, _ := unstructured.NestedString(route.Object, "spec", "host"); h != "" {
		return h, nil
	}
	ingress, _, _ := unstructured.NestedSlice(route.Object, "status", "ingress")
	for _, in := range ingress {
		if h, _ := in.(map[string]any)["host"].(string); h != "" {
			return h, nil
		}
	}
	return "", nil
}

// applyOAuthClient copies the client secret from the Secret the spec names
// into the OAuthClient, with the redirect URI of the Route. The secret is
// never logged or put in a condition.
func (r *Reconciler) applyOAuthClient(ctx context.Context, cr *v1alpha1.DRAGPUPortal, s Settings, want Rendered) bool {
	p := PartOAuthClient
	var sec corev1.Secret
	err := r.Kube.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: s.OAuthClientSecret}, &sec)
	var value string
	if err == nil {
		value = string(sec.Data["client_secret"])
	}
	if err != nil || value == "" {
		reason, msg := "SecretMissing", fmt.Sprintf("create the Secret %s in %s with the key client_secret (docs/install.md)", s.OAuthClientSecret, s.Namespace)
		if err != nil && !apierrors.IsNotFound(err) {
			reason, msg = "SecretUnreadable", fmt.Sprintf("cannot read the Secret %s in %s: %s", s.OAuthClientSecret, s.Namespace, apierrors.ReasonForError(err))
		}
		setCondition(cr, ConditionFor(p), false, reason, msg)
		notReady(cr, reason, msg)
		return false
	}
	objs := make([]*unstructured.Unstructured, 0, len(want[p]))
	for _, u := range want[p] {
		c := u.DeepCopy()
		c.Object["secret"] = value
		c.Object["redirectURIs"] = []any{"https://" + cr.Status.RouteHost + "/oauth/callback"}
		objs = append(objs, c)
	}
	value = ""
	return r.applyPart(ctx, cr, p, objs) == nil
}

// rolledOut returns why a Deployment is not rolled out yet, or "".
func (r *Reconciler) rolledOut(ctx context.Context, ns string) (string, error) {
	var waiting []string
	for _, name := range []string{ControllerDeployment, PortalDeployment, ProxyDeployment} {
		var d appsv1.Deployment
		if err := r.Kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &d); err != nil {
			return "", err
		}
		if !DeploymentRolledOut(&d) {
			waiting = append(waiting, name)
		}
	}
	if len(waiting) == 0 {
		return "", nil
	}
	return "waiting for the rollout of " + strings.Join(waiting, ", "), nil
}

// DeploymentRolledOut tells whether every replica runs the current template
// and is available.
func DeploymentRolledOut(d *appsv1.Deployment) bool {
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	st := d.Status
	return st.ObservedGeneration >= d.Generation && st.UpdatedReplicas == want &&
		st.Replicas == want && st.AvailableReplicas == want && st.UnavailableReplicas == 0
}

func (r *Reconciler) checkPools(ctx context.Context, cr *v1alpha1.DRAGPUPortal, pools []string) {
	var classes resourcev1.DeviceClassList
	if err := r.Kube.List(ctx, &classes); err != nil {
		setCondition(cr, ConditionPoolsAvailable, false, "ListFailed", "cannot list DeviceClasses: "+string(apierrors.ReasonForError(err)))
		return
	}
	var missing []string
	for _, p := range pools {
		if !slices.ContainsFunc(classes.Items, func(c resourcev1.DeviceClass) bool { return c.Name == p }) {
			missing = append(missing, p)
		}
	}
	cr.Status.MissingPools = missing
	if len(missing) > 0 {
		setCondition(cr, ConditionPoolsAvailable, false, "DeviceClassMissing", "no DeviceClass for the pools "+strings.Join(missing, ", "))
		return
	}
	setCondition(cr, ConditionPoolsAvailable, true, "Found", "every pool has a DeviceClass")
}
