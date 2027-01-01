package pools

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// stackNode builds the labels and annotations of a node; a value "-" in
// annotations is the saved layout "" (the node had no nvidia.com/mig.config).
// Its plugin was identified and has been away long enough.
func stackNode(labels map[string]string, saved string) GPUStackNode {
	n := GPUStackNode{Labels: labels, Annotations: map[string]string{}, Identified: true, Settled: true}
	switch saved {
	case "":
	case "-":
		n.Annotations[v1alpha1.AnnotationSavedMIGConfig] = ""
	default:
		n.Annotations[v1alpha1.AnnotationSavedMIGConfig] = saved
	}
	return n
}

// moveString renders a move's writes for comparison: key=value, key- for a
// removal, annotations after "|".
func moveString(m GPUStackMove) string {
	render := func(w map[string]*string) string {
		var out []string
		for _, k := range slices.Sorted(maps.Keys(w)) {
			if w[k] == nil {
				out = append(out, k+"-")
			} else {
				out = append(out, k+"="+*w[k])
			}
		}
		return strings.Join(out, ",")
	}
	s := render(m.Labels)
	if len(m.Annotations) > 0 {
		s += "|" + render(m.Annotations)
	}
	return s
}

const (
	stack   = v1alpha1.LabelGPUStack
	mig     = v1alpha1.LabelMIGConfig
	state   = v1alpha1.LabelMIGConfigState
	plugin  = v1alpha1.LabelDevicePlugin
	saveKey = v1alpha1.AnnotationSavedMIGConfig
)

