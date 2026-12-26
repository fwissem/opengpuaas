package operator

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	celconfig "k8s.io/apiserver/pkg/apis/cel"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

const (
	editorKey        = vap + "/" + PoolEditorGuardPolicy
	editorBindingKey = vapBinding + "/" + PoolEditorGuardPolicy
)

// TestPoolEditorRole pins the role that limits a portal token: no get, no
// update, no status, no deletecollection. No role of the application gives it,
// and nothing that is rendered binds it.
func TestPoolEditorRole(t *testing.T) {
	t.Parallel()
	role := PoolEditorRole()
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{"opengpuaas.io"}, Resources: []string{"gpupoolclasses"}, Verbs: []string{"list", "create", "patch", "delete"}},
		{APIGroups: []string{"opengpuaas.io"}, Resources: []string{"gpupoolclasses/admin"}, Verbs: []string{"administer"}},
	}
	if role.Kind != "ClusterRole" || role.APIVersion != "rbac.authorization.k8s.io/v1" || role.Name != "opengpuaas-pool-editor" ||
		role.AggregationRule != nil || !reflect.DeepEqual(role.Rules, want) {
		t.Errorf("%+v, want rules %+v", role, want)
	}
	for key := range role.Labels {
		if strings.HasPrefix(key, "rbac.authorization.k8s.io/") {
			t.Errorf("the label %s would add the rights to another role", key)
		}
	}
	r, err := Render(FromSpec(customSpec(), Images{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, objs := range r {
		for _, u := range objs {
			if ref, _, _ := unstructured.NestedString(u.Object, "roleRef", "name"); ref == auth.PoolEditorRole || u.GetName() == auth.PoolEditorRole {
				t.Errorf("%s %s: the application must neither bind nor write the role", u.GetKind(), u.GetName())
			}
		}
	}
}

func crb(role string, subjects ...string) map[string]any {
	b := map[string]any{"metadata": map[string]any{"name": "b"}, "roleRef": map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": role}}
	if subjects != nil {
		list := []any{}
		for _, s := range subjects {
			kind, name, _ := strings.Cut(s, ":")
			list = append(list, map[string]any{"kind": kind, "name": name})
		}
		b["subjects"] = list
	}
	return b
}

// TestPoolEditorGuardJudges: which bindings are refused. What the API server
// adds is tested in internal/controller/operatorenvtest.
func TestPoolEditorGuardJudges(t *testing.T) {
	t.Parallel()
	const ours, other = auth.PoolEditorRole, "edit"
	guard := PoolEditorBindingGuard()
	judge := newPolicyJudge(t, guard[0])
	validations, _, _ := unstructured.NestedSlice(guard[0].Object, "spec", "validations")
	message := validations[0].(map[string]any)["message"].(string)
	many := make([]string, 1000)
	for i := range many {
		many[i] = fmt.Sprintf("User:somebody-with-a-long-name-%d", i)
	}
	noKind := crb(ours, "User:a")
	noKind["roleRef"].(map[string]any)["kind"] = "Other"
	for _, tt := range []struct {
		name     string
		old, new map[string]any
		refused  bool
	}{
		{"another role", nil, crb(other, "User:a"), false},
		{"another role, no subject", nil, crb(other), false},
		{"another role, changed", crb(other, "User:a"), crb(other, "User:a", "User:b"), false},
		{"another role, first subject", crb(other), crb(other, "User:b"), false},
		{"another role, 1000 subjects", crb(other, many...), crb(other, append(slices.Clone(many), "User:b")...), false},
		{"another role with a name like it", nil, crb(ours+"-2", "User:a"), false},
		{"another kind of role", nil, noKind, false},
		{"a person", nil, crb(ours, "User:a"), true},
		{"a group", nil, crb(ours, "Group:g"), true},
		{"a service account", nil, crb(ours, "ServiceAccount:s"), true},
		{"no subject", nil, crb(ours), true},
		{"empty subjects", nil, crb(ours, []string{}...), true},
		{"one added", crb(ours, "User:a"), crb(ours, "User:a", "User:b"), true},
		{"the first added", crb(ours), crb(ours, "User:b"), true},
		{"one for another", crb(ours, "User:a"), crb(ours, "User:b"), true},
		{"the same name as a group", crb(ours, "User:a"), crb(ours, "Group:a"), true},
		{"one taken out", crb(ours, "User:a", "User:b"), crb(ours, "User:b"), false},
		{"all taken out", crb(ours, "User:a"), crb(ours), false},
		{"nothing changed", crb(ours, "User:a"), crb(ours, "User:a"), false},
		{"nothing changed, no subject", crb(ours), crb(ours), false},
		{"one of 1000 taken out", crb(ours, many...), crb(ours, many[1:]...), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := map[string]any{"object": tt.new, "request": map[string]any{"operation": "CREATE"}}
			if tt.old != nil {
				in["oldObject"], in["request"] = tt.old, map[string]any{"operation": "UPDATE"}
			}
			// The message alone: with Ignore, one that cannot be evaluated passes.
			var want []string
			if tt.refused {
				want = []string{message}
			}
			got := judge.judge(in)
			if !slices.Equal(got.refusals, want) {
				t.Errorf("refusals %q, want %q", got.refusals, want)
			}
			if got.total > celconfig.PerCallLimit {
				t.Errorf("cost %d, the API server stops at %d", got.total, celconfig.PerCallLimit)
			}
		})
	}
}

// TestPoolEditorGuardShape: what it reaches, and that nothing outside the
// validation decides for whom it is meant. With the role in a match condition a
// guard without that condition would refuse every binding of the cluster, and
// with failurePolicy Fail so would one that cannot be evaluated.
func TestPoolEditorGuardShape(t *testing.T) {
	t.Parallel()
	guard := PoolEditorBindingGuard()
	if len(guard) != 2 || guard[0].GetKind() != vap || guard[1].GetKind() != vapBinding {
		t.Fatalf("%v, want the policy and then its binding", guard)
	}
	spec := guard[0].Object["spec"].(map[string]any)
	for key := range spec {
		if !slices.Contains([]string{"failurePolicy", "matchConstraints", "validations"}, key) {
			t.Errorf("spec.%s is set", key)
		}
	}
	if spec["failurePolicy"] != "Ignore" {
		t.Errorf("failurePolicy %v: an evaluation that fails would refuse the bindings of other products", spec["failurePolicy"])
	}
	want := map[string]any{"matchPolicy": "Equivalent", "resourceRules": []any{map[string]any{
		"apiGroups": []any{"rbac.authorization.k8s.io"}, "apiVersions": []any{"v1"}, "operations": []any{"CREATE", "UPDATE"}, "resources": []any{"clusterrolebindings"}}}}
	if !reflect.DeepEqual(spec["matchConstraints"], want) {
		t.Errorf("matches %v, want %v", spec["matchConstraints"], want)
	}
	if got, want := guard[1].Object["spec"], (map[string]any{"policyName": PoolEditorGuardPolicy, "validationActions": []any{"Deny"}}); !reflect.DeepEqual(got, want) {
		t.Errorf("binding %v, want %v", got, want)
	}
}

// TestPoolEditorGuardKept: made at a look with no pool at all, left alone when
// in place, and put back in one write each, on the version read, whatever was
// done to it.
func TestPoolEditorGuardKept(t *testing.T) {
	t.Parallel()
	g := newPoolRig(t)
	wantGuard := func(when string) {
		t.Helper()
		for i, key := range []string{editorKey, editorBindingKey} {
			want := PoolEditorBindingGuard()[i]
			live := g.objs[key]
			if live == nil {
				t.Fatalf("%s: no %s", when, key)
			}
			if !reflect.DeepEqual(live.Object["spec"], want.Object["spec"]) || !reflect.DeepEqual(live.GetLabels(), want.GetLabels()) {
				t.Errorf("%s: %s is %v", when, key, live.Object)
			}
		}
	}
	wantGuard("the first looks")
	g.look()
	if i := slices.IndexFunc(g.writes, func(w string) bool { return strings.HasSuffix(w, PoolEditorGuardPolicy) }); i >= 0 {
		t.Errorf("in place, and written: %q", g.writes[i])
	}
	for _, tt := range []struct {
		name, key string
		change    func(spec map[string]any)
	}{
		{"a match condition", editorKey, func(s map[string]any) {
			s["matchConditions"] = []any{map[string]any{"name": "none", "expression": "false"}}
		}},
		{"a paramKind", editorKey, func(s map[string]any) { s["paramKind"] = map[string]any{"apiVersion": "v1", "kind": "Nothing"} }},
		{"Fail", editorKey, func(s map[string]any) { s["failurePolicy"] = "Fail" }},
		{"another rule", editorKey, func(s map[string]any) { s["validations"] = []any{map[string]any{"expression": "false"}} }},
		{"a selector", editorKey, func(s map[string]any) {
			s["matchConstraints"].(map[string]any)["objectSelector"] = map[string]any{"matchLabels": map[string]any{"a": "b"}}
		}},
		{"an exception", editorKey, func(s map[string]any) {
			s["matchConstraints"].(map[string]any)["excludeResourceRules"] = []any{map[string]any{"resources": []any{"*"}}}
		}},
		{"only a warning", editorBindingKey, func(s map[string]any) { s["validationActions"] = []any{"Warn"} }},
		{"a variable", editorKey, func(s map[string]any) {
			s["variables"] = []any{map[string]any{"name": "a", "expression": "1"}}
		}},
		{"an audit annotation", editorKey, func(s map[string]any) {
			s["auditAnnotations"] = []any{map[string]any{"key": "a", "valueExpression": "string(object.nothing)"}}
		}},
		{"another message", editorKey, func(s map[string]any) {
			s["validations"].([]any)[0].(map[string]any)["messageExpression"] = `"no"`
		}},
		{"some names only", editorKey, func(s map[string]any) {
			s["matchConstraints"].(map[string]any)["resourceRules"].([]any)[0].(map[string]any)["resourceNames"] = []any{"a"}
		}},
		{"namespaced ones only", editorKey, func(s map[string]any) {
			s["matchConstraints"].(map[string]any)["resourceRules"].([]any)[0].(map[string]any)["scope"] = "Namespaced"
		}},
		{"a field of a later Kubernetes", editorKey, func(s map[string]any) { s["later"] = "x" }},
		{"a paramRef", editorBindingKey, func(s map[string]any) { s["paramRef"] = map[string]any{"name": "x"} }},
		{"match resources", editorBindingKey, func(s map[string]any) {
			s["matchResources"] = map[string]any{"objectSelector": map[string]any{"matchLabels": map[string]any{"a": "b"}}}
		}},
	} {
		g.changeSpec(tt.key, tt.change)
		g.writes = nil
		g.look()
		wantGuard(tt.name)
		if w := slices.DeleteFunc(slices.Clone(g.writes), func(w string) bool { return !strings.HasSuffix(w, PoolEditorGuardPolicy) }); !slices.Equal(w, []string{"patch " + tt.key}) {
			t.Errorf("%s: written %q, want one patch", tt.name, w)
		}
	}
	delete(g.objs, editorKey)
	delete(g.objs, editorBindingKey)
	g.look()
	wantGuard("deleted")

	// What the API server fills in is no change.
	g.changeSpec(editorKey, func(s map[string]any) {
		m := s["matchConstraints"].(map[string]any)
		m["namespaceSelector"], m["objectSelector"] = map[string]any{}, map[string]any{}
		m["resourceRules"].([]any)[0].(map[string]any)["scope"] = "*"
	})
	g.writes = nil
	g.look()
	if i := slices.IndexFunc(g.writes, func(w string) bool { return strings.HasSuffix(w, PoolEditorGuardPolicy) }); i >= 0 {
		t.Errorf("only defaults, and written: %q", g.writes[i])
	}

	// A guard that cannot be kept is said, and holds back no pool.
	g.add("a", cardA)
	g.before = func(r string) error {
		if r == "get "+editorKey {
			return apierrors.NewServiceUnavailable("injected")
		}
		return nil
	}
	g.fails("the guard cannot be read")
	g.want("the guard cannot be read", "a", true, ReasonPoolAccepted)
}

// loginRig is an install whose OAuth client lists the role, the role there and
// the guard in place, type-checked and seen long enough.
type loginRig struct {
	*poolRig
	cr v1alpha1.OpenGPUaaS
	// asking: the live proxy asks for the scope.
	asking bool
	// clientFails: the OAuth client could not be written in the pass.
	clientFails bool
}

func newLoginRig(t *testing.T) *loginRig {
	t.Helper()
	g := &loginRig{poolRig: newPoolRig(t)}
	g.put(PoolEditorRole())
	g.client(auth.LabelerRole, auth.PoolEditorRole)
	g.proxy(proxyScope(false))
	g.portal(true, true)
	g.checked()
	g.look() // seen in force for the first time
	g.wantAsk("the client is seen for the first time", false, "GuardSettling")
	g.later(DefaultClientSettle)
	return g
}

// checked is the API server's type check of the guard, without a warning.
func (g *loginRig) checked(warnings ...any) {
	u := g.objs[editorKey].DeepCopy()
	u.Object["status"] = map[string]any{"observedGeneration": u.GetGeneration(), "typeChecking": map[string]any{"expressionWarnings": warnings}}
	g.store(editorKey, u)
}

func (g *loginRig) client(roles ...any) {
	u := &unstructured.Unstructured{Object: map[string]any{"scopeRestrictions": []any{
		map[string]any{"literals": []any{"user:info"}},
		map[string]any{"clusterRole": map[string]any{"roleNames": roles, "namespaces": []any{"*"}}},
	}}}
	u.SetKind("OAuthClient")
	u.SetName(OAuthClientName)
	g.store("OAuthClient/"+OAuthClientName, u)
}

// portal is the live portal: whether it accepts the second set, and whether
// all its replicas are of that kind.
func (g *loginRig) portal(accepts, rolledOut bool) {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: PortalDeployment, Namespace: "opengpuaas"}}
	c := corev1.Container{Name: "portal", Args: []string{"--listen=:8443"}}
	if accepts {
		c.Args = append(c.Args, "--also-accepted-token-scopes="+auth.PoolScopes)
	}
	d.Spec.Template.Spec.Containers = []corev1.Container{c}
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: 99, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if !rolledOut {
		d.Status.Replicas = 2 // one of them is an old one
	}
	g.put(d)
}

