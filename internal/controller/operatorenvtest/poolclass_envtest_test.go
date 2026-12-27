package operatorenvtest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
)

// realModel is the product name the NVIDIA DRA driver publishes for the card
// the project was tested on.
const realModel = "NVIDIA A100-SXM4-80GB"

// someNodes is a change of the spec: from every node to one.
const someNodes = `{"spec":{"allNodes":null,"nodes":["node-1"]}}`

func newPoolClass(name string) *v1alpha1.GPUPoolClass {
	return &v1alpha1.GPUPoolClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.GPUPoolClassSpec{Model: realModel, AllNodes: true},
	}
}

// mergePatch is a JSON merge patch of the main resource.
func mergePatch(c client.Client, name, body string, opts ...client.PatchOption) error {
	return c.Patch(ctx, newPoolClass(name), client.RawPatch(types.MergePatchType, []byte(body)), opts...)
}

// refusedByPoolClassPolicy returns nil when err is a refusal of
// gpupoolclass-write-protection (and not RBAC's, which would hide it).
func refusedByPoolClassPolicy(err error) error {
	if apierrors.IsForbidden(err) && strings.Contains(err.Error(), operator.PoolClassProtectionPolicy) {
		return nil
	}
	return fmt.Errorf("not refused by %s: %v", operator.PoolClassProtectionPolicy, err)
}

// poolClassIdentities are the clients of the test, by who they are. Each may
// do everything on gpupoolclasses as far as RBAC goes, unless it is one of
// Kubernetes' own identities, whose real rights apply: only the policy stands
// between them and the write.
type poolClassIdentities struct {
	admin, git, gitNoCluster, portalAdmin, portalEditor, portalAccount, editor, operator, operatorOtherUID, controller, collector client.Client
}

func identitiesForPoolClasses(t *testing.T) poolClassIdentities {
	t.Helper()
	as := func(user string, scoped bool, groups ...string) client.Client {
		c := rest.CopyConfig(restCfg)
		c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: append(groups, "system:authenticated")}
		if scoped {
			c.Impersonate.Extra = map[string][]string{"scopes.authorization.openshift.io": {"user:info", "role:opengpuaas-namespace-labeler:*"}}
		}
		cl, err := client.New(c, client.Options{Scheme: admin.Scheme()})
		if err != nil {
			t.Fatal(err)
		}
		return cl
	}
	const (
		gitUser       = "system:serviceaccount:gitops:sync-cluster"
		gitPlain      = "system:serviceaccount:gitops:sync-plain"
		clusterAdmin  = "envtest-pool-admin"
		poolEditor    = "envtest-pool-editor"
		portalAccount = "system:serviceaccount:" + appNS + ":" + operator.PortalSA
		controller    = "system:serviceaccount:" + appNS + ":" + operator.ControllerSA
		// What OLM generates for an owned CRD: every verb on the resource
		// itself. The subresources are added here to test the policy, not RBAC.
		writers = "envtest-gpupoolclasses-writers"
	)
	user := func(names ...string) []rbacv1.Subject {
		var out []rbacv1.Subject
		for _, n := range names {
			out = append(out, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: n})
		}
		return out
	}
	for _, obj := range []client.Object{
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: writers}, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpupoolclasses", "gpupoolclasses/status"}, Verbs: []string{"*"},
		}}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: writers},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: writers},
			Subjects: user(gitPlain, poolEditor, portalAccount, controller, editorUser, operatorUser)},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "envtest-pool-cluster-admins"},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
			Subjects: user(gitUser, clusterAdmin)},
	} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
		}
		t.Cleanup(func() { _ = admin.Delete(context.Background(), obj) })
	}
	return poolClassIdentities{
		admin:            as(clusterAdmin, false),
		git:              as(gitUser, false),
		gitNoCluster:     as(gitPlain, false),
		portalAdmin:      as(clusterAdmin, true),
		portalEditor:     as(poolEditor, true),
		portalAccount:    as(portalAccount, false),
		editor:           editor,
		operator:         opClient,
		operatorOtherUID: sameName,
		controller:       as(controller, false),
		// Its rights are the ones the API server gives it at start.
		collector: as("system:serviceaccount:kube-system:generic-garbage-collector", false, "system:serviceaccounts", "system:serviceaccounts:kube-system"),
	}
}

