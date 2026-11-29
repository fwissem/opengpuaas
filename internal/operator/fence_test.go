package operator

import (
	"context"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// memKube keeps applied unstructured objects by kind and name.
type memKube struct {
	objs     map[string]*unstructured.Unstructured
	applyErr error
}

func (m *memKube) Get(_ context.Context, key client.ObjectKey, obj client.Object) error {
	u := obj.(*unstructured.Unstructured)
	live, ok := m.objs[u.GetKind()+"/"+key.Name]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
	}
	live.DeepCopyInto(u)
	return nil
}

func (m *memKube) List(context.Context, client.ObjectList, ...client.ListOption) error { return nil }

func (m *memKube) Apply(_ context.Context, u *unstructured.Unstructured) error {
	if m.applyErr != nil {
		return m.applyErr
	}
	c := u.DeepCopy()
	// What the API server adds.
	c.SetResourceVersion("7")
	_ = unstructured.SetNestedField(c.Object, map[string]any{"observedGeneration": int64(1)}, "status")
	m.objs[u.GetKind()+"/"+u.GetName()] = c
	return nil
}

func (m *memKube) Create(context.Context, client.Object) error { return nil }

func (m *memKube) Delete(context.Context, client.Object, ...client.DeleteOption) error { return nil }

const testOperatorUser = "system:serviceaccount:dra-gpu-portal-operator:dra-gpu-portal-operator"

func TestWriteProtectionPolicy(t *testing.T) {
	objs := WriteProtection(testOperatorUser)
	if len(objs) != 2 || objs[0].GetKind() != "ValidatingAdmissionPolicy" || objs[1].GetKind() != "ValidatingAdmissionPolicyBinding" {
		t.Fatalf("objects %v", objs)
	}
	policy := objs[0]
	if fp, _, _ := unstructured.NestedString(policy.Object, "spec", "failurePolicy"); fp != "Fail" {
		t.Errorf("failurePolicy %s", fp)
	}
	rules, _, _ := unstructured.NestedSlice(policy.Object, "spec", "matchConstraints", "resourceRules")
	rule := rules[0].(map[string]any)
	if !fieldsMatch([]any{"CREATE", "UPDATE", "DELETE"}, rule["operations"]) || !fieldsMatch([]any{"dragpuportals", "dragpuportals/*"}, rule["resources"]) {
		t.Errorf("resource rule %v", rule)
	}
	vars, _, _ := unstructured.NestedSlice(policy.Object, "spec", "variables")
	var exprs []string
	for _, v := range vars {
		exprs = append(exprs, v.(map[string]any)["expression"].(string))
	}
	joined := strings.Join(exprs, "\n")
	for _, want := range []string{`"` + testOperatorUser + `"`, `resource("clusterroles").check("escalate")`} {
		if !strings.Contains(joined, want) {
			t.Errorf("variables %q do not contain %s", joined, want)
		}
	}
	if actions, _, _ := unstructured.NestedStringSlice(objs[1].Object, "spec", "validationActions"); len(actions) != 1 || actions[0] != "Deny" {
		t.Errorf("binding actions %v", actions)
	}
	for _, u := range objs {
		if !IsManaged(u.GetLabels()) {
			t.Errorf("%s without the managed-by label", u.GetKind())
		}
	}
}