// restricted is a client that allows the scope of the role in one namespace.
func (g *loginRig) restricted() {
	g.client(auth.LabelerRole)
	key := "OAuthClient/" + OAuthClientName
	u := g.objs[key].DeepCopy()
	u.Object["scopeRestrictions"] = append(u.Object["scopeRestrictions"].([]any),
		map[string]any{"clusterRole": map[string]any{"roleNames": []any{auth.PoolEditorRole}, "namespaces": []any{"team-a"}}})
	g.store(key, u)
}

func (g *loginRig) proxy(scope string) {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: ProxyDeployment, Namespace: "opengpuaas"}}
	d.Spec.Template.Spec.Containers = []corev1.Container{{Name: "proxy", Args: []string{"--provider=openshift", "--scope=" + scope}}}
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: 99, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	g.asking = scope == proxyScope(true)
	g.put(d)
}

func (g *loginRig) bind(name, role string) {
	g.put(&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", Name: role}})
}

// wantAsk is one decision; the proxy then has the scope it says.
func (g *loginRig) wantAsk(when string, want bool, reason string, says ...string) time.Duration {
	g.t.Helper()
	if want && !g.asking {
		// The setting comes first, and is not called done before the roll-out.
		if ask, _, err := g.r.askPoolScope(g.t.Context(), &g.cr, "opengpuaas", true); err != nil || !ask {
			g.t.Fatalf("%s: ask %v, %v", when, ask, err)
		}
		if c := meta.FindStatusCondition(g.cr.Status.Conditions, ConditionPoolLogin); c.Status != metav1.ConditionFalse || c.Reason != "RollingOut" {
			g.t.Errorf("%s: before the roll-out: %+v", when, c)
		}
		g.proxy(proxyScope(true))
	}
	ask, again, err := g.r.askPoolScope(g.t.Context(), &g.cr, "opengpuaas", !g.clientFails)
	if err != nil {
		g.t.Fatalf("%s: %v", when, err)
	}
	c := meta.FindStatusCondition(g.cr.Status.Conditions, ConditionPoolLogin)
	if c == nil {
		g.t.Fatalf("%s: no condition", when)
	}
	if ask != want || (c.Status == metav1.ConditionTrue) != want || c.Reason != reason {
		g.t.Errorf("%s: ask %v, condition %+v, want %v, %s", when, ask, c, want, reason)
	}
	for _, s := range says {
		if !strings.Contains(c.Message, s) {
			g.t.Errorf("%s: %q does not say %q", when, c.Message, s)
		}
	}
	g.proxy(proxyScope(ask))
	return again
}

func TestLoginAsksForPoolScope(t *testing.T) {
	t.Parallel()
	g := newLoginRig(t)
	g.bind("somebody", "edit")
	g.wantAsk("everything in place", true, "Asked")

	// Once asked for, neither the guard nor a later binding takes it back.
	delete(g.objs, editorKey)
	g.bind("late", auth.PoolEditorRole)
	g.r.guardSeen = guardSight{} // also after a restart
	g.wantAsk("later", true, "Asked")

	// The role does, and it then comes back as for the first time.
	delete(g.objs, "ClusterRole/"+auth.PoolEditorRole)
	g.wantAsk("the role is gone", false, "RoleMissing", auth.PoolEditorRole)
	g.put(PoolEditorRole())
	g.wantAsk("the role is back, the guard is not", false, "GuardNotInForce", PoolEditorGuardPolicy)
	g.look()
	g.checked()
	if again := g.wantAsk("the guard is new", false, "GuardSettling"); again <= 0 || again > DefaultFenceSettle {
		t.Errorf("again in %s", again)
	}
	g.later(DefaultFenceSettle)
	g.wantAsk("the role is bound", false, "RoleBound", "late", "oc delete clusterrolebinding")
	delete(g.objs, "ClusterRoleBinding/late")
	g.wantAsk("the binding is deleted", false, "ClientSettling")
	g.later(DefaultClientSettle)
	g.wantAsk("a while later", true, "Asked")
}

// TestLoginDoesNotSwing: a client that fails now and then takes the scope back
// once. It returns only after the proxy has rolled out without it and the client
// was good for the whole DefaultClientSettle. Each roll-out is a generation.
func TestLoginDoesNotSwing(t *testing.T) {
	t.Parallel()
	const key = "Deployment/" + ProxyDeployment
	g := newLoginRig(t)
	rolling := false
	pass := func(when string, clientOK, want bool, reason string) time.Duration {
		t.Helper()
		ask, again, err := g.r.askPoolScope(t.Context(), &g.cr, "opengpuaas", clientOK)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if c := meta.FindStatusCondition(g.cr.Status.Conditions, ConditionPoolLogin); ask != want || c.Reason != reason {
			t.Errorf("%s: ask %v, %s: %s, want %v, %s", when, ask, c.Reason, c.Message, want, reason)
		}
		if ask != g.asking {
			g.proxy(proxyScope(ask))
		}
		u := g.objs[key].DeepCopy()
		observed := u.GetGeneration()
		if rolling {
			observed--
		}
		if err := unstructured.SetNestedField(u.Object, observed, "status", "observedGeneration"); err != nil {
			t.Fatal(err)
		}
		g.store(key, u)
		return again
	}
	generation := func() int64 { return g.objs[key].GetGeneration() }

	pass("the first time", true, true, "RollingOut")
	pass("rolled out", true, true, "Asked")
	first := generation()

	rolling = true
	pass("the client fails", false, false, "ClientNotReady")
	for range 5 {
		g.later(DefaultClientSettle)
		pass("good again, the proxy rolls out", true, false, "ClientSettling")
		pass("fails again", false, false, "ClientNotReady")
	}
	pass("good", true, false, "ClientSettling")
	g.later(DefaultClientSettle)
	if again := pass("long enough, the proxy still rolls out", true, false, "ProxyRollingOut"); again != waitRollout {
		t.Errorf("again in %s", again)
	}
	rolling = false
	pass("fails with the proxy rolled out", false, false, "ClientNotReady")
	for range 5 {
		pass("good for the first time", true, false, "ClientSettling")
		g.later(DefaultClientSettle - time.Second)
		if again := pass("a second is missing", true, false, "ClientSettling"); again != time.Second {
			t.Errorf("again in %s", again)
		}
		pass("fails", false, false, "ClientNotReady")
		g.later(time.Second)
	}
	if again := pass("good for the first time", true, false, "ClientSettling"); again != waitAssignment {
		t.Errorf("again in %s, want looks in between", again)
	}
	g.later(DefaultClientSettle - time.Second)
	g.r.clientGood = time.Time{} // a restart
	pass("after a restart", true, false, "ClientSettling")
	g.later(time.Second)
	pass("the time before the restart does not count", true, false, "ClientSettling")
	if got := generation(); got != first+1 {
		t.Errorf("generations %d and %d, want one roll-out back", first, got)
	}
	g.later(DefaultClientSettle)
	pass("good for long enough", true, true, "RollingOut")
	pass("rolled out", true, true, "Asked")
	if got := generation(); got != first+2 {
		t.Errorf("generations %d and %d, want one roll-out back and one forth", first, got)
	}
}

// TestClientFailureStartsTheTimeAgain: whatever else fails in the same pass, and
// wherever the pass ends, the time before it does not count.
func TestClientFailureStartsTheTimeAgain(t *testing.T) {
	t.Parallel()
	const role, oauthClient = "get ClusterRole/" + auth.PoolEditorRole, "get OAuthClient/" + OAuthClientName
	ask := func(g *loginRig, clientOK bool) (bool, string) {
		ask, _, err := g.r.askPoolScope(g.t.Context(), &g.cr, "opengpuaas", clientOK)
		if err != nil {
			return ask, "error"
		}
		return ask, meta.FindStatusCondition(g.cr.Status.Conditions, ConditionPoolLogin).Reason
	}
	look := func(clientOK bool, unreadable string) func(*loginRig) {
		return func(g *loginRig) {
			g.before = func(r string) error {
				if r == unreadable {
					return apierrors.NewServiceUnavailable("injected")
				}
				return nil
			}
			if got, reason := ask(g, clientOK); got {
				g.t.Errorf("asked for: %s", reason)
			}
			g.before = nil
		}
	}
	for name, failure := range map[string]func(*loginRig){
		"client not written":                       look(false, ""),
		"client not written, proxy unreadable":     look(false, "get Deployment/"+ProxyDeployment),
		"client not written, portal unreadable":    look(false, "get Deployment/"+PortalDeployment),
		"client not written, role unreadable":      look(false, role),
		"role unreadable":                          look(true, role),
		"client unreadable":                        look(true, oauthClient),
		"the Route is not admitted":                func(g *loginRig) { g.r.withdrawRedirect(g.t.Context(), &g.cr, Rendered{}, "opengpuaas") },
		"the install is removed, whatever is left": func(g *loginRig) { _, _ = g.r.uninstall(g.t.Context(), &g.cr) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLoginRig(t)
			g.later(-time.Minute) // the client was right for all but a minute
			failure(g)
			g.later(time.Minute)
			if got, reason := ask(g, true); got || reason != "ClientSettling" {
				t.Errorf("at the old deadline: ask %v, %s", got, reason)
			}
			g.later(DefaultClientSettle - time.Second)
			if got, reason := ask(g, true); got || reason != "ClientSettling" {
				t.Errorf("a second early: ask %v, %s", got, reason)
			}
			g.later(time.Second)
			if got, reason := ask(g, true); !got {
				t.Errorf("at the new deadline: %s", reason)
			}
		})
	}
	// A guard that is away says nothing about the client, and has its own time.
	g := newLoginRig(t)
	guard := g.objs[editorBindingKey]
	delete(g.objs, editorBindingKey)
	if got, reason := ask(g, true); got || reason != "GuardNotInForce" {
		t.Errorf("no guard: ask %v, %s", got, reason)
	}
	g.objs[editorBindingKey] = guard
	if got, reason := ask(g, true); got || reason != "GuardSettling" {
		t.Errorf("the guard is back: ask %v, %s", got, reason)
	}
	g.later(DefaultFenceSettle)
	if got, reason := ask(g, true); !got {
		t.Errorf("the guard settled: %s", reason)
	}
}