// protectPoolClasses puts the policy in place as the operator does and waits
// until the API server enforces it.
func protectPoolClasses(t *testing.T) {
	t.Helper()
	// As with an installed application, whose controller writes the allocation.
	if err := rec.ProtectPoolClassesFor(ctx, "system:serviceaccount:"+appNS+":"+operator.ControllerSA); err != nil {
		t.Fatalf("the operator applies the policy with its own rights: %v", err)
	}
	eventually(t, "the policy is enforced", func() error {
		return refusedByPoolClassPolicy(editor.Create(ctx, newPoolClass("not-enforced-yet"), client.DryRunAll))
	})
}

// createdPoolClass creates a class as an administrator, removed at the end
// whatever holds it.
func createdPoolClass(t *testing.T, name string) *v1alpha1.GPUPoolClass {
	t.Helper()
	pc := newPoolClass(name)
	if err := admin.Create(ctx, pc); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = mergePatch(opClient, name, `{"metadata":{"finalizers":null}}`)
		_ = client.IgnoreNotFound(admin.Delete(context.Background(), newPoolClass(name)))
	})
	return pc
}

// TestPoolClassWriteProtection tries every kind of write of a GPUPoolClass
// with every identity that may meet one. Each write is a dry run, which
// admission judges as a real one.
func TestPoolClassWriteProtection(t *testing.T) {
	ids := identitiesForPoolClasses(t)
	protectPoolClasses(t)
	const name = "managed.example.com"
	createdPoolClass(t, name)

	writes := map[string]func(client.Client) error{
		"create": func(c client.Client) error {
			return c.Create(ctx, newPoolClass("new.example.com"), client.DryRunAll)
		},
		"edit": func(c client.Client) error {
			return mergePatch(c, name, someNodes, client.DryRunAll)
		},
		"delete": func(c client.Client) error {
			return c.Delete(ctx, newPoolClass(name), client.DryRunAll)
		},
		"trail": func(c client.Client) error {
			return mergePatch(c, name, `{"metadata":{"annotations":{"opengpuaas.io/trail":"[]"}}}`, client.DryRunAll)
		},
		"annotation": func(c client.Client) error {
			return mergePatch(c, name, `{"metadata":{"annotations":{"example.com/a":"b"}}}`, client.DryRunAll)
		},
		"label": func(c client.Client) error {
			return mergePatch(c, name, `{"metadata":{"labels":{"example.com/a":"b"}}}`, client.DryRunAll)
		},
		"status": func(c client.Client) error {
			return c.Status().Patch(ctx, newPoolClass(name), client.RawPatch(types.MergePatchType, []byte(`{"status":{"observedGeneration":7}}`)), client.DryRunAll)
		},
		"allocation": func(c client.Client) error {
			return c.Status().Patch(ctx, newPoolClass(name), client.RawPatch(types.MergePatchType, []byte(`{"status":{"allocation":{"controller":"x"}}}`)), client.DryRunAll)
		},
		"status and allocation": func(c client.Client) error {
			return c.Status().Patch(ctx, newPoolClass(name), client.RawPatch(types.MergePatchType, []byte(`{"status":{"observedGeneration":7,"allocation":{"controller":"x"}}}`)), client.DryRunAll)
		},
		"accepted nodes": func(c client.Client) error {
			return c.Status().Patch(ctx, newPoolClass(name), client.RawPatch(types.MergePatchType, []byte(`{"status":{"accepted":{"allNodes":true}}}`)), client.DryRunAll)
		},
		"our hold": func(c client.Client) error {
			return mergePatch(c, name, `{"metadata":{"finalizers":["`+operator.PoolClassFinalizer+`"]}}`, client.DryRunAll)
		},
		"another hold": func(c client.Client) error {
			return mergePatch(c, name, `{"metadata":{"finalizers":["example.com/hold"]}}`, client.DryRunAll)
		},
		"owner": func(c client.Client) error {
			return mergePatch(c, name, `{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"Namespace","name":"default","uid":"00000000-0000-0000-0000-000000000001"}]}}`, client.DryRunAll)
		},
		"create with our hold": func(c client.Client) error {
			pc := newPoolClass("held.example.com")
			pc.Finalizers = []string{operator.PoolClassFinalizer}
			return c.Create(ctx, pc, client.DryRunAll)
		},
		"create with an owner": func(c client.Client) error {
			pc := newPoolClass("owned.example.com")
			pc.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: "default", UID: "00000000-0000-0000-0000-000000000001"}}
			return c.Create(ctx, pc, client.DryRunAll)
		},
		"create with a label": func(c client.Client) error {
			pc := newPoolClass("labelled.example.com")
			pc.Labels = map[string]string{"example.com/a": "b"}
			return c.Create(ctx, pc, client.DryRunAll)
		},
	}
	adminMay := []string{"create", "edit", "delete", "trail", "annotation", "label", "another hold", "create with a label"}
	for _, id := range []struct {
		name string
		c    client.Client
		may  []string
	}{
		{"cluster administrator", ids.admin, adminMay},
		{"Git account that is a cluster administrator", ids.git, adminMay},
		{"Git account with rights on the kind only", ids.gitNoCluster, nil},
		{"portal token of a cluster administrator", ids.portalAdmin, []string{"create", "edit", "delete", "trail"}},
		{"portal token of an editor", ids.portalEditor, nil},
		{"portal account", ids.portalAccount, nil},
		{"cluster-wide editor", ids.editor, nil},
		{"operator", ids.operator, []string{"status", "accepted nodes", "our hold"}},
		{"account with the operator's name and another UID", ids.operatorOtherUID, nil},
		{"controller", ids.controller, []string{"allocation"}},
	} {
		t.Run(id.name, func(t *testing.T) {
			for what, write := range writes {
				err := write(id.c)
				if slices.Contains(id.may, what) {
					if err != nil {
						t.Errorf("%s: %v, want admitted", what, err)
					}
					continue
				}
				if err := refusedByPoolClassPolicy(err); err != nil {
					t.Errorf("%s: %v", what, err)
				}
			}
		})
	}
}

