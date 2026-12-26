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
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

// PoolEditorRole is the limit of a portal token for the pools (decision 123):
// with its scope the token of an administrator may list, create, change and
// delete GPUPoolClasses, as far as he may himself. It is bound to nobody. It
// comes with the bundle: the operator could create it only by holding its
// rights. It has no get, as the portal reads one pool with its own account.
func PoolEditorRole() *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "ClusterRole"},
		ObjectMeta: metav1.ObjectMeta{
			Name:   auth.PoolEditorRole,
			Labels: map[string]string{"app.kubernetes.io/name": "opengpuaas", "app.kubernetes.io/part-of": "opengpuaas", "app.kubernetes.io/component": "portal"},
		},
		Rules: []rbacv1.PolicyRule{
			rule(opengpuaasGroup, strs("gpupoolclasses"), strs("list", "create", "patch", "delete")),
			// The marker that PoolClassProtection asks of a portal token.
			rule(opengpuaasGroup, strs("gpupoolclasses/admin"), strs("administer")),
		},
	}
}

// PoolEditorGuardPolicy names the ValidatingAdmissionPolicy and binding that
// refuse a ClusterRoleBinding of PoolEditorRole. The role holds the marker that
// PoolClassProtection asks of a portal token, so somebody it is bound to by
// mistake could write pools with his. The guard stops the mistake of a cluster
// administrator, not his intent: a binding older than it, a copy of the role and
// a new member of a bound group pass.
const PoolEditorGuardPolicy = "pool-editor-binding-guard"

// PoolEditorBindingGuard returns the policy and its binding. They judge every
// ClusterRoleBinding of the cluster, so they must never refuse one of another
// role, also when half written or changed by hand:
//   - the role is asked in the validation, never in a match condition, without
//     which the rest would refuse every binding;
//   - failurePolicy is Ignore: what cannot be evaluated passes, as with a
//     paramKind put on the policy that names no kind. roleRef is a required
//     field, so an ordinary binding never makes the expression fail.
//
// A change that adds no subject passes, so a binding from before the guard can
// be emptied and deleted, in the foreground too. A RoleBinding is not judged:
// it gives no right on a kind without a namespace.
func PoolEditorBindingGuard() []*unstructured.Unstructured {
	expression := fmt.Sprintf(`!(object.roleRef.kind == "ClusterRole" && object.roleRef.name == %q) || `+
		`(request.operation == "UPDATE" && (!has(object.subjects) || `+
		`(has(oldObject.subjects) && object.subjects.all(s, s in oldObject.subjects))))`, auth.PoolEditorRole)
	return []*unstructured.Unstructured{
		{Object: map[string]any{
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingAdmissionPolicy",
			"metadata":   map[string]any{"name": PoolEditorGuardPolicy, "labels": managedLabels("operator")},
			"spec": map[string]any{
				"failurePolicy": "Ignore",
				"matchConstraints": map[string]any{
					"matchPolicy": "Equivalent",
					"resourceRules": []any{map[string]any{
						"apiGroups":   []any{rbacv1.GroupName},
						"apiVersions": []any{"v1"},
						"operations":  []any{"CREATE", "UPDATE"},
						"resources":   []any{"clusterrolebindings"},
					}},
				},
				"validations": []any{map[string]any{
					"expression": expression,
					"message": "The role " + auth.PoolEditorRole + " is the limit of the portal's tokens and is bound to nobody. Delete this binding. " +
						"To manage pools a person must be a cluster administrator.",
					"reason": "Forbidden",
				}},
			},
		}},
		{Object: map[string]any{
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingAdmissionPolicyBinding",
			"metadata":   map[string]any{"name": PoolEditorGuardPolicy, "labels": managedLabels("operator")},
			"spec":       map[string]any{"policyName": PoolEditorGuardPolicy, "validationActions": []any{"Deny"}},
		}},
	}
}