func TestCheckWriteProtection(t *testing.T) {
	ctx := context.Background()
	kube := &memKube{objs: map[string]*unstructured.Unstructured{}}
	if err := CheckWriteProtection(ctx, kube, testOperatorUser); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing policy accepted: %v", err)
	}
	if err := EnsureWriteProtection(ctx, kube, testOperatorUser); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	// Another operator user is not what is in place.
	if err := CheckWriteProtection(ctx, kube, "system:serviceaccount:x:y"); err == nil {
		t.Error("a policy for another operator user accepted")
	}
	for name, change := range map[string]func(){
		"validation changed": func() {
			v, _, _ := unstructured.NestedSlice(kube.objs["ValidatingAdmissionPolicy/"+WriteProtectionPolicy].Object, "spec", "validations")
			v[0].(map[string]any)["expression"] = "true"
			_ = unstructured.SetNestedSlice(kube.objs["ValidatingAdmissionPolicy/"+WriteProtectionPolicy].Object, v, "spec", "validations")
		},
		"match condition added": func() {
			_ = unstructured.SetNestedSlice(kube.objs["ValidatingAdmissionPolicy/"+WriteProtectionPolicy].Object,
				[]any{map[string]any{"name": "never", "expression": "false"}}, "spec", "matchConditions")
		},
		"failure policy Ignore": func() {
			_ = unstructured.SetNestedField(kube.objs["ValidatingAdmissionPolicy/"+WriteProtectionPolicy].Object, "Ignore", "spec", "failurePolicy")
		},
		"binding audit only": func() {
			_ = unstructured.SetNestedSlice(kube.objs["ValidatingAdmissionPolicyBinding/"+WriteProtectionPolicy].Object, []any{"Audit"}, "spec", "validationActions")
		},
		"binding object selector": func() {
			_ = unstructured.SetNestedMap(kube.objs["ValidatingAdmissionPolicyBinding/"+WriteProtectionPolicy].Object,
				map[string]any{"objectSelector": map[string]any{"matchLabels": map[string]any{"x": "y"}}}, "spec", "matchResources")
		},
		"binding deleted": func() { delete(kube.objs, "ValidatingAdmissionPolicyBinding/"+WriteProtectionPolicy) },
	} {
		t.Run(name, func(t *testing.T) {
			if err := EnsureWriteProtection(ctx, kube, testOperatorUser); err != nil {
				t.Fatal(err)
			}
			change()
			if err := CheckWriteProtection(ctx, kube, testOperatorUser); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	// Defaults the server fills in are no difference.
	if err := EnsureWriteProtection(ctx, kube, testOperatorUser); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedMap(kube.objs["ValidatingAdmissionPolicyBinding/"+WriteProtectionPolicy].Object,
		map[string]any{"namespaceSelector": map[string]any{}, "objectSelector": map[string]any{}, "matchPolicy": "Equivalent"}, "spec", "matchResources")
	unstructured.RemoveNestedField(kube.objs["ValidatingAdmissionPolicy/"+WriteProtectionPolicy].Object, "spec", "matchConstraints", "namespaceSelector")
	if err := CheckWriteProtection(ctx, kube, testOperatorUser); err != nil {
		t.Errorf("server defaults refused: %v", err)
	}
	// An apply that fails is reported.
	kube.applyErr = apierrors.NewForbidden(schema.GroupResource{}, WriteProtectionPolicy, nil)
	delete(kube.objs, "ValidatingAdmissionPolicy/"+WriteProtectionPolicy)
	if err := EnsureWriteProtection(ctx, kube, testOperatorUser); err == nil {
		t.Error("a failed apply reported no error")
	}
}

func TestIsOpenShiftDefaultRoleBinding(t *testing.T) {
	ok := rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "system:deployers", Namespace: "gpu-apps"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "system:deployer"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "deployer", Namespace: "gpu-apps"}},
	}
	if !IsOpenShiftDefaultRoleBinding(ok) {
		t.Error("OpenShift's deployer binding refused")
	}
	user := ok.DeepCopy()
	user.Subjects = append(user.Subjects, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "alice"})
	admin := ok.DeepCopy()
	admin.RoleRef.Name = "admin"
	other := ok.DeepCopy()
	other.Subjects[0].Namespace = "elsewhere"
	named := ok.DeepCopy()
	named.Name = "admin"
	for name, rb := range map[string]*rbacv1.RoleBinding{"user added": user, "admin role": admin, "other namespace": other, "other name": named} {
		if IsOpenShiftDefaultRoleBinding(*rb) {
			t.Errorf("%s accepted as an OpenShift default", name)
		}
	}
}
