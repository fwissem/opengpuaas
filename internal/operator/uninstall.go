package operator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// errFinalizerRemoved ends the reconcile of a removed OpenGPUaaS: there
// is no status left to write.
var errFinalizerRemoved = errors.New("finalizer removed")

// Reasons of the Deleting condition.
const (
	ReasonPoolsExist           = "PoolsExist"
	ReasonAssignmentsExist     = "AssignmentsExist"
	ReasonBillingRecordsExist  = "BillingRecordsExist"
	ReasonRemovingBindings     = "RemovingBindings"
	ReasonNamespaceTerminating = "NamespaceTerminating"
	ReasonRemovingCluster      = "RemovingClusterObjects"
)

// UninstallSteps lists the kinds removed by each step, in order
// (docs/architecture.md, section 9): first the webhook configuration of the
// OpenShift AI option, so that the API server stops calling a service that
// goes with the namespace; then the bindings, those of the rights before
// those of the policies that narrow them, so that nobody who recreates the namespace and the ServiceAccounts inherits the
// controller's rights and exemptions; then the namespace with everything in
// it, Secrets included; then the remaining cluster-scoped objects. The CRD
// of GPUReservation stays: OLM owns it, and deleting it would delete the
// users' assignments. So does the write protection of the OpenGPUaaS.
// The usage histories refuse nothing (unlike the billing records): a
// reservation's goes with its reservation, a card's with the application
// namespace, a pool's with its GPUPool, and all of them with their CRDs.
var UninstallSteps = [][]string{
	{"MutatingWebhookConfiguration"},
	{"ClusterRoleBinding", "ValidatingAdmissionPolicyBinding"},
	{"Namespace"},
	{"ValidatingAdmissionPolicy", "OAuthClient", "ClusterRole"},
}