// TestGPUStackOut walks the switch to whole cards one observation at a time:
// each step writes, or waits, and never turns the device plugin on while a
// slice names the node or a claim is allocated there (decision 90).
func TestGPUStackOut(t *testing.T) {
	tests := []struct {
		name        string
		node        GPUStackNode
		wantStep    v1alpha1.GPUStackStep
		wantWrites  string
		wantWait    bool
		wantProblem string
	}{
		{name: "first step takes the dra plugin off",
			node:     stackNode(map[string]string{mig: "all-3g.40gb", state: "success", plugin: "false"}, ""),
			wantStep: v1alpha1.GPUStackDRAPluginOff, wantWrites: stack + "=whole"},
		{name: "waits while a slice names the node",
			node:     withSlices(stackNode(map[string]string{stack: "whole", mig: "all-3g.40gb", state: "success"}, "")),
			wantStep: v1alpha1.GPUStackDRAPluginOff, wantWait: true},
		{name: "saves the layout and disables mig together",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-3g.40gb", state: "success"}, ""),
			wantStep: v1alpha1.GPUStackMIGOff, wantWrites: mig + "=all-disabled|" + saveKey + "=all-3g.40gb"},
		{name: "a node with no layout saves an empty one",
			node:     stackNode(map[string]string{stack: "whole"}, ""),
			wantStep: v1alpha1.GPUStackMIGOff, wantWrites: mig + "=all-disabled|" + saveKey + "="},
		{name: "a saved layout is never saved again",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-1g.10gb", state: "success"}, "all-3g.40gb"),
			wantStep: v1alpha1.GPUStackMIGOff, wantWrites: mig + "=all-disabled"},
		{name: "waits for mig manager",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "pending"}, "all-3g.40gb"),
			wantStep: v1alpha1.GPUStackMIGOff, wantWait: true},
		{name: "a success from before the write is not taken",
			node:     stale(stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success"}, "all-3g.40gb")),
			wantStep: v1alpha1.GPUStackMIGOff, wantWait: true},
		{name: "mig manager failed stops the switch",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "failed"}, "all-3g.40gb"),
			wantStep: v1alpha1.GPUStackMIGOff, wantWait: true, wantProblem: "MIG Manager"},
		{name: "device plugin on once mig is off and no slice is left",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "false"}, "all-3g.40gb"),
			wantStep: v1alpha1.GPUStackDevicePluginOn, wantWrites: plugin + "=true"},
		{name: "waits until the node advertises whole gpus",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "true"}, "all-3g.40gb"),
			wantStep: v1alpha1.GPUStackDevicePluginOn, wantWait: true},
		{name: "done",
			node:     withGPUs(stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "true"}, "all-3g.40gb")),
			wantStep: v1alpha1.GPUStackWholeCards},
		{name: "a claim on the node holds the first step",
			node:     withClaims(stackNode(map[string]string{mig: "all-3g.40gb", state: "success"}, "")),
			wantStep: v1alpha1.GPUStackDRAPluginOff, wantWait: true, wantProblem: "allocated"},
		{name: "a claim on the node holds mig off",
			node:     withClaims(stackNode(map[string]string{stack: "whole", mig: "all-3g.40gb", state: "success"}, "")),
			wantStep: v1alpha1.GPUStackMIGOff, wantWait: true, wantProblem: "allocated"},
		{name: "a claim on the node holds the device plugin",
			node:     withClaims(stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success"}, "all-3g.40gb")),
			wantStep: v1alpha1.GPUStackDevicePluginOn, wantWait: true, wantProblem: "allocated"},
		// Code review M1 of part 3: both seen fails toward one stack, the
		// device plugin off, and says so.
		{name: "both stacks seen on the node is reported",
			node:     withGPUs(withSlices(stackNode(map[string]string{stack: "whole", plugin: "true"}, ""))),
			wantStep: v1alpha1.GPUStackDRAPluginOff, wantWrites: plugin + "=false", wantProblem: "both"},
		{name: "slices come back at whole cards: the device plugin goes off",
			node: withGPUs(withSlices(stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "true"},
				"all-3g.40gb"))),
			wantStep: v1alpha1.GPUStackDRAPluginOff, wantWrites: plugin + "=false", wantProblem: "both"},
		{name: "gpus advertised with no device plugin label while slices are back: the device plugin goes off",
			node:     withGPUs(withSlices(stackNode(map[string]string{stack: "whole"}, ""))),
			wantStep: v1alpha1.GPUStackDRAPluginOff, wantWrites: plugin + "=false", wantProblem: "both"},
		{name: "device plugin label already off while gpus are still advertised: waits",
			node:     withGPUs(withSlices(stackNode(map[string]string{stack: "whole", plugin: "false"}, ""))),
			wantStep: v1alpha1.GPUStackDRAPluginOff, wantWait: true, wantProblem: "both"},
		{name: "a claim does not hold the device plugin off when both are seen",
			node:     withClaims(withGPUs(withSlices(stackNode(map[string]string{stack: "whole", plugin: "true"}, "")))),
			wantStep: v1alpha1.GPUStackDRAPluginOff, wantWrites: plugin + "=false", wantProblem: "both"},
		// Code review H1(c) of part 3: whole cards only with evidence.
		{name: "mig devices advertised: not whole cards",
			node: withMIGDevices(stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "true"},
				"all-3g.40gb")),
			wantStep: v1alpha1.GPUStackDevicePluginOn, wantWait: true, wantProblem: "nvidia.com/mig-"},
		{name: "whole gpus and mig devices advertised: not whole cards",
			node: withMIGDevices(withGPUs(stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "true"},
				"all-3g.40gb"))),
			wantStep: v1alpha1.GPUStackDevicePluginOn, wantWait: true, wantProblem: "nvidia.com/mig-"},
		// Code review M-1 of the fixes: with the single MIG strategy the
		// device plugin advertises MIG devices as nvidia.com/gpu; GPU Feature
		// Discovery names the product ...-MIG-<profile>. Fail toward waiting.
		{name: "single mig strategy with a mig product: not whole cards",
			node: withGPUs(stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "true",
				"nvidia.com/mig.strategy": "single", "nvidia.com/gpu.product": "NVIDIA-A100-SXM4-40GB-MIG-3g.20gb"}, "all-3g.40gb")),
			wantStep: v1alpha1.GPUStackDevicePluginOn, wantWait: true, wantProblem: "nvidia.com/mig.strategy=single"},
		{name: "single mig strategy with a whole product: whole cards",
			node: withGPUs(stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "true",
				"nvidia.com/mig.strategy": "single", "nvidia.com/gpu.product": "NVIDIA-A100-SXM4-40GB"}, "all-3g.40gb")),
			wantStep: v1alpha1.GPUStackWholeCards},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GPUStackOut(tt.node)
			checkMove(t, got, tt.wantStep, tt.wantWrites, tt.wantWait, tt.wantProblem)
			if got.Labels[plugin] != nil && *got.Labels[plugin] == "true" && (tt.node.Slices || tt.node.PluginPod || !tt.node.Settled || tt.node.Claims > 0) {
				t.Errorf("the device plugin turned on while a slice or a claim is on the node")
			}
			if got.Step == v1alpha1.GPUStackWholeCards && (!tt.node.DevicePluginGPUs || tt.node.MIGDevices) {
				t.Errorf("whole cards without whole GPUs advertised, or with MIG devices")
			}
		})
	}
}

