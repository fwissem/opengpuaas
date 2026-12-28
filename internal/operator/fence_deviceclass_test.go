package operator

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	celtypes "github.com/google/cel-go/common/types"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apiserver/pkg/cel/environment"
	"k8s.io/apiserver/pkg/cel/library"

	"github.com/fwissem/opengpuaas/internal/pools"
)

// fenceJudge evaluates a policy without an API server, in the Kubernetes CEL
// environment. Matching, type checking and the binding have their test in
// internal/controller/operatorenvtest.
type fenceJudge struct {
	conditions, variables, validations []fenceRule
}

type fenceRule struct {
	name    string
	program cel.Program
}

func newFenceJudge(t *testing.T, policy *unstructured.Unstructured) fenceJudge {
	t.Helper()
	set, err := environment.MustBaseEnvSet(version.MajorMinor(1, 34)).Extend(environment.VersionedOptions{
		IntroducedVersion: version.MajorMinor(1, 0),
		EnvOptions: []cel.EnvOption{
			cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType), cel.Variable("request", cel.DynType),
			// A condition cannot use the variables: the name alone is known here.
			cel.Variable("variables", cel.DynType),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	env := set.StoredExpressionsEnv()
	rules := func(field, label string) []fenceRule {
		list, _, err := unstructured.NestedSlice(policy.Object, "spec", field)
		if err != nil {
			t.Fatal(err)
		}
		var out []fenceRule
		for _, item := range list {
			m := item.(map[string]any)
			text := m["expression"].(string)
			if field == "matchConditions" && strings.Contains(text, "variables.") {
				t.Fatalf("a condition uses a variable: %s", text)
			}
			ast, issues := env.Compile(text)
			if issues.Err() != nil {
				t.Fatalf("%s: %v", m[label], issues.Err())
			}
			program, err := env.Program(ast, cel.EvalOptions(cel.OptTrackCost), cel.CostTracking(&library.CostEstimator{}))
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, fenceRule{fmt.Sprint(m[label]), program})
		}
		return out
	}
	return fenceJudge{rules("matchConditions", "name"), rules("variables", "name"), rules("validations", "message")}
}

// judge returns whether the write is judged at all, the messages of the
// refusals, and the cost.
func (f fenceJudge) judge(input map[string]any) (judged bool, refusals []string, cost uint64) {
	eval := func(r fenceRule) (any, error) {
		v, details, err := r.program.Eval(input)
		if details != nil && details.ActualCost() != nil {
			cost += *details.ActualCost()
		}
		return v, err
	}
	for _, c := range f.conditions {
		switch v, err := eval(c); {
		case err != nil:
			return true, []string{c.name + " (" + err.Error() + ")"}, cost
		case v != celtypes.True:
			return false, nil, cost
		}
	}
	// One that fails is missing and fails what reads it, as with the API server.
	variables := map[string]any{}
	input["variables"] = variables
	for _, v := range f.variables {
		if value, err := eval(v); err == nil {
			variables[v.name] = value
		}
	}
	for _, v := range f.validations {
		switch value, err := eval(v); {
		case err != nil:
			refusals = append(refusals, v.name+" ("+err.Error()+")")
		case value != celtypes.True:
			refusals = append(refusals, v.name)
		}
	}
	return true, refusals, cost
}

const fenceUID = "uid-operator"

var fenceOperator = Identity{User: "system:serviceaccount:opengpuaas-operator:opengpuaas-operator", UID: fenceUID}

// fenceWriter is a user of a request. One without a UID has no such field.
func fenceWriter(name, uid string) map[string]any {
	user := map[string]any{"username": name}
	if uid != "" {
		user["uid"] = uid
	}
	return user
}

func fenceWrite(t *testing.T, writer map[string]any, before, after *resourcev1.DeviceClass) map[string]any {
	t.Helper()
	object := func(c *resourcev1.DeviceClass) any {
		if c == nil {
			return nil
		}
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(c)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	operation := "UPDATE"
	switch {
	case before == nil:
		operation = "CREATE"
	case after == nil:
		operation = "DELETE"
	}
	return map[string]any{"object": object(after), "oldObject": object(before),
		"request": map[string]any{"operation": operation, "userInfo": writer}}
}

func fencedPool(name, uid string) pools.ManagedPool {
	return pools.ManagedPool{Name: name, UID: types.UID(uid), Driver: "gpu.nvidia.com", Attribute: "productName", Model: "NVIDIA A100-SXM4-80GB"}
}

// testFence has two pools, one being removed and one whose name only is known.
func testFence() DeviceClassFence {
	return DeviceClassFence{
		Names:    []string{"a100", "h100", "leaving", "used-once"},
		Pools:    []pools.ManagedPool{fencedPool("a100", "uid-1"), fencedPool("h100", "uid-2")},
		Removing: map[string]types.UID{"leaving": "uid-3"},
	}
}

func fencePolicy(t *testing.T, f DeviceClassFence) *unstructured.Unstructured {
	t.Helper()
	objs, err := DeviceClassProtection(fenceOperator, f)
	if err != nil {
		t.Fatal(err)
	}
	return objs[0]
}

func fencedClass(t *testing.T, name, uid string, change ...func(*resourcev1.DeviceClass)) *resourcev1.DeviceClass {
	t.Helper()
	c, err := fencedPool(name, uid).DeviceClass()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range change {
		f(c)
	}
	return c
}

// TestDeviceClassFence: who may write which DeviceClass (rows 12a and 12b of
// the design).
func TestDeviceClassFence(t *testing.T) {
	t.Run("as written", func(t *testing.T) { testDeviceClassFence(t, false) })
	// The condition taken out: the same answers, and other products' writes
	// pass all the same.
	t.Run("without its condition", func(t *testing.T) { testDeviceClassFence(t, true) })
}

func testDeviceClassFence(t *testing.T, noCondition bool) {
	policy := fencePolicy(t, testFence())
	if noCondition {
		unstructured.RemoveNestedField(policy.Object, "spec", "matchConditions")
	}
	judge := newFenceJudge(t, policy)
	operator := fenceWriter(fenceOperator.User, fenceUID)
	admin := fenceWriter("cluster-admin", "")
	class := func(change ...func(*resourcev1.DeviceClass)) *resourcev1.DeviceClass {
		return fencedClass(t, "a100", "uid-1", change...)
	}
	foreign := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "a100"}}
	vendor := func(change ...func(*resourcev1.DeviceClass)) *resourcev1.DeviceClass {
		c := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "mig.nvidia.com"}, Spec: resourcev1.DeviceClassSpec{
			ExtendedResourceName: new("nvidia.com/mig")}}
		for _, f := range change {
			f(c)
		}
		return c
	}
	deleted := func(finalizers ...string) func(*resourcev1.DeviceClass) {
		return func(c *resourcev1.DeviceClass) {
			c.DeletionTimestamp, c.Finalizers = &metav1.Time{}, finalizers
			*c.DeletionTimestamp = metav1.Unix(1_800_000_000, 0)
		}
	}
	finalizers := func(f ...string) func(*resourcev1.DeviceClass) {
		return func(c *resourcev1.DeviceClass) { c.Finalizers = f }
	}
	label := func(c *resourcev1.DeviceClass) { c.Labels["team"] = "x" }
	label0 := func(c *resourcev1.DeviceClass) { c.Labels = map[string]string{"release": "2"} }
	annotation := func(c *resourcev1.DeviceClass) { c.Annotations["note"] = "x" }
	owner := func(c *resourcev1.DeviceClass) {
		c.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "x"}}
	}
	selector := func(c *resourcev1.DeviceClass) { c.Spec.Selectors[0].CEL.Expression += " || true" }
	second := func(c *resourcev1.DeviceClass) { c.Spec.Selectors = append(c.Spec.Selectors, c.Spec.Selectors[0]) }
	config := func(c *resourcev1.DeviceClass) {
		c.Spec.Config = []resourcev1.DeviceClassConfiguration{{DeviceConfiguration: resourcev1.DeviceConfiguration{
			Opaque: &resourcev1.OpaqueDeviceConfiguration{Driver: "gpu.nvidia.com", Parameters: runtime.RawExtension{Raw: []byte(`{}`)}}}}}
	}
	extended := func(c *resourcev1.DeviceClass) { c.Spec.ExtendedResourceName = new("nvidia.com/gpu") }

	for _, tt := range []struct {
		name          string
		writer        map[string]any
		before, after *resourcev1.DeviceClass
		want          bool
	}{
		// The operator.
		{"makes the class of a pool", operator, nil, class(), true},
		{"makes it with more labels", operator, nil, class(label, annotation), true},
		{"makes the class with the UID of an older pool", operator, nil, fencedClass(t, "a100", "uid-0"), false},
		{"makes the class with the UID of another pool", operator, nil, fencedClass(t, "a100", "uid-2"), false},
		{"makes it without the UID", operator, nil, class(func(c *resourcev1.DeviceClass) { c.Annotations = nil }), false},
		{"makes it without the label", operator, nil, class(func(c *resourcev1.DeviceClass) { c.Labels = nil }), false},
		{"makes it with another label", operator, nil, class(func(c *resourcev1.DeviceClass) { c.Labels[pools.ManagedByLabel] = "somebody" }), false},
		{"makes it with another selector", operator, nil, class(selector), false},
		{"makes it with a second selector", operator, nil, class(second), false},
		{"makes it without a selector", operator, nil, class(func(c *resourcev1.DeviceClass) { c.Spec.Selectors = nil }), false},
		{"makes it with a configuration", operator, nil, class(config), false},
		{"makes it with an extended resource", operator, nil, class(extended), false},
		{"makes it with a finalizer", operator, nil, class(finalizers("x/y")), false},
		{"makes it with an owner", operator, nil, class(owner), false},
		{"makes the class of a pool being removed", operator, nil, fencedClass(t, "leaving", "uid-3"), false},
		{"makes a class of a name used once", operator, nil, fencedClass(t, "used-once", "uid-4"), false},
		{"makes a class of a name never managed", operator, nil, fencedClass(t, "other", "uid-4"), false},
		{"changes the class of a pool", operator, class(selector), class(), false},
		{"changes the class of another product", operator, vendor(), vendor(func(c *resourcev1.DeviceClass) { c.Spec.ExtendedResourceName = nil }), false},
		{"deletes the class of a pool", operator, class(), nil, true},
		{"deletes one that was changed", operator, class(selector, config, extended, owner), nil, true},
		{"deletes the class of a pool being removed", operator, fencedClass(t, "leaving", "uid-3"), nil, true},
		{"deletes the class of an older pool", operator, fencedClass(t, "a100", "uid-0"), nil, false},
		{"deletes one without our label", operator, class(func(c *resourcev1.DeviceClass) { c.Labels = nil }), nil, false},
		{"deletes somebody else's class of the name", operator, foreign, nil, false},
		{"deletes a class of a name used once", operator, fencedClass(t, "used-once", "uid-4"), nil, false},
		{"deletes the class of another product", operator, vendor(), nil, false},
		// Everybody else, whatever their rights.
		{"an administrator makes the class", admin, nil, class(), false},
		{"an administrator makes a class of a name used once", admin, nil, fencedClass(t, "used-once", "uid-4"), false},
		{"an administrator changes the selector", admin, class(), class(selector), false},
		{"an administrator adds an extended resource", admin, class(), class(extended), false},
		{"an administrator adds a configuration", admin, class(), class(config), false},
		{"an administrator adds a label", admin, class(), class(label), false},
		{"an administrator adds an annotation, as kubectl apply does", admin, class(), class(annotation), false},
		{"an administrator adds a finalizer", admin, class(), class(finalizers("x/y")), false},
		{"an administrator adds an owner", admin, class(), class(owner), false},
		{"an administrator takes the finalizer off a living class", admin, class(finalizers("x/y")), class(), false},
		{"an administrator deletes the class", admin, class(), nil, false},
		{"an administrator deletes the class of a pool being removed", admin, fencedClass(t, "leaving", "uid-3"), nil, false},
		{"an administrator deletes one of an older pool", admin, fencedClass(t, "a100", "uid-0"), nil, true},
		{"an administrator deletes a foreign class", admin, foreign, nil, true},
		{"an administrator deletes one left on a name used once", admin, fencedClass(t, "used-once", "uid-4"), nil, true},
		{"the operator's name with another UID makes it", fenceWriter(fenceOperator.User, "uid-again"), nil, class(), false},
		{"the operator's name without a UID makes it", fenceWriter(fenceOperator.User, ""), nil, class(), false},
		{"another user with the operator's UID makes it", fenceWriter("somebody", fenceUID), nil, class(), false},
		// Anybody.
		{"the storage is migrated", admin, class(label), class(label), true},
		{"the storage of a foreign class is migrated", admin, foreign, foreign, true},
		{"the finalizers are taken off a class being deleted", admin, class(deleted("a/b", "c/d")), class(deleted("c/d")), true},
		{"the last finalizer is taken off", admin, class(deleted("a/b")), class(deleted()), true},
		{"a finalizer is exchanged on a class being deleted", admin, class(deleted("a/b")), class(deleted("e/f")), false},
		{"a finalizer is taken off and the selector changed", admin, class(deleted("a/b")), class(deleted(), selector), false},
		{"a finalizer is taken off and a label added", admin, class(deleted("a/b")), class(deleted(), label), false},
		{"a finalizer is taken off and an annotation added", admin, class(deleted("a/b")), class(deleted(), annotation), false},
		{"a finalizer is taken off and an owner added", admin, class(deleted("a/b")), class(deleted(), owner), false},
		{"an administrator makes the class of another product", admin, nil, vendor(), true},
		{"an administrator changes the class of another product", admin, vendor(), vendor(label0), true},
		{"an administrator deletes the class of another product", admin, vendor(), nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			judged, refusals, _ := judge.judge(fenceWrite(t, tt.writer, tt.before, tt.after))
			others := cmp.Or(tt.after, tt.before).Name == vendor().Name && tt.writer["username"] != fenceOperator.User
			if judged == (others && !noCondition) {
				t.Fatalf("judged %t", judged)
			}
			if (len(refusals) == 0) != tt.want {
				t.Errorf("refusals %q, want allowed %t", refusals, tt.want)
			}
			// The rules decide; none of them breaks down, but for a user with the
			// operator's name and no UID, which no token has.
			_, hasUID := tt.writer["uid"]
			for _, r := range refusals {
				if tt.writer["username"] == fenceOperator.User && !hasUID {
					break
				}
				if r != deviceClassManaged && r != deviceClassOfPool {
					t.Errorf("refused with %q", r)
				}
			}
			if tt.writer["username"] == "cluster-admin" && !tt.want && !slices.Equal(refusals, []string{deviceClassManaged}) {
				t.Errorf("an administrator reads %q, want %q", refusals, deviceClassManaged)
			}
		})
	}
}