// uninstall removes the application of a OpenGPUaaS being deleted.
//
// Progress is read from the cluster, never from the status: until the
// deletion of the application namespace has started (the namespace carries
// a deletionTimestamp or is gone), every pass counts the GPUReservations and
// refuses while any exists, whatever is left of the bindings: they may have
// been removed by an earlier pass or by someone else. The Deleting condition
// only reports progress. Only status.namespace says where the application
// is, and only objects that carry the operator's managed-by label are
// deleted; the namespace only when it also carries this OpenGPUaaS's
// install marker (InstallMarkerAnnotation), which goes with it. A marker
// with another UID was written for another OpenGPUaaS and is not
// trusted: the namespace is left in place.
func (r *Reconciler) uninstall(ctx context.Context, cr *v1alpha1.OpenGPUaaS) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	r.clientGood = time.Time{}        // the client goes; the next install has its own
	r.claimsSaid = metav1.Condition{} // the protection goes; the next install looks at once
	if !controllerutil.ContainsFinalizer(cr, Finalizer) {
		return ctrl.Result{}, errFinalizerRemoved
	}
	// The managed pools come first, on every pass, whatever became of the
	// namespace: without the operator, a class with its finalizer could never
	// go, and its DeviceClass would stay. No pool can come after a count of
	// none: none is accepted while the OpenGPUaaS is being deleted.
	left, err := r.poolsLeft(ctx, cr)
	if err != nil {
		why := string(apierrors.ReasonForError(err))
		if errors.Is(err, errPoolNamesLost) {
			why = err.Error() // what an administrator must do
		}
		setCondition(cr, ConditionDeleting, false, "CountFailed", "cannot tell whether managed pools still exist: "+why)
		return ctrl.Result{}, err
	}
	if left != "" {
		if err := r.repairPolicies(ctx, cr); err != nil {
			left += "; the policies that a removal waits for cannot be put back: " + err.Error()
			setCondition(cr, ConditionDeleting, false, ReasonPoolsExist, left)
			notReady(cr, ReasonPoolsExist, left)
			return ctrl.Result{}, err
		}
		setCondition(cr, ConditionDeleting, false, ReasonPoolsExist, left)
		notReady(cr, ReasonPoolsExist, left)
		return ctrl.Result{RequeueAfter: waitAssignment}, nil
	}
	ns := cr.Status.Namespace
	if ns == "" {
		// status.namespace is recorded as soon as the namespace is applied:
		// without it nothing was installed by this resource.
		log.Info("nothing to remove: the application was never installed by this OpenGPUaaS")
		return r.removeFinalizer(ctx, cr)
	}

	// With the OpenShift AI option, whatever the spec says now: it may have
	// gone off a moment ago, with its objects still there.
	spec := baseSpec()
	spec.Namespace = ns
	spec.OpenShiftAI.Enabled = true
	rendered, err := Render(FromSpec(spec, Images{}))
	if err != nil {
		return ctrl.Result{}, err
	}
	objectsOf := func(kinds ...string) []*unstructured.Unstructured {
		var out []*unstructured.Unstructured
		for _, kind := range kinds {
			for _, p := range InstallOrder {
				if p == PartOpenShiftAI { // judged one by one (option, below)
					continue
				}
				for _, u := range rendered[p] {
					if u.GetKind() == kind {
						out = append(out, u)
					}
				}
			}
		}
		return out
	}

	// The namespace: whether its deletion has started decides whether the
	// GPUReservations are counted.
	var current corev1.Namespace
	err = r.Kube.Get(ctx, client.ObjectKey{Name: ns}, &current)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	nsGone := apierrors.IsNotFound(err)
	if !nsGone && current.DeletionTimestamp.IsZero() {
		// A fresh count on every pass until the namespace deletion started.
		n, err := r.countAssignments(ctx)
		if err != nil {
			setCondition(cr, ConditionDeleting, false, "CountFailed", cannotRead("cannot count the GPUReservations", err)+": "+string(apierrors.ReasonForError(err)))
			return ctrl.Result{}, err
		}
		cr.Status.RemainingAssignments = n
		if n > 0 {
			msg := fmt.Sprintf("%d GPUReservation(s) still exist: the application is not removed until they are deleted (oc get gpureservations.opengpuaas.io -A)", n)
			setCondition(cr, ConditionDeleting, false, ReasonAssignmentsExist, msg)
			notReady(cr, ReasonAssignmentsExist, msg)
			return ctrl.Result{RequeueAfter: waitAssignment}, nil
		}
		// The billing records live in the namespace and would go with it
		// (N5): kept until exported and discarded on purpose.
		// A count that fails refuses this pass, the discard annotation
		// set or not: logged once here, retried on the next reconcile.
		records, err := r.countRecords(ctx, ns)
		if err != nil {
			log.Error(err, "cannot count the billing records; the uninstall waits and counts again", "namespace", ns,
				"retryIn", waitAssignment.String())
			setCondition(cr, ConditionDeleting, false, "CountFailed", "cannot count the GPUUsageRecords: "+string(apierrors.ReasonForError(err)))
			return ctrl.Result{RequeueAfter: waitAssignment}, nil
		}
		switch {
		case records == 0:
		case cr.Annotations[DiscardBillingRecordsAnnotation] == "true":
			log.Info("discarding the billing records on request: they are deleted with the application namespace",
				"namespace", ns, "records", records, "annotation", DiscardBillingRecordsAnnotation)
		default:
			msg := BillingRecordsRefusal(records, ns)
			setCondition(cr, ConditionDeleting, false, ReasonBillingRecordsExist, msg)
			notReady(cr, ReasonBillingRecordsExist, msg)
			return ctrl.Result{RequeueAfter: waitAssignment}, nil
		}
	}
	// The objects of the OpenShift AI option, judged before anything goes, on
	// every pass. Held, they hold the uninstall while there is something to
	// keep; with the namespace gone or going there is not: they are named,
	// not waited for, and stay.
	option, err := r.judgeOption(ctx, rendered[PartOpenShiftAI], ns)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(option.hold) > 0 && !nsGone && current.DeletionTimestamp.IsZero() {
		msg := strings.Join(option.hold, "; ") + objectsLeft
		setCondition(cr, ConditionDeleting, false, ReasonObjectsLeft, msg)
		notReady(cr, ReasonObjectsLeft, msg)
		return ctrl.Result{RequeueAfter: waitAssignment}, nil
	}
	for _, why := range slices.Concat(option.hold, option.leave) {
		log.Info("left in place by the uninstall: "+why, "namespace", ns)
	}

	// 1. The webhook configuration, then the policy bindings and the
	// ClusterRoleBindings.
	bindings, err := r.liveManaged(ctx, append(objectsOf(UninstallSteps[0]...), objectsOf(UninstallSteps[1]...)...))
	if err != nil {
		return ctrl.Result{}, err
	}
	bindings = slices.Concat(option.of(UninstallSteps[0]...), bindings, option.of(UninstallSteps[1]...))
	if len(bindings) > 0 {
		setCondition(cr, ConditionDeleting, false, ReasonRemovingBindings, "removing the webhook configuration, the policy bindings and the ClusterRoleBindings")
		if err := r.deleteLive(ctx, bindings); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.deleteAdminsBinding(ctx); err != nil {
		return ctrl.Result{}, err
	}

	// 2. The namespace, when the operator manages it, and wait until it is
	// gone.
	switch {
	case nsGone:
	case IsManaged(current.Labels) && cr.UID != "" && current.Annotations[InstallMarkerAnnotation] == string(cr.UID):
		if current.DeletionTimestamp.IsZero() {
			uid := current.UID
			if err := r.Kube.Delete(ctx, &current, client.Preconditions{UID: &uid}); err != nil {
				setCondition(cr, ConditionDeleting, false, "NamespaceDeleteFailed", fmt.Sprintf("cannot delete the namespace %s: %s", ns, apierrors.ReasonForError(err)))
				return ctrl.Result{}, err
			}
		}
		setCondition(cr, ConditionDeleting, false, ReasonNamespaceTerminating, "waiting for the namespace "+ns+" to be removed")
		return ctrl.Result{RequeueAfter: waitShort}, nil
	default:
		log.Info("the namespace does not carry the operator's label and this resource's install marker and is left in place", "namespace", ns,
			"label", ManagedByLabel+"="+ManagedByValue, "annotation", InstallMarkerAnnotation+"="+string(cr.UID))
	}

	// 3. The remaining cluster-scoped objects.
	setCondition(cr, ConditionDeleting, false, ReasonRemovingCluster, "removing the policies, the OAuthClient and the ClusterRoles")
	rest, err := r.liveManaged(ctx, objectsOf(UninstallSteps[3]...))
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.deleteLive(ctx, append(rest, option.of(UninstallSteps[3]...)...)); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("application removed", "namespace", ns)
	return r.removeFinalizer(ctx, cr)
}