// TestGPUStackBack walks the switch back: device plugin off, layout
// restored, DRA plugin back, annotation removed; never the DRA plugin back
// while the device plugin is on (decision 90).
func TestGPUStackBack(t *testing.T) {
	tests := []struct {
		name        string
		node        GPUStackNode
		wantStep    v1alpha1.GPUStackStep
		wantWrites  string
		wantWait    bool
		wantProblem string
	}{
		{name: "first the device plugin off",
			node:     withGPUs(stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "true"}, "all-3g.40gb")),
			wantStep: v1alpha1.GPUStackDevicePluginOff, wantWrites: plugin + "=false"},
		{name: "waits until no gpu is advertised",
			node:     withGPUs(stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "false"}, "all-3g.40gb")),
			wantStep: v1alpha1.GPUStackDevicePluginOff, wantWait: true},
		{name: "restores the saved layout",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "false"}, "all-3g.40gb"),
			wantStep: v1alpha1.GPUStackMIGRestore, wantWrites: mig + "=all-3g.40gb"},
		{name: "an empty saved layout removes the label",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "false"}, "-"),
			wantStep: v1alpha1.GPUStackMIGRestore, wantWrites: mig + "-"},
		{name: "waits for mig manager",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-3g.40gb", state: "rebooting", plugin: "false"}, "all-3g.40gb"),
			wantStep: v1alpha1.GPUStackMIGRestore, wantWait: true},
		{name: "a success from before the restore is not taken",
			node:     stale(stackNode(map[string]string{stack: "whole", mig: "all-3g.40gb", state: "success", plugin: "false"}, "all-3g.40gb")),
			wantStep: v1alpha1.GPUStackMIGRestore, wantWait: true},
		{name: "mig manager failed stops the way back",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-3g.40gb", state: "failed", plugin: "false"}, "all-3g.40gb"),
			wantStep: v1alpha1.GPUStackMIGRestore, wantWait: true, wantProblem: "MIG Manager"},
		{name: "the dra plugin back",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-3g.40gb", state: "success", plugin: "false"}, "all-3g.40gb"),
			wantStep: v1alpha1.GPUStackDRAPluginOn, wantWrites: stack + "-"},
		{name: "no layout saved: the dra plugin back at once",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-3g.40gb", state: "success", plugin: "false"}, ""),
			wantStep: v1alpha1.GPUStackDRAPluginOn, wantWrites: stack + "-"},
		{name: "waits for the slices",
			node:     stackNode(map[string]string{mig: "all-3g.40gb", state: "success", plugin: "false"}, "all-3g.40gb"),
			wantStep: v1alpha1.GPUStackDRAPluginOn, wantWait: true},
		{name: "slices back: the annotation goes",
			node:     withSlices(stackNode(map[string]string{mig: "all-3g.40gb", state: "success", plugin: "false"}, "all-3g.40gb")),
			wantStep: v1alpha1.GPUStackDRAPluginOn, wantWrites: "|" + saveKey + "-"},
		{name: "nothing left: done",
			node:     withSlices(stackNode(map[string]string{mig: "all-3g.40gb", state: "success", plugin: "false"}, "")),
			wantStep: ""},
		{name: "a node the switch stopped half way out comes back",
			node:     withSlices(stackNode(map[string]string{stack: "whole", mig: "all-3g.40gb", state: "success", plugin: "false"}, "")),
			wantStep: v1alpha1.GPUStackDRAPluginOn, wantWrites: stack + "-"},
		// Security review L3: anything but false is not off.
		{name: "no device plugin label: off first",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-3g.40gb", state: "success"}, ""),
			wantStep: v1alpha1.GPUStackDevicePluginOff, wantWrites: plugin + "=false"},
		{name: "device plugin paused by mig manager: off first",
			node:     stackNode(map[string]string{stack: "whole", mig: "all-3g.40gb", state: "success", plugin: "paused-for-mig-change"}, ""),
			wantStep: v1alpha1.GPUStackDevicePluginOff, wantWrites: plugin + "=false"},
		// Security review M2: both stacks on the way back.
		{name: "the dra plugin's pod back early: device plugin off, named",
			node:     but(stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "true"}, "all-3g.40gb"), func(n *GPUStackNode) { n.PluginPod = true }),
			wantStep: v1alpha1.GPUStackDevicePluginOff, wantWrites: plugin + "=false", wantProblem: "both"},
		{name: "slices back early, gpus still advertised: waits, named",
			node:     withGPUs(withSlices(stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "false"}, "all-3g.40gb"))),
			wantStep: v1alpha1.GPUStackDevicePluginOff, wantWait: true, wantProblem: "both"},
		// Owner note 18 Dec 01:24 (1, 2): the way back ends only on devices
		// of the saved layout; an empty slice (after a reboot, E59) is none.
		{name: "an empty slice after the mig restore: waits",
			node:     withPublished(stackNode(map[string]string{mig: "all-3g.40gb", state: "success", plugin: "false"}, "all-3g.40gb"), inventory.ModeUnknown),
			wantStep: v1alpha1.GPUStackDRAPluginOn, wantWait: true},
		{name: "an empty slice after a reboot with no layout saved: waits",
			node:     withPublished(stackNode(map[string]string{state: "success", plugin: "false"}, "-"), inventory.ModeUnknown),
			wantStep: v1alpha1.GPUStackDRAPluginOn, wantWait: true},
		{name: "whole gpus published while the saved layout is mig: waits and says so",
			node:     withPublished(stackNode(map[string]string{mig: "all-3g.40gb", state: "success", plugin: "false"}, "all-3g.40gb"), inventory.ModeNone),
			wantStep: v1alpha1.GPUStackDRAPluginOn, wantWait: true, wantProblem: "saved layout"},
		{name: "mig devices published while the saved layout is all-disabled: waits and says so",
			node: withPublished(stackNode(map[string]string{mig: "all-disabled", state: "success", plugin: "false"}, "all-disabled"),
				inventory.ModeStatic),
			wantStep: v1alpha1.GPUStackDRAPluginOn, wantWait: true, wantProblem: "saved layout"},
		{name: "whole gpus published for an all-disabled layout: the annotation goes",
			node: withPublished(stackNode(map[string]string{mig: "all-disabled", state: "success", plugin: "false"}, "all-disabled"),
				inventory.ModeNone),
			wantStep: v1alpha1.GPUStackDRAPluginOn, wantWrites: "|" + saveKey + "-"},
		{name: "dynamic mig published: the annotation goes",
			node:     withPublished(stackNode(map[string]string{mig: "all-3g.40gb", state: "success", plugin: "false"}, "all-3g.40gb"), inventory.ModeDynamic),
			wantStep: v1alpha1.GPUStackDRAPluginOn, wantWrites: "|" + saveKey + "-"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GPUStackBack(tt.node)
			checkMove(t, got, tt.wantStep, tt.wantWrites, tt.wantWait, tt.wantProblem)
			if w, ok := got.Labels[stack]; ok && w == nil && (tt.node.Labels[plugin] == "true" || tt.node.DevicePluginGPUs) {
				t.Errorf("the DRA plugin came back while the device plugin is on")
			}
		})
	}
}