// TestBindingsTextFits: a condition longer than its limit would make the API
// server refuse the whole status, and a command must not look complete when
// names are missing.
func TestBindingsTextFits(t *testing.T) {
	t.Parallel()
	const all = 5000
	g := newLoginRig(t)
	g.bind("aaa-"+strings.Repeat("x", 40000), auth.PoolEditorRole) // names have no limit of their own
	for i := range all - 1 {
		g.bind(fmt.Sprintf("bound-%04d-end", i), auth.PoolEditorRole)
	}
	g.r.reportPoolRole(t.Context(), &g.cr)
	g.wantAsk("bound", false, "RoleBound")
	for _, typ := range []string{ConditionPoolRoleUnbound, ConditionPoolLogin} {
		msg := meta.FindStatusCondition(g.cr.Status.Conditions, typ).Message
		named := len(regexp.MustCompile(`\bbound-[0-9]{4}-end\b`).FindAllString(msg, -1))
		if len(msg) > 8000 || named < 100 || strings.Count(msg, "bound-") != named || strings.Contains(msg, "xx") {
			t.Errorf("%s: %d bytes, %d whole names, %d begun", typ, len(msg), named, strings.Count(msg, "bound-"))
		}
		for _, says := range []string{fmt.Sprintf("%d ClusterRoleBinding", all), fmt.Sprintf("and %d more", all-named), "oc get clusterrolebindings"} {
			if !strings.Contains(msg, says) {
				t.Errorf("%s does not say %q", typ, says)
			}
		}
		if strings.Contains(msg, "oc delete") {
			t.Errorf("%s gives a command that leaves some out", typ)
		}
	}
}

