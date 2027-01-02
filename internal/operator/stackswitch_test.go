package operator

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/usage"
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
		"bring no node back to OpenGPUaaS"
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

// TestIdleReleaseHasNoEffect: an object that asks for the idle release stays
// valid, is told that it has no effect, and the parameters say Off.
func TestIdleReleaseHasNoEffect(t *testing.T) {
	t.Parallel()
	g := newPassRig(t)
	for _, c := range []struct {
		release v1alpha1.IdleRelease
		delay   *metav1.Duration
		told    bool
	}{{v1alpha1.IdleReleaseOn, nil, true}, {v1alpha1.IdleReleaseOff, nil, false}, {"", &metav1.Duration{Duration: time.Hour}, true}} {
		release, told := c.release, c.told
		g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Idle.Release, cr.Spec.Idle.ReleaseDelay = release, c.delay })
		g.passes(fmt.Sprintf("release %q, delay %v", release, c.delay))
		c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionSpecValid)
		if c == nil || c.Status != metav1.ConditionTrue || strings.Contains(c.Message, "have no effect") != told {
			t.Errorf("%s: SpecValid %+v; want it true, the note %t", release, c, told)
		}
		if got := g.parameters()[usage.ParamIdleRelease]; got != usage.ReleaseOff {
			t.Errorf("%s: idleRelease %q, want Off", release, got)
		}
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

// extendedPolicy has the device-plugin names of the spec.
const extendedPolicy = "gpu-extended-resource-protection"

// setParameter writes a parameter as an earlier version left it.
func (g *passRig) setParameter(key, value string) {
	g.t.Helper()
	params := g.objs["ConfigMap/"+PolicyParamsConfigMap].DeepCopy()
	if err := unstructured.SetNestedField(params.Object, value, "data", key); err != nil {
		g.t.Fatal(err)
	}
	g.store("ConfigMap/"+PolicyParamsConfigMap, params)
}

// forbiddenPair: the switch is on in the cluster while the policy that is
// bound there has a name the switch does not count. Without the parameters a
// controller keeps the value it read last, so that may be on too.
func (g *passRig) forbiddenPair() bool {
	on := g.objs["ConfigMap/"+PolicyParamsConfigMap] == nil || g.stackSwitch() != "false"
	return on && g.objs[vap+"/"+extendedPolicy] != nil &&
		strings.Contains(g.variable(extendedPolicy, "devicePluginResourceNames"), renamedGPU)
}

// switchRefused: every write of the parameters is refused until free is true.
// It looks at the switch and the list in the cluster at every request.
func (g *passRig) switchRefused(when string, free func(request string) bool, pairAllowed bool) {
	freed := false
	g.before = func(request string) error {
		if g.forbiddenPair() && !pairAllowed {
			g.t.Errorf("%s: before %q the switch is on with the renamed GPU in the policy", when, request)
			pairAllowed = true // say it once
		}
		freed = freed || free(request)
		if !freed && strings.HasSuffix(request, " ConfigMap/"+PolicyParamsConfigMap) && !strings.HasPrefix(request, "get ") {
			return errors.New("the guard refuses")
		}
		return nil
	}
}

// stackSwitchStarts are the sites whose switch has to go off. older: the real
// policy has the renamed GPU already, as an earlier version applied it.
var stackSwitchStarts = map[string]struct {
	edit  func(*v1alpha1.OpenGPUaaSSpec)
	older bool
}{
	"a refused edit": {edit: renamed},
	"a valid edit": {edit: func(s *v1alpha1.OpenGPUaaSSpec) {
		renamed(s)
		s.UnmanagedNodes.SwitchGPUStack = false
	}},
	"an older installation": {edit: renamed, older: true},
}

func startedStackSwitch(t *testing.T, name string, held bool) *passRig {
	t.Helper()
	g := newPassRig(t)
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.UnmanagedNodes.SwitchGPUStack = true })
	g.passes("installed")
	start := stackSwitchStarts[name]
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
		start.edit(&cr.Spec)
		if start.older {
			cr.Status.AppliedSpec = cr.Spec.DeepCopy()
		}
	})
	if start.older {
		g.setVariable(extendedPolicy, "devicePluginResourceNames", celList([]string{renamedGPU}))
	}
	if held {
		g.put(labelledClass("broad", "true", nil))
	}
	return g
}

