package operatorenvtest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/operator"
)

const poolEditorDenial = "is bound to nobody"

func guardObjects() (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	name := metav1.ObjectMeta{Name: operator.PoolEditorGuardPolicy}
	return &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: name}, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: name}
}

func bindingOf(name, role string, subjects ...rbacv1.Subject) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role}, Subjects: subjects}
}

func person(name string) rbacv1.Subject {
	return rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}
}

// losePoolGuard takes the guard away until the API server no longer refuses.
func losePoolGuard(t *testing.T) {
	t.Helper()
	policy, binding := guardObjects()
	for _, o := range []client.Object{binding, policy} {
		if err := client.IgnoreNotFound(admin.Delete(ctx, o)); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "the guard of the pool editor role is gone", func() error {
		return admin.Create(ctx, bindingOf("envtest-guard-probe", auth.PoolEditorRole), client.DryRunAll)
	})
}

// keepPoolGuard is the operator's own repair, with nothing but its rights.
func keepPoolGuard(t *testing.T) {
	t.Helper()
	if err := rec.KeepPoolEditorGuard(ctx); err != nil {
		t.Fatalf("the operator keeps the guard: %v", err)
	}
	eventually(t, "the guard is enforced", func() error {
		return refusedWith(admin.Create(ctx, bindingOf("envtest-guard-probe", auth.PoolEditorRole, person("a")), client.DryRunAll), poolEditorDenial)
	})
}

// otherBindings: another product makes, changes and deletes its binding.
func otherBindings(t *testing.T, when string) {
	t.Helper()
	b := bindingOf("envtest-other-product", "view", person("a"))
	if err := admin.Create(ctx, b); err != nil {
		t.Fatalf("%s: a binding of another role: %v", when, err)
	}
	b.Subjects = append(b.Subjects, person("b"))
	if err := admin.Update(ctx, b); err != nil {
		t.Errorf("%s: a subject added to it: %v", when, err)
	}
	if err := admin.Delete(ctx, b); err != nil {
		t.Errorf("%s: deleted: %v", when, err)
	}
}

// TestPoolEditorGuard: nobody can be bound to the role, however it is written.
// A binding from before the guard can only be emptied and deleted.
func TestPoolEditorGuard(t *testing.T) {
	losePoolGuard(t)
	t.Cleanup(func() { losePoolGuard(t) })
	const old = "envtest-older-than-the-guard"
	older := bindingOf(old, auth.PoolEditorRole, person("a"), person("b"))
	again := bindingOf(old+"-2", auth.PoolEditorRole, person("a"))
	for _, b := range []*rbacv1.ClusterRoleBinding{older, again} {
		if err := admin.Create(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	keepPoolGuard(t)

	for name, b := range map[string]*rbacv1.ClusterRoleBinding{
		"a person":          bindingOf("envtest-mistake", auth.PoolEditorRole, person("a")),
		"a group":           bindingOf("envtest-mistake", auth.PoolEditorRole, rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "g"}),
		"a service account": bindingOf("envtest-mistake", auth.PoolEditorRole, rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "default", Name: "s"}),
		"no subject":        bindingOf("envtest-mistake", auth.PoolEditorRole),
	} {
		if err := refusedWith(admin.Create(ctx, b.DeepCopy()), poolEditorDenial); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(b)
		if err != nil {
			t.Fatal(err)
		}
		u := &unstructured.Unstructured{Object: content}
		u.SetGroupVersionKind(rbacv1.SchemeGroupVersion.WithKind("ClusterRoleBinding"))
		unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
		if err := refusedWith(operator.NewKube(admin, admin).Apply(ctx, u), poolEditorDenial); err != nil {
			t.Errorf("%s, server-side apply: %v", name, err)
		}
	}
	// It gives no right on a kind without a namespace.
	rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "envtest-mistake"},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: auth.PoolEditorRole}, Subjects: []rbacv1.Subject{person("a")}}
	if err := admin.Create(ctx, rb, client.DryRunAll); err != nil {
		t.Errorf("a RoleBinding: %v", err)
	}
	otherBindings(t, "in force")

	patch := func(body string) error {
		return admin.Patch(ctx, bindingOf(old, ""), client.RawPatch(types.MergePatchType, []byte(body)))
	}
	subject := func(name string) string {
		return `{"kind":"User","apiGroup":"rbac.authorization.k8s.io","name":"` + name + `"}`
	}
	if err := refusedWith(patch(`{"subjects":[`+subject("a")+`,`+subject("b")+`,`+subject("c")+`]}`), poolEditorDenial); err != nil {
		t.Errorf("a subject added: %v", err)
	}
	if err := refusedWith(patch(`{"subjects":[`+subject("c")+`]}`), poolEditorDenial); err != nil {
		t.Errorf("a subject in place of another: %v", err)
	}
	for what, body := range map[string]string{"a label": `{"metadata":{"labels":{"a":"b"}}}`, "a subject taken out": `{"subjects":[` + subject("b") + `]}`} {
		if err := patch(body); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	// In the foreground the garbage collector, which envtest does not run,
	// ends the deletion with an update.
	if err := admin.Delete(ctx, older, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
		t.Errorf("delete in the foreground: %v", err)
	}
	if err := client.IgnoreNotFound(patch(`{"metadata":{"finalizers":null}}`)); err != nil {
		t.Errorf("the garbage collector's update: %v", err)
	}
	if err := admin.Delete(ctx, again); err != nil {
		t.Errorf("delete: %v", err)
	}
	for _, name := range []string{old, old + "-2"} {
		if exists(t, &rbacv1.ClusterRoleBinding{}, client.ObjectKey{Name: name}) {
			t.Errorf("%s is still there", name)
		}
	}
}