// TestLoginNeedsEachPart: what is missing, changed or unreadable is not asked
// for the first time.
func TestLoginNeedsEachPart(t *testing.T) {
	t.Parallel()
	const unread = "Unreadable"
	fail := func(request string) func(*loginRig) {
		return func(g *loginRig) {
			g.before = func(r string) error {
				if r == request {
					return apierrors.NewServiceUnavailable("injected")
				}
				return nil
			}
		}
	}
	for _, tt := range []struct {
		name, reason string
		change       func(*loginRig)
	}{
		{"no role", "RoleMissing", func(g *loginRig) { delete(g.objs, "ClusterRole/"+auth.PoolEditorRole) }},
		{"role unreadable", unread, fail("get ClusterRole/" + auth.PoolEditorRole)},
		{"no client", "ClientNotReady", func(g *loginRig) { delete(g.objs, "OAuthClient/"+OAuthClientName) }},
		{"client without the role", "ClientNotReady", func(g *loginRig) { g.client(auth.LabelerRole) }},
		{"client allows the role in one namespace only", "ClientNotReady", (*loginRig).restricted},
		{"no portal yet", "PortalNotReady", func(g *loginRig) { delete(g.objs, "Deployment/"+PortalDeployment) }},
		{"a portal that does not accept it", "PortalNotReady", func(g *loginRig) { g.portal(false, true) }},
		{"an old replica of the portal left", "PortalNotReady", func(g *loginRig) { g.portal(true, false) }},
		{"client not written", "ClientNotReady", func(g *loginRig) { g.clientFails = true }},
		{"client unreadable", unread, fail("get OAuthClient/" + OAuthClientName)},
		{"no policy", "GuardNotInForce", func(g *loginRig) { delete(g.objs, editorKey) }},
		{"no binding", "GuardNotInForce", func(g *loginRig) { delete(g.objs, editorBindingKey) }},
		{"policy changed", "GuardNotInForce", func(g *loginRig) {
			g.changeSpec(editorKey, func(s map[string]any) {
				s["matchConditions"] = []any{map[string]any{"name": "a", "expression": "false"}}
			})
			g.checked()
		}},
		{"only warns", "GuardNotInForce", func(g *loginRig) {
			g.changeSpec(editorBindingKey, func(s map[string]any) { s["validationActions"] = []any{"Warn"} })
		}},
		{"not type-checked", "GuardNotInForce", func(g *loginRig) {
			u := g.objs[editorKey].DeepCopy()
			delete(u.Object, "status")
			g.store(editorKey, u)
		}},
		{"type check warns", "GuardNotInForce", func(g *loginRig) {
			g.checked(map[string]any{"fieldRef": "spec.validations[0].expression", "warning": "undefined field"})
		}},
		{"made again meanwhile", "GuardSettling", func(g *loginRig) {
			u := g.objs[editorKey].DeepCopy()
			u.SetUID("another")
			g.store(editorKey, u)
		}},
		{"loosened and put back meanwhile", "GuardSettling", func(g *loginRig) {
			g.changeSpec(editorBindingKey, func(s map[string]any) { s["validationActions"] = []any{"Warn"} })
			g.changeSpec(editorBindingKey, func(s map[string]any) { s["validationActions"] = []any{"Deny"} })
		}},
		{"never seen before", "GuardSettling", func(g *loginRig) { g.r.guardSeen = guardSight{} }},
		{"policy unreadable", unread, fail("get " + editorKey)},
		{"binding unreadable", unread, fail("get " + editorBindingKey)},
		{"bound", "RoleBound", func(g *loginRig) { g.bind("mistake", auth.PoolEditorRole) }},
		{"bindings unreadable", unread, fail("list ClusterRoleBinding")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := newLoginRig(t)
			tt.change(g)
			g.wantAsk(tt.name, false, tt.reason)
		})
	}
	// While it is asked for, only the role and the client count.
	for _, request := range []string{"get ClusterRole/" + auth.PoolEditorRole, "get OAuthClient/" + OAuthClientName} {
		g := newLoginRig(t)
		g.wantAsk("in place", true, "Asked")
		fail(request)(g)
		g.wantAsk(request, false, unread)
	}
	// Nor does it stay with a client or a portal that would refuse it; a
	// portal that rolls out from one that accepts it to another is none.
	for name, change := range map[string]func(*loginRig){
		"ClientNotReady": func(g *loginRig) { g.restricted(); g.clientFails = true },
		"PortalNotReady": func(g *loginRig) { g.portal(false, true) },
	} {
		g := newLoginRig(t)
		g.wantAsk("in place", true, "Asked")
		change(g)
		g.wantAsk(name, false, name)
	}
	g := newLoginRig(t)
	g.wantAsk("in place", true, "Asked")
	g.portal(true, false)
	g.wantAsk("the portal rolls out", true, "Asked")
	// Whether it is asked for already is never guessed.
	g = newLoginRig(t)
	fail("get Deployment/" + ProxyDeployment)(g)
	if _, _, err := g.r.askPoolScope(t.Context(), &g.cr, "opengpuaas", true); err == nil {
		t.Error("the proxy cannot be read, and no error")
	}
}