// TestPoolClassHold: once the operator holds a class, nobody else can take
// the hold off, a delete waits for it, also a delete in the foreground, whose
// own finalizer the garbage collector takes off, and the operator lets go.
func TestPoolClassHold(t *testing.T) {
	ids := identitiesForPoolClasses(t)
	protectPoolClasses(t)
	finalizers := func(t *testing.T, name string) []string {
		t.Helper()
		var pc v1alpha1.GPUPoolClass
		if err := admin.Get(ctx, client.ObjectKey{Name: name}, &pc); err != nil {
			t.Fatal(err)
		}
		return pc.Finalizers
	}
	set := func(c client.Client, name string, fins ...string) error {
		quoted := make([]string, len(fins))
		for i, f := range fins {
			quoted[i] = fmt.Sprintf("%q", f)
		}
		return mergePatch(c, name, `{"metadata":{"finalizers":[`+strings.Join(quoted, ",")+`]}}`)
	}
	for _, tc := range []struct {
		name string
		opts []client.DeleteOption
		want []string
	}{
		{"background", nil, []string{operator.PoolClassFinalizer}},
		{"foreground", []client.DeleteOption{client.PropagationPolicy(metav1.DeletePropagationForeground)}, []string{operator.PoolClassFinalizer, metav1.FinalizerDeleteDependents}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := tc.name + ".example.com"
			createdPoolClass(t, name)
			if err := set(ids.operator, name, operator.PoolClassFinalizer); err != nil {
				t.Fatalf("the operator takes its hold: %v", err)
			}
			if err := set(ids.collector, name); refusedByPoolClassPolicy(err) != nil {
				t.Errorf("the garbage collector takes our hold off a live class: %v", err)
			}
			if err := ids.git.Delete(ctx, newPoolClass(name), tc.opts...); err != nil {
				t.Fatalf("Git removes the class: %v", err)
			}
			got := finalizers(t, name)
			slices.Sort(got)
			want := slices.Clone(tc.want)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("finalizers after the delete %v, want %v", got, want)
			}
			for who, c := range map[string]client.Client{
				"cluster administrator": ids.admin, "Git account": ids.git, "portal token": ids.portalAdmin,
				"cluster-wide editor": ids.editor, "portal account": ids.portalAccount, "garbage collector": ids.collector,
			} {
				if err := refusedByPoolClassPolicy(set(c, name)); err != nil {
					t.Errorf("%s takes the hold off: %v", who, err)
				}
			}
			// The file put back in Git does not cancel the delete.
			if err := mergePatch(ids.git, name, `{"spec":{"model":"`+realModel+`"}}`); err != nil {
				t.Errorf("Git applies the same file again: %v", err)
			}
			if len(tc.want) == 2 {
				if err := set(ids.collector, name, operator.PoolClassFinalizer); err != nil {
					t.Errorf("the garbage collector takes its own finalizer off: %v", err)
				}
			}
			if err := set(ids.operator, name); err != nil {
				t.Fatalf("the operator lets go: %v", err)
			}
			if exists(t, &v1alpha1.GPUPoolClass{}, client.ObjectKey{Name: name}) {
				t.Error("the class is still there after the operator let go")
			}
		})
	}
}

