package operator

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// errFinalizerRemoved ends the reconcile of a removed DRAGPUPortal: there
// is no status left to write.
var errFinalizerRemoved = errors.New("finalizer removed")

// Reasons of the Deleting condition.
const (
	ReasonAssignmentsExist     = "AssignmentsExist"
	ReasonRemovingBindings     = "RemovingBindings"
	ReasonNamespaceTerminating = "NamespaceTerminating"
	ReasonRemovingCluster      = "RemovingClusterObjects"
)

// UninstallSteps lists the kinds removed by each step, in order
// (docs/architecture.md, section 9): first the bindings, so that nobody
// who recreates the namespace and the ServiceAccounts inherits the
// controller's rights and exemptions; then the namespace with everything in
// it, Secrets included; then the remaining cluster-scoped objects. The CRD
// of GPUAssignment stays: OLM owns it, and deleting it would delete the
// users' assignments.
var UninstallSteps = [][]string{
	{"ValidatingAdmissionPolicyBinding", "ClusterRoleBinding"},
	{"Namespace"},
	{"ValidatingAdmissionPolicy", "OAuthClient", "ClusterRole"},
}

// uninstall removes the application of a DRAGPUPortal being deleted. It
// refuses while any GPUAssignment exists, and reports the count.
func (r *Reconciler) uninstall(ctx context.Context, cr *v1alpha1.DRAGPUPortal) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(cr, Finalizer) {
		return ctrl.Result{}, errFinalizerRemoved
	}
	ns := cr.Status.Namespace
	if ns == "" {
		ns = or(cr.Spec.Namespace, DefaultNamespace)
	}
	// Once removal has started it goes on: stopping half-way would leave the
	// cluster with some protections gone.
	started, bindingsGone := false, false
	if c := meta.FindStatusCondition(cr.Status.Conditions, ConditionDeleting); c != nil && c.Reason != ReasonAssignmentsExist && c.Reason != "CountFailed" {
		started = true
		bindingsGone = c.Reason == ReasonNamespaceTerminating || c.Reason == ReasonRemovingCluster
	}
	if !started {
		n, err := r.countAssignments(ctx)
		if err != nil {
			setCondition(cr, ConditionDeleting, false, "CountFailed", "cannot count the GPUAssignments: "+string(apierrors.ReasonForError(err)))
			return ctrl.Result{}, err
		}
		cr.Status.RemainingAssignments = n
		if n > 0 {
			msg := fmt.Sprintf("%d GPUAssignment(s) still exist: the application is not removed until they are deleted (oc get gpuassignments.gaas.dra-gpu-portal.io -A)", n)
			setCondition(cr, ConditionDeleting, false, ReasonAssignmentsExist, msg)
			notReady(cr, ReasonAssignmentsExist, msg)
			return ctrl.Result{RequeueAfter: waitAssignment}, nil
		}
	}

	spec := baseSpec()
	spec.Namespace = ns
	rendered, err := Render(FromSpec(spec, Images{}))
	if err != nil {
		return ctrl.Result{}, err
	}
	objectsOf := func(kind string) []*unstructured.Unstructured {
		var out []*unstructured.Unstructured
		for _, p := range InstallOrder {
			for _, u := range rendered[p] {
				if u.GetKind() == kind {
					out = append(out, u)
				}
			}
		}
		return out
	}

	// 1. Policy bindings and ClusterRoleBindings.
	if !bindingsGone {
		setCondition(cr, ConditionDeleting, false, ReasonRemovingBindings, "removing the policy bindings and ClusterRoleBindings")
		for _, kind := range UninstallSteps[0] {
			for _, u := range objectsOf(kind) {
				if err := r.Kube.Delete(ctx, u); err != nil {
					return ctrl.Result{}, fmt.Errorf("delete %s %s: %w", kind, u.GetName(), err)
				}
			}
		}
		if err := r.deleteAdminsBinding(ctx); err != nil {
			return ctrl.Result{}, err
		}
	}

	// 2. The namespace, and wait until it is gone.
	nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
	if err := r.Kube.Delete(ctx, nsObj); err != nil {
		setCondition(cr, ConditionDeleting, false, "NamespaceDeleteFailed", fmt.Sprintf("cannot delete the namespace %s: %s", ns, apierrors.ReasonForError(err)))
		return ctrl.Result{}, err
	}
	var current corev1.Namespace
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: ns}, &current); err == nil {
		setCondition(cr, ConditionDeleting, false, ReasonNamespaceTerminating, "waiting for the namespace "+ns+" to be removed")
		return ctrl.Result{RequeueAfter: waitShort}, nil
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}

	// 3. The remaining cluster-scoped objects.
	setCondition(cr, ConditionDeleting, false, ReasonRemovingCluster, "removing the policies, the OAuthClient and the ClusterRoles")
	for _, kind := range UninstallSteps[2] {
		for _, u := range objectsOf(kind) {
			if err := r.Kube.Delete(ctx, u); err != nil {
				return ctrl.Result{}, fmt.Errorf("delete %s %s: %w", kind, u.GetName(), err)
			}
		}
	}

	controllerutil.RemoveFinalizer(cr, Finalizer)
	if err := r.Client.Update(ctx, cr); err != nil {
		return ctrl.Result{}, err
	}
	ctrl.LoggerFrom(ctx).Info("application removed", "namespace", ns)
	return ctrl.Result{}, errFinalizerRemoved
}

// countAssignments counts the GPUAssignments of every namespace; none when
// the CRD is not installed.
func (r *Reconciler) countAssignments(ctx context.Context) (int32, error) {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("GPUAssignmentList"))
	if err := r.Kube.List(ctx, list); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return 0, nil
		}
		return 0, err
	}
	return int32(len(list.Items)), nil
}

// deleteAdminsBinding removes the portal administrators' binding that
// scripts/grant-admin.sh manages, only when it binds gaas-admin: left
// behind it would grant the role again on a reinstall.
func (r *Reconciler) deleteAdminsBinding(ctx context.Context) error {
	var crb rbacv1.ClusterRoleBinding
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: AdminsBinding}, &crb); err != nil {
		return client.IgnoreNotFound(err)
	}
	if crb.RoleRef.Kind != "ClusterRole" || crb.RoleRef.Name != AdminRole {
		return nil
	}
	return r.Kube.Delete(ctx, &crb)
}
