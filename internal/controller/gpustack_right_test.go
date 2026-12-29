package controller

import (
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// The right to read the plugin's DaemonSet (W29-RIGHTS-AT-INSTALLATION-01):
// each guarded write of the way out needs the DaemonSet's node rule, read
// then; the way back never reads it.

// stackDaemonSet is the DRA plugin's DaemonSet, whose rule keeps it off a
// node at whole cards.
func stackDaemonSet(name string, uid types.UID) *appsv1.DaemonSet {
	ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "dra", Name: name, UID: uid, Generation: 2},
		Status: appsv1.DaemonSetStatus{ObservedGeneration: 2}}
	ds.Spec.Template.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
			{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: v1alpha1.LabelGPUStack,
				Operator: corev1.NodeSelectorOpNotIn, Values: []string{v1alpha1.GPUStackWhole}}}}}}}}
	return ds
}

func (a *stackAPI) getDaemonSet(key client.ObjectKey, out *appsv1.DaemonSet) error {
	a.dsGets++
	if a.dsErr != nil {
		return a.dsErr
	}
	for _, ds := range a.daemonSets {
		if client.ObjectKeyFromObject(ds) == key {
			ds.DeepCopyInto(out)
			return nil
		}
	}
	return apierrors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "daemonsets"}, key.Name)
}

var errNoRight = apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "daemonsets"}, "dra-plugin", errors.New("no right"))

// guardedWrites are the way out's three guarded writes: the rig just before
// the write, and whether it was made.
var guardedWrites = []struct {
	name    string
	rig     func(*testing.T) *stackRig
	written func(*stackRig) bool
}{
	{"off the DRA plugin", outRig, func(r *stackRig) bool { return r.labels()[v1alpha1.LabelGPUStack] != "" }},
	{"MIG off", func(t *testing.T) *stackRig { r := outRig(t); r.leave(); return r },
		func(r *stackRig) bool { return r.labels()[v1alpha1.LabelMIGConfig] == v1alpha1.MIGConfigAllDisabled }},
	{"device plugin on", func(t *testing.T) *stackRig {
		r := migOffWritten(t)
		r.label(v1alpha1.LabelMIGConfigState, "pending")
		r.pass()
		r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
		return r
	}, func(r *stackRig) bool { return r.labels()[v1alpha1.LabelDevicePlugin] == "true" }},
}

// TestStackRightHoldsEachWrite: without the right, the rule or the DaemonSet
// itself, none of the way out's guarded writes is made; the entry and one
// event name the DaemonSet and what to do; put right, the switch goes on by
// itself.
func TestStackRightHoldsEachWrite(t *testing.T) {
	rule := func(r *stackRig) *corev1.NodeSelector {
		return r.api.daemonSets[0].Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	}
	var terms []corev1.NodeSelectorTerm
	var kept *appsv1.DaemonSet
	for _, c := range []struct {
		name         string
		spoil, mend  func(*stackRig)
		want         string
		note, silent bool // no problem yet; nothing shown at all
	}{
		{"no right", func(r *stackRig) { r.api.dsErr = errNoRight }, func(r *stackRig) { r.api.dsErr = nil }, "scripts/grant-rights.sh", false, false},
		{"rule missing", func(r *stackRig) {
			terms = rule(r).NodeSelectorTerms
			rule(r).NodeSelectorTerms = append(terms[:1:1], corev1.NodeSelectorTerm{})
		},
			func(r *stackRig) { rule(r).NodeSelectorTerms = terms }, "does not exclude", false, false},
		{"deleted", func(r *stackRig) { kept, r.api.daemonSets = r.api.daemonSets[0], nil },
			func(r *stackRig) { r.api.daemonSets = []*appsv1.DaemonSet{kept} }, "was deleted or installed again", false, false},
		{"being deleted", func(r *stackRig) { r.api.daemonSets[0].DeletionTimestamp = &metav1.Time{Time: r.clock} },
			func(r *stackRig) { r.api.daemonSets[0].DeletionTimestamp = nil }, "was deleted or installed again", false, false},
		{"installed again", func(r *stackRig) { r.api.daemonSets[0].UID = "ds-9" }, func(r *stackRig) { r.api.daemonSets[0].UID = "ds-1" },
			"was deleted or installed again", false, false},
		{"just changed", func(r *stackRig) { r.api.daemonSets[0].Generation = 3 }, func(r *stackRig) { r.api.daemonSets[0].Status.ObservedGeneration = 3 },
			"was just changed", true, false},
		{"unreadable", func(r *stackRig) { r.api.dsErr = errors.New("timeout") }, func(r *stackRig) { r.api.dsErr = nil }, "", true, true},
	} {
		for _, w := range guardedWrites {
			t.Run(c.name+"/"+w.name, func(t *testing.T) {
				r := w.rig(t)
				r.warnings()
				c.spoil(r)
				writes := r.writes()
				s, _, armed := r.armedPass()
				r.clock = r.clock.Add(15 * time.Second)
				r.pass()
				if w.written(r) || r.writes() != writes {
					t.Fatalf("written: labels %v, patches %v", r.labels(), r.api.bodies[writes:])
				}
				if !armed {
					t.Error("not looked at again")
				}
				warned := strings.Join(r.warnings(), "\n")
				if c.silent {
					if s.message != "" || warned != "" {
						t.Errorf("a failed read shown: %+v, %s", s, warned)
					}
				} else if !strings.Contains(s.message, "dra/dra-plugin") || !strings.Contains(s.message, c.want) {
					t.Errorf("state %+v, want one naming dra/dra-plugin and %q", s, c.want)
				}
				if !c.note && strings.Count(warned, "dra/dra-plugin") != 1 || c.note && warned != "" {
					t.Errorf("warnings %q", warned)
				}
				c.mend(r)
				r.clock = r.clock.Add(15 * time.Second)
				if c.silent { // a pass that broke off starts the settle time again
					r.pass()
					r.wait(settleTime)
				}
				if s, _ := r.pass(); !w.written(r) {
					t.Errorf("put right, not written: state %+v, labels %v", s, r.labels())
				}
			})
		}
	}
}

