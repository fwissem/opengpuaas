package controller

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// The proof the GPU stack switch needs before each write that can take a GPU
// from a pod: on the way out the DRA plugin was there, left and stayed away;
// on the way back no claim is allocated, or MIG was never changed.

// settleTime is the settle time of these tests: the envtest suite, which runs
// them too, shortens pluginSettle.
const settleTime = time.Minute

const heldUnknown = "then take it out again"

// outRig is a managed node just taken out: its plugin pod and slices there.
func outRig(t *testing.T) *stackRig {
	t.Helper()
	r := newStackRig(t, map[string]string{v1alpha1.LabelMIGConfig: "all-3g.40gb",
		v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess, v1alpha1.LabelDevicePlugin: "false"})
	r.slices(true, "mig")
	return r
}

// claimOn is a claim allocated on a device of the test driver's pool named
// pool, with a node selector of terms (none: no selector).
func claimOn(pool string, terms ...corev1.NodeSelectorTerm) resourcev1.ResourceClaim {
	c := resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "c"}}
	c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
		Results: []resourcev1.DeviceRequestAllocationResult{{Request: "gpu", Driver: stackTestDriver, Pool: pool, Device: "dev-0"}}}}
	if len(terms) > 0 {
		c.Status.Allocation.NodeSelector = &corev1.NodeSelector{NodeSelectorTerms: terms}
	}
	return c
}

// noMIG fails the test when MIG was written.
func (r *stackRig) noMIG(when string) {
	r.t.Helper()
	if _, ok := r.saved(); ok || r.labels()[v1alpha1.LabelMIGConfig] != "all-3g.40gb" {
		r.t.Fatalf("%s: MIG was written: labels %v", when, r.labels())
	}
}

// TestStackProofLabelOfAnotherRun: a node that already carries the label
// (set by hand, by an older version or before a restart, or by a write whose
// answer was lost) is held, plugin pod there or not, and says how to go on.
func TestStackProofLabelOfAnotherRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*stackRig)
	}{
		{"by hand, plugin there", func(r *stackRig) { r.label(v1alpha1.LabelGPUStack, v1alpha1.GPUStackWhole) }},
		{"by hand, plugin gone", func(r *stackRig) {
			r.label(v1alpha1.LabelGPUStack, v1alpha1.GPUStackWhole)
			r.plugin = nil
			r.slices(false)
		}},
		{"write with a lost answer", func(r *stackRig) {
			r.api.patchErr = errors.New("connection reset")
			r.pass()
			r.api.patchErr = nil
			r.label(v1alpha1.LabelGPUStack, v1alpha1.GPUStackWhole)
			r.plugin = nil
			r.slices(false)
			r.warnings()
		}},
		{"restart in the settle time", func(r *stackRig) { r.leave(); r.restart() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := outRig(t)
			tc.setup(r)
			r.pass()
			s := r.wait(10 * time.Minute)
			r.noMIG("held")
			if !strings.Contains(s.message, heldUnknown) || s.back {
				t.Errorf("state %+v, want the hold that asks to bring the node back", s)
			}
			if w := r.warnings(); len(w) != 1 {
				t.Errorf("warnings %q, want one", w)
			}
		})
	}
}

// TestStackProofRestartDuringMIGOff: a restart while MIG is being turned off
// holds the node before the device plugin comes on, without turning it round;
// the way back (no claim) and then out again work.
func TestStackProofRestartDuringMIGOff(t *testing.T) {
	r := migOffWritten(t)
	r.restart()
	r.label(v1alpha1.LabelMIGConfigState, "pending")
	if s, _ := r.pass(); !strings.Contains(s.message, heldUnknown) {
		t.Errorf("MIG Manager at work: state %+v, want the hold at once", s)
	}
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	writes := r.writes()
	if s := r.wait(5 * time.Minute); r.writes() != writes || !strings.Contains(s.message, heldUnknown) {
		t.Fatalf("after the restart: state %+v, writes %v", s, r.api.bodies[writes:])
	}
	r.back(v1alpha1.GPUStackMIGOff)
	r.pass()
	r.label(v1alpha1.LabelMIGConfigState, "pending")
	r.pass()
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	if r.pass(); r.labels()[v1alpha1.LabelGPUStack] != "" || r.labels()[v1alpha1.LabelMIGConfig] != "all-3g.40gb" {
		t.Fatalf("back: labels %v", r.labels())
	}
	r.plugin = stackPlugin("dra-plugin", "ds-1")
	r.slices(true, "mig")
	r.pass()
	r.outside(v1alpha1.NodePhaseUnmanaged)
	r.leave()
	if r.pass(); r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		t.Errorf("out again: labels %v", r.labels())
	}
}

// TestStackProofNoPlugin: with no plugin identified, two DaemonSets that
// match, or slices of a second driver without a plugin pod, the label is not
// written: said at once, a Warning after the step's bound.
func TestStackProofNoPlugin(t *testing.T) {
	const other = "gpu-b.example.com"
	for _, tc := range []struct {
		name  string
		setup func(*stackRig)
	}{
		{"no plugin pod", func(r *stackRig) { r.plugin = nil }},
		{"two daemonsets", func(r *stackRig) { r.podsOn(*stackPlugin("dra-plugin-2", "ds-2")) }},
		{"slices of a second driver", func(r *stackRig) {
			inv := *r.invs["pool-a"]
			inv.Name, inv.Driver = "pool-b", other
			r.invs["pool-b"] = &inv
			s := *r.api.slices[0].DeepCopy()
			s.Spec.Driver = other
			r.api.slices = append(r.api.slices, s)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := outRig(t)
			tc.setup(r)
			s, _ := r.pass()
			if r.writes() != 0 || !strings.Contains(s.message, "kubelet plugin on the node") || len(r.events.Events) != 0 {
				t.Fatalf("state %+v, writes %v, %d events", s, r.api.bodies, len(r.events.Events))
			}
			r.wait(gpuStackBounds[v1alpha1.GPUStackDRAPluginOff] + time.Minute)
			if w := r.warnings(); len(w) != 1 || !strings.Contains(w[0], "kubelet plugin on the node") || r.writes() != 0 {
				t.Errorf("past the bound: warnings %q, writes %v", w, r.api.bodies)
			}
		})
	}
}

// TestStackProofSettle: MIG goes off only after a whole settle time of
// unbroken looks with no plugin pod, no slice and no claim; each break starts
// it again.
func TestStackProofSettle(t *testing.T) {
	for _, tc := range []struct {
		name string
		// at the time after the plugin left, breaks the looks; the clock may move.
		at     time.Duration
		breaks func(*stackRig)
	}{
		{"replacement pod", 45 * time.Second, func(r *stackRig) {
			r.plugin = stackPlugin("dra-plugin", "ds-1")
			r.pass()
			r.plugin = nil
		}},
		{"a slice", 45 * time.Second, func(r *stackRig) { r.slices(true); r.pass(); r.slices(false) }},
		{"pods unreadable", 59 * time.Second, func(r *stackRig) {
			r.api.podsErr = errors.New("refused")
			r.pass()
			r.api.podsErr = nil
		}},
		{"slices unreadable", 59 * time.Second, func(r *stackRig) {
			r.api.slicesErr = errors.New("refused")
			r.pass()
			r.api.slicesErr = nil
		}},
		{"node unreadable", 59 * time.Second, func(r *stackRig) {
			r.api.getErr = errors.New("refused")
			r.pass()
			r.api.getErr = nil
		}},
		{"labels unknown for a pass", 45 * time.Second, func(r *stackRig) {
			outside := r.p.unmanaged
			r.p.unmanaged = nil
			r.pass()
			r.p.unmanaged = outside
		}},
		{"a gap between looks", 30 * time.Second, func(r *stackRig) { r.clock = r.clock.Add(46 * time.Second) }},
		{"a claim", 60 * time.Second, func(r *stackRig) {
			r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
			if s, _ := r.pass(); !strings.Contains(s.message, "allocated") {
				r.t.Errorf("claim on the node: state %+v", s)
			}
			r.api.claims = nil
		}},
		{"claims unreadable", 60 * time.Second, func(r *stackRig) {
			r.api.listErr = errors.New("refused")
			r.pass()
			r.api.listErr = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := outRig(t)
			r.pass()
			r.plugin = nil
			r.slices(false)
			r.pass()
			if tc.at < settleTime {
				r.wait(tc.at)
			} else {
				r.wait(tc.at - time.Second)
				r.clock = r.clock.Add(time.Second)
			}
			r.noMIG("before the break")
			tc.breaks(r)
			r.pass()
			r.wait(settleTime - time.Second)
			r.noMIG("the settle time not over since the break")
			if r.wait(time.Second); r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
				t.Errorf("settled: MIG still on: %v", r.labels())
			}
		})
	}
}

