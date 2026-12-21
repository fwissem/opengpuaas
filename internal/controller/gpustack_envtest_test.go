package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// patchNodeAs sends a merge patch of the node's metadata labels (and
// annotations) as c; a nil value removes the key.
func patchNodeAs(ctx context.Context, c client.Client, node string, labels, annotations map[string]any, opts ...client.PatchOption) error {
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
	return c.Patch(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}, client.RawPatch(types.MergePatchType, body), opts...)
}

// setNodeGPUs plays the device plugin: the node's allocatable nvidia.com/gpu
// (0 removes it).
func setNodeGPUs(t *testing.T, node string, n int) {
	t.Helper()
	var v any
	if n > 0 {
		v = fmt.Sprint(n)
	}
	body, _ := json.Marshal(map[string]any{"status": map[string]any{"allocatable": map[string]any{"nvidia.com/gpu": v}}})
	if err := adminClient.Status().Patch(testCtx(t), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}},
		client.RawPatch(types.MergePatchType, body)); err != nil {
		t.Fatalf("set the GPUs of node %s: %v", node, err)
	}
}

// migManager plays MIG Manager: the state leaves success for a few of the
// switch's polls (the suite's gpuStackPoll), then comes back.
func migManager(t *testing.T, node string) {
	t.Helper()
	for _, s := range []string{"pending", v1alpha1.MIGConfigStateSuccess} {
		if err := patchNodeAs(testCtx(t), adminClient, node, map[string]any{v1alpha1.LabelMIGConfigState: s}, nil); err != nil {
			t.Fatalf("set the MIG state of node %s: %v", node, err)
		}
		if s == "pending" {
			time.Sleep(3 * gpuStackPoll)
		}
	}
}

// waitNode waits until the node satisfies ok.
func waitNode(t *testing.T, node, what string, ok func(*corev1.Node) bool) *corev1.Node {
	t.Helper()
	var got corev1.Node
	eventually(t, waitTimeout, what, func(ctx context.Context) (bool, string) {
		if err := adminClient.Get(ctx, client.ObjectKey{Name: node}, &got); err != nil {
			return false, err.Error()
		}
		return ok(&got), fmt.Sprintf("labels %v, annotations %v", got.Labels, got.Annotations)
	})
	return &got
}

// stackEntry is the node's entry in pool b's status.unmanagedNodes.
func stackEntry(gp *v1alpha1.GPUPool, node string) *v1alpha1.UnmanagedNodeStatus {
	for i := range gp.Status.UnmanagedNodes {
		if gp.Status.UnmanagedNodes[i].Node == node {
			return &gp.Status.UnmanagedNodes[i]
		}
	}
	return nil
}