// TestStackRightBackNeedsNone: from every step the node comes back without
// the right, and its DaemonSet is never read.
func TestStackRightBackNeedsNone(t *testing.T) {
	for _, tc := range []struct {
		name string
		rig  func(*testing.T) *stackRig
		step v1alpha1.GPUStackStep
	}{
		{"the label written, the plugin still there", func(t *testing.T) *stackRig { r := outRig(t); r.pass(); return r }, v1alpha1.GPUStackDRAPluginOff},
		{"the plugin gone", func(t *testing.T) *stackRig { r := outRig(t); r.leave(); return r }, v1alpha1.GPUStackDRAPluginOff},
		{"MIG off", migOffWritten, v1alpha1.GPUStackMIGOff},
		{"whole cards", wholeRig, v1alpha1.GPUStackWholeCards},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.rig(t)
			r.api.dsErr, r.api.dsGets = errNoRight, 0
			r.back(tc.step)
			for range 40 {
				r.clock = r.clock.Add(15 * time.Second)
				r.pass()
				if r.labels()[v1alpha1.LabelDevicePlugin] == "false" {
					r.gpus()
				}
				if r.labels()[v1alpha1.LabelMIGConfig] == "all-3g.40gb" && r.labels()[v1alpha1.LabelMIGConfigState] != "pending" {
					r.label(v1alpha1.LabelMIGConfigState, "pending")
				} else {
					r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
				}
				if r.labels()[v1alpha1.LabelGPUStack] == "" {
					r.slices(true, "mig")
				}
			}
			if _, saved := r.saved(); saved || r.labels()[v1alpha1.LabelGPUStack] != "" || r.labels()[v1alpha1.LabelMIGConfig] != "all-3g.40gb" {
				t.Errorf("not back: labels %v, saved %v", r.labels(), saved)
			}
			if r.api.dsGets != 0 {
				t.Errorf("the way back read the DaemonSet %d times", r.api.dsGets)
			}
		})
	}
}

// TestStackRightBothServe: the device plugin goes off when both stacks serve
// the node, right or not.
func TestStackRightBothServe(t *testing.T) {
	r := wholeRig(t)
	r.api.dsErr = errNoRight
	r.plugin = stackPlugin("dra-plugin", "ds-1")
	if r.pass(); r.labels()[v1alpha1.LabelDevicePlugin] != "false" {
		t.Errorf("both stacks still serve: %v", r.labels())
	}
}

// TestStackRightEveryPlugin: with two drivers on the node, the DaemonSet of
// each must pass; the one that does not is named.
func TestStackRightEveryPlugin(t *testing.T) {
	r := outRig(t)
	const driver = "gpu.second.example.com" // looked at after the first
	r.invs["pool-b"] = &inventory.Pool{Name: "pool-b", Driver: driver}
	second := stackPlugin("dra-second", "ds-2")
	second.Spec.Containers[0].Env[0].Value = driver
	r.podsOn(*second)
	r.api.daemonSets = append(r.api.daemonSets, stackDaemonSet("dra-second", "ds-2"))
	r.api.daemonSets[1].Spec.Template.Spec.Affinity = nil
	if s, _ := r.pass(); r.labels()[v1alpha1.LabelGPUStack] != "" || !strings.Contains(s.message, "dra/dra-second") {
		t.Fatalf("one plugin of two without the rule: state %+v, labels %v", s, r.labels())
	}
	r.api.daemonSets[1] = stackDaemonSet("dra-second", "ds-2")
	if r.pass(); r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
		t.Errorf("both with the rule: %v", r.labels())
	}
}

// TestStackRightAfterClaims: a claim is named first; a missing right does not
// start the settle time again.
func TestStackRightAfterClaims(t *testing.T) {
	r := outRig(t)
	r.api.dsErr = errNoRight
	r.api.claims = []resourcev1.ResourceClaim{claimOn(stackTestNode, nodeTerm(stackTestNode))}
	if s, _ := r.pass(); !strings.Contains(s.message, "allocated") {
		t.Errorf("claim and no right: state %+v", s)
	}
	r.api.dsErr, r.api.claims = nil, nil
	r.leave()
	r.api.dsErr = errNoRight
	if s, _ := r.pass(); !strings.Contains(s.message, "grant-rights.sh") {
		t.Fatalf("no right: state %+v", s)
	}
	r.noMIG("no right")
	r.api.dsErr = nil
	r.clock = r.clock.Add(15 * time.Second)
	if r.pass(); r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		t.Errorf("the missing right started the settle time again: %v", r.labels())
	}
}