// TestStackProofIdentityEnds: what the controller knows of the plugin ends
// with another DaemonSet, another driver, a node made again, or the node
// turned round: held, no MIG write.
func TestStackProofIdentityEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		ends func(*stackRig)
	}{
		{"daemonset installed again", func(r *stackRig) { r.plugin = stackPlugin("dra-plugin", "ds-9"); r.pass(); r.plugin = nil }},
		{"another daemonset", func(r *stackRig) { r.plugin = stackPlugin("dra-plugin-2", "ds-1"); r.pass(); r.plugin = nil }},
		{"a second daemonset", func(r *stackRig) {
			r.plugin = stackPlugin("dra-plugin", "ds-1")
			r.podsOn(*stackPlugin("dra-plugin-2", "ds-2"))
			r.pass()
			r.plugin = nil
			r.podsOn()
		}},
		{"pool driver changed", func(r *stackRig) { r.invs["pool-a"].Driver = "gpu-b.example.com" }},
		{"node made again", func(r *stackRig) { r.api.nodes[stackTestNode].UID = "uid-2" }},
		{"turned round twice", func(r *stackRig) {
			r.api.podsErr = errors.New("refused") // the way back cannot go on
			r.back(v1alpha1.GPUStackDRAPluginOff)
			r.pass()
			r.api.podsErr = nil
			r.outside(v1alpha1.NodePhaseUnmanaged)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := outRig(t)
			r.leave()
			tc.ends(r)
			r.pass()
			s := r.wait(5 * time.Minute)
			r.noMIG("held")
			if !strings.Contains(s.message, heldUnknown) {
				t.Errorf("state %+v, want held", s)
			}
		})
	}
}

// TestStackProofLateReplacement records the limit of this proof: a plugin
// whose DaemonSet does not keep it off, back after the settle time, is not
// foreseen; MIG is off by then. The device plugin stays off, or goes off once
// the pod is seen, slices or not, and claims or not.
func TestStackProofLateReplacement(t *testing.T) {
	r := migOffWritten(t)
	r.label(v1alpha1.LabelMIGConfigState, "pending")
	r.pass()
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	r.plugin = stackPlugin("dra-plugin", "ds-1")
	if s, _ := r.pass(); r.labels()[v1alpha1.LabelDevicePlugin] != "false" || s.step != v1alpha1.GPUStackDRAPluginOff {
		t.Fatalf("plugin back during MIG off: state %+v, labels %v", s, r.labels())
	}
	r.plugin = nil
	r.pass()
	if r.wait(settleTime - time.Second); r.labels()[v1alpha1.LabelDevicePlugin] != "false" {
		t.Fatalf("device plugin on before the plugin had been away for the settle time")
	}
	if r.wait(time.Second); r.labels()[v1alpha1.LabelDevicePlugin] != "true" {
		t.Fatalf("device plugin still off: %v", r.labels())
	}
	r.gpus("nvidia.com/gpu")
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackWholeCards {
		t.Fatalf("state %+v, want whole cards", s)
	}
	r.plugin = stackPlugin("dra-plugin", "ds-1")
	r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode)}
	r.api.listErr = errors.New("refused")
	if s, _ := r.pass(); r.labels()[v1alpha1.LabelDevicePlugin] != "false" || !strings.Contains(s.message, "both") {
		t.Errorf("both stacks: state %+v, labels %v", s, r.labels())
	}
}

// TestStackProofFreshClaimsPerNode: the claims are read again for each node,
// so one allocated on the second node while the first is written holds it.
func TestStackProofFreshClaimsPerNode(t *testing.T) {
	r := outRig(t)
	second := &stackAPINode{*r.api.nodes[stackTestNode].DeepCopy()}
	second.Name, second.UID = "n2", "uid-2"
	r.api.nodes["n2"] = second
	r.p.unmanaged["n2"] = true
	r.pools["pool-a"] = append(r.pools["pool-a"], v1alpha1.UnmanagedNodeStatus{Node: "n2", Phase: v1alpha1.NodePhaseUnmanaged})
	pod := stackPlugin("dra-plugin", "ds-1")
	pod.Spec.NodeName = "n2"
	r.podsOn(*pod)
	r.api.beforePatch = func() { r.api.claims = []resourcev1.ResourceClaim{claimOn("n2", nodeTerm("n2"))} }
	r.pass()
	if _, ok := second.Labels[v1alpha1.LabelGPUStack]; ok || r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
		t.Errorf("n1 %v, n2 %v; want only n1 written", r.labels(), second.Labels)
	}
}

// TestClaimsOnNode: a claim counts unless every term of its own node selector
// names other nodes; a slice never places it elsewhere, it can only add a
// doubt.
func TestClaimsOnNode(t *testing.T) {
	slice := func(node, pool string) resourcev1.ResourceSlice {
		return resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{Driver: stackTestDriver,
			Pool: resourcev1.ResourcePool{Name: pool}, NodeName: ptr.To(node)}}
	}
	here, elsewhere := slice(stackTestNode, "p"), slice("n2", "p")
	notIn := nodeTerm("n2")
	notIn.MatchFields[0].Operator = corev1.NodeSelectorOpNotIn
	byLabel := corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
		{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"n2"}}}}
	noValues := nodeTerm("n2")
	noValues.MatchFields[0].Values = nil
	otherDriver := claimOn("p", nodeTerm(stackTestNode))
	otherDriver.Status.Allocation.Devices.Results[0].Driver = "nic.example.com"
	second := claimOn("p", nodeTerm(stackTestNode))
	second.Status.Allocation.Devices.Results = append(slices.Clone(otherDriver.Status.Allocation.Devices.Results),
		second.Status.Allocation.Devices.Results...)
	noTerms := claimOn("p")
	noTerms.Status.Allocation.NodeSelector = &corev1.NodeSelector{}
	for _, tt := range []struct {
		name                string
		claim               resourcev1.ResourceClaim
		slices              []resourcev1.ResourceSlice
		wantOn, wantUnclear int
	}{
		{name: "not allocated", claim: resourcev1.ResourceClaim{}},
		{name: "another driver", claim: otherDriver},
		{name: "every term names other nodes", claim: claimOn("p", nodeTerm("n2"), nodeTerm("n3", "n4"))},
		{name: "every term names other nodes, the pool seen there", claim: claimOn("p", nodeTerm("n2")), slices: []resourcev1.ResourceSlice{elsewhere}},
		{name: "names this node", claim: claimOn("p", nodeTerm(stackTestNode)), wantOn: 1},
		{name: "one of two terms names this node", claim: claimOn("p", nodeTerm("n2"), nodeTerm("n3", stackTestNode)), wantOn: 1},
		{name: "pool driver only in the second result", claim: second, wantOn: 1},
		{name: "no selector, the pool here", claim: claimOn("p"), slices: []resourcev1.ResourceSlice{here}, wantOn: 1},
		{name: "no selector, no slice of the pool", claim: claimOn("p"), wantUnclear: 1},
		{name: "no selector, the pool on another node", claim: claimOn("p"), slices: []resourcev1.ResourceSlice{elsewhere}, wantUnclear: 1},
		{name: "a selector without terms", claim: noTerms, wantUnclear: 1},
		{name: "NotIn", claim: claimOn("p", notIn), wantUnclear: 1},
		{name: "by label", claim: claimOn("p", byLabel), wantUnclear: 1},
		{name: "no values", claim: claimOn("p", noValues), wantUnclear: 1},
		{name: "an empty value", claim: claimOn("p", nodeTerm("")), wantUnclear: 1},
		{name: "the last of two terms open", claim: claimOn("p", nodeTerm("n2"), corev1.NodeSelectorTerm{}), wantUnclear: 1},
		{name: "the first of two terms open", claim: claimOn("p", corev1.NodeSelectorTerm{}, nodeTerm("n2")), wantUnclear: 1},
		{name: "names another node, the pool here", claim: claimOn("p", nodeTerm("n2")), slices: []resourcev1.ResourceSlice{here}, wantUnclear: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			on, unclear := claimsOnNode([]resourcev1.ResourceClaim{tt.claim}, tt.slices, []string{stackTestDriver}, stackTestNode)
			if on != tt.wantOn || unclear != tt.wantUnclear {
				t.Errorf("on the node %d, unclear %d; want %d, %d", on, unclear, tt.wantOn, tt.wantUnclear)
			}
		})
	}
}

