package operator

import (
	"context"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The NVIDIA classes, as the GPU Operator writes them, and a per-model pool.
var (
	nvidiaPool = deviceClass("a100-80gb", `device.driver == "gpu.nvidia.com" && device.attributes["gpu.nvidia.com"].productName == "NVIDIA A100-SXM4-80GB"`)
	nvidiaGPU  = deviceClass("gpu.nvidia.com", `device.driver == 'gpu.nvidia.com' && device.attributes['gpu.nvidia.com'].type == 'gpu'`)
	nvidiaMIG  = deviceClass("mig.nvidia.com", `device.driver == 'gpu.nvidia.com' && device.attributes['gpu.nvidia.com'].type == 'mig'`)
	nvidiaVFIO = deviceClass("vfio.gpu.nvidia.com", `device.driver == 'gpu.nvidia.com' && device.attributes['gpu.nvidia.com'].type == 'vfio'`)
	nvidiaAll  = []string{"gpu.nvidia.com", "mig.nvidia.com", "vfio.gpu.nvidia.com"}
)

// TestValidateProtected: the protected classes follow the rules of the
// acknowledged ones, and none may be a pool.
func TestValidateProtected(t *testing.T) {
	for name, c := range map[string]struct {
		protected []string
		want      string
	}{
		"valid":      {nvidiaAll, ""},
		"not a name": {[]string{"Not_A_Class"}, "protectedDeviceClasses"},
		"twice":      {[]string{"gpu.nvidia.com", "gpu.nvidia.com"}, "listed twice"},
		"a pool":     {[]string{"gpu.nvidia.com", "gpu-x.example.com"}, `protectedDeviceClasses: "gpu-x.example.com" is a pool`},
	} {
		t.Run(name, func(t *testing.T) {
			spec := customSpec()
			spec.ProtectedDeviceClasses = c.protected
			err := FromSpec(spec, Images{}).Validate("opengpuaas-operator", "apps.example.com")
			switch {
			case c.want == "" && err != nil:
				t.Errorf("refused: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("error %v, want one containing %q", err, c.want)
			}
		})
	}
}

// policyLiteral returns the expression of variable name in a rendered
// policy, and whether the policy has one.
func policyLiteral(t *testing.T, r Rendered, policy, name string) (string, bool) {
	t.Helper()
	u := r.Find("ValidatingAdmissionPolicy", policy)
	if u == nil {
		t.Fatalf("no policy %s in the render", policy)
	}
	vars, _, _ := unstructured.NestedSlice(u.Object, "spec", "variables")
	for _, v := range vars {
		if m := v.(map[string]any); m["name"] == name {
			expr, _ := m["expression"].(string)
			return expr, true
		}
	}
	return "", false
}

// TestRenderProtected: the three user-side policies carry the protected
// classes, the policies of the controller and the pools do not, and the
// parameter ConfigMap names them for the controller and the portal; none
// is the base's [] once set, and the base's [] when not.
func TestRenderProtected(t *testing.T) {
	spec := customSpec()
	spec.ProtectedDeviceClasses = nvidiaAll
	s := FromSpec(spec, Images{})
	r, err := Render(s)
	if err != nil {
		t.Fatal(err)
	}
	want := `["gpu.nvidia.com", "mig.nvidia.com", "vfio.gpu.nvidia.com"]`
	for _, p := range []string{"gpu-claim-write-protection", "gpu-claim-template-write-protection", "gpu-extended-resource-protection"} {
		if got, ok := policyLiteral(t, r, p, "protectedDeviceClasses"); !ok || got != want {
			t.Errorf("%s: protectedDeviceClasses %q (found %v), want %s", p, got, ok, want)
		}
	}
	// The controller may claim and offer the pools only.
	for _, p := range []string{"controller-restrictions-claims", "gpupool-write-protection", "gpureservation-policy"} {
		if _, ok := policyLiteral(t, r, p, "protectedDeviceClasses"); ok {
			t.Errorf("%s carries the protected classes; it must keep the pools only", p)
		}
	}
	params := r.Find("ConfigMap", "opengpuaas-policy-params")
	if got, _, _ := unstructured.NestedString(params.Object, "data", "protectedDeviceClasses"); got != strings.Join(nvidiaAll, ",") {
		t.Errorf("parameter ConfigMap protectedDeviceClasses %q", got)
	}
	none, err := Render(FromSpec(customSpec(), Images{}))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := policyLiteral(t, none, "gpu-claim-write-protection", "protectedDeviceClasses"); got != "[]" {
		t.Errorf("no protected class: literal %q, want []", got)
	}
}

// TestProtectedPolicySettings: the protected classes are policy settings,
// read back from the live policies, carried through a change (both lists
// during the transition, so a removal never loosens before the tightening)
// and kept while the DeviceClass gate holds (WithPolicySettings).
func TestProtectedPolicySettings(t *testing.T) {
	spec := customSpec()
	spec.ProtectedDeviceClasses = nvidiaAll
	s := FromSpec(spec, Images{})
	if got := s.PolicySettings().ProtectedDeviceClasses; !slices.Equal(got, nvidiaAll) {
		t.Fatalf("PolicySettings protected %v", got)
	}
	r, err := Render(s)
	if err != nil {
		t.Fatal(err)
	}
	carried := CarriedPolicySettings(r[PartPolicies])
	if carried == nil || !SamePolicySettings(*carried, s.PolicySettings()) {
		t.Fatalf("carried %+v, want %+v", carried, s.PolicySettings())
	}
	desired := s.PolicySettings()
	desired.ProtectedDeviceClasses = []string{"gpu.nvidia.com"}
	if SamePolicySettings(*carried, desired) {
		t.Error("SamePolicySettings ignores the protected classes")
	}
	tr := TransitionalPolicySettings(carried, desired)
	if !slices.Equal(tr.ProtectedDeviceClasses, []string{"gpu.nvidia.com", "mig.nvidia.com", "vfio.gpu.nvidia.com"}) {
		t.Errorf("transitional protected %v, want every class of both lists", tr.ProtectedDeviceClasses)
	}
	if got := settingsDescription(*carried, desired); !strings.Contains(got, "protected DeviceClasses gpu.nvidia.com,mig.nvidia.com,vfio.gpu.nvidia.com") {
		t.Errorf("settingsDescription = %q", got)
	}
	held := FromSpec(customSpec(), Images{}).WithPolicySettings(*carried)
	if !slices.Equal(held.ProtectedDeviceClasses, nvidiaAll) {
		t.Errorf("WithPolicySettings protected %v, want the carried ones", held.ProtectedDeviceClasses)
	}
}

// TestCheckPoolsProtected: the GPU Operator's classes pass once protected,
// add no pool driver, and a protected class being removed while it exists
// is held like a pool being removed.
func TestCheckPoolsProtected(t *testing.T) {
	run := func(t *testing.T, classes []resourcev1.DeviceClass, s Settings, carried *v1alpha1.OpenGPUaaSSettings) (*metav1.Condition, bool) {
		t.Helper()
		cr := &v1alpha1.OpenGPUaaS{Status: v1alpha1.OpenGPUaaSStatus{Namespace: DefaultNamespace, PolicySettings: carried}}
		ok, err := (&Reconciler{Kube: &classKube{classes: classes}}).checkPools(context.Background(), cr, s, carried, nil)
		if err != nil {
			t.Fatal(err)
		}
		return meta.FindStatusCondition(cr.Status.Conditions, ConditionPoolsAvailable), ok
	}
	classes := []resourcev1.DeviceClass{nvidiaPool, nvidiaGPU, nvidiaMIG, nvidiaVFIO}
	pools := []string{"a100-80gb"}

	c, ok := run(t, classes, Settings{Pools: pools}, nil)
	if ok || c == nil || c.Reason != ReasonUnprotectedDeviceClasses || !strings.Contains(c.Message, "spec.protectedDeviceClasses") {
		t.Errorf("without the list: ok %v, %+v; want the install held, naming spec.protectedDeviceClasses", ok, c)
	}
	c, ok = run(t, classes, Settings{Pools: pools, ProtectedDeviceClasses: nvidiaAll}, nil)
	if !ok || c == nil || c.Status != metav1.ConditionTrue || !strings.Contains(c.Message, "; protected: "+strings.Join(nvidiaAll, ", ")) {
		t.Errorf("with the list: ok %v, %+v; want PoolsAvailable naming the protected classes", ok, c)
	}
	// A protected class adds no pool driver: a class pinned to its driver
	// only is still safe when the pools use another driver.
	other := deviceClass("nic.example.com", `device.driver == "gpu.nvidia.com"`)
	simPool := deviceClass("sim", `device.driver == "sim.example.com"`)
	if _, ok := run(t, []resourcev1.DeviceClass{simPool, nvidiaGPU, other}, Settings{Pools: []string{"sim"}, ProtectedDeviceClasses: []string{"gpu.nvidia.com"}}, nil); !ok {
		t.Error("a protected class made its driver a pool driver")
	}
	// Removing a protected class whose class still exists is held, and the
	// message says so.
	carried := &v1alpha1.OpenGPUaaSSettings{Pools: pools, ProtectedDeviceClasses: nvidiaAll}
	c, ok = run(t, classes, Settings{Pools: pools, ProtectedDeviceClasses: []string{"gpu.nvidia.com", "vfio.gpu.nvidia.com"}}, carried)
	if ok || c == nil || c.Reason != ReasonUnprotectedDeviceClasses || !strings.Contains(c.Message, "the protected classes mig.nvidia.com are being removed") {
		t.Errorf("removal: ok %v, %+v; want it held", ok, c)
	}
	// While a pool has no class, a protected class is not "outside".
	if c, ok = run(t, []resourcev1.DeviceClass{nvidiaGPU}, Settings{Pools: pools, ProtectedDeviceClasses: []string{"gpu.nvidia.com"}}, nil); !ok || c.Reason != ReasonDeviceClassMissing {
		t.Errorf("missing pool class: ok %v, %+v; want only the missing pool reported", ok, c)
	}
}

// TestHeldPolicySettings (security review of #159, L1): while the
// DeviceClass gate holds, the policies keep the carried settings, but the
// protected classes are those of both lists: listing a class only ever
// tightens the users' side, so it is applied at once, and a class being
// removed stays.
func TestHeldPolicySettings(t *testing.T) {
	desired := v1alpha1.OpenGPUaaSSettings{Pools: []string{"a100-80gb"}, TeamLabel: "t", AllocationPodImage: "i2", ProtectedDeviceClasses: []string{"gpu.nvidia.com", "new.nvidia.com"}}
	carried := &v1alpha1.OpenGPUaaSSettings{Pools: []string{"old"}, TeamLabel: "t", AllocationPodImage: "i1", ProtectedDeviceClasses: []string{"mig.nvidia.com", "gpu.nvidia.com"}}
	got := heldPolicySettings(carried, nil, desired)
	if !slices.Equal(got.Pools, []string{"old"}) || got.AllocationPodImage != "i1" {
		t.Errorf("held %+v: want the carried pools and image", got)
	}
	if !slices.Equal(got.ProtectedDeviceClasses, []string{"mig.nvidia.com", "gpu.nvidia.com", "new.nvidia.com"}) {
		t.Errorf("held protected %v, want the carried ones then the newly listed", got.ProtectedDeviceClasses)
	}
	if first := heldPolicySettings(nil, nil, desired); !SamePolicySettings(first, desired) {
		t.Errorf("nothing carried: %+v, want the desired settings", first)
	}
}

// TestOperatorHasNoBreakGlass (security review of #159 round 3, N1): whoever
// may update gpu-claim-write-protection, gpu-claim-template-write-protection,
// allocation-pod-write-protection or claim-label-protection passes their
// break-glass (decisions 48, 69);
// the operator patches and deletes them but must never hold update on them,
// nor any role it renders, or the break-glass would extend to it.
func TestOperatorHasNoBreakGlass(t *testing.T) {
	own, err := OwnRules()
	if err != nil {
		t.Fatal(err)
	}
	holders := map[string][]rbacv1.PolicyRule{"the operator": own}
	for name, rules := range grantedRules(t) {
		holders[name] = rules
	}
	for who, rules := range holders {
		for _, policy := range breakGlassPolicies {
			a := atom{group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicies", name: policy, verb: "update"}
			if slices.ContainsFunc(rules, func(r rbacv1.PolicyRule) bool { return covers(r, a) }) {
				t.Errorf("%s may update %s, so it would pass that policy's break-glass", who, policy)
			}
		}
	}
	// The check above would catch a rule that grants it.
	if !covers(rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies"), strs("update"), breakGlassPolicies[0]),
		atom{group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicies", name: breakGlassPolicies[0], verb: "update"}) {
		t.Fatal("covers does not see a rule granting update")
	}
}

// breakGlassPolicies are the policies whose updaters pass their break-glass.
var breakGlassPolicies = []string{"gpu-claim-write-protection", "gpu-claim-template-write-protection", "allocation-pod-write-protection",
	"claim-label-protection"}
