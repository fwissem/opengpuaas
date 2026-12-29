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
)

// The proof the GPU stack switch needs before each write that can take a GPU
// from a pod: on the way out the DRA plugin was there, left and stayed away;
// on the way back no claim is allocated, or MIG was never changed.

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
			if tc.at < pluginSettle {
				r.wait(tc.at)
			} else {
				r.wait(tc.at - time.Second)
				r.clock = r.clock.Add(time.Second)
			}
			r.noMIG("before the break")
			tc.breaks(r)
			r.pass()
			r.wait(pluginSettle - time.Second)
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
	if r.wait(pluginSettle - time.Second); r.labels()[v1alpha1.LabelDevicePlugin] != "false" {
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
			r.wait(pluginSettle)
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := outRig(t)
			r.pass()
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
	t.Run("absent is not empty", func(t *testing.T) {
		r := newStackRig(t, nil)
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

// TestStackProofOutHeldPolls: a node on its way out that a pool lists
// Draining (a claim allocated just as the label was written), or a pass whose
// labels are unknown, is looked at again in gpuStackPoll: a longer gap would
// end what the controller knows, and with it the way back for that claim.
func TestStackProofOutHeldPolls(t *testing.T) {
	r := outRig(t)
	r.pass()
	r.plugin = nil
	r.slices(false)
	r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
	r.pools["pool-a"][0].Phase = v1alpha1.NodePhaseDraining
	for range 4 {
		r.clock = r.clock.Add(gpuStackPoll)
		if s, _, armed := r.armedPass(); !armed || !strings.Contains(s.message, "until every pool lists the node Unmanaged") {
			t.Fatalf("draining: state %+v, re-check armed %v", s, armed)
		}
	}
	r.stored = r.pools
	r.stored["pool-a"][0].GPUStack = v1alpha1.GPUStackDRAPluginOff
	outside := r.p.unmanaged
	r.p.unmanaged = nil
	r.clock = r.clock.Add(gpuStackPoll)
	if _, _, armed := r.armedPass(); !armed {
		t.Error("labels unknown: the re-check is not armed")
	}
	r.p.unmanaged = outside
	r.back(v1alpha1.GPUStackDRAPluginOff)
	r.clock = r.clock.Add(gpuStackPoll)
	if s, _ := r.pass(); r.labels()[v1alpha1.LabelGPUStack] != "" {
		t.Errorf("back with the claim: the plugin did not return: state %+v", s)
	}
}