// TestStackProofNodeChanges: a node changed since the last look writes
// nothing and warns of nothing; the next pass sees it as it is.
func TestStackProofNodeChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*stackRig)
	}{
		{"mig layout", func(r *stackRig) { r.label(v1alpha1.LabelMIGConfig, "all-1g.10gb") }},
		{"managed again", func(r *stackRig) {
			delete(r.labels(), v1alpha1.LabelManaged)
			r.api.nodes[stackTestNode].changed()
		}},
		{"an unrelated label", func(r *stackRig) { r.label("a", "b") }},
	} {
		for _, when := range []string{"before the write", "before the last look"} {
			if tc.name != "managed again" && when != "before the write" {
				continue // seen in time: the switch decides on it
			}
			t.Run(tc.name+" "+when, func(t *testing.T) {
				r := outRig(t)
				r.leave()
				if when == "before the write" {
					r.api.beforePatch = func() { tc.change(r) }
				} else {
					r.api.onClaims = func() { tc.change(r) }
				}
				s, ok := r.pass()
				if _, saved := r.saved(); saved || !ok || s.message != "" {
					t.Errorf("state %+v, %v, labels %v; want nothing written, no problem", s, ok, r.labels())
				}
				if w := r.warnings(); len(w) != 0 {
					t.Errorf("warnings %q", w)
				}
			})
		}
	}
	r := outRig(t)
	r.leave()
	r.api.beforePatch = func() { r.label("a", "b") }
	r.pass()
	r.clock = r.clock.Add(15 * time.Second)
	if r.pass(); r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		t.Errorf("after a conflict the next pass did not go on: %v", r.labels())
	}
}

// TestStackProofUnknownWritesNothing: anything that cannot be read, a pool
// without inventory or a node that is not Ready stops every guarded write,
// out and back, and is looked at again soon.
func TestStackProofUnknownWritesNothing(t *testing.T) {
	refused := errors.New("refused")
	for _, tc := range []struct {
		name  string
		setup func(*stackRig)
		polls bool
	}{
		{"pods", func(r *stackRig) { r.api.podsErr = refused }, true},
		{"slices", func(r *stackRig) { r.api.slicesErr = refused }, true},
		{"claims", func(r *stackRig) { r.api.listErr = refused }, true},
		{"node", func(r *stackRig) { r.api.getErr = refused }, true},
		{"inventory", func(r *stackRig) { r.invs["pool-a"] = nil }, false},
		{"not ready", func(r *stackRig) {
			r.api.nodes[stackTestNode].Status.Conditions[0].Status = corev1.ConditionUnknown
		}, true},
	} {
		for _, back := range []bool{false, true} {
			name := tc.name + ", out"
			if back {
				name = tc.name + ", back"
			}
			t.Run(name, func(t *testing.T) {
				r := outRig(t)
				r.leave()
				if back {
					r.back(v1alpha1.GPUStackDRAPluginOff)
				} else {
					r.stored = r.pools
				}
				tc.setup(r)
				writes := r.writes()
				_, _, armed := r.armedPass()
				if r.writes() != writes {
					t.Errorf("wrote %v", r.api.bodies[writes:])
				}
				if tc.polls && !armed {
					t.Error("the re-check is not armed")
				}
				if w := r.warnings(); len(w) != 0 {
					t.Errorf("warnings %q", w)
				}
			})
		}
	}
}

// TestStackProofBackWithClaim (deadlock 1): a claim was prepared just as the
// label was written, so its pod cannot end without the plugin. Back again,
// the plugin returns only when this controller knows that MIG was never
// touched; otherwise the node is held and says so.
func TestStackProofBackWithClaim(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event func(*stackRig)
		want  bool
	}{
		{"untouched", func(*stackRig) {}, true},
		{"after a restart", func(r *stackRig) { r.restart() }, false},
		{"a mig write that failed", func(r *stackRig) {
			r.api.claims = nil
			r.api.patchErr = errors.New("connection reset")
			r.clock = r.clock.Add(30 * time.Second)
			r.pass()
			r.wait(settleTime)
			r.api.patchErr = nil
		}, false},
		{"a mig write refused by a conflict", func(r *stackRig) {
			r.api.claims = nil
			r.clock = r.clock.Add(30 * time.Second)
			r.api.beforePatch = func() { r.label("a", "b") }
			r.pass()
			if r.api.beforePatch != nil {
				r.t.Fatal("no mig write was tried")
			}
		}, false},
		{"a gap between looks", func(r *stackRig) { r.clock = r.clock.Add(46 * time.Second) }, false},
		{"mig.config changed and set back", func(r *stackRig) {
			r.label(v1alpha1.LabelMIGConfig, "all-1g.10gb")
			r.pass()
			r.label(v1alpha1.LabelMIGConfig, "all-3g.40gb")
		}, false},
		{"mig state changed", func(r *stackRig) { r.label(v1alpha1.LabelMIGConfigState, "pending") }, false},
		{"node made again", func(r *stackRig) { r.api.nodes[stackTestNode].UID = "uid-2" }, false},
		{"a saved layout seen", func(r *stackRig) {
			r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
			r.pass()
			delete(r.api.nodes[stackTestNode].Annotations, v1alpha1.AnnotationSavedMIGConfig)
		}, false},
		{"the plugin back for a while", func(r *stackRig) {
			r.plugin = stackPlugin("dra-plugin", "ds-1")
			r.pass()
			r.plugin = nil
		}, false},
		{"a slice back for a while", func(r *stackRig) { r.slices(true); r.pass(); r.slices(false) }, false},
		{"the plugin back while its pool has no inventory", func(r *stackRig) {
			r.back(v1alpha1.GPUStackDRAPluginOff)
			inv := r.invs["pool-a"]
			r.invs["pool-a"], r.plugin = nil, stackPlugin("dra-plugin", "ds-1")
			r.pass()
			r.invs["pool-a"], r.plugin = inv, nil
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := outRig(t)
			r.pass()
			r.pass() // the plugin has not left yet: that is no return
			r.plugin = nil
			r.slices(false)
			claim := claimOn(stackTestNode, nodeTerm(stackTestNode))
			r.api.claims = []resourcev1.ResourceClaim{claim}
			r.pass()
			r.wait(30 * time.Second)
			tc.event(r)
			r.warnings()
			r.api.claims = []resourcev1.ResourceClaim{claim}
			r.back(v1alpha1.GPUStackDRAPluginOff)
			s, _ := r.pass()
			if _, held := r.labels()[v1alpha1.LabelGPUStack]; held == tc.want {
				t.Fatalf("plugin back %v, want %v: state %+v", !held, tc.want, s)
			}
			if tc.want {
				return
			}
			if !strings.Contains(s.message, "1 ResourceClaims are allocated on this node and it is not known") || len(r.warnings()) != 1 {
				t.Errorf("state %+v, want the recovery hold and one warning", s)
			}
			r.api.claims = nil
			if r.pass(); r.labels()[v1alpha1.LabelGPUStack] != "" {
				t.Errorf("the claim released: labels %v", r.labels())
			}
		})
	}
	t.Run("mig manager at work at the label write", func(t *testing.T) {
		r := outRig(t)
		r.label(v1alpha1.LabelMIGConfigState, "pending")
		r.pass()
		r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
		r.back(v1alpha1.GPUStackDRAPluginOff)
		if s, _ := r.pass(); r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
			t.Errorf("plugin back while MIG changes: state %+v", s)
		}
	})
	t.Run("absent is not empty", func(t *testing.T) {
		r := newStackRig(t, map[string]string{v1alpha1.LabelDevicePlugin: "false"})
		r.pass()
		r.label(v1alpha1.LabelMIGConfig, "")
		r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
		r.back(v1alpha1.GPUStackDRAPluginOff)
		if s, _ := r.pass(); r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
			t.Errorf("plugin back although mig.config appeared: state %+v", s)
		}
	})
}