// repairPolicies puts the policies and bindings of the last applied spec back,
// with the settings they had. A pool being removed waits for those that close
// its name, and no install pass runs while the OpenGPUaaS is being deleted. The
// managed pools of now, or while they are not known those there may be, and those
// that the live policies have are protected with them.
func (r *Reconciler) repairPolicies(ctx context.Context, cr *v1alpha1.OpenGPUaaS) error {
	if cr.Status.AppliedSpec == nil {
		return nil // there never was one
	}
	s := FromSpec(*cr.Status.AppliedSpec, r.Images)
	settings := s.PolicySettings()
	if cr.Status.PolicySettings != nil {
		settings = *cr.Status.PolicySettings
	}
	want, err := Render(s)
	if err != nil {
		return err
	}
	live, err := r.livePolicies(ctx, want)
	if err != nil {
		return err
	}
	var names []string
	managed, err := r.managedPools(ctx, cr, s.Pools, live)
	if err != nil {
		if names, err = r.likelyManaged(ctx); err != nil {
			return err
		}
	}
	for _, p := range managed {
		names = append(names, p.Name)
	}
	if carried := CarriedPolicySettings(live); carried != nil {
		names = append(names, carried.ManagedPools...)
	}
	settings = withManaged(settings, pools.HandMadeNames(cr), names...)
	if want, err = Render(s.WithPolicySettings(settings)); err != nil {
		return err
	}
	ok, on, _, err := r.applyPolicies(ctx, cr, want[PartPolicies], false)
	if on != nil {
		ctrl.LoggerFrom(ctx).Error(on, "the device-plugin names in the policies stay as they were; the uninstall goes on")
	}
	if ok {
		cr.Status.PolicySettings = &settings
	}
	return err
}