// stopAtBinding fails the write of the guard's binding: a pass that stops
// half-way.
type stopAtBinding struct{ operator.Kube }

var errHalfWay = errors.New("stopped half-way")

func (k stopAtBinding) stop(obj client.Object) error {
	if obj.GetObjectKind().GroupVersionKind().Kind == "ValidatingAdmissionPolicyBinding" {
		return errHalfWay
	}
	return nil
}

func (k stopAtBinding) Create(c context.Context, obj client.Object) error {
	if err := k.stop(obj); err != nil {
		return err
	}
	return k.Kube.Create(c, obj)
}

func (k stopAtBinding) Patch(c context.Context, obj client.Object, patch client.Patch) error {
	if err := k.stop(obj); err != nil {
		return err
	}
	return k.Kube.Patch(c, obj, patch)
}

// TestPoolEditorGuardNeverBlocksOthers: bindings of other roles pass at each
// step of a pass, after one that stopped half-way, and while the guard is as
// somebody changed it by hand; the next pass puts it back. A paramKind that
// names no kind would, with failurePolicy Fail, refuse them all.
func TestPoolEditorGuardNeverBlocksOthers(t *testing.T) {
	losePoolGuard(t)
	t.Cleanup(func() { losePoolGuard(t) })
	policy, binding := guardObjects()
	// What was changed is enforced after a moment that nothing tells, so the
	// others are tried for a while.
	others := func(when string) {
		t.Helper()
		for range 8 {
			otherBindings(t, when)
			time.Sleep(150 * time.Millisecond)
		}
	}
	halfWay := func(when string) {
		t.Helper()
		kube := rec.Kube
		rec.Kube = stopAtBinding{kube}
		err := rec.KeepPoolEditorGuard(ctx)
		rec.Kube = kube
		if !errors.Is(err, errHalfWay) {
			t.Fatalf("%s: %v", when, err)
		}
		others(when)
	}
	halfWay("the policy without its binding")
	keepPoolGuard(t)
	others("in force")

	specs := func() (admissionregistrationv1.ValidatingAdmissionPolicySpec, admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec) {
		t.Helper()
		p, b := policy.DeepCopy(), binding.DeepCopy()
		if err := errors.Join(admin.Get(ctx, client.ObjectKeyFromObject(p), p), admin.Get(ctx, client.ObjectKeyFromObject(b), b)); err != nil {
			t.Fatal(err)
		}
		return p.Spec, b.Spec
	}
	wantPolicy, wantBinding := specs()
	const noKind = `{"spec":{"paramKind":{"apiVersion":"nothing.example.com/v1","kind":"Nothing"}}}`
	for _, tt := range []struct{ name, policy, binding string }{
		{"a paramKind that names no kind", noKind, ""},
		{"that and a paramRef", noKind, `{"spec":{"paramRef":{"name":"x","parameterNotFoundAction":"Deny"}}}`},
		{"a match condition", `{"spec":{"matchConditions":[{"name":"own","expression":"true"}]}}`, ""},
		{"a match condition that fails", `{"spec":{"matchConditions":[{"name":"own","expression":"object.nothing == 1"}]}}`, ""},
		{"more kinds", `{"spec":{"matchConstraints":{"resourceRules":[{"apiGroups":["","rbac.authorization.k8s.io"],"apiVersions":["*"],"operations":["*"],"resources":["clusterrolebindings","configmaps"]}]}}}`, ""},
		{"a variable and an audit annotation that fail", `{"spec":{"variables":[{"name":"own","expression":"object.nothing"}],"auditAnnotations":[{"key":"own","valueExpression":"string(variables.own)"}]}}`, ""},
		{"only a warning", "", `{"spec":{"validationActions":["Warn"]}}`},
	} {
		if tt.policy != "" {
			if err := admin.Patch(ctx, policy.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(tt.policy))); err != nil {
				t.Fatalf("%s: %v", tt.name, err)
			}
		}
		if tt.binding != "" {
			if err := admin.Patch(ctx, binding.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(tt.binding))); err != nil {
				t.Fatalf("%s: %v", tt.name, err)
			}
		}
		others(tt.name)
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "envtest-other-kind"}}
		if err := admin.Create(ctx, cm, client.DryRunAll); err != nil {
			t.Errorf("%s: another kind: %v", tt.name, err)
		}
		if tt.binding != "" {
			halfWay(tt.name + ", half repaired")
		}
		keepPoolGuard(t)
		if p, b := specs(); !reflect.DeepEqual(p, wantPolicy) || !reflect.DeepEqual(b, wantBinding) {
			t.Errorf("%s: after the next pass\n%+v\n%+v\nwant\n%+v\n%+v", tt.name, p, b, wantPolicy, wantBinding)
		}
		others(tt.name + ", repaired")
	}
}