// TestStackProofSavedLayoutClaims (deadlock 2): with a saved layout an
// allocated claim holds the MIG restore and then the plugin's return, however
// its consumer looks, until a fresh list no longer has the allocation.
func TestStackProofSavedLayoutClaims(t *testing.T) {
	consumers := map[string][]resourcev1.ResourceClaimConsumerReference{
		"no consumer":       nil,
		"a pod":             {{Resource: "pods", Name: "p", UID: "u"}},
		"a reservation":     {{APIGroup: v1alpha1.GroupVersion.Group, Resource: "gpureservations", Name: "g", UID: "u"}},
		"claim terminating": {{Resource: "pods", Name: "p", UID: "u"}},
	}
	for name, consumer := range consumers {
		t.Run(name, func(t *testing.T) {
			claim := claimOn(stackTestNode, nodeTerm(stackTestNode))
			claim.Status.ReservedFor = consumer
			if name == "claim terminating" {
				claim.DeletionTimestamp = &metav1.Time{Time: time.Unix(1, 0)}
			}
			r := migOffWritten(t)
			r.label(v1alpha1.LabelMIGConfigState, "pending")
			r.pass()
			r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
			r.back(v1alpha1.GPUStackMIGOff)
			hold := func(layout string) {
				t.Helper()
				r.api.claims = []resourcev1.ResourceClaim{claim}
				for range 3 {
					if s, _ := r.pass(); !strings.Contains(s.message, "allocated on this node and MIG was changed") ||
						r.labels()[v1alpha1.LabelMIGConfig] != layout || r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
						t.Fatalf("state %+v, labels %v; want held at layout %s", s, r.labels(), layout)
					}
					r.clock = r.clock.Add(30 * time.Second)
				}
				r.api.claims = nil
			}
			hold(v1alpha1.MIGConfigAllDisabled)
			r.pass()
			r.label(v1alpha1.LabelMIGConfigState, "pending")
			r.pass()
			r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
			hold("all-3g.40gb")
			if r.pass(); r.labels()[v1alpha1.LabelGPUStack] != "" {
				t.Errorf("released: labels %v", r.labels())
			}
		})
	}
}

// TestStackProofLostMIGAnswer: a MIG write whose answer was lost may have
// been done, so the old success is not taken for its result.
func TestStackProofLostMIGAnswer(t *testing.T) {
	r := outRig(t)
	r.leave()
	r.api.patchErr = errors.New("connection reset")
	r.pass()
	r.api.patchErr = nil
	r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
	r.label(v1alpha1.LabelMIGConfig, v1alpha1.MIGConfigAllDisabled)
	if r.wait(5 * time.Minute); r.labels()[v1alpha1.LabelDevicePlugin] != "false" {
		t.Errorf("the device plugin came on with the old success: %v", r.labels())
	}
}

// wholeRig is a node this run took to whole cards, the device plugin serving.
func wholeRig(t *testing.T) *stackRig {
	t.Helper()
	r := migOffWritten(t)
	r.label(v1alpha1.LabelMIGConfigState, "pending")
	r.pass()
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	r.wait(15 * time.Second)
	r.gpus("nvidia.com/gpu")
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackWholeCards {
		t.Fatalf("not at whole cards: state %+v, labels %v", s, r.labels())
	}
	return r
}

// settled runs passes until the settle time after a break is over, and fails
// the test when MIG goes off before that, or not then.
func (r *stackRig) settled(since string) {
	r.t.Helper()
	r.wait(15 * time.Second)
	r.wait(settleTime - time.Second)
	r.noMIG("less than the settle time since " + since)
	if r.wait(time.Second); r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		r.t.Errorf("the settle time over since %s: labels %v", since, r.labels())
	}
}

// TestStackProofGPUPodHoldsMIGOff (security review H1): a pod that still uses
// a device-plugin GPU holds MIG off on the way out, though the device plugin
// itself is off already.
func TestStackProofGPUPodHoldsMIGOff(t *testing.T) {
	r := outRig(t)
	r.label(v1alpha1.LabelDevicePlugin, "true")
	r.gpus("nvidia.com/mig-3g.40gb")
	r.podsOn(gpuPod("job", corev1.PodRunning, false))
	r.pass()
	if r.pass(); r.labels()[v1alpha1.LabelDevicePlugin] != "false" {
		t.Fatalf("both stacks: labels %v", r.labels())
	}
	r.gpus()
	r.plugin = nil
	r.slices(false)
	r.pass()
	s := r.wait(5 * time.Minute)
	r.noMIG("a pod uses a GPU of the device plugin")
	if s.step != v1alpha1.GPUStackMIGOff || !strings.Contains(s.message, "1 now") {
		t.Errorf("state %+v, want the wait with the number of pods", s)
	}
	r.podsOn(gpuPod("job", corev1.PodSucceeded, false))
	if r.wait(15 * time.Second); r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		t.Errorf("the pod ended: labels %v", r.labels())
	}
}

// TestStackProofBothWhileHeld (security review M1, M2): the device plugin goes
// off when the DRA plugin is back beside it, whatever holds the switch; only
// the setting off keeps it read only.
func TestStackProofBothWhileHeld(t *testing.T) {
	for _, tc := range []struct {
		name string
		hold func(*stackRig)
		want string
	}{
		{"draining", func(r *stackRig) { r.pools["pool-a"][0].Phase = v1alpha1.NodePhaseDraining }, "false"},
		{"no pool lists it", func(r *stackRig) { r.pools["pool-a"] = nil }, "false"},
		{"a pool without inventory", func(r *stackRig) { r.invs["pool-b"] = nil; r.pools["pool-b"] = r.pools["pool-a"] }, "false"},
		{"back, a pod on the device plugin", func(r *stackRig) {
			r.podsOn(gpuPod("job", corev1.PodRunning, false))
			r.back(v1alpha1.GPUStackWholeCards)
		}, "false"},
		{"switch off", func(r *stackRig) {
			r.pools["pool-a"][0].GPUStack = v1alpha1.GPUStackWholeCards
			r.stored, r.on = r.pools, false
		}, "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := wholeRig(t)
			r.plugin = stackPlugin("dra-plugin", "ds-1")
			r.slices(true, "gpu")
			tc.hold(r)
			first, _ := r.pass()
			if got := r.labels()[v1alpha1.LabelDevicePlugin]; got != tc.want {
				t.Fatalf("device plugin %q, want %q: state %+v", got, tc.want, first)
			}
			if tc.want == "true" {
				return
			}
			if !strings.Contains(first.message, "both serve") {
				t.Errorf("the write: state %+v", first)
			}
			if tc.name == "a pool without inventory" {
				return // the published step is kept after the correction
			}
			// The node still advertises its GPUs: said beside the hold.
			if s := r.wait(5 * time.Minute); !strings.Contains(s.message, "both serve") {
				t.Errorf("later: state %+v", s)
			}
		})
	}
}

