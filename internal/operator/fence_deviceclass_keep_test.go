package operator

import (
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

const (
	fenceKey        = vap + "/" + DeviceClassProtectionPolicy
	fenceBindingKey = vapBinding + "/" + DeviceClassProtectionPolicy
)

// fenceRig has the policies of an installed application and the pool a, in use
// with its fence.
func fenceRig(t *testing.T) *poolRig {
	t.Helper()
	g := newPoolRig(t)
	g.with(userPolicy)
	g.add("a", cardA)
	g.look()
	g.want("before", "a", true, ReasonPoolAccepted)
	if g.objs[fenceKey] == nil || g.objs[fenceBindingKey] == nil {
		t.Fatalf("no fence after the first look: %q", g.writes)
	}
	g.writes = nil
	return g
}

// fenceWrites are the writes of the fence.
func (g *poolRig) fenceWrites() []string {
	return slices.DeleteFunc(slices.Clone(g.writes), func(w string) bool { return !strings.HasSuffix(w, "/"+DeviceClassProtectionPolicy) })
}

func (g *poolRig) wantFenceWrites(when string, writes ...string) {
	g.t.Helper()
	if got := g.fenceWrites(); !slices.Equal(got, writes) {
		g.t.Errorf("%s: written %q, want %q", when, got, writes)
	}
	g.writes = nil
}

// changeSpec writes the spec of a policy or binding by hand.
func (g *poolRig) changeSpec(key string, f func(spec map[string]any)) {
	u := g.objs[key].DeepCopy()
	f(u.Object["spec"].(map[string]any))
	g.store(key, u)
}

// theFence is what DeviceClassProtection writes for the pool a and these names.
func (g *poolRig) theFence(f DeviceClassFence) []*unstructured.Unstructured {
	g.t.Helper()
	want, err := DeviceClassProtection(g.r.identity(), f)
	if err != nil {
		g.t.Fatal(err)
	}
	return want
}

func (g *poolRig) poolA() pools.ManagedPool {
	return pools.ManagedPool{Name: "a", UID: g.class("a").UID, Driver: "gpu.example.com", Attribute: DefaultProductAttribute, Model: cardA}
}

func (g *poolRig) wantFence(when string, f DeviceClassFence) {
	g.t.Helper()
	for i, key := range []string{fenceKey, fenceBindingKey} {
		want, live := g.theFence(f)[i], g.objs[key]
		if live == nil {
			g.t.Errorf("%s: no %s", when, key)
			continue
		}
		if !reflect.DeepEqual(want.Object["spec"], live.Object["spec"]) || !reflect.DeepEqual(want.GetLabels(), live.GetLabels()) {
			g.t.Errorf("%s: %s is\n%v\nwant\n%v", when, key, live.Object, want.Object)
		}
	}
}

// Without a managed pool nothing asks for the fence, and with one it is made
// at the look that takes the pool, the policy first, and then left alone.
func TestFenceMade(t *testing.T) {
	t.Parallel()
	g := newPoolRig(t)
	g.with(userPolicy)
	asked := []string{}
	g.before = func(r string) error { asked = append(asked, r); return nil }
	g.look()
	if i := slices.IndexFunc(asked, func(r string) bool { return strings.Contains(r, DeviceClassProtectionPolicy) }); i >= 0 {
		t.Errorf("without a managed pool: %q", asked[i])
	}
	g.before = nil
	g.writes = nil
	g.add("a", cardA)
	g.look()
	g.wantFenceWrites("the first pool", "create "+fenceKey, "create "+fenceBindingKey)
	g.wantFence("the first pool", DeviceClassFence{Names: []string{"a"}, Pools: []pools.ManagedPool{g.poolA()}})
	g.look()
	g.wantFenceWrites("the next look")
}

// A look without the application writes no fence: after an uninstall nobody
// puts it back, so whoever deletes it is rid of it.
func TestFenceNotWithoutApplication(t *testing.T) {
	t.Parallel()
	g := fenceRig(t)
	for _, key := range []string{vap + "/" + userPolicy, fenceKey, fenceBindingKey} {
		delete(g.objs, key)
	}
	g.look()
	g.wantFenceWrites("no policy of the application")

	// The same when the last policy goes during the look.
	g = fenceRig(t)
	delete(g.objs, fenceKey)
	delete(g.objs, fenceBindingKey)
	g.setVariable(userPolicy, managedNamesList, "[]")
	g.writes = nil
	g.once("patch "+vap+"/"+userPolicy, func() error { delete(g.objs, vap+"/"+userPolicy); return nil })
	g.look()
	g.wantFenceWrites("the last policy goes during the look")
}

// The DeviceClass of a pool made by hand is not taken from its administrators,
// also when its name was noted with a class. One that a refused spec names is
// no such pool.
func TestFenceLeavesHandMade(t *testing.T) {
	t.Parallel()
	g := newPoolRig(t)
	g.install("mine")
	g.with(userPolicy)
	g.note("mine")
	g.writes = nil
	g.look()
	g.wantFenceWrites("a pool made by hand only")

	g = fenceRig(t)
	u := g.objs["OpenGPUaaS/"+v1alpha1.OpenGPUaaSName].DeepCopy()
	if err := unstructured.SetNestedStringSlice(u.Object, []string{"a"}, "spec", "pools"); err != nil {
		t.Fatal(err)
	}
	g.store("OpenGPUaaS/"+v1alpha1.OpenGPUaaSName, u)
	if err := g.r.keepDeviceClassFence(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.wantFenceWrites("a refused spec")

	g.setVariable(DeviceClassProtectionPolicy, managedNamesList, `["a", "mine"]`)
	g.setVariable(userPolicy, managedNamesList, `["a", "mine"]`)
	u = g.objs["OpenGPUaaS/"+v1alpha1.OpenGPUaaSName].DeepCopy()
	if err := unstructured.SetNestedStringSlice(u.Object, []string{"mine"}, "status", "appliedSpec", "pools"); err != nil {
		t.Fatal(err)
	}
	g.store("OpenGPUaaS/"+v1alpha1.OpenGPUaaSName, u)
	if err := g.r.keepDeviceClassFence(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.wantFence("a pool made by hand in the lists", DeviceClassFence{Names: []string{"a"}, Pools: []pools.ManagedPool{g.poolA()}})
}

// Whatever was changed by hand is put back at the next look, each time in one
// write, and the one after it writes nothing.
func TestFencePutBack(t *testing.T) {
	t.Parallel()
	policy, binding := "patch "+fenceKey, "patch "+fenceBindingKey
	constraints := func(spec map[string]any) map[string]any { return spec["matchConstraints"].(map[string]any) }
	resourceRule := func(spec map[string]any) map[string]any {
		return constraints(spec)["resourceRules"].([]any)[0].(map[string]any)
	}
	variable := func(name, text string) func(*poolRig) {
		return func(g *poolRig) { g.setVariable(DeviceClassProtectionPolicy, name, text) }
	}
	spec := func(key string, f func(map[string]any)) func(*poolRig) {
		return func(g *poolRig) { g.changeSpec(key, f) }
	}
	selector := map[string]any{"matchLabels": map[string]any{"x": "y"}}
	for _, tt := range []struct {
		name   string
		change func(*poolRig)
		writes []string
	}{
		{"the policy deleted", func(g *poolRig) { delete(g.objs, fenceKey) }, []string{"create " + fenceKey}},
		{"the binding deleted", func(g *poolRig) { delete(g.objs, fenceBindingKey) }, []string{"create " + fenceBindingKey}},
		{"both deleted", func(g *poolRig) { delete(g.objs, fenceKey); delete(g.objs, fenceBindingKey) }, []string{"create " + fenceKey, "create " + fenceBindingKey}},
		{"the condition taken out", spec(fenceKey, func(s map[string]any) { delete(s, "matchConditions") }), []string{policy}},
		{"a condition added", spec(fenceKey, func(s map[string]any) {
			s["matchConditions"] = append(s["matchConditions"].([]any), map[string]any{"name": "never", "expression": "false"})
		}), []string{policy}},
		{"it fails open", spec(fenceKey, func(s map[string]any) { s["failurePolicy"] = "Ignore" }), []string{policy}},
		{"a parameter", spec(fenceKey, func(s map[string]any) { s["paramKind"] = map[string]any{"apiVersion": "v1", "kind": "ConfigMap"} }), []string{policy}},
		{"a namespace selector", spec(fenceKey, func(s map[string]any) { constraints(s)["namespaceSelector"] = selector }), []string{policy}},
		{"an object selector", spec(fenceKey, func(s map[string]any) { constraints(s)["objectSelector"] = selector }), []string{policy}},
		{"a resource left out", spec(fenceKey, func(s map[string]any) {
			constraints(s)["excludeResourceRules"] = []any{map[string]any{"apiGroups": []any{"*"}, "apiVersions": []any{"*"}, "operations": []any{"*"}, "resources": []any{"*"}}}
		}), []string{policy}},
		{"one name only", spec(fenceKey, func(s map[string]any) { resourceRule(s)["resourceNames"] = []any{"b"} }), []string{policy}},
		{"no delete", spec(fenceKey, func(s map[string]any) { resourceRule(s)["operations"] = []any{"CREATE", "UPDATE"} }), []string{policy}},
		{"no rule", spec(fenceKey, func(s map[string]any) { s["validations"] = s["validations"].([]any)[:1] }), []string{policy}},
		{"the name taken out", variable(managedNamesList, "[]"), []string{policy}},
		{"names nobody can read", variable(managedNamesList, "dyn(1)"), []string{policy}},
		{"the pool taken out", variable("poolClasses", "{}"), []string{policy}},
		{"the names' variable taken out", variable(managedNamesList, ""), []string{policy}},
		{"its label gone", func(g *poolRig) {
			u := g.objs[fenceKey].DeepCopy()
			u.SetLabels(nil)
			g.store(fenceKey, u)
		}, []string{policy}},
		{"only a warning", spec(fenceBindingKey, func(s map[string]any) { s["validationActions"] = []any{"Warn"} }), []string{binding}},
		{"bound for some", spec(fenceBindingKey, func(s map[string]any) { s["matchResources"] = map[string]any{"objectSelector": selector} }), []string{binding}},
		{"bound with a parameter", spec(fenceBindingKey, func(s map[string]any) { s["paramRef"] = map[string]any{"name": "x"} }), []string{binding}},
		{"bound to another policy", spec(fenceBindingKey, func(s map[string]any) { s["policyName"] = "other" }), []string{binding}},
		{"the operator's account made again", func(g *poolRig) { g.r.OperatorUID = "uid-again" }, []string{policy}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := fenceRig(t)
			tt.change(g)
			g.writes = nil
			if tt.name == "the operator's account made again" {
				if err := g.r.keepDeviceClassFence(t.Context()); err != nil { // the other protections settle for minutes first
					t.Fatal(err)
				}
			} else {
				g.look()
			}
			g.wantFenceWrites("the look", tt.writes...)
			g.wantFence("the look", DeviceClassFence{Names: []string{"a"}, Pools: []pools.ManagedPool{g.poolA()}})
			if err := g.r.keepDeviceClassFence(t.Context()); err != nil {
				t.Fatal(err)
			}
			g.wantFenceWrites("the next look")
		})
	}
}

// The DeviceClasses of other products can be written at every moment of a
// look, whatever state of the fence it begins with. A write in two steps, that
// takes the condition out first, would refuse them in between.
func TestFenceNeverStopsOthers(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*poolRig){
		"not there":      func(g *poolRig) { delete(g.objs, fenceKey); delete(g.objs, fenceBindingKey) },
		"no condition":   func(g *poolRig) { g.changeSpec(fenceKey, func(s map[string]any) { delete(s, "matchConditions") }) },
		"another change": func(g *poolRig) { g.setVariable(DeviceClassProtectionPolicy, "poolClasses", "{}") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := fenceRig(t)
			change(g)
			vendor := labelledClass("gpu.nvidia.com", "true", nil)
			looked, version := 0, "none"
			check := func(when string) {
				policy := g.objs[fenceKey]
				if policy == nil || policy.GetResourceVersion() == version {
					return
				}
				looked, version = looked+1, policy.GetResourceVersion()
				judge := newFenceJudge(t, policy)
				for _, writer := range []map[string]any{fenceWriter("gpu-operator", "uid-x"), fenceWriter("cluster-admin", "")} {
					if _, refusals, _ := judge.judge(fenceWrite(t, writer, nil, vendor)); len(refusals) > 0 {
						t.Errorf("before %s, create: %q", when, refusals)
					}
					if _, refusals, _ := judge.judge(fenceWrite(t, writer, vendor, vendor.DeepCopy())); len(refusals) > 0 {
						t.Errorf("before %s, update: %q", when, refusals)
					}
					if _, refusals, _ := judge.judge(fenceWrite(t, writer, vendor, nil)); len(refusals) > 0 {
						t.Errorf("before %s, delete: %q", when, refusals)
					}
				}
			}
			g.before = func(r string) error { check(r); return nil }
			g.look()
			check("the end")
			if looked == 0 {
				t.Error("nothing was judged")
			}
		})
	}
}

