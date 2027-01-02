package pools

import (
	"fmt"
	"strings"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// ParamSwitchGPUStack is the policy parameter of the GPU stack switch (F13
// part 3, decision 90): "true" lets the controller switch a node outside
// OpenGPUaaS to whole cards and back; absent, empty or "false" (the
// default) only publishes the phases.
const ParamSwitchGPUStack = "switchGPUStack"

// ParseSwitchGPUStack reads switchGPUStack: empty is false.
func ParseSwitchGPUStack(v string) (bool, error) {
	switch v {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	}
	return false, fmt.Errorf("%s is %q, want true or false", ParamSwitchGPUStack, v)
}

// GPUStackNode is what the switch sees of one node.
type GPUStackNode struct {
	Labels, Annotations map[string]string
	// DevicePluginGPUs: the node advertises nvidia.com/gpu or
	// nvidia.com/mig-* (allocatable above zero).
	DevicePluginGPUs bool
	// MIGDevices: the node advertises nvidia.com/mig-*, so MIG is still on.
	MIGDevices bool
	// Slices: a ResourceSlice of a pool's driver names the node, even one
	// that publishes no device: enough to hold the way out.
	Slices bool
	// Published is how those slices publish the node's devices
	// (inventory.Detect: None for whole GPUs, Static, Dynamic or Mixed for
	// MIG); ModeUnknown when they publish none (an empty slice after a
	// reboot, E59) or are still being published. The way back ends only on
	// devices of the saved layout (owner note of 18 Dec 2026 01:24).
	Published inventory.Mode
	// PluginPod: a pod of a pool's driver's kubelet plugin is on the node, in
	// any phase, also when it publishes no slice.
	PluginPod bool
	// Identified: this controller run saw which DaemonSet's plugin the node
	// had when it took it off, or, before that write, sees it now. Settled:
	// that plugin has been away (no pod, no slice, no claim) long enough.
	Identified, Settled bool
	// Untouched: this controller run took the plugin off and knows that MIG
	// was not changed since.
	Untouched bool
	// GPUPods are the pods on the node that use a device-plugin GPU.
	GPUPods int
	// Claims are the ResourceClaims allocated on devices of the node;
	// UnclearClaims those that may be: their allocation does not say where.
	Claims, UnclearClaims int
	// PluginProblem says why the DaemonSet of a plugin of the node is not known
	// to keep it off, PluginNote what is still awaited of it: the way out
	// writes nothing guarded then. Read for the last look before a write only.
	PluginProblem, PluginNote string
	// StaleMIGState: the controller wrote nvidia.com/mig.config and has not
	// seen nvidia.com/mig.config.state leave success since, so a success
	// may be the old layout's.
	StaleMIGState bool
}

// GPUStackMove is one step of the switch: the keys to write (a nil value
// removes the key), or a wait. Problem says why the switch does not go on.
type GPUStackMove struct {
	Step                v1alpha1.GPUStackStep
	Labels, Annotations map[string]*string
	Wait                bool
	Problem             string
	// Note says what a wait waits for, when that is no problem yet.
	Note string
}

// Writes tells whether the move writes the node.
func (m GPUStackMove) Writes() bool { return len(m.Labels)+len(m.Annotations) > 0 }

// Guarded tells whether the move may take a GPU from a pod: a write of
// opengpuaas.io/gpu-stack or nvidia.com/mig.config, or the device plugin on.
// Only a fresh look at the node allows it.
func (m GPUStackMove) Guarded() bool {
	_, stack := m.Labels[v1alpha1.LabelGPUStack]
	_, mig := m.Labels[v1alpha1.LabelMIGConfig]
	plugin := m.Labels[v1alpha1.LabelDevicePlugin]
	return stack || mig || plugin != nil && *plugin == "true"
}

// Marked tells whether the switch has touched the node: its label or its
// saved layout. Only such a node is switched back.
func Marked(n GPUStackNode) bool {
	_, saved := n.Annotations[v1alpha1.AnnotationSavedMIGConfig]
	return n.Labels[v1alpha1.LabelGPUStack] == v1alpha1.GPUStackWhole || saved
}

const (
	bothServe     = "the device plugin and the DRA kubelet plugin both serve this node's GPUs (double allocation possible): "
	problemClaims = "a ResourceClaim is still allocated on a device of this node; the switch waits until it is released"
	problemBoth   = bothServe + "the switch turns the device plugin off and waits until the DRA plugin's pod and slices are gone; " +
		"check the node affinity of the DRA driver's kubelet plugin DaemonSet (docs/install.md)"
	// problemUnclear, with the number of claims.
	problemUnclear = "%d ResourceClaims hold a GPU and their allocation does not clearly say on which node; the switch waits until they are released"
	// problemUnknown: the label is not of this controller run, or its
	// knowledge ended (another plugin, the node turned round).
	problemUnknown = "OpenGPUaaS does not know which DRA plugin this node had (the controller restarted, the label " +
		"opengpuaas.io/gpu-stack was set by hand, the plugin was replaced, or the node had not finished coming back): nothing more is written; " +
		"bring the node back to OpenGPUaaS, then take it out again"
	// problemRecovery, with the number of claims and what is known of MIG.
	problemRecovery = "%d ResourceClaims are allocated on this node and %s. End their reservations or delete their pods. " +
		"If a pod stays Terminating, the switch cannot go on safely: see the guide."
	// problemBothBack is problemBoth on the way back.
	problemBothBack = bothServe + "the switch turns the device plugin off; pods that already have a GPU keep it until they end; " +
		"check the node affinity of the DRA driver's kubelet plugin DaemonSet (docs/install.md)"
	// noteGPUPods, with the number of pods.
	noteGPUPods = "MIG stays as it is until no pod on the node uses a device-plugin GPU " +
		"(nvidia.com/gpu, nvidia.com/gpu.shared or nvidia.com/mig-*; %d now)"
	noteNoPlugin = "the switch waits until it finds the DRA driver's kubelet plugin on the node: one DaemonSet's pod for each driver that publishes GPUs there"
	problemMIG   = "MIG Manager failed to apply nvidia.com/mig.config (nvidia.com/mig.config.state=failed); " +
		"read the MIG Manager pod's log on this node"
	problemMIGDevices = "the device plugin advertises MIG devices (nvidia.com/mig-*) on this node although nvidia.com/mig.config=all-disabled: " +
		"MIG is still on; check MIG Manager on the node"
	problemMIGSingle = "the node's GPUs are MIG devices (nvidia.com/mig.strategy=single and a -MIG- nvidia.com/gpu.product) although nvidia.com/mig.config=all-disabled: " +
		"MIG is still on, or GPU Feature Discovery has not relabelled the node yet; check MIG Manager on the node (docs/install.md asks for the mixed MIG strategy)"
)

// migSingleStrategy tells whether the node's labels show MIG devices under
// the single MIG strategy, where the device plugin advertises them as
// nvidia.com/gpu: GPU Feature Discovery then names the product
// <card>-MIG-<profile> (code review M-1 of the F13 fixes: fail toward waiting).
func migSingleStrategy(l map[string]string) bool {
	return l["nvidia.com/mig.strategy"] == "single" && strings.Contains(l["nvidia.com/gpu.product"], "-MIG-")
}

// GPUStackOut is the next step of a node outside OpenGPUaaS with no
// reservation left towards whole cards: DRA plugin off (label), wait until
// its pod and slices have been away for the settle time, the layout saved and
// MIG off, wait for MIG Manager, device plugin on, wait until the node
// advertises whole GPUs and no MIG device. A guarded write (Guarded) needs
// the plugin identified by this controller run, no claim that is or may be on
// the node, and the plugin's DaemonSet known to keep it off (PluginProblem).
// The device plugin off needs none of it: it takes nothing from a claim, and
// the two plugins must never serve one node.
func GPUStackOut(n GPUStackNode) GPUStackMove {
	m := gpuStackOut(n)
	marked := n.Labels[v1alpha1.LabelGPUStack] == v1alpha1.GPUStackWhole
	switch {
	case m.Problem != "":
	case !n.Identified && !Marked(n):
		return GPUStackMove{Step: m.Step, Wait: true, Note: noteNoPlugin}
	case !n.Identified && (m.Guarded() || n.Labels[v1alpha1.LabelDevicePlugin] != "true"):
		// Said at once, also while MIG Manager works: a write is still to come.
		return GPUStackMove{Step: m.Step, Wait: true, Problem: problemUnknown}
	case !m.Guarded():
	case marked && !n.Settled:
		return GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOff, Wait: true}
	case n.GPUPods > 0 && m.Labels[v1alpha1.LabelMIGConfig] != nil:
		return GPUStackMove{Step: m.Step, Wait: true, Note: fmt.Sprintf(noteGPUPods, n.GPUPods)}
	case n.Claims > 0:
		return GPUStackMove{Step: m.Step, Wait: true, Problem: problemClaims}
	case n.UnclearClaims > 0:
		return GPUStackMove{Step: m.Step, Wait: true, Problem: fmt.Sprintf(problemUnclear, n.UnclearClaims)}
	case n.PluginProblem != "" || n.PluginNote != "":
		return GPUStackMove{Step: m.Step, Wait: true, Problem: n.PluginProblem, Note: n.PluginNote}
	}
	return m
}