// TestStackSwitchGuardDamaged: the policy that guards the parameters was
// changed so that it refuses the operator too. The refused early write does
// not stop the pass: it repairs the policies, writes the switch off as soon as
// the guard is repaired, and only then writes the renamed GPU into the policy,
// also when a type check then holds the rest.
func TestStackSwitchGuardDamaged(t *testing.T) {
	t.Parallel()
	for name, start := range stackSwitchStarts {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, pools held %v", name, held), func(t *testing.T) {
				t.Parallel()
				g := startedStackSwitch(t, name, held)
				g.setVariable(userPolicy, "pools", "[]")                 // drift
				g.kube.types = map[string]map[string]any{userPolicy: {}} // not type-checked
				g.switchRefused(name, func(request string) bool { return request == "apply "+vap+"/policy-params-protection" }, start.older)
				g.passes("waits for the type check")
				if got := g.stackSwitch(); got != "false" {
					t.Errorf("the switch is %q while the type check waits, want false", got)
				}
				if c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionFor(PartConfiguration)); c == nil || c.Status != metav1.ConditionFalse || strings.Contains(c.Message, "may still be on") {
					t.Errorf("the switch is off and the parameters wait, but Configuration is %+v", c)
				}
				if got := g.variable(extendedPolicy, "devicePluginResourceNames"); strings.Contains(got, renamedGPU) != (name != "a refused edit") {
					t.Errorf("the policy has the names %s", got)
				}
				g.wantPolicies("waits for the type check", []string{"mine"}, nil)
				g.kube.types = nil
				g.passes("type-checked")
				if g.forbiddenPair() || g.stackSwitch() != "false" {
					t.Errorf("type-checked: the switch is %q", g.stackSwitch())
				}
			})
		}
	}
}

// TestStackSwitchPolicyFails: another policy cannot be written after the guard
// is repaired. The pass ends there, with the switch off.
func TestStackSwitchPolicyFails(t *testing.T) {
	t.Parallel()
	g := startedStackSwitch(t, "a valid edit", false)
	g.switchRefused("", func(request string) bool { return request == "apply "+vap+"/policy-params-protection" }, false)
	before := g.before
	g.before = func(request string) error {
		if request == "apply "+vap+"/unmanaged-node-claims" {
			return errors.New("the API server fails")
		}
		return before(request)
	}
	if err := g.pass(); err == nil {
		t.Error("the pass went on")
	}
	if got := g.stackSwitch(); got != "false" {
		t.Errorf("the switch is %q, want false", got)
	}
}

// TestStackSwitchRefusedForGood: the parameters stay refused after the
// policies. The renamed GPU does not come into the policy, the rest is
// repaired, and the status says that the switch may still be on.
func TestStackSwitchRefusedForGood(t *testing.T) {
	t.Parallel()
	for name, start := range stackSwitchStarts {
		for _, held := range []bool{false, true} {
			for _, waits := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, pools held %v, type check waits %v", name, held, waits), func(t *testing.T) {
					t.Parallel()
					g := startedStackSwitch(t, name, held)
					g.setVariable(userPolicy, "pools", "[]") // drift
					if waits {
						g.kube.types = map[string]map[string]any{userPolicy: {}}
					}
					g.switchRefused(name, func(string) bool { return false }, start.older)
					for range 2 {
						g.writes = nil
						if err := g.pass(); (err == nil) != waits {
							t.Errorf("the pass gave %v", err)
						}
						if got := g.stackSwitch(); got != "true" {
							t.Fatalf("the switch is %q: this case needs it still on", got)
						}
						if got := g.variable(extendedPolicy, "devicePluginResourceNames"); strings.Contains(got, renamedGPU) != start.older {
							t.Errorf("the policy has the names %s", got)
						}
						if got := g.variable(userPolicy, "pools"); got != celList([]string{"mine"}) {
							t.Errorf("the other policies are not repaired: %s", got)
						}
						if roles := slices.ContainsFunc(g.writes, func(w string) bool { return strings.HasPrefix(w, "apply ClusterRole/") }); roles == waits {
							t.Errorf("the roles are repaired: %v", roles)
						}
						conditions := g.cr().Status.Conditions
						if c := meta.FindStatusCondition(conditions, ConditionFor(PartConfiguration)); c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "the GPU stack switch may still be on") {
							t.Errorf("Configuration is %+v", c)
						}
						if c := meta.FindStatusCondition(conditions, ConditionFor(PartPolicies)); name != "a refused edit" &&
							(c == nil || c.Status != metav1.ConditionFalse || strings.Count(c.Message, errNamesHeld.Error()) != 1) {
							t.Errorf("the names are held, but Policies is %+v", c)
						}
						ready := "the GPU stack switch may still be on"
						if name != "a valid edit" {
							ready = stackSwitchHold
						}
						if c := meta.FindStatusCondition(conditions, ConditionReady); c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, ready) {
							t.Errorf("Ready is %+v, want %q", c, ready)
						}
					}
					g.before, g.kube.types = nil, nil
					g.passes("free again")
					if got := g.stackSwitch(); got != "false" {
						t.Errorf("free again: the switch is %q", got)
					}
					if got := g.variable(extendedPolicy, "devicePluginResourceNames"); strings.Contains(got, renamedGPU) != (name != "a refused edit") {
						t.Errorf("free again: the policy has the names %s", got)
					}
					if c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionFor(PartPolicies)); c == nil || strings.Contains(c.Message, errNamesHeld.Error()) {
						t.Errorf("free again: Policies is %+v", c)
					}
				})
			}
		}
	}
}