// TestPoolRoleBindingsReported: at any pass, and at the look that repairs the
// guard, a binding of the role is named; a list that cannot be read is not
// called clean; no binding is written.
func TestPoolRoleBindingsReported(t *testing.T) {
	t.Parallel()
	g := newLoginRig(t)
	want := func(when string, cr *v1alpha1.OpenGPUaaS, status metav1.ConditionStatus, reason, says string) {
		t.Helper()
		c := meta.FindStatusCondition(cr.Status.Conditions, ConditionPoolRoleUnbound)
		if c == nil || c.Status != status || c.Reason != reason || !strings.Contains(c.Message, says) {
			t.Errorf("%s: %+v, want %s, %s, %q", when, c, status, reason, says)
		}
	}
	live := func() *v1alpha1.OpenGPUaaS {
		t.Helper()
		cr, err := g.r.installObject(t.Context())
		if err != nil || cr == nil {
			t.Fatal(cr, err)
		}
		return cr
	}
	g.r.reportPoolRole(t.Context(), &g.cr)
	want("nobody", &g.cr, metav1.ConditionTrue, "Unbound", auth.PoolEditorRole)

	delete(g.objs, "ClusterRole/"+auth.PoolEditorRole) // a binding outlives it
	g.bind("late", auth.PoolEditorRole)
	g.look()
	want("the guard was in place", live(), metav1.ConditionTrue, "Unbound", "")
	g.r.reportPoolRole(t.Context(), &g.cr)
	want("a pass", &g.cr, metav1.ConditionFalse, "RoleBound", "oc delete clusterrolebinding late")
	delete(g.objs, editorBindingKey)
	g.writes = nil
	g.look()
	want("the look that repairs the guard", live(), metav1.ConditionFalse, "RoleBound", "late")
	if i := slices.IndexFunc(g.writes, func(w string) bool { return strings.Contains(w, "ClusterRoleBinding/") }); i >= 0 {
		t.Errorf("written: %q", g.writes[i])
	}
	g.before = func(r string) error {
		if r == "list ClusterRoleBinding" {
			return apierrors.NewServiceUnavailable("injected")
		}
		return nil
	}
	g.r.reportPoolRole(t.Context(), &g.cr)
	want("unreadable", &g.cr, metav1.ConditionFalse, "Unreadable", "cannot tell")
}