// deviceClassesOf are DeviceClasses with the operator's label, by name with the
// UID each says it was made for.
func deviceClassesOf(made map[string]string) []resourcev1.DeviceClass {
	var out []resourcev1.DeviceClass
	for name, uid := range made {
		c := labelledClass(name, "true", map[string]string{ManagedByLabel: ManagedByValue})
		c.Annotations = map[string]string{AnnotationPoolClassUID: uid}
		out = append(out, *c)
	}
	return out
}

// deviceClassFence: which pool may be made, which only removed.
func TestDeviceClassFenceOf(t *testing.T) {
	t.Parallel()
	class := func(name, uid string, change ...func(*v1alpha1.GPUPoolClass)) v1alpha1.GPUPoolClass {
		c := v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid), Finalizers: []string{PoolClassFinalizer}}}
		for _, f := range change {
			f(&c)
		}
		return c
	}
	used := func(name, uid, driver, model string) UsedPoolName {
		return UsedPoolName{Name: name, UID: types.UID(uid), Driver: driver, Model: model}
	}
	pool := func(name, uid string) pools.ManagedPool {
		return pools.ManagedPool{Name: name, UID: types.UID(uid), Driver: "d.example.com", Attribute: "model", Model: "M"}
	}
	b := used("b", "u-b", "d.example.com", "M")
	for _, tt := range []struct {
		name     string
		used     []UsedPoolName
		classes  []v1alpha1.GPUPoolClass
		orphans  map[string]string // DeviceClass to the UID it says, with our label
		pools    []pools.ManagedPool
		removing map[string]types.UID
	}{
		{name: "in use", used: []UsedPoolName{used("a", "u-a", "d.example.com", "M")}, classes: []v1alpha1.GPUPoolClass{class("a", "u-a")}, pools: []pools.ManagedPool{pool("a", "u-a")}},
		{name: "in use, its DeviceClass there", used: []UsedPoolName{used("a", "u-a", "d.example.com", "M")}, classes: []v1alpha1.GPUPoolClass{class("a", "u-a")},
			orphans: map[string]string{"a": "u-a"}, pools: []pools.ManagedPool{pool("a", "u-a")}},
		{name: "being removed", used: []UsedPoolName{used("a", "u-a", "d.example.com", "M")},
			classes:  []v1alpha1.GPUPoolClass{class("a", "u-a", func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = ptr(metav1.Now()) })},
			removing: map[string]types.UID{"a": "u-a"}},
		{name: "removed", used: []UsedPoolName{used("a", "u-a", "d.example.com", "M")}},
		{name: "removed, its DeviceClass left", used: []UsedPoolName{used("a", "u-a", "d.example.com", "M")}, orphans: map[string]string{"a": "u-a"}, removing: map[string]types.UID{"a": "u-a"}},
		{name: "a DeviceClass of a UID that is not noted", used: []UsedPoolName{used("a", "u-a", "d.example.com", "M")}, orphans: map[string]string{"a": "u-x", "c": "u-a", "d": ""}},
		{name: "no finalizer", used: []UsedPoolName{used("a", "u-a", "d.example.com", "M")}, classes: []v1alpha1.GPUPoolClass{class("a", "u-a", func(c *v1alpha1.GPUPoolClass) { c.Finalizers = nil })}},
		{name: "another UID", used: []UsedPoolName{used("a", "u-a", "d.example.com", "M")}, classes: []v1alpha1.GPUPoolClass{class("a", "u-x")}},
		{name: "a name of the hand-made list", used: []UsedPoolName{used("a", "", "", "")}, classes: []v1alpha1.GPUPoolClass{class("a", "")}},
		{name: "no driver noted", used: []UsedPoolName{used("a", "u-a", "", "M")}, classes: []v1alpha1.GPUPoolClass{class("a", "u-a")}, removing: map[string]types.UID{"a": "u-a"}},
		{name: "two drivers noted", used: []UsedPoolName{used("a", "u-a", "d.example.com", "M"), used("a", "u-a", "e.example.com", "M")},
			classes: []v1alpha1.GPUPoolClass{class("a", "u-a")}, removing: map[string]types.UID{"a": "u-a"}},
		{name: "a model that no selector can hold", used: []UsedPoolName{used("a", "u-a", "d.example.com", `M"`)}, classes: []v1alpha1.GPUPoolClass{class("a", "u-a")}, removing: map[string]types.UID{"a": "u-a"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := deviceClassFence(append(tt.used, b), append(tt.classes, class("b", "u-b")), deviceClassesOf(tt.orphans), "model")
			wantPools := append(tt.pools, pool("b", "u-b"))
			if !slices.Equal(f.Pools, wantPools) || !maps.Equal(f.Removing, tt.removing) {
				t.Errorf("pools %v, removing %v, want %v and %v", f.Pools, f.Removing, wantPools, tt.removing)
			}
			if want := managedNames(append(tt.used, b)); !slices.Equal(f.Names, want) {
				t.Errorf("names %q, want %q", f.Names, want)
			}
			if _, err := DeviceClassProtection(fenceOperator, f); err != nil {
				t.Errorf("no rules: %v", err)
			}
		})
	}
}