// TestGPUStackResume: each observation decides alone (a restart resumes
// from the labels), and a run of the moves applied to a node reaches the
// end, out and back, in the order of the design.
func TestGPUStackResume(t *testing.T) {
	n := stackNode(map[string]string{mig: "all-3g.40gb", state: "success", plugin: "false"}, "")
	n.Slices = true
	apply := func(m GPUStackMove) {
		for k, v := range m.Labels {
			if v == nil {
				delete(n.Labels, k)
			} else {
				n.Labels[k] = *v
			}
		}
		for k, v := range m.Annotations {
			if v == nil {
				delete(n.Annotations, k)
			} else {
				n.Annotations[k] = *v
			}
		}
	}
	var steps []string
	// The world: the DRA plugin leaves with the label, MIG Manager succeeds,
	// the device plugin follows its label.
	world := func() {
		n.Slices = n.Labels[stack] != "whole"
		n.Published = inventory.ModeUnknown
		if n.Slices {
			n.Published = inventory.ModeStatic // the layout all-3g.40gb
		}
		n.DevicePluginGPUs = n.Labels[plugin] == "true"
		n.Labels[state] = "success"
	}
	for range 20 {
		m := GPUStackOut(n)
		if m.Problem != "" {
			t.Fatalf("out: problem %q", m.Problem)
		}
		steps = append(steps, string(m.Step)+":"+moveString(m))
		if m.Step == v1alpha1.GPUStackWholeCards {
			break
		}
		apply(m)
		world()
	}
	for range 20 {
		m := GPUStackBack(n)
		if m.Problem != "" {
			t.Fatalf("back: problem %q", m.Problem)
		}
		if m.Step == "" {
			break
		}
		steps = append(steps, string(m.Step)+":"+moveString(m))
		apply(m)
		world()
	}
	want := []string{
		"DRAPluginOff:" + stack + "=whole",
		"MIGOff:" + mig + "=all-disabled|" + saveKey + "=all-3g.40gb",
		"DevicePluginOn:" + plugin + "=true",
		"WholeCards:",
		"DevicePluginOff:" + plugin + "=false",
		"MIGRestore:" + mig + "=all-3g.40gb",
		"DRAPluginOn:" + stack + "-",
		"DRAPluginOn:|" + saveKey + "-",
	}
	if strings.Join(steps, "\n") != strings.Join(want, "\n") {
		t.Errorf("steps:\n%s\nwant:\n%s", strings.Join(steps, "\n"), strings.Join(want, "\n"))
	}
	if n.Labels[mig] != "all-3g.40gb" || n.Labels[plugin] != "false" || len(n.Annotations) != 0 || n.Labels[stack] != "" {
		t.Errorf("node after the way back: labels %v, annotations %v", n.Labels, n.Annotations)
	}
}

