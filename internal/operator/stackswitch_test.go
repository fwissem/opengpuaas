package operator

import (
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// stackSwitch is switchGPUStack as the controller reads it.
func (g *passRig) stackSwitch() string {
	g.t.Helper()
	params := g.objs["ConfigMap/"+PolicyParamsConfigMap]
	if params == nil {
		return "no parameters"
	}
	data, _, _ := unstructured.NestedStringMap(params.Object, "data")
	return data[pools.ParamSwitchGPUStack]
}

// refusedFor checks that the spec is refused for the device-plugin name, and
// what Ready says of the application.
func (g *passRig) refusedFor(name, ready string) {
	g.t.Helper()
	conditions := g.cr().Status.Conditions
	c := meta.FindStatusCondition(conditions, ConditionSpecValid)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonInvalidSpec || !strings.Contains(c.Message, name) {
		g.t.Errorf("SpecValid is %+v, want it refused for %s", c, name)
	}
	c = meta.FindStatusCondition(conditions, ConditionReady)
	if c == nil || c.Status != metav1.ConditionFalse || c.Message != ready {
		g.t.Errorf("Ready is %+v, want False with %q", c, ready)
	}
}

const renamedGPU = "example.com/gpu"

func renamed(s *v1alpha1.OpenGPUaaSSpec) {
	s.DevicePluginResourceNames = []string{renamedGPU}
	s.UnmanagedNodes.SwitchGPUStack = true
}

// TestStackSwitchOfAnEarlierVersion: a site that an earlier version installed
// with the GPU stack switch on and a device-plugin name the switch does not
// count. The spec is refused, but the application is still repaired and
// upgraded, with the switch off, until an administrator changes the spec.
func TestStackSwitchOfAnEarlierVersion(t *testing.T) {
	t.Parallel()
	g := newPassRig(t)
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.UnmanagedNodes.SwitchGPUStack = true })
	g.passes("installed")
	if got := g.stackSwitch(); got != "true" {
		t.Fatalf("installed: the switch is %q", got)
	}
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
		renamed(&cr.Spec)
		cr.Status.AppliedSpec = cr.Spec.DeepCopy()
	})
	g.setVariable(userPolicy, "pools", "[]") // drift
	for _, when := range []string{"upgraded", "the next pass"} {
		g.passes(when)
		if got := g.stackSwitch(); got != "false" {
			t.Errorf("%s: the switch is %q, want false", when, got)
		}
		g.wantPolicies(when, []string{"mine"}, nil)
		g.refusedFor(renamedGPU, "the spec is refused; the application is kept in step with the last valid spec, with the GPU stack switch off")
	}
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.UnmanagedNodes.SwitchGPUStack = false })
	g.passes("the switch taken off")
	if c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionSpecValid); c.Status != metav1.ConditionTrue {
		t.Errorf("the switch taken off: %+v", c)
	}
}

// TestStackSwitchRefusedEdit: a good spec changed into a refused one keeps the
// application as it was, its switch on with its own good list.
func TestStackSwitchRefusedEdit(t *testing.T) {
	t.Parallel()
	g := newPassRig(t)
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.UnmanagedNodes.SwitchGPUStack = true })
	g.passes("installed")
	good := slices.Clone(g.cr().Status.AppliedSpec.DevicePluginResourceNames)
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { renamed(&cr.Spec) })
	g.passes("refused")
	g.refusedFor(renamedGPU, "the spec is refused; the application is kept in step with the last valid spec")
	if got := g.stackSwitch(); got != "true" {
		t.Errorf("the switch is %q, want true", got)
	}
	if got := g.cr().Status.AppliedSpec.DevicePluginResourceNames; !slices.Equal(got, good) {
		t.Errorf("applied %q, want %q", got, good)
	}
}

// TestStackSwitchRefusedInstall: a first install with it applies nothing.
func TestStackSwitchRefusedInstall(t *testing.T) {
	t.Parallel()
	g := newPassRig(t)
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { renamed(&cr.Spec) })
	g.writes = nil
	g.passes("refused")
	g.refusedFor(renamedGPU, "the spec is refused and no earlier spec was applied; nothing was applied")
	if i := slices.IndexFunc(g.writes, func(w string) bool { return strings.HasPrefix(w, "apply ") }); i >= 0 {
		t.Errorf("applied: %q", g.writes)
	}
}
