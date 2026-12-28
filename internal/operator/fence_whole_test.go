package operator

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestGuardsAreWhole: whatever somebody adds to the policy or the binding of
// a guard, in the lists too, is taken out in one patch. An audit annotation that
// cannot be evaluated would refuse every write the policy judges.
func TestGuardsAreWhole(t *testing.T) {
	t.Parallel()
	sub := func(m map[string]any, field string) map[string]any { return m[field].(map[string]any) }
	item := func(m map[string]any, field string) map[string]any {
		return m[field].([]any)[0].(map[string]any)
	}
	selector := map[string]any{"matchLabels": map[string]any{"x": "y"}}
	fields := map[string]map[string]func(spec map[string]any){
		vap: {
			"an audit annotation": func(s map[string]any) {
				s["auditAnnotations"] = []any{map[string]any{"key": "a", "valueExpression": "string(object.nothing)"}}
			},
			"a message expression":    func(s map[string]any) { item(s, "validations")["messageExpression"] = `"no"` },
			"a field in a validation": func(s map[string]any) { item(s, "validations")["later"] = "x" },
			"a field in a variable":   func(s map[string]any) { item(s, "variables")["later"] = "x" },
			"a field in a rule":       func(s map[string]any) { item(sub(s, "matchConstraints"), "resourceRules")["later"] = "x" },
			"a rule for some names": func(s map[string]any) {
				item(sub(s, "matchConstraints"), "resourceRules")["resourceNames"] = []any{"x"}
			},
			"a rule for one scope": func(s map[string]any) { item(sub(s, "matchConstraints"), "resourceRules")["scope"] = "Namespaced" },
			"a variable": func(s map[string]any) {
				s["variables"] = append(s["variables"].([]any), map[string]any{"name": "x", "expression": "1"})
			},
			"a match condition": func(s map[string]any) {
				s["matchConditions"] = []any{map[string]any{"name": "never", "expression": "false"}}
			},
			"a parameter": func(s map[string]any) { s["paramKind"] = map[string]any{"apiVersion": "v1", "kind": "ConfigMap"} },
			"an exclusion": func(s map[string]any) {
				sub(s, "matchConstraints")["excludeResourceRules"] = []any{map[string]any{"resources": []any{"*"}}}
			},
			"a selector":                   func(s map[string]any) { sub(s, "matchConstraints")["objectSelector"] = selector },
			"a field of a later version":   func(s map[string]any) { s["later"] = map[string]any{"x": "y"} },
			"one in the match constraints": func(s map[string]any) { sub(s, "matchConstraints")["later"] = "x" },
		},
		vapBinding: {
			"a parameter":                func(s map[string]any) { s["paramRef"] = map[string]any{"name": "x"} },
			"match resources":            func(s map[string]any) { s["matchResources"] = map[string]any{"objectSelector": selector} },
			"an action":                  func(s map[string]any) { s["validationActions"] = []any{"Deny", "Audit"} },
			"a field of a later version": func(s map[string]any) { s["later"] = "x" },
		},
	}
	for guard, repair := range map[string]func(*poolRig) error{
		DeviceClassProtectionPolicy: func(g *poolRig) error { return g.r.keepDeviceClassFence(g.t.Context()) },
		PoolClassProtectionPolicy: func(g *poolRig) error {
			// Apply leaves what others wrote: the patch before it takes it out.
			g.failOn("apply "+vap+"/"+PoolClassProtectionPolicy, "apply "+vapBinding+"/"+PoolClassProtectionPolicy)
			_ = g.r.ProtectPoolClasses(g.t.Context())
			g.failOn("apply " + vapBinding + "/" + PoolClassProtectionPolicy)
			_ = g.r.ProtectPoolClasses(g.t.Context())
			g.before = nil
			return nil
		},
	} {
		for kind, fields := range fields {
			for field, add := range fields {
				t.Run(guard+", "+kind+", "+field, func(t *testing.T) {
					t.Parallel()
					g := fenceRig(t)
					key := kind + "/" + guard
					before := g.objs[key].DeepCopy()
					g.changeSpec(key, add)
					if reflect.DeepEqual(g.objs[key].Object["spec"], before.Object["spec"]) {
						t.Fatal("nothing changed")
					}
					g.writes = nil
					if err := repair(g); err != nil {
						t.Fatal(err)
					}
					if got := g.objs[key].Object["spec"]; !reflect.DeepEqual(got, before.Object["spec"]) {
						t.Errorf("the spec is %v, want %v", got, before.Object["spec"])
					}
					n := 0
					for _, w := range g.writes {
						if w == "patch "+key {
							n++
						}
					}
					if n != 1 {
						t.Errorf("written %q, want one patch", g.writes)
					}
				})
			}
		}
	}
}

// TestSameGuardDefaults: what the API server fills in is no change.
func TestSameGuardDefaults(t *testing.T) {
	t.Parallel()
	for _, want := range PoolClassProtection(Identity{User: "u", UID: "1"}, "c") {
		live := want.DeepCopy()
		if live.GetKind() == vap {
			match := live.Object["spec"].(map[string]any)["matchConstraints"].(map[string]any)
			match["namespaceSelector"], match["objectSelector"] = map[string]any{}, map[string]any{}
			match["resourceRules"].([]any)[0].(map[string]any)["scope"] = "*"
		}
		if !sameGuard(want, live) {
			t.Errorf("%s: another guard", want.GetKind())
		}
		if err := unstructured.SetNestedField(live.Object, "x", "spec", "later"); err != nil {
			t.Fatal(err)
		}
		if sameGuard(want, live) {
			t.Errorf("%s: the same guard with a field more", want.GetKind())
		}
	}
}