// TestStackProofNotReadyRestartsSettle (security review L1): looks at a node
// that is not Ready prove nothing of what still runs there; the claims of the
// cluster are not even listed for it.
func TestStackProofNotReadyRestartsSettle(t *testing.T) {
	r := outRig(t)
	r.pass()
	ready := &r.api.nodes[stackTestNode].Status.Conditions[0].Status
	*ready = corev1.ConditionUnknown
	r.plugin = nil
	r.slices(false)
	r.pass()
	r.wait(5 * time.Minute)
	*ready = corev1.ConditionTrue
	r.settled("the node is Ready")

	r = outRig(t)
	r.api.nodes[stackTestNode].Status.Conditions[0].Status = corev1.ConditionUnknown
	r.api.onClaims = func() { t.Error("claims listed for a node that is not Ready") }
	if s, _ := r.pass(); !strings.Contains(s.message, "not Ready") {
		t.Errorf("first step, not Ready: state %+v", s)
	}
}

// TestStackProofBackDevicePluginOff (security review L3): the DRA plugin
// returns only once the device plugin's label is false, not merely not true.
func TestStackProofBackDevicePluginOff(t *testing.T) {
	for _, v := range []string{"", "paused-for-mig-change"} {
		r := outRig(t)
		r.pass()
		r.label(v1alpha1.LabelDevicePlugin, v)
		if v == "" {
			delete(r.labels(), v1alpha1.LabelDevicePlugin)
		}
		r.back(v1alpha1.GPUStackDRAPluginOff)
		if s, _ := r.pass(); r.labels()[v1alpha1.LabelDevicePlugin] != "false" || r.labels()[v1alpha1.LabelGPUStack] == "" {
			t.Errorf("%q: labels %v, state %+v; want the device plugin off first", v, r.labels(), s)
		}
		if r.pass(); r.labels()[v1alpha1.LabelGPUStack] != "" {
			t.Errorf("%q: the plugin did not return: %v", v, r.labels())
		}
	}
}

// TestStackProofFailedLastRead: a pass whose last read of the node fails is no
// whole look: the settle time starts again, a claim seen in it or not, and
// what its first read ended stays ended.
func TestStackProofFailedLastRead(t *testing.T) {
	refuse := func(r *stackRig) {
		r.api.onClaims = func() { r.api.getErr = errors.New("refused") }
		r.pass()
		r.api.onClaims, r.api.getErr, r.api.claims = nil, nil, nil
	}
	claims := []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
	for _, seen := range [][]resourcev1.ResourceClaim{nil, claims} {
		r := outRig(t)
		r.leave()
		r.api.claims = seen
		refuse(r)
		r.settled("the failed read")
	}

	r := outRig(t)
	r.leave()
	r.label(v1alpha1.LabelMIGConfig, "all-1g.10gb")
	refuse(r)
	r.label(v1alpha1.LabelMIGConfig, "all-3g.40gb")
	r.api.claims = claims
	r.back(v1alpha1.GPUStackDRAPluginOff)
	if s, _ := r.pass(); r.labels()[v1alpha1.LabelGPUStack] == "" {
		t.Errorf("the changed layout was forgotten: state %+v", s)
	}
}

// TestStackProofReversalAtLastRead: a turn round seen only by the last read of
// a pass, and undone before the next one, ends what was known of the plugin,
// not what is known of MIG.
func TestStackProofReversalAtLastRead(t *testing.T) {
	r := outRig(t)
	r.leave()
	r.api.onClaims = func() {
		delete(r.labels(), v1alpha1.LabelManaged)
		r.api.nodes[stackTestNode].changed()
	}
	r.pass()
	r.api.onClaims = nil
	r.label(v1alpha1.LabelManaged, v1alpha1.LabelManagedFalse)
	s := r.wait(5 * time.Minute)
	r.noMIG("turned round twice")
	if !strings.Contains(s.message, heldUnknown) {
		t.Errorf("state %+v, want held", s)
	}
	r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
	r.back(v1alpha1.GPUStackDRAPluginOff)
	if s, _ := r.pass(); r.labels()[v1alpha1.LabelGPUStack] != "" {
		t.Errorf("back: state %+v", s)
	}
}

// TestStackProofNodeMadeAgainAtLastRead (security review L5): a node made
// again between the two reads is not written on what was seen of the old one.
func TestStackProofNodeMadeAgainAtLastRead(t *testing.T) {
	for name, before := range map[string]func(*stackRig){
		"marked":   (*stackRig).leave,
		"unmarked": func(*stackRig) {}, // the first write, the label
	} {
		t.Run(name, func(t *testing.T) {
			r := outRig(t)
			before(r)
			writes := r.writes()
			made := false
			r.api.onClaims = func() { r.api.nodes[stackTestNode].UID, made = "uid-2", true }
			if r.pass(); !made || r.writes() != writes {
				t.Errorf("made again %v, wrote %v", made, r.api.bodies[writes:])
			}
		})
	}
}

// TestStackProofClaimStaysNamed (code review, finding 2): a claim that blocks
// after the settle time is said at every pass, with one Warning, though each
// time it is seen the settle time starts again; so is an unclear one.
func TestStackProofClaimStaysNamed(t *testing.T) {
	for name, claim := range map[string]resourcev1.ResourceClaim{
		"on the node": claimOn(stackTestNode, nodeTerm(stackTestNode)), "unclear": claimOn("p")} {
		t.Run(name, func(t *testing.T) {
			r := outRig(t)
			r.leave()
			r.warnings()
			r.api.claims = []resourcev1.ResourceClaim{claim}
			for range 40 {
				if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGOff || !strings.Contains(s.message, "released") {
					t.Fatalf("state %+v, want the claim named", s)
				}
				r.clock = r.clock.Add(15 * time.Second)
			}
			r.noMIG("a claim")
			if w := r.warnings(); len(w) != 1 {
				t.Errorf("warnings %q, want one", w)
			}
			r.api.claims = nil
			// Something else in the way is said instead.
			r.plugin = stackPlugin("dra-plugin", "ds-1")
			if s, _ := r.pass(); s.step != v1alpha1.GPUStackDRAPluginOff || s.message != "" {
				t.Errorf("the plugin is back: state %+v", s)
			}
			r.plugin = nil
			r.settled("the plugin left again")
		})
	}
}

// TestStackProofReleasedClaimForgotten: a claim that was released is not named
// again when the settle time runs for another reason.
func TestStackProofReleasedClaimForgotten(t *testing.T) {
	r := outRig(t)
	r.leave()
	r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
	r.pass()
	r.api.claims = nil
	r.wait(settleTime + 45*time.Second)
	if r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		t.Fatalf("the claim released and the settle time over: labels %v", r.labels())
	}
	r.label(v1alpha1.LabelMIGConfigState, "pending")
	r.pass()
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	r.clock = r.clock.Add(time.Minute) // a gap: the settle time runs again
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDRAPluginOff || s.message != "" {
		t.Errorf("state %+v, want the settle time without a claim named", s)
	}
}

