package operator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
	ConditionSpecValid      = "SpecValid"
	ConditionPoolsAvailable = "PoolsAvailable"
	ConditionReady          = "Ready"
	ConditionDeleting       = "Deleting"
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

var routeGVK = schema.GroupVersionKind{Group: "route.openshift.io", Version: "v1", Kind: "Route"}

// Reconciler reconciles the DRAGPUPortal named cluster into the application.
type Reconciler struct {
	// Client reads the DRAGPUPortal from the cache and writes it.
	Client client.Client
	// Kube applies and reads the application's objects.
	Kube Kube
	// Images are the default images.
	Images Images
	// OperatorNamespace is the operator's own namespace.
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

func (r *Reconciler) install(ctx context.Context, cr *v1alpha1.DRAGPUPortal) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	st := &cr.Status
	s := FromSpec(cr.Spec, r.Images)
	if err := s.Validate(r.OperatorNamespace); err != nil {
		setCondition(cr, ConditionSpecValid, false, "InvalidSpec", err.Error())
		notReady(cr, "InvalidSpec", "the spec is invalid; nothing was applied")
		return ctrl.Result{}, nil
	}
	if st.Namespace != "" && st.Namespace != s.Namespace {
		msg := fmt.Sprintf("the application is installed in %s; delete this DRAGPUPortal and create it again to move it", st.Namespace)
		setCondition(cr, ConditionSpecValid, false, "NamespaceChanged", msg)
		notReady(cr, "NamespaceChanged", msg)
		return ctrl.Result{}, nil
	}
	setCondition(cr, ConditionSpecValid, true, "Valid", "the spec is valid")

	desired := s.PolicySettings()
	transitional := TransitionalPolicySettings(st.PolicySettings, desired)
	inTransition := !SamePolicySettings(transitional, desired)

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
	trans, err := Render(s.WithPolicySettings(transitional))
	if err != nil {
		return ctrl.Result{}, err
	}

	// 1-2. Namespace and RBAC.
	if err := r.applyPart(ctx, cr, PartNamespace, want[PartNamespace]); err != nil {
		return ctrl.Result{}, err
	}
	st.Namespace = s.Namespace
	if err := r.applyPart(ctx, cr, PartRBAC, want[PartRBAC]); err != nil {
		return ctrl.Result{}, err
	}
	// 3-4. Policies and the parameter ConfigMap, loosened first: they carry
	// the transitional settings until the Deployments carry the new ones.
	if err := r.applyPart(ctx, cr, PartPolicies, trans[PartPolicies]); err != nil {
		return ctrl.Result{}, err
	}
	carried := transitional
	st.PolicySettings = &carried
	if inTransition {
		setCondition(cr, ConditionFor(PartPolicies), false, "Transitional",
			fmt.Sprintf("the policies carry pools %s and opt-in label %s until the Deployments are rolled out", strings.Join(transitional.Pools, ","), transitional.OptInLabel))
	}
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