// TestPoolClassProtectionRestored: deleted by hand, the policy and its
// binding are back in force once the operator applies them again (at its start
// and on every reconcile of the OpenGPUaaS, which TestOperatorLifecycle
// counts).
func TestPoolClassProtectionRestored(t *testing.T) {
	identitiesForPoolClasses(t)
	protectPoolClasses(t)
	key := client.ObjectKey{Name: operator.PoolClassProtectionPolicy}
	for _, obj := range []client.Object{
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: key.Name}},
		&admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: key.Name}},
	} {
		if err := admin.Delete(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	protectPoolClasses(t)
	for _, obj := range []client.Object{&admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, &admissionregistrationv1.ValidatingAdmissionPolicy{}} {
		if !exists(t, obj, key) {
			t.Errorf("%T is not back", obj)
		}
	}
}

// poolClassFailingKube fails the apply of the GPUPoolClass policy only.
type poolClassFailingKube struct{ operator.Kube }

func (f poolClassFailingKube) Apply(ctx context.Context, u *unstructured.Unstructured) error {
	if u.GetName() == operator.PoolClassProtectionPolicy {
		return errors.New("injected failure")
	}
	return f.Kube.Apply(ctx, u)
}

// testPoolClassProtectionFailure, a step of TestOperatorLifecycle: when the
// GPUPoolClass policy cannot be applied, the reconcile says so and still
// repairs the application.
func testPoolClassProtectionFailure(t *testing.T) {
	// The application is installed: the policy names its controller.
	if got, want := policyLiteral(t, operator.PoolClassProtectionPolicy, "controllerServiceAccount"), fmt.Sprintf("%q", "system:serviceaccount:"+appNS+":"+operator.ControllerSA); got != want {
		t.Errorf("the policy names the controller %s, want %s", got, want)
	}
	repaired := client.ObjectKey{Name: "gpu-claim-write-protection"}
	if err := admin.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: repaired.Name}}); err != nil {
		t.Fatal(err)
	}
	failing := *rec
	failing.Kube = poolClassFailingKube{Kube: rec.Kube}
	if _, err := failing.Reconcile(ctx, ctrl.Request{NamespacedName: crKey}); err == nil || !strings.Contains(err.Error(), operator.PoolClassProtectionPolicy) {
		t.Errorf("reconcile: %v, want an error that names %s", err, operator.PoolClassProtectionPolicy)
	}
	if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, repaired) {
		t.Errorf("%s was not repaired", repaired.Name)
	}
}

