package operator

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// memKube keeps applied unstructured objects by kind and name, and serves
// the OpenGPUaaS cr when it is set.
type memKube struct {
	objs     map[string]*unstructured.Unstructured
	cr       *v1alpha1.OpenGPUaaS
	applyErr error
	applies  int
	uids     int
}

func (m *memKube) Get(_ context.Context, key client.ObjectKey, obj client.Object) error {
	if c, ok := obj.(*v1alpha1.OpenGPUaaS); ok {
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
	// What the API server adds: a UID kept for the object's life, a
	// generation increased by every change of the spec.
	key := u.GetKind() + "/" + u.GetName()
	if old, ok := m.objs[key]; ok {
		c.SetUID(old.GetUID())
		gen := old.GetGeneration()
		if !reflect.DeepEqual(old.Object["spec"], c.Object["spec"]) {
			gen++
		}
		c.SetGeneration(gen)
	} else {
		m.uids++
		c.SetUID(types.UID(fmt.Sprintf("uid-%d", m.uids)))
		c.SetGeneration(1)
	}
	c.SetResourceVersion("7")
	_ = unstructured.SetNestedField(c.Object, map[string]any{"observedGeneration": int64(1)}, "status")
	m.objs[key] = c
	return nil
}

func (m *memKube) Create(context.Context, client.Object) error { return nil }

func (m *memKube) TryCreate(context.Context, client.Object) error { return nil }

func (m *memKube) Delete(context.Context, client.Object, ...client.DeleteOption) error { return nil }

func (m *memKube) Patch(context.Context, client.Object, client.Patch) error { return nil }

const testOperatorUser = "system:serviceaccount:opengpuaas-operator:opengpuaas-operator"

var testID = Identity{User: testOperatorUser, UID: "0b5c6a8e-7f1d-4c2a-9e3b-2d4f6a8c0e1f"}

func noCR(context.Context) (int64, string, error) { return 0, "", nil }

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
	if !fieldsMatch([]any{"CREATE", "UPDATE", "DELETE"}, rule["operations"]) || !fieldsMatch([]any{"opengpuaas", "opengpuaas/*"}, rule["resources"]) {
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

// policyVariables are the write protection's variables by name, and its one
// validation.
func policyVariables(t *testing.T) (map[string]string, string) {
	t.Helper()
	policy := WriteProtection(testID, nil)[0]
	vars, _, _ := unstructured.NestedSlice(policy.Object, "spec", "variables")
	out := map[string]string{}
	for _, v := range vars {
		m := v.(map[string]any)
		out[m["name"].(string)] = m["expression"].(string)
	}
	validations, _, _ := unstructured.NestedSlice(policy.Object, "spec", "validations")
	if len(validations) != 1 {
		t.Fatalf("validations %v, want one", validations)
	}
	return out, validations[0].(map[string]any)["expression"].(string)
}

// TestWriteProtectionPortalTokenBranch: decision 35. A request whose token
// carries the portal's role scope meets only the scoped branch: an update of
// the main resource of a trusted spec, changing spec.mig and the trail alone,
// that the token itself may patch. Every other request meets the branch of
// decision 19 unchanged, so a cluster administrator's scoped token can do no
// more than the scoped branch allows.
func TestWriteProtectionPortalTokenBranch(t *testing.T) {
	vars, validation := policyVariables(t)
	const decision19 = `variables.isClusterAdmin || (variables.isOperator && (variables.subResource == "status" || (variables.subResource == "" && request.operation == "UPDATE" && object.spec == oldObject.spec)))`
	want := `variables.isPortalToken ? (variables.subResource == "" && request.operation == "UPDATE" && variables.trusted && (variables.migOnly || (variables.isClusterAdmin && variables.eventsOnly)) && ` +
		`authorizer.group("opengpuaas.io").resource("opengpuaas").name("cluster").check("patch").allowed()) : (` + decision19 + `)`
	if validation != want {
		t.Errorf("validation\n%s\nwant\n%s", validation, want)
	}
	scope := vars["isPortalToken"]
	if !strings.HasPrefix(scope, "has(request.userInfo.extra) && ") ||
		!strings.Contains(scope, `request.userInfo.extra["scopes.authorization.openshift.io"].exists(s, s.startsWith("role:opengpuaas-namespace-labeler:"))`) {
		t.Errorf("isPortalToken %q: want has() first and the labeler role scope prefix", scope)
	}
	if got := vars["trusted"]; got != `!has(oldObject.status) || !has(oldObject.status.untrustedGeneration) || oldObject.status.untrustedGeneration < oldObject.metadata.generation` {
		t.Errorf("trusted %q", got)
	}
	migOnly := vars["migOnly"]
	for _, want := range []string{
		`(has(object.metadata.labels) ? object.metadata.labels : {}) == (has(oldObject.metadata.labels) ? oldObject.metadata.labels : {})`,
		`(has(object.metadata.finalizers) ? object.metadata.finalizers : []) == (has(oldObject.metadata.finalizers) ? oldObject.metadata.finalizers : [])`,
		`(has(object.metadata.ownerReferences) ? object.metadata.ownerReferences : []) == (has(oldObject.metadata.ownerReferences) ? oldObject.metadata.ownerReferences : [])`,
		`variables.newAnnotations.all(k, k == "opengpuaas.io/trail" || (k in variables.oldAnnotations && variables.oldAnnotations[k] == variables.newAnnotations[k]))`,
		`variables.oldAnnotations.all(k, k == "opengpuaas.io/trail" || k in variables.newAnnotations)`,
	} {
		for _, branch := range []string{"migOnly", "eventsOnly"} {
			if !strings.Contains(vars[branch], want) {
				t.Errorf("%s lacks %s", branch, want)
			}
		}
	}
	if !strings.Contains(vars["eventsOnly"], `object.metadata.name == "cluster"`) {
		t.Error("event toggles must be restricted to the singleton")
	}
	if strings.Contains(migOnly, "spec.mig") {
		t.Errorf("migOnly compares spec.mig: %s", migOnly)
	}
}

// TestWriteProtectionMIGOnlyCoversEverySpecField: every field of
// OpenGPUaaSSpec except the one writable by each branch is compared, so a field added later
// cannot be written with a portal token unnoticed; and spec.mig holds only
// the two fields the portal writes.
func TestWriteProtectionMIGOnlyCoversEverySpecField(t *testing.T) {
	vars, _ := policyVariables(t)
	tags := func(v any) []string {
		var out []string
		ty := reflect.TypeOf(v)
		for i := range ty.NumField() {
			name, _, _ := strings.Cut(ty.Field(i).Tag.Get("json"), ",")
			out = append(out, name)
		}
		return out
	}
	spec := tags(v1alpha1.OpenGPUaaSSpec{})
	if len(spec) < 20 {
		t.Fatalf("OpenGPUaaSSpec fields %v", spec)
	}
	for _, f := range spec {
		// CEL escapes a property named like a reserved word.
		if f == "namespace" {
			f = "__namespace__"
		}
		want := fmt.Sprintf("has(object.spec.%[1]s) == has(oldObject.spec.%[1]s) && (!has(object.spec.%[1]s) || object.spec.%[1]s == oldObject.spec.%[1]s)", f)
		for branch, except := range map[string]string{"migOnly": "mig", "eventsOnly": "notifications"} {
			if f != except && !strings.Contains(vars[branch], want) {
				t.Errorf("%s does not compare spec.%s", branch, f)
			}
		}
	}
	if fields := tags(v1alpha1.OpenGPUaaSNotifications{}); !slices.Equal(fields, []string{"events", "expiryNoticeHours"}) {
		t.Errorf("notification fields %v: review the scoped branch before adding fields", fields)
	}
	if mig := tags(v1alpha1.OpenGPUaaSMIG{}); !slices.Equal(mig, []string{"mode", "technologyPreviewAcknowledged"}) {
		t.Errorf("OpenGPUaaSMIG fields %v: the portal's switch writes mode and technologyPreviewAcknowledged only; review the scoped branch", mig)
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
			if _, ok := errors.AsType[*NotGuardingError](err); !ok {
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
// write protection records the generation of the OpenGPUaaS on the
// policy; a check that passes changes nothing.
func TestEnsureWriteProtectionRecordsUntrusted(t *testing.T) {
	ctx := context.Background()
	kube := &memKube{objs: map[string]*unstructured.Unstructured{}}
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	gen := func(context.Context) (int64, string, error) { return 4, "cr-uid", nil }
	record, repaired, err := EnsureWriteProtection(ctx, kube, testID, gen, t0)
	policyKey, bindingKey := "ValidatingAdmissionPolicy/"+WriteProtectionPolicy, "ValidatingAdmissionPolicyBinding/"+WriteProtectionPolicy
	want := FenceRecord{
		UntrustedGeneration: 4, UntrustedUID: "cr-uid", RepairedAt: t0,
		Policy: appliedOf(kube.objs[policyKey]), Binding: appliedOf(kube.objs[bindingKey]),
	}
	if err != nil || !repaired || record == nil || *record != want || want.Policy.UID == "" || want.Binding.UID == "" {
		t.Fatalf("first ensure = %+v, %v, %v; want %+v", record, repaired, err, want)
	}
	ann := kube.objs[policyKey].GetAnnotations()
	if ann[AnnotationUntrustedGeneration] != "4" || ann[AnnotationSettled] != "false" || ann[AnnotationUntrustedUID] != "cr-uid" || ann[AnnotationAppliedPolicy] != want.Policy.String() {
		t.Errorf("annotations %v", ann)
	}
	applies := kube.applies
	again, repaired, err := EnsureWriteProtection(ctx, kube, testID, gen, t0.Add(time.Hour))
	if err != nil || repaired || again == nil || *again != *record || kube.applies != applies {
		t.Fatalf("second ensure = %+v, %v, %v (%d applies)", again, repaired, err, kube.applies-applies)
	}
	// Without a OpenGPUaaS there is nothing untrusted, but the record is
	// still made, to be settled.
	kube = &memKube{objs: map[string]*unstructured.Unstructured{}}
	if record, _, err := EnsureWriteProtection(ctx, kube, testID, noCR, t0); err != nil || record.UntrustedGeneration != 0 || record.Settled {
		t.Fatalf("without a OpenGPUaaS: %+v, %v", record, err)
	}
	// A record a cluster administrator mangled is a problem, repaired.
	kube.objs["ValidatingAdmissionPolicy/"+WriteProtectionPolicy].SetAnnotations(map[string]string{AnnotationUntrustedGeneration: "x"})
	if _, err := CheckWriteProtection(ctx, kube, testID); err == nil {
		t.Error("a mangled record accepted")
	}
	// The OpenGPUaaS cannot be read: the protection is applied all the
	// same, nothing recorded as untrusted yet and the record unsettled.
	kube = &memKube{objs: map[string]*unstructured.Unstructured{}}
	failing := func(context.Context) (int64, string, error) { return 0, "", errors.New("unavailable") }
	if record, repaired, err := EnsureWriteProtection(ctx, kube, testID, failing, t0); err != nil || !repaired || record.UntrustedGeneration != 0 || record.Settled {
		t.Fatalf("with the OpenGPUaaS unreadable: %+v, %v, %v", record, repaired, err)
	}
	if _, err := CheckWriteProtection(ctx, kube, testID); err != nil {
		t.Fatalf("not in place after a failed read: %v", err)
	}
}

// TestWriteProtectionChangedSinceApplied: a policy or binding whose spec
// changed since the operator applied it, even back to what the operator
// renders, or that was created again, is repaired and the OpenGPUaaS
// untrusted; a policy without a record is recorded as it is.
func TestWriteProtectionChangedSinceApplied(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	cr := func(context.Context) (int64, string, error) { return 7, "cr-uid", nil }
	policyKey, bindingKey := "ValidatingAdmissionPolicy/"+WriteProtectionPolicy, "ValidatingAdmissionPolicyBinding/"+WriteProtectionPolicy
	for name, change := range map[string]func(k *memKube){
		// Loosened and put back: only the generation tells.
		"policy changed and changed back": func(k *memKube) { k.objs[policyKey].SetGeneration(k.objs[policyKey].GetGeneration() + 2) },
		"binding changed and changed back": func(k *memKube) {
			k.objs[bindingKey].SetGeneration(k.objs[bindingKey].GetGeneration() + 2)
		},
		"binding created again": func(k *memKube) { k.objs[bindingKey].SetUID("another") },
		"policy created again":  func(k *memKube) { k.objs[policyKey].SetUID("another") },
	} {
		t.Run(name, func(t *testing.T) {
			kube := &memKube{objs: map[string]*unstructured.Unstructured{}}
			if _, _, err := EnsureWriteProtection(ctx, kube, testID, noCR, t0); err != nil {
				t.Fatal(err)
			}
			change(kube)
			_, err := CheckWriteProtection(ctx, kube, testID)
			var ng *NotGuardingError
			if !errors.As(err, &ng) || !strings.Contains(err.Error(), "created again or changed since the operator applied it") {
				t.Fatalf("check = %v", err)
			}
			record, repaired, err := EnsureWriteProtection(ctx, kube, testID, cr, t0.Add(time.Hour))
			if err != nil || !repaired || record.UntrustedGeneration != 7 || record.Settled || record.RepairedAt != t0.Add(time.Hour) {
				t.Fatalf("repair = %+v, %v, %v", record, repaired, err)
			}
			if got, err := CheckWriteProtection(ctx, kube, testID); err != nil || *got != *record {
				t.Fatalf("after the repair: %+v, %v", got, err)
			}
		})
	}
	// Without a record: recorded settled, nothing untrusted, then guarded.
	kube := &memKube{objs: map[string]*unstructured.Unstructured{}}
	if err := ApplyWriteProtection(ctx, kube, testID, nil); err != nil {
		t.Fatal(err)
	}
	record, repaired, err := EnsureWriteProtection(ctx, kube, testID, cr, t0)
	if err != nil || repaired || record == nil || !record.Settled || record.UntrustedGeneration != 0 || record.Policy != appliedOf(kube.objs[policyKey]) {
		t.Fatalf("adopt = %+v, %v, %v", record, repaired, err)
	}
	kube.objs[policyKey].SetGeneration(kube.objs[policyKey].GetGeneration() + 1)
	if _, err := CheckWriteProtection(ctx, kube, testID); err == nil {
		t.Error("a change after the adoption was not seen")
	}
}

// TestCheckTrustIdentityAndDeletion: once settled, a OpenGPUaaS with
// another UID than the record's is trusted when it was created more than a
// settle period after the due time; the one the record names is trusted
// past the untrusted generation, but deleted after the settling read it
// needs one more generation (a review) before anything is removed, whatever
// its deletionTimestamp says.
func TestCheckTrustIdentityAndDeletion(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	r := &Reconciler{FenceSettle: 30 * time.Second, Now: func() time.Time { return t0.Add(time.Hour) }}
	settled := &FenceRecord{UntrustedGeneration: 5, UntrustedUID: "old", RepairedAt: t0, Settled: true}
	unsettled := *settled
	unsettled.Settled = false
	deletedAtSettle := *settled
	deletedAtSettle.UntrustedDeleted = true
	adopted := &FenceRecord{Settled: true}
	at := func(d time.Duration) *metav1.Time { ts := metav1.NewTime(t0.Add(d).Truncate(time.Second)); return &ts }
	for name, c := range map[string]struct {
		record  *FenceRecord
		uid     string
		gen     int64
		created time.Duration
		deleted *metav1.Time
		trusted bool
	}{
		"same UID, untrusted generation":           {settled, "old", 5, -time.Hour, nil, false},
		"same UID, reviewed":                       {settled, "old", 6, -time.Hour, nil, true},
		"another UID, created after the margin":    {settled, "new", 1, 61 * time.Second, nil, true},
		"another UID, created within the margin":   {settled, "new", 1, 59 * time.Second, nil, false},
		"another UID, created at the margin":       {settled, "new", 1, 60 * time.Second, nil, false},
		"another UID, reviewed but created early":  {settled, "new", 9, 40 * time.Second, nil, false},
		"another UID, not settled":                 {&unsettled, "new", 1, time.Hour, nil, false},
		"none at the repair, created later":        {&FenceRecord{UntrustedGeneration: 3, RepairedAt: t0, Settled: true}, "new", 1, time.Hour, nil, true},
		"adopted record, created before":           {adopted, "any", 1, -time.Hour, nil, true},
		"deleted after settling, no review":        {settled, "old", 6, -time.Hour, at(time.Hour), false},
		"deleted after settling, reviewed":         {settled, "old", 7, -time.Hour, at(time.Hour), true},
		"deleted after settling, skewed timestamp": {settled, "old", 6, -time.Hour, at(-time.Minute), false},
		"deleted at the settle read, counted":      {&deletedAtSettle, "old", 6, -time.Hour, at(time.Hour), true},
		"deleted at the settle read, not reviewed": {&deletedAtSettle, "old", 5, -time.Hour, at(time.Hour), false},
		"another UID, deleted, created after":      {settled, "new", 2, time.Hour, at(time.Hour), true},
	} {
		t.Run(name, func(t *testing.T) {
			cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{
				Name: v1alpha1.OpenGPUaaSName, UID: types.UID(c.uid), Generation: c.gen,
				CreationTimestamp: *at(c.created), DeletionTimestamp: c.deleted,
			}}
			_, untrusted := r.checkTrust(cr, c.record)
			if untrusted == c.trusted {
				t.Fatalf("untrusted = %v, want trusted %v (%+v)", untrusted, c.trusted, cr.Status.Conditions)
			}
			if c.trusted {
				return
			}
			cond := cr.Status.Conditions[0]
			switch {
			case c.record.Settled && c.uid != c.record.UntrustedUID:
				if cond.Reason != "CreatedDuringRepair" || !strings.Contains(cond.Message, "creates it again after") {
					t.Errorf("condition %+v", cond)
				}
			case c.deleted != nil && c.record.Settled && c.gen > c.record.UntrustedGeneration:
				if cond.Reason != "DeletedUnreviewed" || !strings.Contains(cond.Message, "spec.reviewed") {
					t.Errorf("condition %+v", cond)
				}
			}
		})
	}
}

// TestProtectSettles: until the settle period after the repair is over,
// every generation the operator reads is untrusted; the first read after
// it settles the record; a later generation is trusted.
func TestProtectSettles(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	now := t0
	kube := &memKube{objs: map[string]*unstructured.Unstructured{}, cr: &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName, Generation: 3}}}
	r := &Reconciler{Kube: kube, OperatorNamespace: "opengpuaas-operator", OperatorUID: testID.UID, FenceSettle: 30 * time.Second, Now: func() time.Time { return now }}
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

// TestProtectRecordsDeletion: the settling read records whether the
// OpenGPUaaS was already deleted, so that its deletion is counted in the
// untrusted generation and a review after it is trusted.
func TestProtectRecordsDeletion(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	now := t0
	// The deletionTimestamp is far behind the operator's clock: it plays no
	// part.
	deleted := metav1.NewTime(t0.Add(-24 * time.Hour))
	kube := &memKube{objs: map[string]*unstructured.Unstructured{}, cr: &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName, UID: "cr-uid", Generation: 4, DeletionTimestamp: &deleted}}}
	r := &Reconciler{Kube: kube, OperatorNamespace: "opengpuaas-operator", OperatorUID: testID.UID, FenceSettle: 30 * time.Second, Now: func() time.Time { return now }}
	if _, err := r.Protect(ctx); err != nil {
		t.Fatal(err)
	}
	now = t0.Add(31 * time.Second)
	record, err := r.Protect(ctx)
	if err != nil || !record.Settled || !record.UntrustedDeleted || record.UntrustedGeneration != 4 {
		t.Fatalf("settled record %+v, %v", record, err)
	}
	if stored, _ := recordFrom(kube.objs["ValidatingAdmissionPolicy/"+WriteProtectionPolicy].GetAnnotations()); stored == nil || !stored.UntrustedDeleted {
		t.Fatalf("stored record %+v", stored)
	}
	cr := kube.cr.DeepCopy()
	cr.Generation = 5
	if _, untrusted := r.checkTrust(cr, record); untrusted {
		t.Errorf("a review after a deletion counted at the settle read is untrusted: %+v", cr.Status.Conditions)
	}
}