// failingClientKube fails the write of the OAuthClient.
type failingClientKube struct{ operator.Kube }

func (f failingClientKube) Apply(c context.Context, u *unstructured.Unstructured) error {
	if u.GetKind() == "OAuthClient" {
		return apierrors.NewServiceUnavailable("injected failure")
	}
	return f.Kube.Apply(c, u)
}

// testPoolLogin: with its own rights the operator lets the login ask for the
// right to change pools once the role is there, the guard in force and nobody
// bound to the role, and takes it back in one roll-out when the role goes.
func testPoolLogin(t *testing.T) {
	today := strings.Join(auth.ParseScopes(auth.DefaultRequiredScopes), " ")
	more := strings.Join(auth.ParseScopes(auth.PoolScopes), " ")
	proxy := func(when, scope string) int64 {
		t.Helper()
		if got := deploymentArgs(t, operator.ProxyDeployment)["--scope"]; got != scope {
			t.Fatalf("%s: the proxy asks for %q, want %q", when, got, scope)
		}
		if got := deploymentArgs(t, operator.PortalDeployment)["--also-accepted-token-scopes"]; got != auth.PoolScopes {
			t.Fatalf("%s: the portal also accepts %q", when, got)
		}
		var d appsv1.Deployment
		if err := admin.Get(ctx, client.ObjectKey{Namespace: appNS, Name: operator.ProxyDeployment}, &d); err != nil {
			t.Fatal(err)
		}
		return d.Generation
	}
	until := func(reason string) string {
		t.Helper()
		message := ""
		eventually(t, "the login: "+reason, func() error {
			reconcile(t)
			c := condition(t, operator.ConditionPoolLogin)
			if c == nil || c.Reason != reason {
				return fmt.Errorf("%+v", c)
			}
			message = c.Message
			return nil
		})
		return message
	}
	until("RoleMissing")
	first := proxy("without the role", today)

	losePoolGuard(t)
	mistake := bindingOf("envtest-made-during-the-install", auth.PoolEditorRole, person("a"))
	role := operator.PoolEditorRole()
	t.Cleanup(func() {
		_ = admin.Delete(context.Background(), mistake)
		_ = admin.Delete(context.Background(), operator.PoolEditorRole())
	})
	for _, o := range []client.Object{mistake, role} {
		if err := admin.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if msg := until("RoleBound"); !strings.Contains(msg, mistake.Name) {
		t.Errorf("the status does not name the binding: %s", msg)
	}
	if now := proxy("bound", today); now != first {
		t.Errorf("the proxy was written: generation %d, then %d", first, now)
	}
	noted := func(when string, status metav1.ConditionStatus, says string) {
		t.Helper()
		if c := condition(t, operator.ConditionPoolRoleUnbound); c == nil || c.Status != status || !strings.Contains(c.Message, says) {
			t.Errorf("%s: %+v, want %s, %q", when, c, status, says)
		}
	}
	noted("bound", metav1.ConditionFalse, mistake.Name)

	// An upgrade: the running portal does not accept the scope, and the one
	// that does rolls out slowly. The proxy waits for the last old replica.
	var old appsv1.Deployment
	if err := admin.Get(ctx, client.ObjectKey{Namespace: appNS, Name: operator.PortalDeployment}, &old); err != nil {
		t.Fatal(err)
	}
	c := &old.Spec.Template.Spec.Containers[0]
	c.Args = slices.DeleteFunc(c.Args, func(a string) bool { return strings.HasPrefix(a, "--also-accepted-token-scopes=") })
	if err := admin.Update(ctx, &old); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, mistake); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		until("PortalNotReady")
		if now := proxy("the portal rolls out", today); now != first {
			t.Errorf("the proxy was written: generation %d, then %d", first, now)
		}
	}
	noted("the binding is deleted", metav1.ConditionTrue, "")
	activate := func(when string) int64 {
		t.Helper()
		markRolledOut(t)
		until("RollingOut")
		generation := proxy(when, more)
		markRolledOut(t)
		until("Asked")
		if now := proxy(when+", later", more); now != generation {
			t.Errorf("%s: generations %d and %d", when, generation, now)
		}
		if c := condition(t, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
			t.Errorf("%s: Ready %+v", when, c)
		}
		return generation
	}
	if asked := activate("everything in place"); asked != first+1 {
		t.Errorf("generations %d and %d, want one roll-out", first, asked)
	}

	// A binding made while the guard is away is named, and takes nothing back.
	losePoolGuard(t)
	late := bindingOf(mistake.Name, auth.PoolEditorRole, person("a"))
	if err := admin.Create(ctx, late); err != nil {
		t.Fatal(err)
	}
	until("Asked")
	noted("a late binding", metav1.ConditionFalse, late.Name)
	if !exists(t, &rbacv1.ClusterRoleBinding{}, client.ObjectKeyFromObject(late)) {
		t.Error("the operator deleted the binding")
	}
	if err := admin.Delete(ctx, late); err != nil {
		t.Fatal(err)
	}
	until("Asked")
	noted("the late binding is deleted", metav1.ConditionTrue, "")

	// The client permits the role in one namespace only and cannot be repaired.
	oauthClient := unstr("oauth.openshift.io/v1", "OAuthClient")
	oauthClient.SetName(operator.OAuthClientName)
	if err := admin.Patch(ctx, oauthClient, client.RawPatch(types.MergePatchType, []byte(`{"scopeRestrictions":[{"literals":["user:info","user:check-access"]},`+
		`{"clusterRole":{"roleNames":["`+auth.LabelerRole+`"],"namespaces":["*"],"allowEscalation":false}},`+
		`{"clusterRole":{"roleNames":["`+auth.PoolEditorRole+`"],"namespaces":["team-a"],"allowEscalation":false}}]}`))); err != nil {
		t.Fatal(err)
	}
	kube, settle := rec.Kube, rec.ClientSettle
	defer func() { rec.Kube, rec.ClientSettle = kube, settle }()
	rec.Kube = failingClientKube{kube}
	until("ClientNotReady")
	fallen := proxy("the client cannot be repaired", today)
	// It fails now and then: one roll-out back, and none forth before that one
	// is done and the client was right for long enough.
	for range 3 {
		rec.Kube = kube
		until("ProxyRollingOut")
		rec.Kube = failingClientKube{kube}
		until("ClientNotReady")
	}
	rec.Kube, rec.ClientSettle = kube, time.Hour
	markRolledOut(t)
	until("ClientSettling")
	if now := proxy("the client fails now and then", today); now != fallen {
		t.Errorf("generations %d and %d, want one roll-out back", fallen, now)
	}
	rec.ClientSettle = settle
	asked := activate("the client is repaired")
	if asked != fallen+1 {
		t.Errorf("generations %d and %d, want one roll-out forth", fallen, asked)
	}

	if err := admin.Delete(ctx, role); err != nil {
		t.Fatal(err)
	}
	until("RoleMissing")
	back := proxy("the role is gone", today)
	markRolledOut(t)
	reconcile(t)
	if now := proxy("later without the role", today); now != back || back != asked+1 {
		t.Errorf("generations %d, %d, %d, want one roll-out back", asked, back, now)
	}
}