// poolsLeft says which managed pools hold the uninstall; empty: none. They are
// the GPUPoolClasses with the operator's finalizer or with nodes, and the
// DeviceClasses of the operator.
func (r *Reconciler) poolsLeft(ctx context.Context, cr *v1alpha1.OpenGPUaaS) (string, error) {
	var classes v1alpha1.GPUPoolClassList
	if err := r.listServed(ctx, &classes, "GPUPoolClass"); err != nil {
		return "", fmt.Errorf("list the GPUPoolClasses: %w", err)
	}
	guard, err := r.readPoolClassGuard(ctx)
	if err != nil {
		return "", err
	}
	rules := removalRules{names: pools.ReadUsedPoolNames(guard.policy, guard.binding), handMade: pools.HandMadeNames(cr)}
	if rules.names.Garbled && !rules.names.Found {
		return "", errPoolNamesLost
	}
	inUse, removing := map[string]bool{}, map[string]bool{}
	for _, c := range classes.Items {
		switch {
		case c.Status.Accepted == nil && !controllerutil.ContainsFinalizer(&c, PoolClassFinalizer):
		case c.DeletionTimestamp.IsZero():
			inUse[c.Name] = true
		default:
			removing[c.Name] = true
		}
	}
	if !rules.names.Found || len(pools.ManagedNames(rules.names.Used)) > 0 { // else no DeviceClass is the operator's
		var deviceClasses resourcev1.DeviceClassList
		err := r.Kube.List(ctx, &deviceClasses)
		if err != nil && !meta.IsNoMatchError(err) {
			return "", fmt.Errorf("list the DeviceClasses: %w", err)
		}
		for _, dc := range deviceClasses.Items {
			if !rules.names.Found && IsManaged(dc.Labels) && dc.Annotations[AnnotationPoolClassUID] != "" && !slices.Contains(rules.handMade, dc.Name) {
				return "", errPoolNamesLost // it was made for a name on the list
			}
			if rules.ours(dc) && !inUse[dc.Name] {
				removing[dc.Name] = true
			}
		}
	}
	var says []string
	switch n := len(inUse); n {
	case 0:
	case 1:
		says = append(says, "1 managed pool still exists: delete it first (oc delete gpupoolclass <name>)")
	default:
		says = append(says, fmt.Sprintf("%d managed pools still exist: delete them first (oc delete gpupoolclass <name>)", n))
	}
	switch n := len(removing); n {
	case 0:
	case 1:
		says = append(says, "1 managed pool is still being removed, and goes when nothing uses it any more")
	default:
		says = append(says, fmt.Sprintf("%d managed pools are still being removed, and go when nothing uses them any more", n))
	}
	return strings.Join(says, "; "), nil
}

func (r *Reconciler) removeFinalizer(ctx context.Context, cr *v1alpha1.OpenGPUaaS) (ctrl.Result, error) {
	if err := r.setFinalizer(ctx, cr, false); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, errFinalizerRemoved
}

// liveManaged returns the live objects of the rendered ones that exist and
// carry the operator's managed-by label.
func (r *Reconciler) liveManaged(ctx context.Context, objs []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for _, u := range objs {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(u.GroupVersionKind())
		err := r.Kube.Get(ctx, client.ObjectKeyFromObject(u), live)
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("get %s %s: %w", u.GetKind(), u.GetName(), err)
		}
		if IsManaged(live.GetLabels()) {
			out = append(out, live)
		}
	}
	return out, nil
}

// obsoletePolicies are 0.1's fences on the portal's writes:
// portal-namespace-protection (the portal writes no namespace since step 5b)
// and portal-quota-protection (it writes no ResourceQuota since step 6c). The
// render no longer holds them, so an upgrade deletes each, with its binding.
var obsoletePolicies = []string{"portal-namespace-protection", "portal-quota-protection"}