// A name in the fence is never taken out while another list of the operator has
// it; the pool that is gone can no longer be made; the selectors follow the
// settings. One that only the fence has came by hand: it may be another
// product's, and goes.
func TestFenceFollows(t *testing.T) {
	t.Parallel()
	g := fenceRig(t)
	uid := g.class("a").UID
	g.setVariable(DeviceClassProtectionPolicy, managedNamesList, `["a", "vendor.example.com"]`)
	g.look()
	g.wantFence("another product's name", DeviceClassFence{Names: []string{"a"}, Pools: []pools.ManagedPool{g.poolA()}})

	g.setVariable(userPolicy, managedNamesList, `["a", "old"]`) // the used names were lost and confirmed since
	g.setVariable(DeviceClassProtectionPolicy, managedNamesList, `["a", "", "old", "vendor.example.com"]`)
	g.look()
	g.wantFence("a name of before", DeviceClassFence{Names: []string{"a", "old"}, Pools: []pools.ManagedPool{g.poolA()}})

	u := g.objs["OpenGPUaaS/"+v1alpha1.OpenGPUaaSName].DeepCopy()
	if err := unstructured.SetNestedField(u.Object, "productName", "status", "appliedSpec", "attributes", "product"); err != nil {
		t.Fatal(err)
	}
	g.store("OpenGPUaaS/"+v1alpha1.OpenGPUaaSName, u)
	p := g.poolA()
	p.Attribute = "productName"
	if err := g.r.keepDeviceClassFence(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.wantFence("another attribute", DeviceClassFence{Names: []string{"a", "old"}, Pools: []pools.ManagedPool{p}})

	g.change("a", func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = ptr(metav1.NewTime(g.now)) })
	if err := g.r.keepDeviceClassFence(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.wantFence("being removed", DeviceClassFence{Names: []string{"a", "old"}, Removing: map[string]types.UID{"a": uid}})

	delete(g.objs, "GPUPoolClass/a")
	if err := g.r.keepDeviceClassFence(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.wantFence("gone", DeviceClassFence{Names: []string{"a", "old"}})
}

// What cannot be read is not guessed: nothing is written, the look says so,
// and the next one repairs. A write that fails is tried again likewise, and
// what somebody else wrote between the read and the write is read again.
func TestFenceFailures(t *testing.T) {
	t.Parallel()
	for _, request := range []string{
		"get " + fenceKey, "get " + fenceBindingKey, "list GPUPoolClass", "list DeviceClass", "get OpenGPUaaS/" + v1alpha1.OpenGPUaaSName,
		"get " + vap + "/" + PoolClassProtectionPolicy, "patch " + fenceKey,
	} {
		t.Run(request, func(t *testing.T) {
			t.Parallel()
			g := fenceRig(t)
			g.setVariable(DeviceClassProtectionPolicy, "poolClasses", "{}")
			g.writes = nil
			g.failOn(request)
			if err := g.r.keepDeviceClassFence(t.Context()); err == nil {
				t.Error("no error")
			}
			g.wantFenceWrites(request)
			g.before = nil
			g.look()
			g.wantFenceWrites("the next look", "patch "+fenceKey)
		})
	}
	t.Run("the binding after a stop", func(t *testing.T) {
		t.Parallel()
		g := fenceRig(t)
		delete(g.objs, fenceKey)
		delete(g.objs, fenceBindingKey)
		g.writes = nil
		g.failOn("create " + fenceBindingKey)
		g.fails("the binding is not made")
		g.wantFenceWrites("stopped", "create "+fenceKey)
		g.before = nil
		g.look()
		g.wantFenceWrites("the next look", "create "+fenceBindingKey)
	})
	t.Run("changed meanwhile", func(t *testing.T) {
		t.Parallel()
		g := fenceRig(t)
		g.setVariable(DeviceClassProtectionPolicy, "poolClasses", "{}")
		g.once("patch "+fenceKey, func() error {
			g.setVariable(DeviceClassProtectionPolicy, managedNamesList, `["a", "late"]`)
			g.setVariable(userPolicy, managedNamesList, `["a", "late"]`)
			return nil
		})
		g.look()
		g.wantFence("the look", DeviceClassFence{Names: []string{"a", "late"}, Pools: []pools.ManagedPool{g.poolA()}})
	})
	t.Run("made meanwhile", func(t *testing.T) {
		t.Parallel()
		g := fenceRig(t)
		made := g.objs[fenceKey]
		delete(g.objs, fenceKey)
		g.once("create "+fenceKey, func() error { g.store(fenceKey, made.DeepCopy()); return nil })
		g.look()
		g.wantFence("the look", DeviceClassFence{Names: []string{"a"}, Pools: []pools.ManagedPool{g.poolA()}})
	})
	t.Run("deleted meanwhile", func(t *testing.T) {
		t.Parallel()
		g := fenceRig(t)
		g.setVariable(DeviceClassProtectionPolicy, "poolClasses", "{}")
		g.once("patch "+fenceKey, func() error { delete(g.objs, fenceKey); return nil })
		g.look()
		g.wantFence("the look", DeviceClassFence{Names: []string{"a"}, Pools: []pools.ManagedPool{g.poolA()}})
	})
	t.Run("the other lists cannot be read", func(t *testing.T) {
		t.Parallel()
		g := fenceRig(t)
		g.setVariable(DeviceClassProtectionPolicy, managedNamesList, `["a", "old"]`)
		g.writes = nil
		g.failOn("get " + vap + "/" + userPolicy)
		if err := g.r.keepDeviceClassFence(t.Context()); err == nil {
			t.Error("no error")
		}
		g.wantFenceWrites("not read")
	})
	t.Run("the used names are lost", func(t *testing.T) {
		t.Parallel()
		g := fenceRig(t)
		g.setVariable(DeviceClassProtectionPolicy, "poolClasses", "{}")
		g.lose()
		g.writes = nil
		if err := g.r.keepDeviceClassFence(t.Context()); !errors.Is(err, errPoolNamesLost) {
			t.Errorf("error %v", err)
		}
		g.wantFenceWrites("lost")
	})
}