// TestGPUStackSwitch (F13 part 3, decision 90): a node of pool b labelled
// opengpuaas.io/managed=false with no reservation is switched to whole cards
// only while the setting switchGPUStack is on, step by step as the test
// plays the DRA plugin, MIG Manager and the device plugin, and back once the
// label is removed. A claim allocated on the node holds the first step;
// MIG and the device plugin wait while a slice names the node; a restart of
// the controller resumes from the labels; the controller writes as its
// ServiceAccount, through gpu-stack-node-writes.
func TestGPUStackSwitch(t *testing.T) {
	// The whole walk takes longer than testCtx's 30 seconds.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	node := createNode(t, "pool-b-stack-"+randomSuffix(t), map[string]string{
		v1alpha1.LabelMIGConfig: "all-3g.40gb", v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
		v1alpha1.LabelDevicePlugin: "false"}).Name
	before := waitGPUPool(t, testPoolB, "pool b's GPUPool", func(*v1alpha1.GPUPool) bool { return true }).Status.Cards
	var nodeSlices []*resourcev1.ResourceSlice
	publish := func() {
		nodeSlices = nil
		for _, s := range twoCardSlices(testDriverB, testModelB, "GPU-B-S0", "GPU-B-S1") {
			s.Name += "-" + node
			s.Spec.Pool.Name, s.Spec.NodeName = node, ptr.To(node)
			if err := adminClient.Create(ctx, s); err != nil {
				t.Fatalf("create slice %s: %v", s.Name, err)
			}
			nodeSlices = append(nodeSlices, s)
		}
	}
	unpublish := func() {
		for _, s := range nodeSlices {
			if err := client.IgnoreNotFound(adminClient.Delete(context.WithoutCancel(ctx), s)); err != nil {
				t.Errorf("delete slice %s: %v", s.Name, err)
			}
		}
	}
	publish()
	t.Cleanup(unpublish)
	waitGPUPool(t, testPoolB, "the node's two cards published", func(gp *v1alpha1.GPUPool) bool { return gp.Status.Cards == before+2 })

	// Switch off (the default): the phase is published, nothing is written.
	setManaged(t, node, v1alpha1.LabelManagedFalse)
	waitGPUPool(t, testPoolB, "the node published Unmanaged", func(gp *v1alpha1.GPUPool) bool {
		e := stackEntry(gp, node)
		return e != nil && e.Phase == v1alpha1.NodePhaseUnmanaged
	})
	gp := settledGPUPool(t, testPoolB)
	if e := stackEntry(gp, node); e.GPUStack != "" || e.GPUStackMessage != "" {
		t.Errorf("switch off: entry %+v", *e)
	}
	var obj corev1.Node
	if err := adminClient.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
		t.Fatal(err)
	}
	if _, ok := obj.Labels[v1alpha1.LabelGPUStack]; ok {
		t.Errorf("switch off: the node got the label %s", v1alpha1.LabelGPUStack)
	}

	// A claim of pool b's driver allocated on the node, with no reservation:
	// the node is not switched (the switch holds it, or the phase already
	// says Draining).
	ns := newNamespaceWithoutPools(t, false)
	held := otherClassClaim(ns, "held")
	if err := adminClient.Create(ctx, held); err != nil {
		t.Fatal(err)
	}
	held.Status.Allocation = onNode(held, testDriverB, node, "gpu-b-0")
	if err := adminClient.Status().Update(ctx, held); err != nil {
		t.Fatalf("allocate the claim on the node: %v", err)
	}
	setParamKey(t, pools.ParamSwitchGPUStack, "true")
	waitGPUPool(t, testPoolB, "the claim holds the first step", func(gp *v1alpha1.GPUPool) bool {
		e := stackEntry(gp, node)
		return e != nil && (e.GPUStack == v1alpha1.GPUStackDRAPluginOff && strings.Contains(e.GPUStackMessage, "allocated") ||
			e.Phase == v1alpha1.NodePhaseDraining && e.GPUStack == "")
	})
	if err := adminClient.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
		t.Fatal(err)
	}
	if _, ok := obj.Labels[v1alpha1.LabelGPUStack]; ok {
		t.Errorf("a claim is allocated on the node, yet it got the label %s", v1alpha1.LabelGPUStack)
	}
	if err := adminClient.Delete(ctx, held); err != nil {
		t.Fatal(err)
	}

	// 1. DRA plugin off; MIG waits while the slices are there.
	waitNode(t, node, "the DRA plugin taken off", func(n *corev1.Node) bool { return n.Labels[v1alpha1.LabelGPUStack] == v1alpha1.GPUStackWhole })
	waitGPUPool(t, testPoolB, "waiting for the slices to go", func(gp *v1alpha1.GPUPool) bool {
		e := stackEntry(gp, node)
		return e != nil && e.GPUStack == v1alpha1.GPUStackDRAPluginOff && e.GPUStackMessage == ""
	})
	if err := adminClient.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
		t.Fatal(err)
	}
	if obj.Labels[v1alpha1.LabelMIGConfig] != "all-3g.40gb" || obj.Labels[v1alpha1.LabelDevicePlugin] != "false" {
		t.Errorf("MIG or the device plugin changed while a slice names the node: %v", obj.Labels)
	}

	// 2. The plugin leaves: the layout is saved, MIG off.
	unpublish()
	waitNode(t, node, "the layout saved and MIG off", func(n *corev1.Node) bool {
		return n.Labels[v1alpha1.LabelMIGConfig] == v1alpha1.MIGConfigAllDisabled &&
			n.Annotations[v1alpha1.AnnotationSavedMIGConfig] == "all-3g.40gb"
	})
	// The old success is not taken: still no device plugin.
	waitGPUPool(t, testPoolB, "waiting for MIG Manager", func(gp *v1alpha1.GPUPool) bool {
		e := stackEntry(gp, node)
		return e != nil && e.GPUStack == v1alpha1.GPUStackMIGOff
	})
	if err := adminClient.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
		t.Fatal(err)
	}
	if obj.Labels[v1alpha1.LabelDevicePlugin] != "false" {
		t.Errorf("the device plugin turned on before MIG Manager answered: %v", obj.Labels)
	}

	// A restart resumes from the labels.
	restartManager(t)
	migManager(t, node)
	waitNode(t, node, "the device plugin on", func(n *corev1.Node) bool { return n.Labels[v1alpha1.LabelDevicePlugin] == "true" })
	setNodeGPUs(t, node, 2)
	waitGPUPool(t, testPoolB, "whole cards", func(gp *v1alpha1.GPUPool) bool {
		e := stackEntry(gp, node)
		return e != nil && e.Phase == v1alpha1.NodePhaseUnmanaged && e.GPUStack == v1alpha1.GPUStackWholeCards
	})

	// Back while two pods use nvidia.com/gpu on the node (D2, code review M3
	// of part 3): nothing is written, the entry says what the switch waits
	// for. The second pod's finalizer keeps it terminating once deleted.
	const holdFinalizer = "opengpuaas.io/test-hold"
	var gpuPods []*corev1.Pod
	for _, name := range []string{"whole-gpu", "whole-gpu-2"} {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "c", Image: testImage,
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}}}}}}
		if name == "whole-gpu-2" {
			pod.Finalizers = []string{holdFinalizer}
		}
		gpuPods = append(gpuPods, createPod(t, pod))
	}
	deleteGPUPod := func(pod *corev1.Pod) error {
		// On a node with no kubelet, only a deletion without grace ends it.
		return client.IgnoreNotFound(adminClient.Delete(context.WithoutCancel(ctx), pod, client.GracePeriodSeconds(0)))
	}
	t.Cleanup(func() {
		for _, pod := range gpuPods {
			drop := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))
			if err := client.IgnoreNotFound(adminClient.Patch(context.WithoutCancel(ctx), pod, drop)); err != nil {
				t.Errorf("remove the finalizer of pod %s: %v", pod.Name, err)
			}
			if err := deleteGPUPod(pod); err != nil {
				t.Errorf("delete pod %s: %v", pod.Name, err)
			}
		}
	})
	setManaged(t, node, "")
	waitGPUPool(t, testPoolB, "Returning, the switch back waiting for the pods", func(gp *v1alpha1.GPUPool) bool {
		e := stackEntry(gp, node)
		return e != nil && e.Phase == v1alpha1.NodePhaseReturning && e.GPUPods == 2 &&
			e.GPUStack == v1alpha1.GPUStackDevicePluginOff && strings.Contains(e.GPUStackMessage, "uses a device-plugin GPU")
	})
	for range 3 {
		testReconciler.sizesPublisher.Notify()
		time.Sleep(gpuStackPoll)
	}
	// The last Notify's pass runs within a debounce: wait it out, so that it
	// cannot publish the pod's end below.
	time.Sleep(2 * sizesDebounce)
	if err := adminClient.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
		t.Fatal(err)
	}
	if obj.Labels[v1alpha1.LabelDevicePlugin] != "true" || obj.Labels[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		t.Errorf("the switch back wrote while a pod uses nvidia.com/gpu: %v", obj.Labels)
	}
	// One pod gone, the other terminating (not terminal): the switch still
	// holds the node. Pods are not watched: the switch's re-check while it
	// holds the node (gpuStackPoll, E78) publishes each change, with no Notify
	// here (the outside review of step 15, case 2).
	for _, pod := range gpuPods {
		if err := deleteGPUPod(pod); err != nil {
			t.Fatalf("delete pod %s: %v", pod.Name, err)
		}
	}
	waitGPUPool(t, testPoolB, "one pod left, terminating, holds the switch back", func(gp *v1alpha1.GPUPool) bool {
		e := stackEntry(gp, node)
		return e != nil && e.Phase == v1alpha1.NodePhaseReturning && e.GPUPods == 1 &&
			e.GPUStack == v1alpha1.GPUStackDevicePluginOff && strings.Contains(e.GPUStackMessage, "; 1 now)")
	})
	time.Sleep(3 * gpuStackPoll)
	if err := adminClient.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
		t.Fatal(err)
	}
	if obj.Labels[v1alpha1.LabelDevicePlugin] != "true" {
		t.Errorf("the switch back wrote while a terminating pod uses nvidia.com/gpu: %v", obj.Labels)
	}
	// The last pod reaches a terminal phase, still terminating.
	last := gpuPods[1]
	if err := adminClient.Get(ctx, client.ObjectKeyFromObject(last), last); err != nil {
		t.Fatal(err)
	}
	if last.DeletionTimestamp.IsZero() {
		t.Fatalf("pod %s is not terminating", last.Name)
	}
	last.Status.Phase = corev1.PodSucceeded
	if err := adminClient.Status().Update(ctx, last); err != nil {
		t.Fatalf("pod %s succeeded: %v", last.Name, err)
	}

	// Back: device plugin off, the layout restored, the DRA plugin back.
	waitNode(t, node, "the device plugin off", func(n *corev1.Node) bool { return n.Labels[v1alpha1.LabelDevicePlugin] == "false" })
	waitGPUPool(t, testPoolB, "Returning while the node advertises GPUs", func(gp *v1alpha1.GPUPool) bool {
		e := stackEntry(gp, node)
		return e != nil && e.Phase == v1alpha1.NodePhaseReturning && e.GPUStack == v1alpha1.GPUStackDevicePluginOff && e.GPUPods == 0
	})
	if err := adminClient.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
		t.Fatal(err)
	}
	if obj.Labels[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole || obj.Labels[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		t.Errorf("the DRA plugin or MIG came back while the node advertises GPUs: %v", obj.Labels)
	}
	setNodeGPUs(t, node, 0)
	waitNode(t, node, "the layout restored", func(n *corev1.Node) bool { return n.Labels[v1alpha1.LabelMIGConfig] == "all-3g.40gb" })
	migManager(t, node)
	waitNode(t, node, "the DRA plugin back", func(n *corev1.Node) bool {
		_, ok := n.Labels[v1alpha1.LabelGPUStack]
		return !ok
	})
	waitGPUPool(t, testPoolB, "waiting for the slices", func(gp *v1alpha1.GPUPool) bool {
		e := stackEntry(gp, node)
		return e != nil && e.Phase == v1alpha1.NodePhaseReturning && e.GPUStack == v1alpha1.GPUStackDRAPluginOn
	})
	publish()
	waitNode(t, node, "the saved layout removed", func(n *corev1.Node) bool {
		_, ok := n.Annotations[v1alpha1.AnnotationSavedMIGConfig]
		return !ok
	})
	// Other tests' nodes come and go in pool b: only this node's entry counts.
	waitGPUPool(t, testPoolB, "the node managed again", func(gp *v1alpha1.GPUPool) bool { return stackEntry(gp, node) == nil })
}