// TestGPUStackMarked: only a node the switch touched comes back through it.
func TestGPUStackMarked(t *testing.T) {
	if Marked(stackNode(map[string]string{plugin: "true"}, "")) {
		t.Error("a node without the switch's label or annotation is marked")
	}
	if !Marked(stackNode(map[string]string{stack: "whole"}, "")) || !Marked(stackNode(nil, "-")) {
		t.Error("the label or the annotation does not mark the node")
	}
}

func TestParseSwitchGPUStack(t *testing.T) {
	for in, want := range map[string]bool{"": false, "false": false, "true": true} {
		if got, err := ParseSwitchGPUStack(in); err != nil || got != want {
			t.Errorf("ParseSwitchGPUStack(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"True", "on", "yes"} {
		if _, err := ParseSwitchGPUStack(in); err == nil {
			t.Errorf("ParseSwitchGPUStack(%q): no error", in)
		}
	}
}

func checkMove(t *testing.T, got GPUStackMove, step v1alpha1.GPUStackStep, writes string, wait bool, problem string) {
	t.Helper()
	if got.Step != step {
		t.Errorf("step %q, want %q", got.Step, step)
	}
	if s := moveString(got); s != writes {
		t.Errorf("writes %q, want %q", s, writes)
	}
	if got.Wait != wait {
		t.Errorf("wait %v, want %v", got.Wait, wait)
	}
	done := got.Step == "" || got.Step == v1alpha1.GPUStackWholeCards
	if got.Writes() && got.Wait || !got.Writes() && !got.Wait && !done {
		t.Errorf("a move both waits and writes, or neither before the end: %+v", got)
	}
	if (problem == "") != (got.Problem == "") || !strings.Contains(got.Problem, problem) {
		t.Errorf("problem %q, want one with %q", got.Problem, problem)
	}
}

// withSlices: a slice names the node and publishes MIG devices (the
// fixtures' layout all-3g.40gb).
func withSlices(n GPUStackNode) GPUStackNode { return withPublished(n, inventory.ModeStatic) }

// withPublished: a slice names the node and its devices are of mode
// (ModeUnknown: an empty slice).
func withPublished(n GPUStackNode, mode inventory.Mode) GPUStackNode {
	n.Slices, n.Published = true, mode
	return n
}

func withClaims(n GPUStackNode) GPUStackNode { n.Claims = 1; return n }
func withGPUs(n GPUStackNode) GPUStackNode   { n.DevicePluginGPUs = true; return n }
func stale(n GPUStackNode) GPUStackNode      { n.StaleMIGState = true; return n }

// withMIGDevices: the node advertises nvidia.com/mig-* (DevicePluginGPUs
// counts them too).
func withMIGDevices(n GPUStackNode) GPUStackNode {
	n.DevicePluginGPUs, n.MIGDevices = true, true
	return n
}

// but returns the node changed by change.
func but(n GPUStackNode, change func(*GPUStackNode)) GPUStackNode { change(&n); return n }

// TestGPUStackOutNeedsProof: the way out writes nothing guarded without the
// plugin identified by this controller run, then gone and away for the
// settle time, and no claim that is or may be on the node. The device plugin
// off, when both stacks are there, waits for none of them.
func TestGPUStackOutNeedsProof(t *testing.T) {
	before := func() GPUStackNode { return stackNode(map[string]string{mig: "all-3g.40gb", state: "success"}, "") }
	off := func() GPUStackNode {
		return stackNode(map[string]string{stack: "whole", mig: "all-3g.40gb", state: "success"}, "")
	}
	migOff := func(plug string) GPUStackNode {
		return stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: plug}, "all-3g.40gb")
	}
	unknown := func(n *GPUStackNode) { n.Identified = false }
	unsettled := func(n *GPUStackNode) { n.Settled = false }
	unclear := func(n *GPUStackNode) { n.UnclearClaims = 2 }
	pod := func(n *GPUStackNode) { n.PluginPod, n.Settled = true, false }
	noRight := func(n *GPUStackNode) { n.PluginProblem = "no right" }
	changed := func(n *GPUStackNode) { n.PluginNote = "just changed" }
	tests := []struct {
		name                  string
		node                  GPUStackNode
		wantStep              v1alpha1.GPUStackStep
		wantWrites            string
		wantWait              bool
		wantProblem, wantNote string
	}{
		{name: "no plugin identified: no first step", node: but(before(), unknown), wantStep: v1alpha1.GPUStackDRAPluginOff, wantWait: true, wantNote: "plugin"},
		{name: "the first step needs no settle time", node: but(before(), pod), wantStep: v1alpha1.GPUStackDRAPluginOff, wantWrites: stack + "=whole"},
		{name: "unclear claims hold the first step", node: but(before(), unclear), wantStep: v1alpha1.GPUStackDRAPluginOff, wantWait: true, wantProblem: "2 ResourceClaims"},
		{name: "label of another run: held", node: but(off(), unknown), wantStep: v1alpha1.GPUStackMIGOff, wantWait: true, wantProblem: "then take it out again"},
		{name: "label of another run, plugin there: held", node: withSlices(but(off(), unknown)), wantStep: v1alpha1.GPUStackDRAPluginOff, wantWait: true,
			wantProblem: "then take it out again"},
		{name: "a saved layout left by a way back: no first step", node: but(stackNode(map[string]string{mig: "all-3g.40gb", state: "success"}, "all-3g.40gb"), unknown),
			wantStep: v1alpha1.GPUStackDRAPluginOff, wantWait: true, wantProblem: "then take it out again"},
		{name: "mig manager at work after a restart: said at once", node: but(stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "pending"},
			"all-3g.40gb"), unknown), wantStep: v1alpha1.GPUStackMIGOff, wantWait: true, wantProblem: "then take it out again"},
		{name: "mig off after a restart: no device plugin", node: but(migOff("false"), unknown), wantStep: v1alpha1.GPUStackDevicePluginOn, wantWait: true,
			wantProblem: "then take it out again"},
		{name: "device plugin on after a restart: goes on", node: but(migOff("true"), unknown), wantStep: v1alpha1.GPUStackDevicePluginOn, wantWait: true},
		{name: "whole cards after a restart: stays", node: withGPUs(but(migOff("true"), unknown)), wantStep: v1alpha1.GPUStackWholeCards},
		{name: "a plugin pod without slices holds mig off", node: but(off(), pod), wantStep: v1alpha1.GPUStackDRAPluginOff, wantWait: true},
		{name: "just gone: no mig off", node: but(off(), unsettled), wantStep: v1alpha1.GPUStackDRAPluginOff, wantWait: true},
		{name: "just gone: no device plugin", node: but(migOff("false"), unsettled), wantStep: v1alpha1.GPUStackDRAPluginOff, wantWait: true},
		{name: "unclear claims hold mig off", node: but(off(), unclear), wantStep: v1alpha1.GPUStackMIGOff, wantWait: true, wantProblem: "2 ResourceClaims"},
		{name: "unclear claims hold the device plugin", node: but(migOff("false"), unclear), wantStep: v1alpha1.GPUStackDevicePluginOn, wantWait: true,
			wantProblem: "2 ResourceClaims"},
		{name: "a pod on the device plugin holds mig off", node: but(off(), func(n *GPUStackNode) { n.GPUPods = 2 }), wantStep: v1alpha1.GPUStackMIGOff,
			wantWait: true, wantNote: "2 now"},
		{name: "it does not hold the first step", node: but(before(), func(n *GPUStackNode) { n.GPUPods = 2 }), wantStep: v1alpha1.GPUStackDRAPluginOff,
			wantWrites: stack + "=whole"},
		{name: "nor the device plugin", node: but(migOff("false"), func(n *GPUStackNode) { n.GPUPods = 2 }), wantStep: v1alpha1.GPUStackDevicePluginOn,
			wantWrites: plugin + "=true"},
		{name: "a pod alone is both stacks: device plugin off", node: but(withGPUs(migOff("true")), pod), wantStep: v1alpha1.GPUStackDRAPluginOff,
			wantWrites: plugin + "=false", wantProblem: "both"},
		{name: "the plugin's daemonset holds the first step", node: but(before(), noRight), wantStep: v1alpha1.GPUStackDRAPluginOff, wantWait: true, wantProblem: "no right"},
		{name: "and mig off", node: but(off(), noRight), wantStep: v1alpha1.GPUStackMIGOff, wantWait: true, wantProblem: "no right"},
		{name: "and the device plugin", node: but(migOff("false"), noRight), wantStep: v1alpha1.GPUStackDevicePluginOn, wantWait: true, wantProblem: "no right"},
		{name: "just changed: a note", node: but(off(), changed), wantStep: v1alpha1.GPUStackMIGOff, wantWait: true, wantNote: "just changed"},
		{name: "a claim is named before it", node: but(withClaims(off()), noRight), wantStep: v1alpha1.GPUStackMIGOff, wantWait: true, wantProblem: "allocated"},
		{name: "it holds nothing at whole cards", node: but(withGPUs(migOff("true")), noRight), wantStep: v1alpha1.GPUStackWholeCards},
		{name: "nothing holds the device plugin off", node: but(withClaims(migOff("true")), func(n *GPUStackNode) { pod(n); unknown(n); unclear(n); noRight(n) }),
			wantStep: v1alpha1.GPUStackDRAPluginOff, wantWrites: plugin + "=false", wantProblem: "both"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GPUStackOut(tt.node)
			checkMove(t, got, tt.wantStep, tt.wantWrites, tt.wantWait, tt.wantProblem)
			if (tt.wantNote == "") != (got.Note == "") || !strings.Contains(got.Note, tt.wantNote) {
				t.Errorf("note %q, want one with %q", got.Note, tt.wantNote)
			}
		})
	}
}

