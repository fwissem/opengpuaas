package operator

import (
	"errors"
	"fmt"
	"maps"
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
func (g *passRig) stackSwitch() string { return g.parameters()[pools.ParamSwitchGPUStack] }

func (g *passRig) parameters() map[string]string {
	g.t.Helper()
	params := g.objs["ConfigMap/"+PolicyParamsConfigMap]
	if params == nil {
		g.t.Fatal("no parameters")
	}
	data, _, _ := unstructured.NestedStringMap(params.Object, "data")
	return data
}

// label sets a label as an administrator does.
func (g *passRig) label(object, key, value string) {
	u := g.objs[object].DeepCopy()
	labels := u.GetLabels()
	labels[key] = value
	u.SetLabels(labels)
	g.store(object, u)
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

// stackSwitchGoesOff is true whether or not the parameters were written yet.
const (
	stackSwitchHold = "; the GPU stack switch has to go off: until the key switchGPUStack of the ConfigMap opengpuaas-policy-params is \"false\", " +
		"bring no node back to OpenGPUaaS (if it stays on, another condition says why)"
	stackSwitchGoesOff = "the spec is refused; the application is kept in step with the last valid spec" + stackSwitchHold
)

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
		g.refusedFor(renamedGPU, stackSwitchGoesOff)
	}
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.UnmanagedNodes.SwitchGPUStack = false })
	g.passes("the switch taken off")
	if c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionSpecValid); c.Status != metav1.ConditionTrue {
		t.Errorf("the switch taken off: %+v", c)
	}
}

// TestStackSwitchRefusedEdit: a site with the switch on asks for a name the
// switch does not count. The device plugin may publish it already, so the
// switch goes off, whatever the spec is refused for; the rest stays as the
// last valid spec has it.
func TestStackSwitchRefusedEdit(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		applied, edit func(*v1alpha1.OpenGPUaaSSpec)
	}{
		"the switch still on": {edit: renamed},
		"the switch off, another field refused": {edit: func(s *v1alpha1.OpenGPUaaSSpec) {
			renamed(s)
			s.UnmanagedNodes.SwitchGPUStack = false
			s.ExtendedResourceNames = []string{"gpu"}
		}},
		// An earlier version accepted the name; the edit takes it out.
		"only the applied spec has the name": {applied: renamed, edit: func(s *v1alpha1.OpenGPUaaSSpec) {
			s.ExtendedResourceNames = []string{"gpu"}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newPassRig(t)
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.UnmanagedNodes.SwitchGPUStack = true })
			g.passes("installed")
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
				if tt.applied != nil {
					tt.applied(cr.Status.AppliedSpec)
				}
				tt.edit(&cr.Spec)
			})
			good := slices.Clone(g.cr().Status.AppliedSpec.DevicePluginResourceNames)
			g.passes("refused")
			g.refusedFor("gpu", stackSwitchGoesOff)
			if got := g.stackSwitch(); got != "false" {
				t.Errorf("the switch is %q, want false", got)
			}
			if got := g.cr().Status.AppliedSpec.DevicePluginResourceNames; !slices.Equal(got, good) {
				t.Errorf("applied %q, want %q", got, good)
			}
		})
	}
}

// TestStackSwitchRefusedOtherwise: a spec refused for another reason, with no
// uncounted name, leaves the switch on.
func TestStackSwitchRefusedOtherwise(t *testing.T) {
	t.Parallel()
	g := newPassRig(t)
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.UnmanagedNodes.SwitchGPUStack = true })
	g.passes("installed")
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.ExtendedResourceNames = []string{"gpu"} })
	g.passes("refused")
	g.refusedFor("extendedResourceNames", "the spec is refused; the application is kept in step with the last valid spec")
	if got := g.stackSwitch(); got != "true" {
		t.Errorf("the switch is %q, want true", got)
	}
}

// TestStackSwitchNotWritten: when the parameters are not written, with an
// error or without, the live switch is still on and Ready does not say it is
// off.
func TestStackSwitchNotWritten(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		stop, free func(*passRig)
		err        bool
	}{
		"the write fails": {
			func(g *passRig) {
				g.failOn("patch ConfigMap/"+PolicyParamsConfigMap, "apply ConfigMap/"+PolicyParamsConfigMap)
			},
			func(g *passRig) { g.before = nil }, true},
		"the namespace is not accepted": {
			func(g *passRig) { g.label("Namespace/"+g.cr().Status.Namespace, ApplicationNamespaceLabel, "") },
			func(g *passRig) { g.label("Namespace/"+g.cr().Status.Namespace, ApplicationNamespaceLabel, "true") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newPassRig(t)
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.UnmanagedNodes.SwitchGPUStack = true })
			g.passes("installed")
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { renamed(&cr.Spec) })
			tt.stop(g)
			if err := g.pass(); (err != nil) != tt.err {
				t.Errorf("the pass gave %v", err)
			}
			if got := g.stackSwitch(); got != "true" {
				t.Fatalf("the switch is %q: this case needs it still on", got)
			}
			g.refusedFor(renamedGPU, stackSwitchGoesOff)
			tt.free(g)
			g.passes("free again")
			if got := g.stackSwitch(); got != "false" {
				t.Errorf("free again: the switch is %q, want false", got)
			}
		})
	}
}