// TestStackLookIdentifiedDrivers: a driver that no pool has any more ends the
// record, though another driver's plugin still fits.
func TestStackLookIdentifiedDrivers(t *testing.T) {
	a, b := inventory.PluginOwner{Name: "a"}, inventory.PluginOwner{Name: "b"}
	known := map[string]inventory.PluginOwner{"a.example.com": a, "b.example.com": b}
	if got := (stackLook{}).identified([]string{"a.example.com", "b.example.com"}, known); len(got) != 2 {
		t.Errorf("both drivers still there: %v", got)
	}
	if got := (stackLook{}).identified([]string{"a.example.com"}, known); got != nil {
		t.Errorf("one driver gone: %v, want nothing known", got)
	}
}

// TestStackProofUnclearClaimBack (code review, finding 3): an unclear claim
// holds the way back too.
func TestStackProofUnclearClaimBack(t *testing.T) {
	r := outRig(t)
	r.leave()
	r.restart()
	r.api.claims = []resourcev1.ResourceClaim{claimOn("p")}
	r.back(v1alpha1.GPUStackDRAPluginOff)
	if s, _ := r.pass(); r.labels()[v1alpha1.LabelGPUStack] == "" || !strings.Contains(s.message, "does not clearly say") {
		t.Errorf("state %+v, labels %v", s, r.labels())
	}
}

// TestStackProofNoLookForUnmarked (code review, finding 4): a node a pool
// still drains, never marked by the switch, costs one read of the node.
func TestStackProofNoLookForUnmarked(t *testing.T) {
	r := outRig(t)
	r.pools["pool-a"][0].Phase = v1alpha1.NodePhaseDraining
	r.pass()
	if r.api.listCalls != 1 { // the marked nodes
		t.Errorf("%d lists, want only that of the marked nodes", r.api.listCalls)
	}
}

// TestStackProofOutHeldPolls (code review, finding 1): a claim allocated just
// as the label was written makes the pool list the node Draining. The switch
// holds it but looks again in gpuStackPoll, so that it still knows, minutes
// later, that MIG was never touched: back, the plugin returns and can release
// the claim. The same after a correction of both stacks under that hold and a
// failed last read.
func TestStackProofOutHeldPolls(t *testing.T) {
	phase := func(r *stackRig) v1alpha1.UnmanagedNodePhase {
		list, _ := pools.UnmanagedNodes(pools.NodeFacts{Pool: "pool-a", Unmanaged: r.p.unmanaged, Stored: r.pools["pool-a"],
			ReservationsKnown: true, Claims: gpuClaimNodes(r.api.claims, r.api.slices, map[string]bool{stackTestDriver: true})})
		if len(list) != 1 {
			t.Fatalf("published nodes %+v", list)
		}
		return list[0].Phase
	}
	poll := func(r *stackRig) stackState {
		t.Helper()
		r.clock = r.clock.Add(15 * time.Second) // the suite shortens gpuStackPoll
		s, _, armed := r.armedPass()
		if !armed {
			t.Fatalf("state %+v: the re-check is not armed", s)
		}
		return s
	}
	r := outRig(t)
	r.label(v1alpha1.LabelDevicePlugin, "true")
	r.api.onClaims = func() { r.api.getErr = errors.New("refused") }
	r.stored = map[string][]v1alpha1.UnmanagedNodeStatus{"pool-a": {{Node: stackTestNode, Phase: v1alpha1.NodePhaseUnmanaged,
		GPUStack: v1alpha1.GPUStackDRAPluginOff}}}
	poll(r) // the last read fails: no write
	if r.writes() != 0 {
		t.Fatalf("wrote after a failed last read: %v", r.api.bodies)
	}
	r.api.onClaims, r.api.getErr = nil, nil
	poll(r)
	r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
	r.pools["pool-a"][0].Phase = phase(r)
	if got := r.pools["pool-a"][0].Phase; got != v1alpha1.NodePhaseDraining {
		t.Fatalf("phase %s, want Draining", got)
	}
	if poll(r); r.labels()[v1alpha1.LabelDevicePlugin] != "false" {
		t.Fatalf("both stacks under the hold: labels %v", r.labels())
	}
	r.plugin = nil
	r.slices(false)
	for range 20 {
		if s := poll(r); !strings.Contains(s.message, "until every pool lists the node Unmanaged") {
			t.Fatalf("draining: state %+v", s)
		}
	}
	outside := r.p.unmanaged
	r.p.unmanaged = nil
	poll(r) // labels unknown for a pass
	r.p.unmanaged = outside
	r.back(v1alpha1.GPUStackDRAPluginOff)
	if s := poll(r); r.labels()[v1alpha1.LabelGPUStack] != "" {
		t.Errorf("back with the claim: the plugin did not return: state %+v", s)
	}
}