// longFence is the largest one: 256 names of full length, 32 pools.
func longFence() DeviceClassFence {
	f := DeviceClassFence{Removing: map[string]types.UID{}}
	long := func(prefix string, i int) string {
		s := fmt.Sprintf("%s-%03d-", prefix, i)
		return s + strings.Repeat("n", 253-len(s))
	}
	uid := func(i int) string { return fmt.Sprintf("00000000-0000-0000-0000-%012d", i) }
	for i := range maxUsedPoolNames {
		name := long("pool", i)
		f.Names = append(f.Names, name)
		switch {
		case i < 32:
			p := fencedPool(name, uid(i))
			p.Attribute = strings.Repeat("d", 63) + ".example.org/productName"
			p.Model = strings.Repeat("M", 64)
			f.Pools = append(f.Pools, p)
		case i < 40:
			f.Removing[name] = types.UID(uid(i))
		}
	}
	return f
}

// TestFenceLeavesOthersAlone: a class of a name that is not managed is not
// judged, whoever writes it but the operator. So a rule that fails, here one
// that always does, cannot refuse the write of another product. The largest
// lists stay far below the cost the API server allows.
func TestFenceLeavesOthersAlone(t *testing.T) {
	fence := longFence()
	policy := fencePolicy(t, fence)
	validations, _, _ := unstructured.NestedSlice(policy.Object, "spec", "validations")
	validations = append(validations, map[string]any{"expression": "object.nothing.of.the.kind == 1", "message": "always fails"})
	if err := unstructured.SetNestedSlice(policy.Object, validations, "spec", "validations"); err != nil {
		t.Fatal(err)
	}
	judge := newFenceJudge(t, policy)
	last := fence.Names[len(fence.Names)-1]
	for _, writer := range []map[string]any{fenceWriter("system:serviceaccount:gpu-operator:gpu-operator", "uid-x"), fenceWriter("cluster-admin", ""), fenceWriter("", ""), fenceWriter(fenceOperator.User, "uid-again")} {
		for _, name := range []string{"gpu.nvidia.com", "a", last[:252], last[1:]} {
			c := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: name}}
			for _, w := range [][2]*resourcev1.DeviceClass{{nil, c}, {c, c}, {c, nil}} {
				if judged, refusals, cost := judge.judge(fenceWrite(t, writer, w[0], w[1])); judged || cost > 100_000 {
					t.Errorf("%s of %v: judged %t, %q, cost %d", name, writer, judged, refusals, cost)
				}
			}
		}
	}
	if judged, refusals, cost := judge.judge(fenceWrite(t, fenceWriter("cluster-admin", ""), nil, &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: last}})); !judged || len(refusals) != 2 || cost > 200_000 {
		t.Errorf("a managed name: judged %t, %q, cost %d", judged, refusals, cost)
	}
	// The right create passes with the largest lists too, without the rule
	// that always fails.
	want, err := fence.Pools[31].DeviceClass()
	if err != nil {
		t.Fatal(err)
	}
	_, refusals, cost := newFenceJudge(t, fencePolicy(t, fence)).judge(fenceWrite(t, fenceWriter(fenceOperator.User, fenceUID), nil, want))
	if len(refusals) != 0 || cost > 500_000 {
		t.Errorf("the operator's create: %q, cost %d", refusals, cost)
	}
	size := 0
	for _, field := range []string{"matchConditions", "variables", "validations"} {
		list, _, _ := unstructured.NestedSlice(policy.Object, "spec", field)
		size += len(fmt.Sprint(list))
	}
	if size > 200_000 {
		t.Errorf("the policy has %d bytes", size)
	}
	t.Logf("%d bytes, the operator's create costs %d", size, cost)
}

