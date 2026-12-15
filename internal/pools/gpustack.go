package pools

import (
	"fmt"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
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
	// Slices: a ResourceSlice of a pool's driver names the node.
	Slices bool
	// Claims: a ResourceClaim is allocated on a device of the node.
	Claims bool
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
}

// Writes tells whether the move writes the node.
func (m GPUStackMove) Writes() bool { return len(m.Labels)+len(m.Annotations) > 0 }

// Marked tells whether the switch has touched the node: its label or its
// saved layout. Only such a node is switched back.
func Marked(n GPUStackNode) bool {
	_, saved := n.Annotations[v1alpha1.AnnotationSavedMIGConfig]
	return n.Labels[v1alpha1.LabelGPUStack] == v1alpha1.GPUStackWhole || saved
}

const (
	problemClaims = "a ResourceClaim is still allocated on a device of this node; the switch waits until it is released"
	problemBoth   = "the device plugin and the DRA kubelet plugin both serve this node's GPUs (double allocation possible); " +
		"the switch only turns the DRA plugin off"
	problemMIG = "MIG Manager failed to apply nvidia.com/mig.config (nvidia.com/mig.config.state=failed); " +
		"read the MIG Manager pod's log on this node"
)

// GPUStackOut is the next step of a node outside OpenGPUaaS with no
// reservation left towards whole cards: DRA plugin off (label), wait until
// no slice names the node, the layout saved and MIG off, wait for MIG
// Manager, device plugin on, wait until the node advertises GPUs. It never
// writes while a claim is allocated on the node, and turns the device
// plugin on only once no slice names it (the two must never serve one node).
func GPUStackOut(n GPUStackNode) GPUStackMove {
	m := gpuStackOut(n)
	if n.Claims && m.Writes() {
		return GPUStackMove{Step: m.Step, Wait: true, Problem: problemClaims}
	}
	return m
}

func gpuStackOut(n GPUStackNode) GPUStackMove {
	l := n.Labels
	_, hasSaved := n.Annotations[v1alpha1.AnnotationSavedMIGConfig]
	switch {
	case l[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole:
		return GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOff, Labels: set(v1alpha1.LabelGPUStack, v1alpha1.GPUStackWhole)}
	case n.Slices:
		m := GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOff, Wait: true}
		if l[v1alpha1.LabelDevicePlugin] == "true" || n.DevicePluginGPUs {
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
		// Here the label is whole and no slice names the node.
		return GPUStackMove{Step: v1alpha1.GPUStackDevicePluginOn, Labels: set(v1alpha1.LabelDevicePlugin, "true")}
	case !n.DevicePluginGPUs:
		return GPUStackMove{Step: v1alpha1.GPUStackDevicePluginOn, Wait: true}
	}
	return GPUStackMove{Step: v1alpha1.GPUStackWholeCards}
}

// GPUStackBack is the next step of a node back to managed with no pod
// using nvidia.com/gpu, whose switch left marks (Marked): device plugin off,
// wait until the node advertises no GPU, the saved layout back, wait for MIG
// Manager, DRA plugin back (label removed), wait for its slices, annotation
// removed. Step "" with no write: nothing is left. The DRA plugin comes
// back only once the device plugin is off and the node advertises no GPU.
func GPUStackBack(n GPUStackNode) GPUStackMove {
	l := n.Labels
	saved, hasSaved := n.Annotations[v1alpha1.AnnotationSavedMIGConfig]
	current, hasCurrent := l[v1alpha1.LabelMIGConfig]
	switch {
	case l[v1alpha1.LabelDevicePlugin] == "true":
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
	case hasSaved && !n.Slices:
		return GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOn, Wait: true}
	case hasSaved:
		return GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOn, Annotations: map[string]*string{v1alpha1.AnnotationSavedMIGConfig: nil}}
	}
	return GPUStackMove{}
}

func set(k, v string) map[string]*string { return map[string]*string{k: &v} }
