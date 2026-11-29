package operator

import (
	"context"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// memKube keeps applied unstructured objects by kind and name, and serves
// the DRAGPUPortal cr when it is set.
type memKube struct {
	objs     map[string]*unstructured.Unstructured
	cr       *v1alpha1.DRAGPUPortal
	applyErr error
	applies  int
}

func (m *memKube) Get(_ context.Context, key client.ObjectKey, obj client.Object) error {
	if c, ok := obj.(*v1alpha1.DRAGPUPortal); ok {
		if m.cr == nil {
			return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
		}
		m.cr.DeepCopyInto(c)
		return nil
	}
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
	m.applies++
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

var testID = Identity{User: testOperatorUser, UID: "0b5c6a8e-7f1d-4c2a-9e3b-2d4f6a8c0e1f"}

func noCR(context.Context) (int64, error) { return 0, nil }

func TestWriteProtectionPolicy(t *testing.T) {
	objs := WriteProtection(testID, nil)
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
	for _, want := range []string{`"` + testOperatorUser + `"`, `"` + testID.UID + `"`, "request.userInfo.uid == variables.operatorServiceAccountUID", `resource("clusterroles").check("escalate")`} {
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
	if len(policy.GetAnnotations()) != 0 {
		t.Errorf("annotations without a record: %v", policy.GetAnnotations())
	}
}

func TestCheckWriteProtection(t *testing.T) {
	ctx := context.Background()
	kube := &memKube{objs: map[string]*unstructured.Unstructured{}}
	if _, err := CheckWriteProtection(ctx, kube, testID); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing policy accepted: %v", err)
	}
	ensure := func() {
		t.Helper()
		if err := ApplyWriteProtection(ctx, kube, testID, nil); err != nil {
			t.Fatalf("apply: %v", err)
		}
	}
	ensure()
	if _, err := CheckWriteProtection(ctx, kube, testID); err != nil {
		t.Fatalf("rendered policy refused: %v", err)
	}
	// Another operator user or UID is not what is in place.
	if _, err := CheckWriteProtection(ctx, kube, Identity{User: "system:serviceaccount:x:y", UID: testID.UID}); err == nil {
		t.Error("a policy for another operator user accepted")
	}
	if _, err := CheckWriteProtection(ctx, kube, Identity{User: testOperatorUser, UID: "another-uid"}); err == nil {
		t.Error("a policy for another operator UID accepted")
	}
	policy := func() map[string]any { return kube.objs["ValidatingAdmissionPolicy/"+WriteProtectionPolicy].Object }
	binding := func() map[string]any {
		return kube.objs["ValidatingAdmissionPolicyBinding/"+WriteProtectionPolicy].Object
	}
	set := func(obj map[string]any, v any, path ...string) {
		if err := unstructured.SetNestedField(obj, v, path...); err != nil {
			t.Fatal(err)
		}
	}
	selector := map[string]any{"matchLabels": map[string]any{"x": "y"}}
	expressions := map[string]any{"matchExpressions": []any{map[string]any{"key": "x", "operator": "DoesNotExist"}}}
	for name, c := range map[string]struct {
		change func()
		field  string
	}{
		"validation changed": {func() {
			v, _, _ := unstructured.NestedSlice(policy(), "spec", "validations")
			v[0].(map[string]any)["expression"] = "true"
			set(policy(), v, "spec", "validations")
		}, "differs"},
		"match condition added": {func() {
			set(policy(), []any{map[string]any{"name": "never", "expression": "false"}}, "spec", "matchConditions")
		}, "spec.matchConditions"},
		"failure policy Ignore":              {func() { set(policy(), "Ignore", "spec", "failurePolicy") }, "differs"},
		"policy object selector labels":      {func() { set(policy(), selector, "spec", "matchConstraints", "objectSelector") }, "spec.matchConstraints.objectSelector.matchLabels"},
		"policy object selector expressions": {func() { set(policy(), expressions, "spec", "matchConstraints", "objectSelector") }, "spec.matchConstraints.objectSelector.matchExpressions"},
		"policy namespace selector labels":   {func() { set(policy(), selector, "spec", "matchConstraints", "namespaceSelector") }, "spec.matchConstraints.namespaceSelector.matchLabels"},
		"policy namespace selector expressions": {func() {
			set(policy(), expressions, "spec", "matchConstraints", "namespaceSelector")
		}, "spec.matchConstraints.namespaceSelector.matchExpressions"},
		"policy resource names": {func() {
			rules, _, _ := unstructured.NestedSlice(policy(), "spec", "matchConstraints", "resourceRules")
			rules[0].(map[string]any)["resourceNames"] = []any{"not-cluster"}
			set(policy(), rules, "spec", "matchConstraints", "resourceRules")
		}, "spec.matchConstraints.resourceRules[0].resourceNames"},
		"policy exclude rules": {func() {
			set(policy(), []any{map[string]any{"apiGroups": []any{"*"}, "apiVersions": []any{"*"}, "operations": []any{"*"}, "resources": []any{"*"}}}, "spec", "matchConstraints", "excludeResourceRules")
		}, "spec.matchConstraints.excludeResourceRules"},
		"policy param kind":     {func() { set(policy(), map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}, "spec", "paramKind") }, "spec.paramKind"},
		"binding audit only":    {func() { set(binding(), []any{"Audit"}, "spec", "validationActions") }, "validationActions"},
		"binding deny and warn": {func() { set(binding(), []any{"Deny", "Warn"}, "spec", "validationActions") }, "validationActions"},
		"binding object selector": {func() {
			set(binding(), map[string]any{"objectSelector": selector}, "spec", "matchResources")
		}, "spec.matchResources.objectSelector"},
		"binding namespace selector expressions": {func() {
			set(binding(), map[string]any{"namespaceSelector": expressions}, "spec", "matchResources")
		}, "spec.matchResources.namespaceSelector"},
		"binding resource rules": {func() {
			set(binding(), map[string]any{"resourceRules": []any{map[string]any{"apiGroups": []any{"none"}, "apiVersions": []any{"*"}, "operations": []any{"*"}, "resources": []any{"none"}}}}, "spec", "matchResources")
		}, "spec.matchResources.resourceRules"},
		"binding exclude rules": {func() {
			set(binding(), map[string]any{"excludeResourceRules": []any{map[string]any{"apiGroups": []any{"*"}, "apiVersions": []any{"*"}, "operations": []any{"*"}, "resources": []any{"*"}}}}, "spec", "matchResources")
		}, "spec.matchResources.excludeResourceRules"},
		"binding match policy Exact": {func() { set(binding(), map[string]any{"matchPolicy": "Exact"}, "spec", "matchResources") }, "spec.matchResources.matchPolicy"},
		"binding param ref":          {func() { set(binding(), map[string]any{"name": "x"}, "spec", "paramRef") }, "spec.paramRef"},
		"binding deleted":            {func() { delete(kube.objs, "ValidatingAdmissionPolicyBinding/"+WriteProtectionPolicy) }, "missing"},
	} {
		t.Run(name, func(t *testing.T) {
			ensure()
			c.change()
			_, err := CheckWriteProtection(ctx, kube, testID)
			if err == nil || !strings.Contains(err.Error(), c.field) {
				t.Fatalf("got %v, want a problem naming %s", err, c.field)
			}
			if _, ok := err.(*NotGuardingError); !ok {
				t.Errorf("error %T, want *NotGuardingError", err)
			}
		})
	}
	// Defaults the server fills in are no difference.
	ensure()
	set(binding(), map[string]any{"namespaceSelector": map[string]any{}, "objectSelector": map[string]any{}, "matchPolicy": "Equivalent"}, "spec", "matchResources")
	unstructured.RemoveNestedField(policy(), "spec", "matchConstraints", "namespaceSelector")
	if _, err := CheckWriteProtection(ctx, kube, testID); err != nil {
		t.Errorf("server defaults refused: %v", err)
	}
	// An apply that fails is reported.
	kube.applyErr = apierrors.NewForbidden(schema.GroupResource{}, WriteProtectionPolicy, nil)
	delete(kube.objs, "ValidatingAdmissionPolicy/"+WriteProtectionPolicy)
	if _, _, err := EnsureWriteProtection(ctx, kube, testID, noCR, time.Now()); err == nil {
		t.Error("a failed apply reported no error")
	}
}

// TestEnsureWriteProtectionRecordsUntrusted: creating or repairing the
// write protection records the generation of the DRAGPUPortal on the
// policy; a check that passes changes nothing.
func TestEnsureWriteProtectionRecordsUntrusted(t *testing.T) {
	ctx := context.Background()
	kube := &memKube{objs: map[string]*unstructured.Unstructured{}}
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	gen := func(context.Context) (int64, error) { return 4, nil }
	record, repaired, err := EnsureWriteProtection(ctx, kube, testID, gen, t0)
	if err != nil || !repaired || record == nil || *record != (FenceRecord{UntrustedGeneration: 4, RepairedAt: t0}) {
		t.Fatalf("first ensure = %+v, %v, %v", record, repaired, err)
	}
	ann := kube.objs["ValidatingAdmissionPolicy/"+WriteProtectionPolicy].GetAnnotations()
	if ann[AnnotationUntrustedGeneration] != "4" || ann[AnnotationSettled] != "false" {
		t.Errorf("annotations %v", ann)
	}
	applies := kube.applies
	again, repaired, err := EnsureWriteProtection(ctx, kube, testID, gen, t0.Add(time.Hour))
	if err != nil || repaired || again == nil || *again != *record || kube.applies != applies {
		t.Fatalf("second ensure = %+v, %v, %v (%d applies)", again, repaired, err, kube.applies-applies)
	}
	// Without a DRAGPUPortal there is nothing untrusted, but the record is
	// still made, to be settled.
	kube = &memKube{objs: map[string]*unstructured.Unstructured{}}
	if record, _, err := EnsureWriteProtection(ctx, kube, testID, noCR, t0); err != nil || record.UntrustedGeneration != 0 || record.Settled {
		t.Fatalf("without a DRAGPUPortal: %+v, %v", record, err)
	}
	// A record a cluster administrator mangled is a problem, repaired.
	kube.objs["ValidatingAdmissionPolicy/"+WriteProtectionPolicy].SetAnnotations(map[string]string{AnnotationUntrustedGeneration: "x"})
	if _, err := CheckWriteProtection(ctx, kube, testID); err == nil {
		t.Error("a mangled record accepted")
	}
}

// TestProtectSettles: until the settle period after the repair is over,
// every generation the operator reads is untrusted; the first read after
// it settles the record; a later generation is trusted.
func TestProtectSettles(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	now := t0
	kube := &memKube{objs: map[string]*unstructured.Unstructured{}, cr: &v1alpha1.DRAGPUPortal{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.DRAGPUPortalName, Generation: 3}}}
	r := &Reconciler{Kube: kube, OperatorNamespace: "dra-gpu-portal-operator", OperatorUID: testID.UID, FenceSettle: 30 * time.Second, Now: func() time.Time { return now }}
	trusted := func(gen int64) bool {
		t.Helper()
		record, err := r.Protect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		cr := kube.cr.DeepCopy()
		cr.Generation = gen
		_, untrusted := r.checkTrust(cr, record)
		return !untrusted
	}
	if trusted(3) {
		t.Fatal("the generation seen at the repair is trusted")
	}
	// A write that slipped in before the API server enforced the policy.
	now = t0.Add(10 * time.Second)
	kube.cr.Generation = 4
	if trusted(4) {
		t.Fatal("a generation written within the settle period is trusted")
	}
	now = t0.Add(31 * time.Second)
	if trusted(4) {
		t.Fatal("generation 4 is trusted once the record is settled")
	}
	record, _ := recordFrom(kube.objs["ValidatingAdmissionPolicy/"+WriteProtectionPolicy].GetAnnotations())
	if record == nil || !record.Settled || record.UntrustedGeneration != 4 {
		t.Fatalf("record %+v", record)
	}
	// A cluster administrator's change after the review.
	kube.cr.Generation = 5
	if !trusted(5) {
		t.Fatal("a generation after the settled record is untrusted")
	}
	// No record: nothing untrusted.
	if _, untrusted := r.checkTrust(kube.cr.DeepCopy(), nil); untrusted {
		t.Error("untrusted without a record")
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
