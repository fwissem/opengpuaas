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
// role, also when half written or when what they depend on is broken. Somebody
// who rewrites the rule itself can make it refuse any, until the next pass:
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

// sameGuard tells whether a live policy or binding has the whole spec of the
// wanted one and nothing else, but for what the API server fills in. sameRule
// is not enough here: it knows the fields that narrow a rule, and lets pass
// variables, audit annotations, a messageExpression and what a later
// Kubernetes adds.
func sameGuard(want, live *unstructured.Unstructured) bool {
	spec, _, err := unstructured.NestedMap(live.Object, "spec")
	if err != nil {
		return false
	}
	if match, ok := spec["matchConstraints"].(map[string]any); ok {
		for _, selector := range []string{"namespaceSelector", "objectSelector"} {
			if emptyAt(match, selector) {
				delete(match, selector)
			}
		}
		rules, _ := match["resourceRules"].([]any)
		for _, item := range rules {
			if m, ok := item.(map[string]any); ok && m["scope"] == "*" {
				delete(m, "scope")
			}
		}
	}
	return reflect.DeepEqual(spec, want.Object["spec"])
}

// onlyWanted is want with a null for each field of the live spec that it does
// not have. putFence writes no object that sameRule finds the same; the null of
// a field that want never has makes it write.
func onlyWanted(want, live *unstructured.Unstructured) *unstructured.Unstructured {
	var nullOthers func(want, live map[string]any)
	nullOthers = func(want, live map[string]any) {
		for k, v := range live {
			w, wanted := want[k]
			if !wanted {
				want[k] = nil
				continue
			}
			wm, ok := w.(map[string]any)
			lm, isMap := v.(map[string]any)
			if ok && isMap {
				nullOthers(wm, lm)
			}
		}
	}
	out := want.DeepCopy()
	spec, _ := out.Object["spec"].(map[string]any)
	liveSpec, _ := live.Object["spec"].(map[string]any)
	nullOthers(spec, liveSpec)
	never := "paramKind"
	if want.GetKind() != vapGVK.Kind {
		never = "paramRef"
	}
	spec[never] = nil
	return out
}