// TestStackProofUntouchedEnds: whatever ends "MIG is untouched" ends it for
// good, though the pass that saw it broke off and all is as before at the
// next look: after a reversal the plugin does not return while a claim is
// allocated.
func TestStackProofUntouchedEnds(t *testing.T) {
	refused := errors.New("refused")
	label := func(k, v string) func(*stackRig) { return func(r *stackRig) { r.label(k, v) } }
	config := label(v1alpha1.LabelMIGConfig, "all-3g.40gb")
	plugin := func(r *stackRig) { r.plugin = stackPlugin("dra-plugin", "ds-1") }
	noPlugin := func(r *stackRig) { r.plugin = nil }
	// A pass sees the node, its pods or its slices: what it must have read.
	const node, pods, slices = 1, 2, 3
	endings := []struct {
		name        string
		seen        int
		slice       bool // a slice stays all the time
		event, undo func(*stackRig)
	}{
		{"mig.config changed", node, false, label(v1alpha1.LabelMIGConfig, "all-1g.10gb"), config},
		{"mig.config removed", node, false, func(r *stackRig) { delete(r.labels(), v1alpha1.LabelMIGConfig) }, config},
		{"mig state changed", node, false, label(v1alpha1.LabelMIGConfigState, "pending"), label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)},
		{"a saved layout", node, false, func(r *stackRig) { r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb") },
			func(r *stackRig) { delete(r.api.nodes[stackTestNode].Annotations, v1alpha1.AnnotationSavedMIGConfig) }},
		{"node made again", node, false, func(r *stackRig) { r.api.nodes[stackTestNode].UID = "uid-2" }, func(*stackRig) {}},
		{"a gap between looks", node, false, func(r *stackRig) { r.clock = r.clock.Add(46 * time.Second) }, func(*stackRig) {}},
		{"the switch's label removed", node, false, func(r *stackRig) { delete(r.labels(), v1alpha1.LabelGPUStack) },
			label(v1alpha1.LabelGPUStack, v1alpha1.GPUStackWhole)},
		{"the plugin back", pods, false, plugin, noPlugin},
		{"the plugin back, a slice never gone", pods, true, plugin, noPlugin},
		{"a slice back", slices, false, func(r *stackRig) { r.slices(true) }, func(r *stackRig) { r.slices(false) }},
	}
	passes := []struct {
		name        string
		seen        int
		writes      bool // the label, when the node lacks it
		start, stop func(*stackRig)
	}{
		{"whole pass", slices, true, func(*stackRig) {}, func(*stackRig) {}},
		{"no inventory", slices, false, func(r *stackRig) { r.invs["pool-a"] = nil },
			func(r *stackRig) { r.invs["pool-a"] = &inventory.Pool{Name: "pool-a", Driver: stackTestDriver} }},
		{"no inventory of another pool", slices, false, func(r *stackRig) { r.invs["pool-b"], r.pools["pool-b"] = nil, r.pools["pool-a"] },
			func(r *stackRig) { delete(r.invs, "pool-b"); delete(r.pools, "pool-b") }},
		{"pods not read", node, false, func(r *stackRig) { r.api.podsErr = refused }, func(r *stackRig) { r.api.podsErr = nil }},
		{"slices not read", pods, false, func(r *stackRig) { r.api.slicesErr = refused }, func(r *stackRig) { r.api.slicesErr = nil }},
		{"claims not read", slices, false, func(r *stackRig) { r.clock = r.clock.Add(30 * time.Second); r.api.listErr = refused }, func(r *stackRig) { r.api.listErr = nil }},
		{"last read failed", slices, false, func(r *stackRig) {
			r.clock = r.clock.Add(30 * time.Second)
			r.api.onClaims = func() { r.api.getErr = refused }
		}, func(r *stackRig) { r.api.onClaims, r.api.getErr = nil, nil }},
		{"draining", slices, false, func(r *stackRig) { r.pools["pool-a"][0].Phase = v1alpha1.NodePhaseDraining }, func(*stackRig) {}},
		{"not Ready", slices, false, func(r *stackRig) { r.api.nodes[stackTestNode].Status.Conditions[0].Status = corev1.ConditionFalse },
			func(r *stackRig) { r.api.nodes[stackTestNode].Status.Conditions[0].Status = corev1.ConditionTrue }},
		{"turned round already", slices, false, func(r *stackRig) { r.back(v1alpha1.GPUStackDRAPluginOff) }, func(*stackRig) {}},
		{"switch off", node, false, func(r *stackRig) {
			r.pools["pool-a"][0].GPUStack = v1alpha1.GPUStackDRAPluginOff
			r.stored, r.on = r.pools, false
		},
			func(r *stackRig) { r.on = true }},
	}
	run := func(t *testing.T, slice bool, start, event, stop, undo func(*stackRig)) bool {
		r := outRig(t)
		r.pass()
		r.plugin = nil
		r.slices(slice)
		r.pass()
		r.wait(30 * time.Second)
		r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
		start(r)
		event(r)
		r.pass()
		stop(r)
		undo(r)
		r.slices(false)
		r.back(v1alpha1.GPUStackDRAPluginOff)
		s, _ := r.pass()
		_, held := r.labels()[v1alpha1.LabelGPUStack]
		if held && !strings.Contains(s.message, "1 ResourceClaims are allocated on this node and it is not known") {
			t.Errorf("state %+v, want the recovery hold", s)
		}
		return held
	}
	for _, p := range passes {
		if run(t, false, p.start, func(*stackRig) {}, p.stop, func(*stackRig) {}) {
			t.Errorf("%s, nothing ended: the plugin did not return", p.name)
		}
		for _, e := range endings {
			if p.seen < e.seen {
				continue // the pass could not see it
			}
			if e.name == "the switch's label removed" && p.writes {
				continue // written again: a new start
			}
			t.Run(p.name+"/"+e.name, func(t *testing.T) {
				if !run(t, e.slice, p.start, e.event, p.stop, e.undo) {
					t.Error("the plugin returned while a claim is allocated")
				}
			})
		}
	}
}

// TestStackProofIdentifiedEnds: a node read as managed, or a plugin of
// another DaemonSet, ends what is known of the plugin though the pass broke
// off there: MIG stays on, whatever the wait.
func TestStackProofIdentifiedEnds(t *testing.T) {
	refused := errors.New("refused")
	for name, broken := range map[string]func(*stackRig){
		"pods not read":         func(r *stackRig) { r.api.podsErr = refused },
		"slices not read":       func(r *stackRig) { r.api.slicesErr = refused },
		"no inventory":          func(r *stackRig) { r.invs["pool-b"], r.pools["pool-b"] = nil, r.pools["pool-a"] },
		"its own pool has none": func(r *stackRig) { r.invs["pool-a"] = nil },
	} {
		for event, end := range map[string]func(*stackRig){
			"read as managed":     func(r *stackRig) { delete(r.labels(), v1alpha1.LabelManaged) },
			"another DaemonSet":   func(r *stackRig) { r.plugin = stackPlugin("dra-plugin", "ds-9") },
			"nothing (only wait)": func(*stackRig) {},
		} {
			if name == "pods not read" && event == "another DaemonSet" {
				continue // not seen
			}
			t.Run(name+"/"+event, func(t *testing.T) {
				r := outRig(t)
				r.leave()
				broken(r)
				end(r)
				r.pass()
				r.api.podsErr, r.api.slicesErr, r.plugin = nil, nil, nil
				r.invs = map[string]*inventory.Pool{"pool-a": {Name: "pool-a", Driver: stackTestDriver}}
				r.outside(v1alpha1.NodePhaseUnmanaged)
				if event == "nothing (only wait)" {
					r.settled("the broken pass")
					return
				}
				s := r.wait(5 * time.Minute)
				r.noMIG(event)
				if !strings.Contains(s.message, heldUnknown) {
					t.Errorf("state %+v, want held", s)
				}
			})
		}
	}
}

// TestStackProofUntouchedStays: a slice that lingers after its pod left, a
// slice list that fails meanwhile and slices published again while the pod is
// there are no return of the plugin; a minute without an inventory is one
// that nobody watched.
func TestStackProofUntouchedStays(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event func(*stackRig)
		want  bool
	}{
		{"a slice lingers", func(r *stackRig) { r.plugin = nil; r.pass(); r.pass() }, true},
		{"slices not read meanwhile", func(r *stackRig) {
			r.plugin, r.api.slicesErr = nil, errors.New("refused")
			r.pass()
			r.api.slicesErr = nil
			r.pass()
		}, true},
		{"published again", func(r *stackRig) { r.slices(false); r.pass(); r.slices(true); r.pass() }, true},
		{"taken out a second time", func(r *stackRig) {
			r.plugin = nil
			r.slices(false)
			r.pass()
			r.plugin = stackPlugin("dra-plugin", "ds-1")
			delete(r.labels(), v1alpha1.LabelGPUStack)
			r.pass() // the label written again
			r.pass()
		}, true},
		{"a minute without inventory", func(r *stackRig) {
			r.invs["pool-b"], r.pools["pool-b"] = nil, r.pools["pool-a"]
			r.wait(time.Minute)
			delete(r.invs, "pool-b")
			delete(r.pools, "pool-b")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := outRig(t)
			r.pass()
			r.pass()
			tc.event(r)
			r.plugin = nil
			r.slices(false)
			r.pass()
			r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
			r.back(v1alpha1.GPUStackDRAPluginOff)
			s, _ := r.pass()
			if _, held := r.labels()[v1alpha1.LabelGPUStack]; held == tc.want {
				t.Errorf("plugin back %v, want %v: state %+v", !held, tc.want, s)
			}
		})
	}
}

// notReady sets whether the node's kubelet reports.
func (r *stackRig) notReady(on bool) {
	st := corev1.ConditionTrue
	if on {
		st = corev1.ConditionUnknown
	}
	r.api.nodes[stackTestNode].Status.Conditions[0].Status = st
}

// TestStackProofNotReadyMidway: one look at a node that is not Ready starts
// the settle time again, and the entry says why it waits, not a claim that is
// long gone.
func TestStackProofNotReadyMidway(t *testing.T) {
	r := outRig(t)
	r.leave()
	r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
	r.pass()
	r.api.claims = nil
	r.wait(30 * time.Second)
	r.notReady(true)
	r.warnings()
	for _, d := range []time.Duration{15 * time.Second, 11 * time.Minute} {
		if s := r.wait(d); !strings.Contains(s.message, "the node is not Ready") {
			t.Errorf("after %s: state %+v, want the node not Ready", d, s)
		}
	}
	if w := r.warnings(); len(w) != 1 || !strings.Contains(w[0], "the node is not Ready") {
		t.Errorf("warnings %q, want one that says not Ready", w)
	}
	r.notReady(false)
	r.settled("the node is Ready")

	r = outRig(t)
	r.leave()
	r.clock = r.clock.Add(-15 * time.Second)
	r.pass()
	r.notReady(true)
	r.clock = r.clock.Add(15 * time.Second)
	r.pass()
	r.notReady(false)
	r.settled("one look at a node not Ready")
}