// TestStackSwitchOnlyTheApplyIsAccepted: the one-key write is refused all the
// time and the apply of the parameters is not: the same pass then writes the
// renamed GPU into the policy, after the switch.
func TestStackSwitchOnlyTheApplyIsAccepted(t *testing.T) {
	t.Parallel()
	for _, held := range []bool{false, true} {
		g := startedStackSwitch(t, "a valid edit", held)
		if held { // so the policies keep the pools of before
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Pools = append(cr.Spec.Pools, "another") })
		}
		g.switchRefused("", func(request string) bool { return request == "apply ConfigMap/"+PolicyParamsConfigMap }, false)
		g.passes("applied")
		if got := g.variable(extendedPolicy, "devicePluginResourceNames"); g.stackSwitch() != "false" || !strings.Contains(got, renamedGPU) {
			t.Errorf("held %v: the switch is %q with the names %s", held, g.stackSwitch(), got)
		}
		conditions := g.cr().Status.Conditions
		ready, policies := meta.FindStatusCondition(conditions, ConditionReady), meta.FindStatusCondition(conditions, ConditionFor(PartPolicies))
		if !held {
			if ready.Status != metav1.ConditionTrue || policies.Status != metav1.ConditionTrue {
				t.Errorf("Ready is %+v and Policies %+v", ready, policies)
			}
			continue
		}
		// The switch is off now: what holds the pools is the reason again.
		if why := meta.FindStatusCondition(conditions, ConditionPoolsAvailable); ready.Status != metav1.ConditionFalse || ready.Reason != why.Reason {
			t.Errorf("Ready is %+v, want the reason of %+v", ready, why)
		}
		if policies.Status != metav1.ConditionFalse || policies.Reason != "Held" || strings.Contains(policies.Message, errNamesHeld.Error()) {
			t.Errorf("Policies is %+v, want Held", policies)
		}
	}
}

// TestStackSwitchHeldList: the live list was emptied or lost, and the switch
// cannot be written off. The names held are the default ones then: an empty
// list would turn the rule off for the usual GPU names too.
func TestStackSwitchHeldList(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"a valid edit", "an older installation"} {
		for list, expression := range map[string]string{"empty": "[]", "missing": ""} {
			t.Run(name+", list "+list, func(t *testing.T) {
				t.Parallel()
				g := startedStackSwitch(t, name, false)
				g.setVariable(extendedPolicy, "devicePluginResourceNames", expression)
				g.switchRefused(name, func(string) bool { return false }, false)
				if err := g.pass(); err == nil {
					t.Error("the pass wrote the parameters")
				}
				if got, want := g.variable(extendedPolicy, "devicePluginResourceNames"), celList(sortedNames(inventory.DevicePluginGPUNames)); got != want {
					t.Errorf("the policy has the names %s, want %s", got, want)
				}
				g.before = nil
				g.passes("free again")
				if got := g.variable(extendedPolicy, "devicePluginResourceNames"); g.stackSwitch() != "false" || got != celList([]string{renamedGPU}) {
					t.Errorf("free again: the switch is %q with the names %s", g.stackSwitch(), got)
				}
			})
		}
	}
}