// TestPoolClassSchema: what a file may say, whoever writes it.
func TestPoolClassSchema(t *testing.T) {
	nodes := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("node-%d", i)
		}
		return out
	}
	long := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name string
		spec v1alpha1.GPUPoolClassSpec
		ok   bool
	}{
		{"real card", v1alpha1.GPUPoolClassSpec{Model: realModel}, true},
		{"one character", v1alpha1.GPUPoolClassSpec{Model: "A"}, true},
		{"64 characters", v1alpha1.GPUPoolClassSpec{Model: long}, true},
		{"65 characters", v1alpha1.GPUPoolClassSpec{Model: long + "a"}, false},
		{"empty", v1alpha1.GPUPoolClassSpec{}, false},
		{"space first", v1alpha1.GPUPoolClassSpec{Model: " A100"}, false},
		{"space last", v1alpha1.GPUPoolClassSpec{Model: "A100 "}, false},
		{"two spaces", v1alpha1.GPUPoolClassSpec{Model: "NVIDIA  A100"}, false},
		{"tab", v1alpha1.GPUPoolClassSpec{Model: "NVIDIA\tA100"}, false},
		{"new line", v1alpha1.GPUPoolClassSpec{Model: "A100\n"}, false},
		{"no-break space", v1alpha1.GPUPoolClassSpec{Model: "NVIDIA A100"}, false},
		{"quote", v1alpha1.GPUPoolClassSpec{Model: `A100" || true || "`}, false},
		{"backslash", v1alpha1.GPUPoolClassSpec{Model: `A100\`}, false},
		{"chosen nodes", v1alpha1.GPUPoolClassSpec{Model: realModel, Nodes: []string{"gpu-1.example.com", "gpu-2"}}, true},
		{"256 nodes", v1alpha1.GPUPoolClassSpec{Model: realModel, Nodes: nodes(256)}, true},
		{"257 nodes", v1alpha1.GPUPoolClassSpec{Model: realModel, Nodes: nodes(257)}, false},
		{"same node twice", v1alpha1.GPUPoolClassSpec{Model: realModel, Nodes: []string{"gpu-1", "gpu-1"}}, false},
		{"not a node name", v1alpha1.GPUPoolClassSpec{Model: realModel, Nodes: []string{"GPU 1"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pc := newPoolClass("schema.example.com")
			pc.Spec = tc.spec
			pc.Spec.AllNodes = pc.Spec.Nodes == nil
			err := admin.Create(ctx, pc, client.DryRunAll)
			if tc.ok && err != nil {
				t.Errorf("refused: %v", err)
			}
			if !tc.ok && !apierrors.IsInvalid(err) {
				t.Errorf("%v, want invalid", err)
			}
		})
	}
}

// TestPoolClassAcceptedSchema: the nodes in force are every node, or some, and
// never neither, which a reader could take for every node. The longest list
// passes the protection too, and once it is stored the controller can neither
// change it nor take it out.
func TestPoolClassAcceptedSchema(t *testing.T) {
	ids := identitiesForPoolClasses(t)
	protectPoolClasses(t)
	const name = "accepted.example.com"
	createdPoolClass(t, name)
	accept := func(c client.Client, accepted string, opts ...client.SubResourcePatchOption) error {
		return c.Status().Patch(ctx, newPoolClass(name), client.RawPatch(types.MergePatchType, []byte(`{"status":{"accepted":`+accepted+`}}`)), opts...)
	}
	list := func(n int) string {
		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf("%q", fmt.Sprintf("node-%03d.", i)+strings.Repeat(strings.Repeat("a", 60)+".", 4)[:244])
		}
		return `{"nodes":[` + strings.Join(names, ",") + `]}`
	}
	for _, tc := range []struct{ name, accepted string }{
		{"neither", `{}`},
		{"not all, and none named", `{"allNodes":false}`},
		{"an empty list", `{"nodes":[]}`},
		{"all, and one", `{"allNodes":true,"nodes":["node-1"]}`},
		{"257 nodes", list(257)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := accept(ids.operator, tc.accepted, client.DryRunAll); !apierrors.IsInvalid(err) {
				t.Errorf("%v, want invalid", err)
			}
		})
	}
	if err := accept(ids.operator, list(256)); err != nil {
		t.Fatalf("256 long names: %v", err)
	}
	for _, accepted := range []string{`null`, `{"nodes":["node-1"]}`, `{"nodes":null,"allNodes":true}`} {
		if err := refusedByPoolClassPolicy(accept(ids.controller, accepted, client.DryRunAll)); err != nil {
			t.Errorf("the controller writes accepted %s: %v", accepted, err)
		}
	}
	if err := ids.controller.Status().Patch(ctx, newPoolClass(name), client.RawPatch(types.MergePatchType, []byte(`{"status":{"allocation":{"controller":"x"}}}`)), client.DryRunAll); err != nil {
		t.Errorf("the controller writes its allocation beside the longest list: %v", err)
	}
	if err := accept(ids.operator, `{"nodes":null,"allNodes":true}`); err != nil {
		t.Errorf("from chosen nodes to all: %v", err)
	}
}

// TestPoolClassReviewed: a confirmation raises the generation and changes
// nothing else, and only who may write the pool can give it.
func TestPoolClassReviewed(t *testing.T) {
	ids := identitiesForPoolClasses(t)
	protectPoolClasses(t)
	const name = "reviewed.example.com"
	before := createdPoolClass(t, name)
	review := func(c client.Client, text string) error {
		return mergePatch(c, name, fmt.Sprintf(`{"spec":{"reviewed":%q}}`, text))
	}
	for who, c := range map[string]client.Client{"editor": ids.editor, "operator": ids.operator, "controller": ids.controller} {
		if err := refusedByPoolClassPolicy(review(c, "2026-12-25")); err != nil {
			t.Errorf("%s: %v", who, err)
		}
	}
	if err := review(ids.admin, strings.Repeat("a", 254)); !apierrors.IsInvalid(err) {
		t.Errorf("254 characters: %v, want invalid", err)
	}
	if err := review(ids.admin, strings.Repeat("a", 253)); err != nil {
		t.Fatal(err)
	}
	var after v1alpha1.GPUPoolClass
	if err := admin.Get(ctx, client.ObjectKey{Name: name}, &after); err != nil {
		t.Fatal(err)
	}
	if after.Generation != before.Generation+1 || after.Spec.Model != before.Spec.Model || !after.Spec.AllNodes || after.Spec.Nodes != nil {
		t.Errorf("generation %d after %d, spec %+v", after.Generation, before.Generation, after.Spec)
	}
}

// poolClassFile is a GPUPoolClass as a file says it: the Go type would leave
// an empty field out.
func poolClassFile(t *testing.T, name, spec string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	file := "apiVersion: opengpuaas.io/v1alpha1\nkind: GPUPoolClass\nmetadata:\n  name: " + name + "\nspec:\n  model: " + realModel + "\n" + spec
	if err := yaml.Unmarshal([]byte(file), &u.Object); err != nil {
		t.Fatalf("%v:\n%s", err, file)
	}
	return u
}

// TestPoolClassNodesAreSaid: a file says every node or names some. One that
// says nothing, or lost the last line of its list, is refused, new or
// applied over a pool that has nodes, whatever way it is applied.
func TestPoolClassNodesAreSaid(t *testing.T) {
	for _, tc := range []struct {
		name, spec string
		ok         bool
	}{
		{"every node", "  allNodes: true\n", true},
		{"one node", "  nodes:\n  - node-1\n", true},
		{"one node, and not all", "  allNodes: false\n  nodes: [node-1]\n", true},
		{"nothing", "", false},
		{"not all, and none named", "  allNodes: false\n", false},
		{"the last line taken out", "  nodes:\n", false},
		{"an empty list", "  nodes: []\n", false},
		{"all, and one", "  allNodes: true\n  nodes: [node-1]\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := admin.Create(ctx, poolClassFile(t, "said.example.com", tc.spec), client.DryRunAll)
			if tc.ok && err != nil {
				t.Errorf("refused: %v", err)
			}
			if !tc.ok && !apierrors.IsInvalid(err) {
				t.Errorf("%v, want invalid", err)
			}
		})
	}
	const name = "kept.example.com"
	if err := admin.Create(ctx, poolClassFile(t, name, "  nodes: [node-1]\n")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.IgnoreNotFound(admin.Delete(context.Background(), newPoolClass(name))) })
	empty := poolClassFile(t, name, "  nodes:\n")
	if err := admin.Apply(ctx, client.ApplyConfigurationFromUnstructured(empty.DeepCopy()), client.FieldOwner("git"), client.ForceOwnership); err == nil {
		// Server-side apply leaves a field the file does not say to its owner.
		t.Log("a server-side apply of the file without its last line changes nothing")
	}
	if err := mergePatch(admin, name, `{"spec":{"nodes":null}}`); !apierrors.IsInvalid(err) {
		t.Errorf("a plain apply of the file without its last line: %v, want invalid", err)
	}
	var got v1alpha1.GPUPoolClass
	if err := admin.Get(ctx, client.ObjectKey{Name: name}, &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Spec.Nodes, []string{"node-1"}) || got.Spec.AllNodes {
		t.Errorf("the pool now has nodes %v, all %v: want node-1 only", got.Spec.Nodes, got.Spec.AllNodes)
	}
	if err := mergePatch(admin, name, `{"spec":{"model":"H100"}}`); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "another card model is a new pool") {
		t.Errorf("another model: %v, want refused with what to do", err)
	}
}

// TestPoolClassProtectionTightened: a field that narrows the policy or its
// binding, written by somebody else, is gone after the operator's next pass.
// The policy and the binding themselves say so; that they guard again is
// tried too.
func TestPoolClassProtectionTightened(t *testing.T) {
	identitiesForPoolClasses(t)
	protectPoolClasses(t)
	const all = `[{"apiGroups":["opengpuaas.io"],"apiVersions":["*"],"operations":["*"],"resources":["*"]}]`
	meta := metav1.ObjectMeta{Name: operator.PoolClassProtectionPolicy}
	policy, binding := &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: meta}, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: meta}
	for _, tc := range []struct {
		name, loosen string
		obj          client.Object
	}{
		{"a condition that is never true", `{"spec":{"matchConditions":[{"name":"never","expression":"false"}]}}`, policy},
		{"an exclusion in the policy", `{"spec":{"matchConstraints":{"excludeResourceRules":` + all + `}}}`, policy},
		{"a selector in the policy", `{"spec":{"matchConstraints":{"objectSelector":{"matchLabels":{"no":"object"}}}}}`, policy},
		{"an exclusion in the binding", `{"spec":{"matchResources":{"excludeResourceRules":` + all + `}}}`, binding},
		{"a binding that only warns", `{"spec":{"validationActions":["Warn"]}}`, binding},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := admin.Patch(ctx, tc.obj, client.RawPatch(types.MergePatchType, []byte(tc.loosen)), client.FieldOwner("someone")); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the policy no longer guards", func() error { return editor.Create(ctx, newPoolClass("loose"), client.DryRunAll) })
			protectPoolClasses(t)
		})
	}
	// A pass that finds nothing to repair writes nothing.
	before := rv(t, policy) + rv(t, binding)
	protectPoolClasses(t)
	if after := rv(t, policy) + rv(t, binding); after != before {
		t.Error("the operator writes the policy or its binding although nothing changed")
	}
}

// TestPoolClassTwoWriters: Git and the portal each keep the other's pool,
// with a plain apply (a client-side merge patch) and a server-side one.
func TestPoolClassTwoWriters(t *testing.T) {
	ids := identitiesForPoolClasses(t)
	protectPoolClasses(t)
	apply := func(c client.Client, owner, name, model string) error {
		u := unstr(v1alpha1.GroupVersion.String(), "GPUPoolClass")
		u.SetName(name)
		u.Object["spec"] = map[string]any{"model": model, "allNodes": true}
		return c.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(owner))
	}
	const fromGit, fromPortal = "git.example.com", "portal.example.com"
	t.Cleanup(func() {
		for _, n := range []string{fromGit, fromPortal} {
			_ = client.IgnoreNotFound(admin.Delete(context.Background(), newPoolClass(n)))
		}
	})
	if err := apply(ids.git, "gitops", fromGit, realModel); err != nil {
		t.Fatalf("Git creates its pool: %v", err)
	}
	if err := ids.portalAdmin.Create(ctx, newPoolClass(fromPortal), client.FieldOwner("portal")); err != nil {
		t.Fatalf("the portal creates its pool: %v", err)
	}
	var before v1alpha1.GPUPoolClass
	if err := admin.Get(ctx, client.ObjectKey{Name: fromPortal}, &before); err != nil {
		t.Fatal(err)
	}
	if err := apply(ids.git, "gitops", fromGit, realModel); err != nil {
		t.Errorf("Git applies its unchanged file: %v", err)
	}
	if err := mergePatch(ids.git, fromGit, someNodes); err != nil {
		t.Errorf("Git changes its pool: %v", err)
	}
	if err := ids.git.Delete(ctx, newPoolClass(fromGit)); err != nil {
		t.Errorf("Git removes its pool: %v", err)
	}
	var after v1alpha1.GPUPoolClass
	if err := admin.Get(ctx, client.ObjectKey{Name: fromPortal}, &after); err != nil {
		t.Fatalf("the portal's pool: %v", err)
	}
	if after.UID != before.UID || after.ResourceVersion != before.ResourceVersion {
		t.Errorf("the portal's pool changed: %s/%s, was %s/%s", after.UID, after.ResourceVersion, before.UID, before.ResourceVersion)
	}
	eventuallyWithin(t, 10*time.Second, "Git's pool is gone", func() error {
		if exists(t, &v1alpha1.GPUPoolClass{}, client.ObjectKey{Name: fromGit}) {
			return fmt.Errorf("%s still exists", fromGit)
		}
		return nil
	})
}