// TestProxyFirst: the way back is written before a portal that may fail.
func TestProxyFirst(t *testing.T) {
	t.Parallel()
	var objs []*unstructured.Unstructured
	for _, name := range []string{ControllerDeployment, PortalDeployment, ProxyDeployment} {
		u := &unstructured.Unstructured{}
		u.SetName(name)
		objs = append(objs, u)
	}
	got := []string{}
	for _, u := range proxyFirst(objs) {
		got = append(got, u.GetName())
	}
	if want := []string{ProxyDeployment, ControllerDeployment, PortalDeployment}; !slices.Equal(got, want) || objs[0].GetName() != ControllerDeployment {
		t.Errorf("%q, want %q and the list as it was", got, want)
	}
}

// TestScopesHaveOneSource: the OAuth client, the proxy and the portal say the
// same scopes, those of internal/auth, before and after the pool scope.
func TestScopesHaveOneSource(t *testing.T) {
	t.Parallel()
	today, more := auth.ParseScopes(auth.DefaultRequiredScopes), auth.ParseScopes(auth.PoolScopes)
	if !slices.Equal(more, append(slices.Clone(today), "role:opengpuaas-pool-editor:*")) {
		t.Fatalf("scopes %q, want today's %q and the pool's", more, today)
	}
	for _, ask := range []bool{false, true} {
		s := FromSpec(customSpec(), Images{})
		s.PoolScope = ask
		r, err := Render(s)
		if err != nil {
			t.Fatal(err)
		}
		want := today
		if ask {
			want = more
		}
		if got := deploymentArg(t, r, s.Namespace, ProxyDeployment, "--scope"); got != strings.Join(want, " ") {
			t.Errorf("ask %v: the proxy asks for %q, want %q", ask, got, want)
		}
		if got := deploymentArg(t, r, s.Namespace, PortalDeployment, "--also-accepted-token-scopes"); got != auth.PoolScopes {
			t.Errorf("ask %v: the portal also accepts %q", ask, got)
		}
		client := r.Find("OAuthClient", OAuthClientName)
		if client == nil {
			t.Fatal("no OAuthClient")
		}
		var listed []string
		restrictions, _, _ := unstructured.NestedSlice(client.Object, "scopeRestrictions")
		for _, item := range restrictions {
			m := item.(map[string]any)
			literals, _, _ := unstructured.NestedStringSlice(m, "literals")
			listed = append(listed, literals...)
			roles, _, _ := unstructured.NestedStringSlice(m, "clusterRole", "roleNames")
			for _, role := range roles {
				listed = append(listed, "role:"+role+":*")
			}
		}
		if !slices.Equal(listed, more) || !clientPermitsPoolScope(client) {
			t.Errorf("ask %v: the client allows %q, want %q", ask, listed, more)
		}
	}
}

func deploymentArg(t *testing.T, r Rendered, ns, name, flag string) string {
	t.Helper()
	for _, u := range r[PartDeployments] {
		if u.GetName() != name || u.GetNamespace() != ns {
			continue
		}
		containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "template", "spec", "containers")
		args, _, _ := unstructured.NestedStringSlice(containers[0].(map[string]any), "args")
		if i := argIndex(args, flag); i >= 0 {
			return strings.TrimPrefix(args[i], flag+"=")
		}
		t.Fatalf("%s has no %s", name, flag)
	}
	t.Fatalf("no Deployment %s", name)
	return ""
}