// TestStackSwitchOffFirst: the live switch goes off before the policies are
// written, so neither a type check that does not end nor a hold of the pools
// leaves it on; the other parameters wait for the policies.
func TestStackSwitchOffFirst(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*v1alpha1.OpenGPUaaS){
		"an earlier version": func(cr *v1alpha1.OpenGPUaaS) {
			renamed(&cr.Spec)
			cr.Status.AppliedSpec = cr.Spec.DeepCopy()
		},
		"a refused edit": func(cr *v1alpha1.OpenGPUaaS) { renamed(&cr.Spec) },
		"a valid edit of both": func(cr *v1alpha1.OpenGPUaaS) {
			renamed(&cr.Spec)
			cr.Spec.UnmanagedNodes.SwitchGPUStack = false
			cr.Spec.NewPoolsDefault = ptr(false)
		},
	} {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, pools held %v", name, held), func(t *testing.T) {
				t.Parallel()
				g := newPassRig(t)
				g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.UnmanagedNodes.SwitchGPUStack = true })
				g.passes("installed")
				before := g.parameters()
				g.changeCR(edit)
				if held {
					g.put(labelledClass("broad", "true", nil))
				}
				g.kube.types = map[string]map[string]any{userPolicy: {}} // not type-checked
				g.before = func(request string) error {
					if strings.HasPrefix(request, "apply "+vap) && g.stackSwitch() != "false" {
						t.Errorf("%s while the switch is %q", request, g.stackSwitch())
					}
					return nil
				}
				g.passes("waits for the type check")
				before[pools.ParamSwitchGPUStack] = "false"
				if got := g.parameters(); !maps.Equal(got, before) {
					t.Errorf("the parameters are %q, want %q", got, before)
				}
				if c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionPoliciesTypeChecked); c == nil || c.Reason != ReasonTypeCheckPending {
					t.Errorf("the pass did not wait for the type check: %+v", c)
				}
				g.kube.types = nil
				g.passes("type-checked")
				if got := g.stackSwitch(); got != "false" {
					t.Errorf("type-checked: the switch is %q", got)
				}
			})
		}
	}
}

// TestStackSwitchGuardDamaged: the policy that guards the parameters was
// changed so that it refuses the operator too. The refused early write does
// not stop the pass, which repairs the policies and then writes the switch
// off; while a type check keeps it from that, Ready stays False.
func TestStackSwitchGuardDamaged(t *testing.T) {
	t.Parallel()
	const guard = vap + "/policy-params-protection"
	for name, edit := range map[string]func(*v1alpha1.OpenGPUaaSSpec){
		"a refused edit": renamed,
		"a valid edit": func(s *v1alpha1.OpenGPUaaSSpec) {
			renamed(s)
			s.UnmanagedNodes.SwitchGPUStack = false
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newPassRig(t)
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.UnmanagedNodes.SwitchGPUStack = true })
			g.passes("installed")
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { edit(&cr.Spec) })
			// breakGuard: the guard refuses until it is applied again.
			breakGuard := func() {
				repaired := false
				g.before = func(request string) error {
					repaired = repaired || request == "apply "+guard
					if !repaired && strings.HasSuffix(request, " ConfigMap/"+PolicyParamsConfigMap) && !strings.HasPrefix(request, "get ") {
						return errors.New("the guard refuses")
					}
					return nil
				}
			}

			breakGuard()
			g.kube.types = map[string]map[string]any{userPolicy: {}} // not type-checked
			g.passes("waits for the type check")
			conditions := g.cr().Status.Conditions
			if got := g.stackSwitch(); got != "true" {
				t.Fatalf("the switch is %q: this case needs it still on", got)
			}
			if meta.IsStatusConditionTrue(conditions, ConditionReady) || !meta.IsStatusConditionFalse(conditions, ConditionFor(PartConfiguration)) {
				t.Errorf("the switch is still on, but the conditions are %+v", conditions)
			}
			g.kube.types = nil

			breakGuard()
			g.setVariable(userPolicy, "pools", "[]") // drift
			g.passes("repaired")
			if got := g.stackSwitch(); got != "false" {
				t.Errorf("the switch is %q, want false", got)
			}
			g.wantPolicies("repaired", []string{"mine"}, nil)
		})
	}
}

// TestStackSwitchUnreadableValue: the controller keeps its last value for one
// it cannot read, so that goes off early too; off or empty needs no write.
func TestStackSwitchUnreadableValue(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]string{"True": "false", "x": "false", "": "", "false": "false"} {
		t.Run(fmt.Sprintf("%q", value), func(t *testing.T) {
			t.Parallel()
			g := newPassRig(t)
			g.passes("installed")
			params := g.objs["ConfigMap/"+PolicyParamsConfigMap].DeepCopy()
			if err := unstructured.SetNestedField(params.Object, value, "data", pools.ParamSwitchGPUStack); err != nil {
				t.Fatal(err)
			}
			g.store("ConfigMap/"+PolicyParamsConfigMap, params)
			g.writes = nil
			if err := g.r.stackSwitchOff(t.Context(), g.cr().Status.Namespace); err != nil {
				t.Fatal(err)
			}
			if got := g.stackSwitch(); got != want || (len(g.writes) > 0) != (value != want) {
				t.Errorf("the switch is %q after the writes %q, want %q", got, g.writes, want)
			}
		})
	}
}

// TestStackSwitchNothingApplied: the last applied spec has another fault too,
// so nothing is applied, and Ready says that the switch still has to go off.
func TestStackSwitchNothingApplied(t *testing.T) {
	t.Parallel()
	g := newPassRig(t)
	g.passes("installed")
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
		renamed(&cr.Spec)
		cr.Spec.ExtendedResourceNames = []string{"gpu"}
		cr.Status.AppliedSpec = cr.Spec.DeepCopy()
	})
	g.passes("refused")
	c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionReady)
	if c.Status != metav1.ConditionFalse || !strings.HasSuffix(c.Message, "nothing was applied"+stackSwitchHold) {
		t.Errorf("Ready is %+v", c)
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