// KeepPoolEditorGuard makes the guard, or puts back what somebody changed, each
// object in one write on the version read. cmd/operator calls it at start, and
// the reconciler at every pass and every look at the pools. An uninstall keeps
// it: the role stays as long as the operator.
func (r *Reconciler) KeepPoolEditorGuard(ctx context.Context) error {
	err := retryNamed(func() error {
		live, err := r.livePolicyAndBinding(ctx, PoolEditorGuardPolicy)
		if err != nil {
			return err
		}
		for _, want := range PoolEditorBindingGuard() {
			if err := r.putFence(ctx, want, live[want.GetKind()]); err != nil {
				return fmt.Errorf("write %s %s: %w", want.GetKind(), want.GetName(), err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	_, err = r.seeGuard(ctx)
	return err
}

// guardSight is a policy and binding this process has seen in force, and since
// when without a change.
type guardSight struct {
	version string // UID and generation of both; empty: not in force
	since   time.Time
}

// seeGuard reads the guard back and notes since when it is as the operator
// writes it, without a change in between. It returns why it is not in force.
func (r *Reconciler) seeGuard(ctx context.Context) (string, error) {
	live, err := r.livePolicyAndBinding(ctx, PoolEditorGuardPolicy)
	if err != nil {
		r.guardSeen = guardSight{}
		return "", err
	}
	version, why := "", ""
	for _, want := range PoolEditorBindingGuard() {
		u := live[want.GetKind()]
		if u == nil || !sameRule(want, u) {
			why = "it is missing or was changed"
			break
		}
		if u.GetKind() == vapGVK.Kind {
			if done, warnings := TypeCheckResult(u); !done || len(warnings) > 0 {
				why = "the API server has not checked it, or warns"
				break
			}
		}
		version += fmt.Sprintf("%s/%d ", u.GetUID(), u.GetGeneration())
	}
	switch {
	case why != "":
		r.guardSeen = guardSight{}
	case version != r.guardSeen.version:
		r.guardSeen = guardSight{version: version, since: r.now()}
	}
	return why, nil
}

// askPoolScope decides whether the login asks for the scope of PoolEditorRole.
// A scope that the OAuth client does not list would lock everybody out, so each
// time the role must exist and the live client must list it; else the login goes
// back to the scopes without it, which the portal always accepts.
//
// To ask for the first time also needs the guard in force for fenceSettle,
// seen twice without a change, and then no binding of the role in the cluster:
// in that order, as one made between the two would be missed. Whether it is
// asked for already is read from the proxy's Deployment, so it outlives this
// process. Later neither the guard nor a binding takes it back: preflight.sh
// reports a binding.
//
// It returns when to look again, where only time is missing.
func (r *Reconciler) askPoolScope(ctx context.Context, cr *v1alpha1.OpenGPUaaS, ns string) (bool, time.Duration, error) {
	asked, err := r.proxyAsksPoolScope(ctx, ns)
	if err != nil {
		return false, 0, err
	}
	no := func(reason string, again time.Duration, format string, args ...any) (bool, time.Duration, error) {
		setCondition(cr, ConditionPoolLogin, false, reason, "the login does not ask for the right to change pools, and everything else works: "+fmt.Sprintf(format, args...))
		return false, again, nil
	}
	unreadable := func(what string, err error) (bool, time.Duration, error) {
		return no("Unreadable", waitAssignment, "cannot read %s: %s", what, apierrors.ReasonForError(err))
	}

	var role rbacv1.ClusterRole
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: auth.PoolEditorRole}, &role); apierrors.IsNotFound(err) {
		return no("RoleMissing", 0, "the ClusterRole %s, which comes with the operator's package, is not there", auth.PoolEditorRole)
	} else if err != nil {
		return unreadable("the ClusterRole "+auth.PoolEditorRole, err)
	}
	oauthClient := &unstructured.Unstructured{}
	oauthClient.SetGroupVersionKind(schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthClient"})
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: OAuthClientName}, oauthClient); client.IgnoreNotFound(err) != nil {
		return unreadable("the OAuthClient "+OAuthClientName, err)
	} else if err != nil || !clientListsPoolRole(oauthClient) {
		return no("ClientNotReady", 0, "the OAuthClient %s does not list the role %s yet", OAuthClientName, auth.PoolEditorRole)
	}

	if !asked {
		why, err := r.seeGuard(ctx)
		if err != nil {
			return unreadable("the policy "+PoolEditorGuardPolicy+" and its binding", err)
		}
		if why != "" {
			return no("GuardNotInForce", waitAssignment, "the policy %s with its binding is not in force: %s", PoolEditorGuardPolicy, why)
		}
		if left := r.fenceSettle() - r.now().Sub(r.guardSeen.since); left > 0 {
			return no("GuardSettling", max(left, time.Second), "the policy %s is new or was written again, and is looked at once more", PoolEditorGuardPolicy)
		}
		var bindings rbacv1.ClusterRoleBindingList
		if err := r.Kube.List(ctx, &bindings); err != nil {
			return unreadable("the ClusterRoleBindings", err)
		}
		var bound []string
		for _, b := range bindings.Items {
			if b.RoleRef.Kind == "ClusterRole" && b.RoleRef.Name == auth.PoolEditorRole {
				bound = append(bound, b.Name)
			}
		}
		if len(bound) > 0 {
			slices.Sort(bound)
			return no("RoleBound", 0, "the ClusterRole %s must be bound to nobody. Delete what binds it: oc delete clusterrolebinding %s", auth.PoolEditorRole, strings.Join(bound, " "))
		}
	}
	setCondition(cr, ConditionPoolLogin, true, "Asked", "the login asks for the right to change pools, which a cluster administrator uses in the portal")
	return true, 0, nil
}

// proxyAsksPoolScope tells whether the live proxy asks for the scope.
func (r *Reconciler) proxyAsksPoolScope(ctx context.Context, ns string) (bool, error) {
	var d appsv1.Deployment
	if err := r.Kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: ProxyDeployment}, &d); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	want := "--scope=" + proxyScope(true)
	return slices.ContainsFunc(d.Spec.Template.Spec.Containers, func(c corev1.Container) bool { return slices.Contains(c.Args, want) }), nil
}