// TestStackSwitchNoParameters: the ConfigMap is gone, and a running controller
// keeps the switch it read last. The renamed GPU goes into the policy only once
// the ConfigMap is there again with the switch off.
func TestStackSwitchNoParameters(t *testing.T) {
	t.Parallel()
	g := startedStackSwitch(t, "a valid edit", false)
	delete(g.objs, "ConfigMap/"+PolicyParamsConfigMap)
	g.switchRefused("", func(string) bool { return true }, false)
	g.kube.types = map[string]map[string]any{userPolicy: {}} // not type-checked
	g.passes("waits for the type check")
	if g.forbiddenPair() {
		t.Error("the renamed GPU is in the policy, and there are no parameters")
	}
	if c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionReady); c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "may still be on") {
		t.Errorf("Ready is %+v", c)
	}
	g.kube.types = nil
	g.passes("type-checked")
	if got := g.variable(extendedPolicy, "devicePluginResourceNames"); g.stackSwitch() != "false" || !strings.Contains(got, renamedGPU) {
		t.Errorf("type-checked: the switch is %q with the names %s", g.stackSwitch(), got)
	}
}

// look puts the policies back as a look at the classes does.
func (g *passRig) look() error {
	rules, err := g.r.readClassRules(g.ctx)
	return errors.Join(err, g.r.putClassRulesBack(g.ctx, rules))
}

// TestStackSwitchUninstall: an uninstall that waits for the pools repairs the
// policies from the spec applied last. No install pass follows it, so it turns
// the switch off itself; until then its renamed GPU stays out, also when the
// switch cannot be read.
func TestStackSwitchUninstall(t *testing.T) {
	t.Parallel()
	for _, missing := range []bool{true, false} {
		for _, unread := range []bool{true, false} {
			t.Run(fmt.Sprintf("policy missing %v, switch not readable %v", missing, unread), func(t *testing.T) {
				t.Parallel()
				g := startedStackSwitch(t, "a valid edit", false)
				g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Status.AppliedSpec = cr.Spec.DeepCopy() })
				if missing {
					delete(g.objs, vap+"/"+extendedPolicy)
				} else {
					g.setVariable(extendedPolicy, "gpuResourceNames", "[]") // damaged
				}
				if unread {
					g.failOn("get ConfigMap/" + PolicyParamsConfigMap)
				} else {
					g.switchRefused("", func(string) bool { return false }, false)
				}
				cr := g.cr()
				if err := g.r.repairPolicies(g.ctx, cr); err != nil {
					t.Fatal(err)
				}
				if got := g.variable(extendedPolicy, "gpuResourceNames"); got == "[]" || got == "" {
					t.Errorf("the policy is not repaired: %q", got)
				}
				if got := g.variable(extendedPolicy, "devicePluginResourceNames"); g.forbiddenPair() || !strings.Contains(got, "nvidia.com/gpu") {
					t.Errorf("the switch is %q with the names %s", g.stackSwitch(), got)
				}
				if c := meta.FindStatusCondition(cr.Status.Conditions, ConditionFor(PartPolicies)); c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, errNamesHeld.Error()) {
					t.Errorf("Policies is %+v", c)
				}
				g.before = nil
				if err := g.r.repairPolicies(g.ctx, cr); err != nil {
					t.Fatal(err)
				}
				if got := g.variable(extendedPolicy, "devicePluginResourceNames"); g.stackSwitch() != "false" || !strings.Contains(got, renamedGPU) {
					t.Errorf("free again: the switch is %q with the names %s", g.stackSwitch(), got)
				}
			})
		}
	}
}

