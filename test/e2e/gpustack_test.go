//go:build e2e && !dynamic

// The GPU stack switch of a node outside OpenGPUaaS (F13 part 3, decision
// 90) on the simulated driver's static base. The simulated driver's kubelet
// plugin has no node affinity on opengpuaas.io/gpu-stack, so its slices stay
// published: the switch takes its first step and must then wait, writing no
// MIG or device-plugin label; once the node is back, the switch removes its
// label. The scenario restores the node's labels when it ends (after a
// killed run: oc label node <node> opengpuaas.io/managed- opengpuaas.io/gpu-stack-,
// and the switchGPUStack key of the policy parameters back to "false").

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// stackKeys are the node labels the switch writes, with the managed label.
var stackKeys = []string{v1alpha1.LabelManaged, v1alpha1.LabelGPUStack, v1alpha1.LabelMIGConfig, v1alpha1.LabelDevicePlugin}

// patchStackNode sends a merge patch of the node's labels and annotations;
// a nil value removes the key, a nil map leaves that part alone (a null
// there would remove every label or annotation of the node).
func patchStackNode(ctx context.Context, node string, labels, annotations map[string]any) error {
	meta := map[string]any{}
	if labels != nil {
		meta["labels"] = labels
	}
	if annotations != nil {
		meta["annotations"] = annotations
	}
	body, err := json.Marshal(map[string]any{"metadata": meta})
	if err != nil {
		return err
	}
	return k8sClient.Patch(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}, client.RawPatch(types.MergePatchType, body))
}

// poolBStackEntry is the node's entry in pool b's status.unmanagedNodes.
func poolBStackEntry(ctx context.Context, node string) (*v1alpha1.UnmanagedNodeStatus, error) {
	var gp v1alpha1.GPUPool
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: secondPool}, &gp); err != nil {
		return nil, err
	}
	for i := range gp.Status.UnmanagedNodes {
		if gp.Status.UnmanagedNodes[i].Node == node {
			return &gp.Status.UnmanagedNodes[i], nil
		}
	}
	return nil, nil
}

// TestGPUStackSwitchSimulated: with switchGPUStack on, the first node of
// pool b labelled opengpuaas.io/managed=false gets opengpuaas.io/gpu-stack=whole
// (the DRA plugin's affinity would take it off), and pool b's status shows
// the step DRAPluginOff. While the simulated driver keeps publishing its
// slices there, MIG and the device plugin are never touched: no
// nvidia.com/mig.config, no nvidia.com/gpu.deploy.device-plugin, no saved
// layout. Back to managed, the label goes and the node leaves the list.
func TestGPUStackSwitchSimulated(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	sl, err := poolBSlices(opContext(t))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range sl {
		if s.Spec.NodeName != nil && !slices.Contains(names, *s.Spec.NodeName) {
			names = append(names, *s.Spec.NodeName)
		}
	}
	if len(names) == 0 {
		t.Fatalf("no slice of %s names a node", secondPool)
	}
	slices.Sort(names)
	node := names[0]
	var obj corev1.Node
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: node}, &obj); err != nil {
		t.Fatal(err)
	}
	// What the node had, restored last (registered first): the label never
	// outlives the test.
	restore := map[string]any{}
	for _, k := range stackKeys {
		if v, ok := obj.Labels[k]; ok {
			restore[k] = v
		} else {
			restore[k] = nil
		}
	}
	var savedBefore any
	if v, ok := obj.Annotations[v1alpha1.AnnotationSavedMIGConfig]; ok {
		savedBefore = v
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := patchStackNode(ctx, node, restore, map[string]any{v1alpha1.AnnotationSavedMIGConfig: savedBefore}); err != nil {
			t.Errorf("restore the labels of node %s: %v; remove opengpuaas.io/managed and opengpuaas.io/gpu-stack by hand", node, err)
		}
	})
	setParam(t, "switchGPUStack", "true")
	if err := patchStackNode(opContext(t), node, map[string]any{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse}, nil); err != nil {
		t.Fatalf("label node %s: %v", node, err)
	}

	poll(t, 3*time.Minute, "the switch's first step on node "+node, func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
			return false, err.Error()
		}
		e, err := poolBStackEntry(ctx, node)
		if err != nil {
			return false, err.Error()
		}
		return obj.Labels[v1alpha1.LabelGPUStack] == v1alpha1.GPUStackWhole && e != nil && e.GPUStack == v1alpha1.GPUStackDRAPluginOff,
			fmt.Sprintf("label %q, entry %+v", obj.Labels[v1alpha1.LabelGPUStack], e)
	})
	// Several of the switch's 15-second polls: the slices stay, so nothing more.
	deadline := time.Now().Add(50 * time.Second)
	for time.Now().Before(deadline) {
		if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: node}, &obj); err != nil {
			t.Fatal(err)
		}
		_, saved := obj.Annotations[v1alpha1.AnnotationSavedMIGConfig]
		if obj.Labels[v1alpha1.LabelMIGConfig] != stringOr(restore[v1alpha1.LabelMIGConfig]) ||
			obj.Labels[v1alpha1.LabelDevicePlugin] != stringOr(restore[v1alpha1.LabelDevicePlugin]) || saved != (savedBefore != nil) {
			t.Fatalf("MIG or the device plugin touched while the simulated driver's slices are published: labels %v, annotations %v",
				obj.Labels, obj.Annotations)
		}
		time.Sleep(5 * time.Second)
	}
	if sl, err := poolBSlices(opContext(t)); err != nil || !slices.ContainsFunc(sl, func(s resourcev1.ResourceSlice) bool { return s.Spec.NodeName != nil && *s.Spec.NodeName == node }) {
		t.Fatalf("the simulated driver's slices of node %s are gone (%v): the scenario no longer proves the wait", node, err)
	}

	// Back to managed: the switch removes its label and the node leaves the list.
	if err := patchStackNode(opContext(t), node, map[string]any{v1alpha1.LabelManaged: nil}, nil); err != nil {
		t.Fatalf("remove the label of node %s: %v", node, err)
	}
	poll(t, 3*time.Minute, "node "+node+" back without the switch's label", func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
			return false, err.Error()
		}
		e, err := poolBStackEntry(ctx, node)
		if err != nil {
			return false, err.Error()
		}
		_, labelled := obj.Labels[v1alpha1.LabelGPUStack]
		return !labelled && e == nil, fmt.Sprintf("labels %v, entry %+v", obj.Labels, e)
	})
}

// stringOr is v as a string, "" for nil.
func stringOr(v any) string {
	s, _ := v.(string)
	return s
}