func gpuStackOut(n GPUStackNode) GPUStackMove {
	l := n.Labels
	_, hasSaved := n.Annotations[v1alpha1.AnnotationSavedMIGConfig]
	switch {
	case l[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole:
		return GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOff, Labels: set(v1alpha1.LabelGPUStack, v1alpha1.GPUStackWhole)}
	case n.Slices || n.PluginPod:
		// Both seen (the DRA plugin stayed or came back): fail toward one
		// stack, the device plugin off (code review M1 of part 3).
		both := l[v1alpha1.LabelDevicePlugin] == "true" || n.DevicePluginGPUs
		if both && l[v1alpha1.LabelDevicePlugin] != "false" {
			return GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOff, Labels: set(v1alpha1.LabelDevicePlugin, "false"), Problem: problemBoth}
		}
		m := GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOff, Wait: true}
		if both {
			m.Problem = problemBoth
		}
		return m
	case !hasSaved:
		// One write: the saved layout is never the all-disabled it sets.
		return GPUStackMove{Step: v1alpha1.GPUStackMIGOff,
			Labels:      set(v1alpha1.LabelMIGConfig, v1alpha1.MIGConfigAllDisabled),
			Annotations: set(v1alpha1.AnnotationSavedMIGConfig, l[v1alpha1.LabelMIGConfig])}
	case l[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled:
		return GPUStackMove{Step: v1alpha1.GPUStackMIGOff, Labels: set(v1alpha1.LabelMIGConfig, v1alpha1.MIGConfigAllDisabled)}
	case l[v1alpha1.LabelMIGConfigState] == v1alpha1.MIGConfigStateFailed:
		return GPUStackMove{Step: v1alpha1.GPUStackMIGOff, Wait: true, Problem: problemMIG}
	case l[v1alpha1.LabelMIGConfigState] != v1alpha1.MIGConfigStateSuccess || n.StaleMIGState:
		return GPUStackMove{Step: v1alpha1.GPUStackMIGOff, Wait: true}
	case l[v1alpha1.LabelDevicePlugin] != "true":
		// Here the label is whole and the DRA plugin is gone.
		return GPUStackMove{Step: v1alpha1.GPUStackDevicePluginOn, Labels: set(v1alpha1.LabelDevicePlugin, "true")}
	case n.MIGDevices:
		// Whole cards only with evidence (code review H1 of part 3).
		return GPUStackMove{Step: v1alpha1.GPUStackDevicePluginOn, Wait: true, Problem: problemMIGDevices}
	case migSingleStrategy(l):
		return GPUStackMove{Step: v1alpha1.GPUStackDevicePluginOn, Wait: true, Problem: problemMIGSingle}
	case !n.DevicePluginGPUs:
		return GPUStackMove{Step: v1alpha1.GPUStackDevicePluginOn, Wait: true}
	}
	return GPUStackMove{Step: v1alpha1.GPUStackWholeCards}
}