// TestStackSwitchLook: the look at the classes puts a policy back from the spec
// applied last. A lost renamed GPU comes back with it at once when the switch is
// off, and stays out while the switch may be on.
func TestStackSwitchLook(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"false", "true"} {
		for _, missing := range []bool{true, false} {
			t.Run(fmt.Sprintf("switch %s, policy missing %v", value, missing), func(t *testing.T) {
				t.Parallel()
				g := startedStackSwitch(t, "a valid edit", false)
				g.passes("applied")
				g.setParameter(pools.ParamSwitchGPUStack, value)
				if missing {
					delete(g.objs, vap+"/"+extendedPolicy)
				} else {
					g.setVariable(extendedPolicy, "gpuResourceNames", "[]") // damaged
					g.setVariable(extendedPolicy, "devicePluginResourceNames", "[]")
				}
				if err := g.look(); err != nil {
					t.Fatal(err)
				}
				if got := g.variable(extendedPolicy, "gpuResourceNames"); got == "[]" || got == "" {
					t.Errorf("the policy is not repaired: %q", got)
				}
				want := []string{renamedGPU}
				if value == "true" {
					want = inventory.DevicePluginGPUNames
				}
				if got := g.variable(extendedPolicy, "devicePluginResourceNames"); got != celList(sortedNames(want)) {
					t.Errorf("the look wrote the names %s, want %q", got, want)
				}
				g.passes("the next pass")
				if got := g.variable(extendedPolicy, "devicePluginResourceNames"); g.stackSwitch() != "false" || got != celList([]string{renamedGPU}) {
					t.Errorf("the next pass: the switch is %q with the names %s", g.stackSwitch(), got)
				}
			})
		}
	}
}

// TestOneRequestAtATime: the guard of the device-plugin names (applyNamed) looks
// at the switch and then writes the policy. That is enough because the install
// pass, the look at the classes and the uninstall share one controller with one
// worker, which is the default. With more workers, a look with the spec applied
// before could write a renamed GPU just before an install pass turns the switch on.
func TestOneRequestAtATime(t *testing.T) {
	t.Parallel()
	controllers := 0
	for _, dir := range []string{".", "../../cmd/operator"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: %d files, %v", dir, len(files), err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			text, err := os.ReadFile(file) //nolint:gosec // the package's own source
			if err != nil {
				t.Fatal(err)
			}
			controllers += strings.Count(string(text), "NewControllerManagedBy(")
			for _, more := range []string{"MaxConcurrentReconciles", "GroupKindConcurrency"} {
				if strings.Contains(string(text), more) {
					t.Errorf("%s sets %s: the guard in applyNamed needs one request at a time", file, more)
				}
			}
		}
	}
	if controllers != 1 {
		t.Errorf("the operator has %d controllers, want one", controllers)
	}
}

// TestStackSwitchNotTurnedOnByTheOption: one edit asks for the default names,
// the switch on and the OpenShift AI option off. The read of one policy fails,
// so the application is not applied; the option is still removed, and its write
// of the parameters changes its own key only.
func TestStackSwitchNotTurnedOnByTheOption(t *testing.T) {
	t.Parallel()
	g := newPassRig(t)
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
		renamed(&cr.Spec)
		cr.Spec.UnmanagedNodes.SwitchGPUStack = false
	})
	g.passes("installed")
	g.setParameter(hwprofile.ParamProfiles, "true") // the option is installed, with its profiles
	g.r.openShiftAIRemoved = false
	want := g.parameters()
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
		cr.Spec.DevicePluginResourceNames = nil
		cr.Spec.UnmanagedNodes.SwitchGPUStack = true
		cr.Spec.OpenShiftAI.Enabled = false
	})
	g.failOn("get " + vap + "/" + userPolicy)
	if err := g.pass(); err == nil {
		t.Fatal("the pass read the policy")
	}
	want[hwprofile.ParamProfiles] = "false"
	if got := g.parameters(); !maps.Equal(got, want) {
		t.Errorf("the parameters are %q, want %q", got, want)
	}
	if got := g.variable(extendedPolicy, "devicePluginResourceNames"); !strings.Contains(got, renamedGPU) {
		t.Fatalf("the policy has the names %s: this case needs the old ones", got)
	}
	g.before = func(request string) error {
		if g.forbiddenPair() {
			t.Errorf("before %q the switch is on with the renamed GPU in the policy", request)
		}
		return nil
	}
	g.passes("read again")
	if got := g.variable(extendedPolicy, "devicePluginResourceNames"); g.stackSwitch() != "true" || strings.Contains(got, renamedGPU) {
		t.Errorf("read again: the switch is %q with the names %s", g.stackSwitch(), got)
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
			g.setParameter(pools.ParamSwitchGPUStack, value)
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