// TestStackProofTurnedAtFirstRead: the labels the pass knows are older than
// its first read of the node: no write and no warning for the old direction.
func TestStackProofTurnedAtFirstRead(t *testing.T) {
	r := outRig(t)
	r.leave()
	r.warnings()
	delete(r.labels(), v1alpha1.LabelManaged)
	if s, _ := r.pass(); len(r.warnings()) != 0 || s.message != "" {
		t.Errorf("managed again: state %+v, want no problem", s)
	}

	r = wholeRig(t)
	n := r.writes()
	r.back(v1alpha1.GPUStackWholeCards)
	r.label(v1alpha1.LabelManaged, v1alpha1.LabelManagedFalse)
	if r.pass(); r.writes() != n || r.labels()[v1alpha1.LabelDevicePlugin] != "true" {
		t.Errorf("out again at whole cards: labels %v", r.labels())
	}
}

// TestStackProofSteadyFailedRead: a success seen for two minutes with one
// failed read inside is no answer of MIG Manager yet.
func TestStackProofSteadyFailedRead(t *testing.T) {
	r := newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole,
		v1alpha1.LabelMIGConfig: "all-3g.40gb", v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
		v1alpha1.LabelDevicePlugin: "false"})
	r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
	r.back(v1alpha1.GPUStackMIGRestore)
	r.pass()
	r.wait(migSettle - 15*time.Second)
	r.api.getErr = errors.New("refused")
	r.pass()
	r.api.getErr = nil
	if r.wait(15 * time.Second); r.writes() != 0 {
		t.Errorf("two minutes counted over a failed read: labels %v", r.labels())
	}
	if r.wait(migSettle); r.labels()[v1alpha1.LabelGPUStack] != "" {
		t.Errorf("two whole minutes: labels %v", r.labels())
	}
}

// TestStackProofOutUnknownPolls: a node on its way out is looked at again
// while a pool has no inventory.
func TestStackProofOutUnknownPolls(t *testing.T) {
	r := outRig(t)
	r.pass()
	r.invs["pool-b"], r.pools["pool-b"] = nil, r.pools["pool-a"]
	if _, _, armed := r.armedPass(); !armed {
		t.Error("the re-check is not armed")
	}
}

// TestStackProofClaimNamedAfterFailedRead: the claim that holds the node is
// still named after a pass whose last read failed.
func TestStackProofClaimNamedAfterFailedRead(t *testing.T) {
	r := outRig(t)
	r.leave()
	r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
	r.pass()
	r.wait(settleTime)
	r.clock = r.clock.Add(30 * time.Second)
	r.api.onClaims = func() { r.api.getErr = errors.New("refused") }
	r.pass()
	if r.api.getErr == nil {
		t.Fatal("no last read")
	}
	r.api.onClaims, r.api.getErr = nil, nil
	if s := r.wait(15 * time.Second); !strings.Contains(s.message, "still allocated") {
		t.Errorf("state %+v, want the claim named", s)
	}
}

// TestStackProofTurnedNodeNotRead: a node listed as managed ends what is
// known of its plugin though it could not be read in that pass.
func TestStackProofTurnedNodeNotRead(t *testing.T) {
	r := outRig(t)
	r.leave()
	r.back(v1alpha1.GPUStackDRAPluginOff)
	r.api.getErr = errors.New("refused")
	r.pass()
	r.api.getErr = nil
	r.outside(v1alpha1.NodePhaseUnmanaged)
	s := r.wait(5 * time.Minute)
	r.noMIG("turned round twice")
	if !strings.Contains(s.message, heldUnknown) {
		t.Errorf("state %+v, want held", s)
	}
}

// slowPass is a pass in which one read takes d; "last node" is the node read
// after the claims.
func (r *stackRig) slowPass(read string, d time.Duration) stackState {
	r.t.Helper()
	claims, done := false, false
	r.api.onRead = func(what string) {
		if what == "node" && claims {
			what = "last node"
		}
		claims = claims || what == "claims"
		if what == read && !done {
			r.clock, done = r.clock.Add(d), true
		}
	}
	s, _ := r.pass()
	r.api.onRead = nil
	if !done {
		r.t.Fatalf("%s: not read", read)
	}
	return s
}

// TestStackProofSlowRead: the gap between two looks counts to the end of each
// read: one that comes too long after the look before starts the settle time
// and the two minutes of an old success again, and ends "MIG is untouched".
func TestStackProofSlowRead(t *testing.T) {
	for _, tc := range []struct {
		read string
		slow time.Duration
	}{
		// 30 s after the look before, so that the node itself is read in time.
		{"pods", 16 * time.Second}, {"slices", 16 * time.Second},
		// Counted from the first node read of the same pass.
		{"claims", 46 * time.Second}, {"last node", 46 * time.Second},
		{"daemonset", 46 * time.Second},
	} {
		t.Run(tc.read+"/settle time", func(t *testing.T) {
			r := outRig(t)
			r.leave()
			r.slowPass(tc.read, tc.slow)
			r.wait(settleTime - time.Second)
			r.noMIG("less than the settle time since the slow read")
			if r.wait(31 * time.Second); r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
				t.Errorf("the settle time over: labels %v", r.labels())
			}
		})
		if tc.read == "daemonset" {
			continue // read on the way out only
		}
		t.Run(tc.read+"/old success", func(t *testing.T) {
			r := newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole,
				v1alpha1.LabelMIGConfig: "all-3g.40gb", v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
				v1alpha1.LabelDevicePlugin: "false"})
			r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
			r.back(v1alpha1.GPUStackMIGRestore)
			r.pass()
			r.wait(migSettle - 30*time.Second)
			r.clock = r.clock.Add(30 * time.Second)
			if tc.read == "pods" || tc.read == "slices" { // held meanwhile: no last look in this pass
				r.podsOn(gpuPod("user", corev1.PodRunning, false))
			}
			r.slowPass(tc.read, tc.slow)
			r.podsOn()
			if r.wait(migSettle - time.Second); r.writes() != 0 {
				t.Errorf("less than two minutes since the slow read: labels %v", r.labels())
			}
			if r.wait(31 * time.Second); r.labels()[v1alpha1.LabelGPUStack] != "" {
				t.Errorf("the two minutes over: labels %v", r.labels())
			}
		})
		t.Run(tc.read+"/untouched", func(t *testing.T) {
			r := outRig(t)
			r.pass()
			r.plugin = nil
			r.slices(false)
			r.pass()
			r.back(v1alpha1.GPUStackDRAPluginOff)
			r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
			r.clock = r.clock.Add(30 * time.Second)
			if s := r.slowPass(tc.read, tc.slow); r.labels()[v1alpha1.LabelGPUStack] == "" {
				t.Errorf("the plugin returned while a claim is allocated: state %+v", s)
			}
		})
	}
	// The pods were read 20 s before the end of the look, and 50 s before the
	// next one.
	t.Run("slow in the look before", func(t *testing.T) {
		r := outRig(t)
		r.pass()
		r.plugin = nil
		r.slices(false)
		r.pass()
		r.clock = r.clock.Add(15 * time.Second)
		r.slowPass("slices", 20*time.Second)
		r.wait(30 * time.Second)
		r.noMIG("50 s between two reads of the pods")
	})
}