// KeepPoolEditorGuard makes the guard, or puts back what somebody changed, each
// object in one write on the version read. cmd/operator calls it at start, and
// the reconciler at every pass and every look at the pools. An uninstall keeps
// it: the role stays as long as the operator. After a write it looks for a
// binding made meanwhile (reportPoolRole).
func (r *Reconciler) KeepPoolEditorGuard(ctx context.Context) error {
	wrote := false
	err := retryNamed(func() error {
		live, err := r.livePolicyAndBinding(ctx, PoolEditorGuardPolicy)
		if err != nil {
			return err
		}
		for _, want := range PoolEditorBindingGuard() {
			u := live[want.GetKind()]
			if u == nil {
				wrote = true
			} else if !sameGuard(want, u) {
				wrote = true
				want = onlyWanted(want, u)
			}
			if err := r.putFence(ctx, want, u); err != nil {
				return fmt.Errorf("write %s %s: %w", want.GetKind(), want.GetName(), err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if _, err := r.seeGuard(ctx); err != nil || !wrote {
		return err
	}
	cr, err := r.installObject(ctx)
	if err != nil || cr == nil {
		return err
	}
	r.reportPoolRole(ctx, cr)
	return r.updateStatus(ctx, cr)
}

// boundToPoolRole are the names of the ClusterRoleBindings of PoolEditorRole.
func (r *Reconciler) boundToPoolRole(ctx context.Context) ([]string, error) {
	var bindings rbacv1.ClusterRoleBindingList
	if err := r.Kube.List(ctx, &bindings); err != nil {
		return nil, err
	}
	var bound []string
	for _, b := range bindings.Items {
		if b.RoleRef.Kind == "ClusterRole" && b.RoleRef.Name == auth.PoolEditorRole {
			bound = append(bound, b.Name)
		}
	}
	slices.Sort(bound)
	return bound, nil
}

// maxBoundNames is how many bytes of names boundText gives. A condition takes
// 32,768 characters, and a longer one makes the API server refuse the whole
// status; the name of a ClusterRoleBinding has no limit of its own.
const maxBoundNames = 4000

// boundText says how many ClusterRoleBindings there are, names those that fit,
// and gives the command that deletes them only when it names them all.
func boundText(bound []string) string {
	var named []string
	size := 0
	for _, name := range bound {
		if size+len(name) <= maxBoundNames {
			named = append(named, name)
			size += len(name) + len(", ")
		}
	}
	left := len(bound) - len(named)
	if left == 0 {
		return fmt.Sprintf("%d ClusterRoleBinding(s) to delete: oc delete clusterrolebinding %s", len(bound), strings.Join(named, " "))
	}
	return fmt.Sprintf("%d ClusterRoleBinding(s) to delete, too many to name here: %s. This lists them all: oc get clusterrolebindings | grep %s",
		len(bound), strings.Join(append(named, fmt.Sprintf("and %d more", left)), ", "), auth.PoolEditorRole)
}

// reportPoolRole says in the status whether somebody is bound to the role. The
// guard stops no binding made before it, while it was missing or not yet
// enforced, or that it could not judge. It is only said: the binding is an
// administrator's to delete, and the login stays as it is.
func (r *Reconciler) reportPoolRole(ctx context.Context, cr *v1alpha1.OpenGPUaaS) {
	bound, err := r.boundToPoolRole(ctx)
	switch {
	case err != nil:
		setCondition(cr, ConditionPoolRoleUnbound, false, "Unreadable", fmt.Sprintf("cannot tell whether somebody is bound to the ClusterRole %s: the ClusterRoleBindings cannot be listed: %s", auth.PoolEditorRole, apierrors.ReasonForError(err)))
	case len(bound) > 0:
		setCondition(cr, ConditionPoolRoleUnbound, false, "RoleBound", fmt.Sprintf("whoever is bound to the ClusterRole %s can change pools with a portal token, so it must be bound to nobody. %s", auth.PoolEditorRole, boundText(bound)))
	default:
		setCondition(cr, ConditionPoolRoleUnbound, true, "Unbound", "no ClusterRoleBinding names the ClusterRole "+auth.PoolEditorRole)
	}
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
		if u == nil || !sameGuard(want, u) {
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
// Asking for a scope that the OAuth client or the portal refuses would lock
// everybody out. So each time, also while it is asked for already:
//   - the role must exist;
//   - the client must have been written in this pass (clientWritten), and the
//     live one must permit the scope;
//   - the live portal must accept the scopes with it.
//
// Else the login goes back to the scopes without it, which the portal always
// accepts.
//
// To ask for the first time also needs every replica of the portal to accept
// them, the guard in force for fenceSettle, seen twice without a change, and
// then no binding of the role in the cluster: in that order, as one made
// between the two would be missed. And the client must have been right for
// clientSettle and the proxy rolled out as it is, so that a client that fails
// now and then turns the proxy back once and not to and fro. This holds for a
// new install too: after a start, nothing tells it from a return. Whether it is asked for already is read from
// the proxy's Deployment, so it outlives this process. Later neither the guard
// nor a binding takes it back: reportPoolRole tells of a binding.
//
// It returns when to look again, where only time is missing. The condition says
// what is chosen, and is true once the proxy has rolled out with it.
func (r *Reconciler) askPoolScope(ctx context.Context, cr *v1alpha1.OpenGPUaaS, ns string, clientWritten bool) (bool, time.Duration, error) {
	good := r.clientGood
	r.clientGood = time.Time{} // before anything can return; back below if the role and the client are right
	proxy, portal := &appsv1.Deployment{}, &appsv1.Deployment{}
	for name, d := range map[string]*appsv1.Deployment{ProxyDeployment: proxy, PortalDeployment: portal} {
		if err := r.Kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, d); client.IgnoreNotFound(err) != nil {
			return false, 0, fmt.Errorf("get the Deployment %s: %w", name, err)
		}
	}
	asked := hasArg(proxy, "--scope="+proxyScope(true))
	no := func(reason string, again time.Duration, format string, args ...any) (bool, time.Duration, error) {
		setCondition(cr, ConditionPoolLogin, false, reason, "the login is set to ask for no right to change pools: "+fmt.Sprintf(format, args...))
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
	if !clientWritten {
		return no("ClientNotReady", waitAssignment, "the OAuthClient %s could not be written (%s)", OAuthClientName, ConditionFor(PartOAuthClient))
	}
	oauthClient := &unstructured.Unstructured{}
	oauthClient.SetGroupVersionKind(schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthClient"})
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: OAuthClientName}, oauthClient); client.IgnoreNotFound(err) != nil {
		return unreadable("the OAuthClient "+OAuthClientName, err)
	} else if err != nil || !clientPermitsPoolScope(oauthClient) {
		return no("ClientNotReady", waitAssignment, "the OAuthClient %s does not permit the role %s in every namespace", OAuthClientName, auth.PoolEditorRole)
	}
	if r.clientGood = good; good.IsZero() {
		r.clientGood = r.now()
	}
	if !hasArg(portal, alsoAcceptedArg) || (!asked && !DeploymentRolledOut(portal)) {
		return no("PortalNotReady", waitRollout, "not every replica of the portal accepts a login with it yet")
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
		bound, err := r.boundToPoolRole(ctx)
		if err != nil {
			return unreadable("the ClusterRoleBindings", err)
		}
		if len(bound) > 0 {
			return no("RoleBound", 0, "the ClusterRole %s must be bound to nobody. %s", auth.PoolEditorRole, boundText(bound))
		}
		// Last, as it only takes time: what somebody must do is said before.
		if left := r.clientSettle() - r.now().Sub(r.clientGood); left > 0 {
			return no("ClientSettling", min(max(left, time.Second), waitAssignment), "the OAuthClient %s must first be found right for %s without a failure; each failure and each start of the operator begins that time again", OAuthClientName, r.clientSettle())
		}
		if !DeploymentRolledOut(proxy) {
			return no("ProxyRollingOut", waitRollout, "the proxy still rolls out with what it asked before")
		}
	}
	if asked && DeploymentRolledOut(proxy) {
		poolScopeAsked(cr)
	} else {
		setCondition(cr, ConditionPoolLogin, false, "RollingOut", "the login is set to ask for the right to change pools, once the proxy has rolled out")
	}
	return true, 0, nil
}

// poolScopeAsked: the proxy that asks for the scope has rolled out.
func poolScopeAsked(cr *v1alpha1.OpenGPUaaS) {
	setCondition(cr, ConditionPoolLogin, true, "Asked", "the login asks for the right to change pools, which a cluster administrator uses in the portal")
}

// alsoAcceptedArg is the argument with which the portal accepts the scopes with
// the pool scope too.
const alsoAcceptedArg = "--also-accepted-token-scopes=" + auth.PoolScopes

func hasArg(d *appsv1.Deployment, arg string) bool {
	return slices.ContainsFunc(d.Spec.Template.Spec.Containers, func(c corev1.Container) bool { return slices.Contains(c.Args, arg) })
}

// proxyFirst puts the proxy before the others. A login that no longer asks for
// the scope must not wait for a portal that cannot be written.
func proxyFirst(objs []*unstructured.Unstructured) []*unstructured.Unstructured {
	isProxy := func(u *unstructured.Unstructured) bool { return u.GetName() == ProxyDeployment }
	return slices.Concat(slices.DeleteFunc(slices.Clone(objs), func(u *unstructured.Unstructured) bool { return !isProxy(u) }), slices.DeleteFunc(slices.Clone(objs), isProxy))
}

// clientPermitsPoolScope tells whether an OAuthClient permits the scope of the
// role as the proxy asks for it: for every namespace, in one restriction.
func clientPermitsPoolScope(oauthClient *unstructured.Unstructured) bool {
	restrictions, _, _ := unstructured.NestedSlice(oauthClient.Object, "scopeRestrictions")
	return slices.ContainsFunc(restrictions, func(item any) bool {
		m, _ := item.(map[string]any)
		roles, _, _ := unstructured.NestedStringSlice(m, "clusterRole", "roleNames")
		namespaces, _, _ := unstructured.NestedStringSlice(m, "clusterRole", "namespaces")
		return slices.Contains(roles, auth.PoolEditorRole) && slices.Contains(namespaces, "*")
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