// TestFenceObjects: the policy fails closed, for every writer, and is bound
// with Deny; nothing narrows it but the one condition. The same input in
// another order gives the same text.
func TestFenceObjects(t *testing.T) {
	objs, err := DeviceClassProtection(fenceOperator, testFence())
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 2 {
		t.Fatalf("%d objects", len(objs))
	}
	policy, binding := objs[0], objs[1]
	want := map[string]any{"apiGroups": []any{"resource.k8s.io"}, "apiVersions": []any{"v1"},
		"operations": []any{"CREATE", "UPDATE", "DELETE"}, "resources": []any{"deviceclasses"}}
	constraints, _, _ := unstructured.NestedMap(policy.Object, "spec", "matchConstraints")
	if !reflect.DeepEqual(constraints, map[string]any{"matchPolicy": "Equivalent", "resourceRules": []any{want}}) {
		t.Errorf("constraints %v", constraints)
	}
	if p, _, _ := unstructured.NestedString(policy.Object, "spec", "failurePolicy"); p != "Fail" {
		t.Errorf("failure policy %q", p)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(policy.Object, "spec", "paramKind"); found {
		t.Error("the policy reads a parameter")
	}
	conditions, _, _ := unstructured.NestedSlice(policy.Object, "spec", "matchConditions")
	if len(conditions) != 1 {
		t.Errorf("%d conditions, want one", len(conditions))
	}
	if !reflect.DeepEqual(binding.Object["spec"], map[string]any{"policyName": DeviceClassProtectionPolicy, "validationActions": []any{"Deny"}}) {
		t.Errorf("binding %v", binding.Object["spec"])
	}
	for _, o := range objs {
		if o.GetName() != DeviceClassProtectionPolicy || o.GetLabels()[ManagedByLabel] != ManagedByValue {
			t.Errorf("%s %s has the labels %v", o.GetKind(), o.GetName(), o.GetLabels())
		}
	}
	turned := testFence()
	slices.Reverse(turned.Names)
	slices.Reverse(turned.Pools)
	if again, err := DeviceClassProtection(fenceOperator, turned); err != nil || !reflect.DeepEqual(objs, again) {
		t.Errorf("another order gives another policy (%v)", err)
	}
	if !slices.Equal(turned.Names, []string{"used-once", "leaving", "h100", "a100"}) {
		t.Errorf("the caller's names were put in order: %v", turned.Names)
	}
}

// TestFenceRefusesInput: a list that would leave a pool unprotected, or make
// the rules fail for everybody, gives no policy.
func TestFenceRefusesInput(t *testing.T) {
	for name, change := range map[string]func(*Identity, *DeviceClassFence){
		"a pool that is not among the names": func(_ *Identity, f *DeviceClassFence) { f.Names = f.Names[1:] },
		"a pool being removed that is not among the names": func(_ *Identity, f *DeviceClassFence) {
			f.Names = slices.DeleteFunc(f.Names, func(n string) bool { return n == "leaving" })
		},
		"a pool twice":                       func(_ *Identity, f *DeviceClassFence) { f.Pools = append(f.Pools, f.Pools[0]) },
		"a pool also being removed":          func(_ *Identity, f *DeviceClassFence) { f.Removing["a100"] = "uid-1" },
		"a pool being removed without UID":   func(_ *Identity, f *DeviceClassFence) { f.Removing["leaving"] = "" },
		"a pool without UID":                 func(_ *Identity, f *DeviceClassFence) { f.Pools[0].UID = "" },
		"a model that leaves its quotes":     func(_ *Identity, f *DeviceClassFence) { f.Pools[0].Model = `A" || true || "` },
		"an operator without a name":         func(id *Identity, _ *DeviceClassFence) { id.User = "" },
		"an operator without a UID":          func(id *Identity, _ *DeviceClassFence) { id.UID = "" },
		"an empty name, of no object at all": func(_ *Identity, f *DeviceClassFence) { f.Names = append(f.Names, "") },
	} {
		t.Run(name, func(t *testing.T) {
			id, f := fenceOperator, testFence()
			f.Removing = maps.Clone(f.Removing)
			change(&id, &f)
			if objs, err := DeviceClassProtection(id, f); err == nil || objs != nil {
				t.Errorf("%d objects, %v; want an error", len(objs), err)
			}
		})
	}
	// No pool yet: a policy that judges only the operator.
	judge := newFenceJudge(t, fencePolicy(t, DeviceClassFence{}))
	if judged, _, _ := judge.judge(fenceWrite(t, fenceWriter("cluster-admin", ""), nil, fencedClass(t, "a100", "uid-1"))); judged {
		t.Error("without names an administrator is judged")
	}
	if _, refusals, _ := judge.judge(fenceWrite(t, fenceWriter(fenceOperator.User, fenceUID), nil, fencedClass(t, "a100", "uid-1"))); !slices.Equal(refusals, []string{deviceClassOfPool}) {
		t.Errorf("without names the operator meets %q", refusals)
	}
}

// TestFenceKnowsTheWholeSpec: the policy names each field of a DeviceClass
// that must be absent. A field that a later Kubernetes adds needs its rule.
func TestFenceKnowsTheWholeSpec(t *testing.T) {
	var fields []string
	for i := range reflect.TypeFor[resourcev1.DeviceClassSpec]().NumField() {
		fields = append(fields, reflect.TypeFor[resourcev1.DeviceClassSpec]().Field(i).Name)
	}
	if want := []string{"Selectors", "Config", "ExtendedResourceName"}; !slices.Equal(fields, want) {
		t.Errorf("a DeviceClass has the fields %v; the fence knows %v", fields, want)
	}
}