// TestGPUStackBackClaims (sections 6 and 7 of the design): on the way back a
// claim holds the MIG restore and the DRA plugin's return, unless the
// controller knows that MIG was never changed; it holds nothing else.
func TestGPUStackBackClaims(t *testing.T) {
	off := map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "false"}
	restored := map[string]string{stack: "whole", mig: "all-3g.40gb", state: "success", plugin: "false"}
	gone := func(layout string) map[string]string {
		return map[string]string{mig: layout, state: "success", plugin: "false"}
	}
	untouched := func(n *GPUStackNode) { n.Untouched = true }
	tests := []struct {
		name        string
		node        GPUStackNode
		wantStep    v1alpha1.GPUStackStep
		wantWrites  string
		wantProblem string
	}{
		{name: "untouched: the plugin comes back", node: but(stackNode(restored, ""), untouched), wantStep: v1alpha1.GPUStackDRAPluginOn, wantWrites: stack + "-"},
		{name: "not known: the plugin stays away", node: stackNode(restored, ""), wantStep: v1alpha1.GPUStackDRAPluginOn, wantProblem: "not known whether MIG was changed"},
		{name: "saved layout: no restore", node: stackNode(off, "all-3g.40gb"), wantStep: v1alpha1.GPUStackMIGRestore, wantProblem: "MIG was changed"},
		{name: "empty saved layout: no removal", node: stackNode(off, "-"), wantStep: v1alpha1.GPUStackMIGRestore, wantProblem: "MIG was changed"},
		{name: "a saved layout wins over untouched", node: but(stackNode(restored, "all-3g.40gb"), untouched), wantStep: v1alpha1.GPUStackDRAPluginOn,
			wantProblem: "MIG was changed"},
		{name: "restored: the plugin stays away", node: stackNode(restored, "all-3g.40gb"), wantStep: v1alpha1.GPUStackDRAPluginOn, wantProblem: "MIG was changed"},
		{name: "label gone, restore pending: no restore", node: stackNode(gone("all-disabled"), "all-3g.40gb"), wantStep: v1alpha1.GPUStackMIGRestore,
			wantProblem: "MIG was changed"},
		{name: "label gone, restore finished: the annotation goes", node: withSlices(stackNode(gone("all-3g.40gb"), "all-3g.40gb")),
			wantStep: v1alpha1.GPUStackDRAPluginOn, wantWrites: "|" + saveKey + "-"},
		{name: "device plugin off", node: stackNode(map[string]string{stack: "whole", mig: "all-disabled", state: "success", plugin: "true"}, "all-3g.40gb"),
			wantStep: v1alpha1.GPUStackDevicePluginOff, wantWrites: plugin + "=false"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := tt.node
			n.Claims = 3
			got := GPUStackBack(n)
			checkMove(t, got, tt.wantStep, tt.wantWrites, tt.wantWrites == "", tt.wantProblem)
			if tt.wantProblem != "" && !strings.HasPrefix(got.Problem, "3 ResourceClaims are allocated on this node") {
				t.Errorf("problem %q does not count the claims", got.Problem)
			}
			n.Claims, n.UnclearClaims = 0, 2
			if tt.wantProblem != "" {
				tt.wantProblem = "2 ResourceClaims"
			}
			checkMove(t, GPUStackBack(n), tt.wantStep, tt.wantWrites, tt.wantWrites == "", tt.wantProblem)
		})
	}
}

// TestGPUStackMoveGuarded: which writes need a fresh look at the node.
func TestGPUStackMoveGuarded(t *testing.T) {
	for _, tt := range []struct {
		name string
		move GPUStackMove
		want bool
	}{
		{"the label on", GPUStackMove{Labels: set(stack, "whole")}, true},
		{"the label off", GPUStackMove{Labels: map[string]*string{stack: nil}}, true},
		{"a layout", GPUStackMove{Labels: set(mig, "all-disabled"), Annotations: set(saveKey, "x")}, true},
		{"a layout removed", GPUStackMove{Labels: map[string]*string{mig: nil}}, true},
		{"the device plugin on", GPUStackMove{Labels: set(plugin, "true")}, true},
		{"the device plugin off", GPUStackMove{Labels: set(plugin, "false")}, false},
		{"the saved layout removed", GPUStackMove{Annotations: map[string]*string{saveKey: nil}}, false},
		{"a wait", GPUStackMove{Wait: true}, false},
	} {
		if got := tt.move.Guarded(); got != tt.want {
			t.Errorf("%s: guarded %v, want %v", tt.name, got, tt.want)
		}
	}
}