// pruneObsoletePolicies deletes each obsolete policy and its binding (binding
// first) when they carry the operator's label.
func (r *Reconciler) pruneObsoletePolicies(ctx context.Context) error {
	var stubs []*unstructured.Unstructured
	for _, name := range obsoletePolicies {
		for _, kind := range []string{"ValidatingAdmissionPolicyBinding", "ValidatingAdmissionPolicy"} {
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1", Kind: kind})
			u.SetName(name)
			stubs = append(stubs, u)
		}
	}
	live, err := r.liveManaged(ctx, stubs)
	if err != nil {
		return err
	}
	return r.deleteLive(ctx, live)
}

// deleteLive deletes live objects, each only as it was read.
func (r *Reconciler) deleteLive(ctx context.Context, objs []*unstructured.Unstructured) error {
	for _, u := range objs {
		uid, rv := u.GetUID(), u.GetResourceVersion()
		if err := r.Kube.Delete(ctx, u, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
			return fmt.Errorf("delete %s %s: %w", u.GetKind(), u.GetName(), err)
		}
	}
	return nil
}

// countAssignments counts the GPUReservations of every namespace, in pages and
// only their metadata; none when the CRD is not installed. A count that is not
// complete is an error, never a number.
func (r *Reconciler) countAssignments(ctx context.Context) (int32, error) {
	ctx, cancel := context.WithTimeout(ctx, usesLimit)
	defer cancel()
	pages, n := 0, 0
	err := pagesOf(ctx, r.Kube, func() *metav1.PartialObjectMetadataList {
		list := &metav1.PartialObjectMetadataList{}
		list.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("GPUReservationList"))
		return list
	}, func(l *metav1.PartialObjectMetadataList) {
		pages++
		n += len(l.Items)
	})
	// After a page "not found" is no proof that there are none (reservationsOf).
	if pages == 0 && (meta.IsNoMatchError(err) || apierrors.IsNotFound(err)) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return int32(n), nil //nolint:gosec // G115: the count of the GPUReservations of one cluster, far below MaxInt32
}

// DiscardBillingRecordsAnnotation, set to "true" on the OpenGPUaaS, lets an
// uninstall delete the billing records with the application namespace.
const DiscardBillingRecordsAnnotation = "opengpuaas.io/discard-billing-records"

// BillingExportCommand exports the billing records of the application
// namespace ns. scripts/uninstall.sh prints the same command (a test holds
// it to it); its refusal is otherwise its own, ending with its flag
// --discard-billing-records instead of the annotation.
func BillingExportCommand(ns string) string {
	return "oc get gpuusagerecords.opengpuaas.io -n " + ns + " -o yaml > billing-records.yaml"
}

// BillingRecordsRefusal is why the operator's uninstall stops while n
// billing records exist in the application namespace ns.
func BillingRecordsRefusal(n int, ns string) string {
	return fmt.Sprintf("%d GPUUsageRecord(s), the billing history, exist in %s and would be deleted with it: export them "+
		"(%s), then annotate the OpenGPUaaS with %s=true to proceed",
		n, ns, BillingExportCommand(ns), DiscardBillingRecordsAnnotation)
}

// countRecords counts the GPUUsageRecords of the application namespace;
// none when the CRD is not installed.
func (r *Reconciler) countRecords(ctx context.Context, ns string) (int, error) {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("GPUUsageRecordList"))
	if err := r.Kube.List(ctx, list, client.InNamespace(ns)); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return 0, nil
		}
		return 0, err
	}
	return len(list.Items), nil
}

// deleteAdminsBinding removes the portal administrators' binding that
// scripts/grant-admin.sh manages, only when it binds opengpuaas-admin: left
// behind it would grant the role again on a reinstall. It is the one object
// removed without the operator's label, since the script creates it.
func (r *Reconciler) deleteAdminsBinding(ctx context.Context) error {
	var crb rbacv1.ClusterRoleBinding
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: AdminsBinding}, &crb); err != nil {
		return client.IgnoreNotFound(err)
	}
	if crb.RoleRef.Kind != "ClusterRole" || crb.RoleRef.Name != AdminRole {
		return nil
	}
	uid := crb.UID
	return r.Kube.Delete(ctx, &crb, client.Preconditions{UID: &uid})
}
