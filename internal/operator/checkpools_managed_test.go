package operator

import (
	"context"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// namedPolicies are the rendered policies with these managed names, in the
// policies given (none: in every one that has the list).
func namedPolicies(t *testing.T, expression string, only ...string) []*unstructured.Unstructured {
	t.Helper()
	rendered, err := Render(FromSpec(customSpec(), Images{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range rendered[PartPolicies] {
		variables, _, err := unstructured.NestedSlice(u.Object, "spec", "variables")
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range variables {
			if m := v.(map[string]any); m["name"] == managedNamesList && (len(only) == 0 || only[0] == u.GetName()) {
				m["expression"] = expression
			}
		}
		if err := unstructured.SetNestedSlice(u.Object, variables, "spec", "variables"); err != nil {
			t.Fatal(err)
		}
	}
	return rendered[PartPolicies]
}

// The DeviceClass of a managed name never holds the install of the pools made
// by hand, whatever its state: its name is protected by the policies.
func TestCheckPoolsManagedNames(t *testing.T) {
	const pin = `device.driver == "gpu.example.com"`
	hand := deviceClass("hand", pin)
	made := deviceClass("pool", pin)
	made.Labels = map[string]string{ManagedByLabel: ManagedByValue}
	deleting := *made.DeepCopy()
	now := metav1.NewTime(time.Unix(1, 0))
	deleting.DeletionTimestamp, deleting.Finalizers = &now, []string{"another/tool"}
	run := func(t *testing.T, live []*unstructured.Unstructured, pools []string, classes ...resourcev1.DeviceClass) (metav1.Condition, []string, bool) {
		t.Helper()
		cr := &v1alpha1.OpenGPUaaS{Status: v1alpha1.OpenGPUaaSStatus{Namespace: DefaultNamespace}}
		ok, err := (&Reconciler{Kube: &classKube{classes: classes}}).checkPools(context.Background(), cr, Settings{Pools: pools}, nil, live)
		if err != nil {
			t.Fatal(err)
		}
		return *meta.FindStatusCondition(cr.Status.Conditions, ConditionPoolsAvailable), cr.Status.MissingPools, ok
	}
	named := namedPolicies(t, `["other", "pool"]`)

	for name, class := range map[string]resourcev1.DeviceClass{
		"right": made, "without a driver": deviceClass("pool", ""), "somebody else's": deviceClass("pool", pin), "being deleted": deleting,
	} {
		c, missing, ok := run(t, named, []string{"hand"}, hand, class)
		if !ok || c.Status != metav1.ConditionTrue || c.Message != "every pool has a DeviceClass" || len(missing) > 0 {
			t.Errorf("%s: ok %v, missing %q, %+v", name, ok, missing, c)
		}
		// A pool made by hand has no DeviceClass: only that is said.
		c, missing, ok = run(t, named, []string{"hand", "late"}, hand, class)
		if !ok || c.Reason != ReasonDeviceClassMissing || strings.Join(missing, ",") != "late" {
			t.Errorf("%s, one missing: ok %v, missing %q, %+v", name, ok, missing, c)
		}
		c, _, ok = run(t, named, []string{"hand", "late"}, hand, class, deviceClass("stranger", pin))
		if ok || c.Reason != ReasonUnprotectedDeviceClasses || strings.Contains(c.Message, "DeviceClasses pool") || strings.Contains(c.Message, "pool,") {
			t.Errorf("%s beside a stranger's: ok %v, %+v", name, ok, c)
		}
	}
	if c, _, ok := run(t, named, []string{"hand"}, hand); !ok || c.Status != metav1.ConditionTrue {
		t.Errorf("absent: ok %v, %+v", ok, c)
	}
	// The list counts from any policy that has it. A name in none, or in a
	// value that is no list of names, protects nothing.
	for name := range namePolicies {
		_, _, ok := run(t, namedPolicies(t, `["pool"]`, name), []string{"hand"}, hand, made)
		if want := namePolicies[name] == managedNamesList; ok != want {
			t.Errorf("the name in %s only: ok %v, want %v", name, ok, want)
		}
	}
	for _, expression := range []string{`[]`, `variables.pools`, `["pool", 1]`, `["other"]`} {
		if c, _, ok := run(t, namedPolicies(t, expression), []string{"hand"}, hand, made); ok || c.Reason != ReasonUnprotectedDeviceClasses {
			t.Errorf("managedNames %s: ok %v, %+v", expression, ok, c)
		}
	}
	// A pool made by hand is one, whatever else its name is on.
	if c, missing, _ := run(t, namedPolicies(t, `["hand"]`), []string{"hand"}, hand); len(missing) > 0 || c.Status != metav1.ConditionTrue {
		t.Errorf("a pool made by hand with a managed name: missing %q, %+v", missing, c)
	}
	if _, _, ok := run(t, nil, []string{"hand"}, hand, made); ok {
		t.Error("no policy: the class passed")
	}
}