// GPUStackBack is the next step of a node back to managed with no pod
// using a device-plugin GPU, whose switch left marks (Marked): device plugin off,
// wait until the node advertises no GPU, the saved layout back, wait for MIG
// Manager, DRA plugin back (label removed), wait for its slices, annotation
// removed. Step "" with no write: nothing is left. The DRA plugin comes
// back only once the device plugin is off and the node advertises no GPU. A
// claim holds the MIG restore and the DRA plugin's return, whatever its pod's
// state, unless MIG is known not to have changed: then the returning plugin
// can still release it.
func GPUStackBack(n GPUStackNode) GPUStackMove {
	m := gpuStackBack(n)
	_, hasSaved := n.Annotations[v1alpha1.AnnotationSavedMIGConfig]
	switch {
	case !m.Guarded() || n.Untouched && !hasSaved:
	case n.Claims > 0:
		mig := "it is not known whether MIG was changed"
		if hasSaved {
			mig = "MIG was changed"
		}
		return GPUStackMove{Step: m.Step, Wait: true, Problem: fmt.Sprintf(problemRecovery, n.Claims, mig)}
	case n.UnclearClaims > 0:
		return GPUStackMove{Step: m.Step, Wait: true, Problem: fmt.Sprintf(problemUnclear, n.UnclearClaims)}
	}
	return m
}