// TestGPUStackPatchRefusesRecreatedNode (security review L5 of part 3; owner
// note of 18 Dec 2026 01:24, item 3): a node deleted and made again under
// its name between the switch's read and its write refuses the write, at the
// API server, as the controller's ServiceAccount; the same write with the
// new node's uid goes through.
func TestGPUStackPatchRefusesRecreatedNode(t *testing.T) {
	ctx := testCtx(t)
	name := "stack-recreated-" + randomSuffix(t)
	outside := map[string]string{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse, v1alpha1.LabelMIGConfig: "all-3g.40gb"}
	old := createNode(t, name, outside)
	if err := adminClient.Delete(ctx, old); err != nil {
		t.Fatalf("delete node %s: %v", name, err)
	}
	again := createNode(t, name, outside)
	if again.UID == old.UID {
		t.Fatalf("the node made again kept its uid %s", old.UID)
	}
	p := &SizesPublisher{writer: clientAs(t, controllerIdentity)}
	move := pools.GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOff, Labels: map[string]*string{v1alpha1.LabelGPUStack: ptr.To(v1alpha1.GPUStackWhole)}}
	if err := p.patchNodeStack(ctx, old, move); err == nil {
		t.Error("a move computed for the deleted node was written to the node made again")
	}
	var got corev1.Node
	if err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Labels[v1alpha1.LabelGPUStack]; ok || got.UID != again.UID {
		t.Errorf("the node made again was changed: uid %s, labels %v", got.UID, got.Labels)
	}
	if err := p.patchNodeStack(ctx, again, move); err != nil {
		t.Errorf("the write with the node's own uid: %v", err)
	}
}