// clientListsPoolRole tells whether an OAuthClient allows the scope of the role.
func clientListsPoolRole(oauthClient *unstructured.Unstructured) bool {
	restrictions, _, _ := unstructured.NestedSlice(oauthClient.Object, "scopeRestrictions")
	return slices.ContainsFunc(restrictions, func(item any) bool {
		m, _ := item.(map[string]any)
		roles, _, _ := unstructured.NestedStringSlice(m, "clusterRole", "roleNames")
		return slices.Contains(roles, auth.PoolEditorRole)
	})
}

// addPoolRole lists the role in the restriction of the OAuthClient that lists
// the namespace labeler. That alone asks for nothing and gives nobody a right.
func addPoolRole(oauthClient *unstructured.Unstructured) error {
	restrictions, _, err := unstructured.NestedSlice(oauthClient.Object, "scopeRestrictions")
	if err != nil {
		return err
	}
	for _, item := range restrictions {
		m, _ := item.(map[string]any)
		roles, _, _ := unstructured.NestedStringSlice(m, "clusterRole", "roleNames")
		if !slices.Contains(roles, auth.LabelerRole) {
			continue
		}
		if err := unstructured.SetNestedStringSlice(m, append(roles, auth.PoolEditorRole), "clusterRole", "roleNames"); err != nil {
			return err
		}
		return unstructured.SetNestedSlice(oauthClient.Object, restrictions, "scopeRestrictions")
	}
	return errors.New("deploy/base no longer allows the scope of " + auth.LabelerRole)
}

// proxyScope is the text of the proxy's --scope, with the pool scope or not.
func proxyScope(pool bool) string {
	scopes := auth.DefaultRequiredScopes
	if pool {
		scopes = auth.PoolScopes
	}
	return strings.Join(auth.ParseScopes(scopes), " ")
}