func gpuStackBack(n GPUStackNode) GPUStackMove {
	l := n.Labels
	saved, hasSaved := n.Annotations[v1alpha1.AnnotationSavedMIGConfig]
	current, hasCurrent := l[v1alpha1.LabelMIGConfig]
	// The DRA plugin came back before its turn.
	early := l[v1alpha1.LabelGPUStack] == v1alpha1.GPUStackWhole && (n.PluginPod || n.Slices)
	switch {
	case early && l[v1alpha1.LabelDevicePlugin] != "false" && (l[v1alpha1.LabelDevicePlugin] == "true" || n.DevicePluginGPUs):
		return GPUStackMove{Step: v1alpha1.GPUStackDevicePluginOff, Labels: set(v1alpha1.LabelDevicePlugin, "false"), Problem: problemBothBack}
	case early && n.DevicePluginGPUs:
		return GPUStackMove{Step: v1alpha1.GPUStackDevicePluginOff, Wait: true, Problem: problemBothBack}
	case l[v1alpha1.LabelDevicePlugin] != "false":
		return GPUStackMove{Step: v1alpha1.GPUStackDevicePluginOff, Labels: set(v1alpha1.LabelDevicePlugin, "false")}
	case n.DevicePluginGPUs:
		return GPUStackMove{Step: v1alpha1.GPUStackDevicePluginOff, Wait: true}
	case hasSaved && saved == "" && hasCurrent:
		return GPUStackMove{Step: v1alpha1.GPUStackMIGRestore, Labels: map[string]*string{v1alpha1.LabelMIGConfig: nil}}
	case hasSaved && saved != "" && current != saved:
		return GPUStackMove{Step: v1alpha1.GPUStackMIGRestore, Labels: set(v1alpha1.LabelMIGConfig, saved)}
	case hasSaved && saved != "" && l[v1alpha1.LabelMIGConfigState] == v1alpha1.MIGConfigStateFailed:
		return GPUStackMove{Step: v1alpha1.GPUStackMIGRestore, Wait: true, Problem: problemMIG}
	case hasSaved && saved != "" && (l[v1alpha1.LabelMIGConfigState] != v1alpha1.MIGConfigStateSuccess || n.StaleMIGState):
		return GPUStackMove{Step: v1alpha1.GPUStackMIGRestore, Wait: true}
	case l[v1alpha1.LabelGPUStack] == v1alpha1.GPUStackWhole:
		// Here the device plugin is off and the node advertises no GPU.
		return GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOn, Labels: map[string]*string{v1alpha1.LabelGPUStack: nil}}
	case hasSaved && (!n.Slices || n.Published == inventory.ModeUnknown):
		return GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOn, Wait: true}
	case hasSaved && !layoutPublished(saved, n.Published):
		// A stale success (after a restart) or a layout MIG Manager did not
		// restore: the saved layout stays on the node, and the entry says so.
		return GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOn, Wait: true, Problem: fmt.Sprintf(problemLayout, saved, published(n.Published))}
	case hasSaved:
		return GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOn, Annotations: map[string]*string{v1alpha1.AnnotationSavedMIGConfig: nil}}
	}
	return GPUStackMove{}
}

// problemLayout: the saved layout, then what the node publishes.
const problemLayout = "the node publishes %[2]s while its saved layout is nvidia.com/mig.config=%[1]s: MIG Manager has not restored it; " +
	"the switch keeps the saved layout (opengpuaas.io/saved-mig-config) and waits; check MIG Manager on the node"

// layoutPublished tells whether the devices published (mode) are of the
// saved layout: all-disabled is whole GPUs, another layout MIG devices, an
// empty one (no layout was set) anything. Dynamic MIG fits both: its
// devices are made on demand. shortcut: the kind of devices only, not their
// profiles (a layout's profiles are MIG Manager's configuration, not read).
func layoutPublished(saved string, mode inventory.Mode) bool {
	switch {
	case saved == "" || mode == inventory.ModeDynamic:
		return true
	case saved == v1alpha1.MIGConfigAllDisabled:
		return mode == inventory.ModeNone
	}
	return mode == inventory.ModeStatic || mode == inventory.ModeMixed
}

// published says what kind of devices a mode is, in words.
func published(mode inventory.Mode) string {
	if mode == inventory.ModeNone {
		return "whole GPUs only"
	}
	return "MIG devices"
}

func set(k, v string) map[string]*string { return map[string]*string{k: &v} }
