package controller

import (
	"encoding/json"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Parts of the refusals of gpu-stack-node-writes and managed-label-protection.
const (
	stackNodeDenial       = "may write only nodes outside OpenGPUaaS or those its GPU stack switch has marked"
	stackLabelDenial      = "may change only the labels opengpuaas.io/gpu-stack, nvidia.com/mig.config and nvidia.com/gpu.deploy.device-plugin"
	stackValueDenial      = "may set opengpuaas.io/gpu-stack only to whole"
	stackAnnotationDenial = "may change only the annotation opengpuaas.io/saved-mig-config"
	stackFieldDenial      = "may change nothing of a node but the GPU stack switch's labels and annotation"
	managedNodeDenial     = "a node may not add, change or remove its label opengpuaas.io/managed"
	managedSADenial       = "a ServiceAccount may not add, change or remove the node label opengpuaas.io/managed"
	managedDeleteDenial   = "a node may not delete a Node labelled opengpuaas.io/managed"
)

// gpuOperatorIdentity is the GPU Operator's ServiceAccount, which writes its
// own nvidia.com/ labels on the GPU nodes (MIG Manager's state among them).
var gpuOperatorIdentity = rest.ImpersonationConfig{
	UserName: "system:serviceaccount:nvidia-gpu-operator:gpu-operator",
	Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:nvidia-gpu-operator", "system:masters"},
}

// TestPolicyGPUStackNodeWrites (decision 90): the controller may add, change
// and remove the switch's three labels and its annotation on a node outside
// OpenGPUaaS or one the switch marked, and nothing else; the GPU Operator's
// own writes, a kubelet's status update and an administrator's writes are
// never refused by it (E11, E20).
func TestPolicyGPUStackNodeWrites(t *testing.T) {
	ctx := testCtx(t)
	suffix := randomSuffix(t)
	common := map[string]string{"nvidia.com/gpu.present": "true", v1alpha1.LabelMIGConfig: "all-3g.40gb", v1alpha1.LabelDevicePlugin: "false"}
	with := func(extra map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range common {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	outside := createNode(t, "stack-outside-"+suffix, with(map[string]string{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse,
		v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole})).Name
	marked := createNode(t, "stack-marked-"+suffix, with(map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole})).Name
	annotated := createNode(t, "stack-annotated-"+suffix, with(nil))
	annotated.Annotations = map[string]string{v1alpha1.AnnotationSavedMIGConfig: "all-3g.40gb", "example.com/note": "a"}
	if err := adminClient.Update(ctx, annotated); err != nil {
		t.Fatal(err)
	}
	plain := createNode(t, "stack-plain-"+suffix, with(nil)).Name

	controller := clientAs(t, controllerIdentity)
	dry := client.DryRunAll
	labels := func(c client.Client, node string, l map[string]any) error {
		return patchNodeAs(ctx, c, node, l, nil, dry)
	}
	notes := func(c client.Client, node string, a map[string]any) error {
		return patchNodeAs(ctx, c, node, nil, a, dry)
	}

	// Add, change and remove of each key by the controller, on each kind of node it may write.
	for _, node := range []string{outside, marked, annotated.Name} {
		wantAllowed(t, node+": gpu-stack removed", labels(controller, node, map[string]any{v1alpha1.LabelGPUStack: nil}))
		wantAllowed(t, node+": mig.config changed", labels(controller, node, map[string]any{v1alpha1.LabelMIGConfig: "all-disabled"}))
		wantAllowed(t, node+": mig.config removed", labels(controller, node, map[string]any{v1alpha1.LabelMIGConfig: nil}))
		wantAllowed(t, node+": device plugin on", labels(controller, node, map[string]any{v1alpha1.LabelDevicePlugin: "true"}))
		wantAllowed(t, node+": device plugin label removed", labels(controller, node, map[string]any{v1alpha1.LabelDevicePlugin: nil}))
		wantAllowed(t, node+": layout saved", notes(controller, node, map[string]any{v1alpha1.AnnotationSavedMIGConfig: "all-1g.10gb"}))
		wantAllowed(t, node+": saved layout removed", notes(controller, node, map[string]any{v1alpha1.AnnotationSavedMIGConfig: nil}))
	}
	wantAllowed(t, "gpu-stack added", labels(controller, annotated.Name, map[string]any{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole}))

	wantDenied(t, "a node the switch never marked", labels(controller, plain, map[string]any{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole}), stackNodeDenial)
	wantDenied(t, "a mig.config on a node never marked", labels(controller, plain, map[string]any{v1alpha1.LabelMIGConfig: "all-disabled"}), stackNodeDenial)
	wantDenied(t, "another label added", labels(controller, outside, map[string]any{"example.com/other": "x"}), stackLabelDenial)
	wantDenied(t, "another label changed", labels(controller, outside, map[string]any{"nvidia.com/gpu.present": "false"}), stackLabelDenial)
	wantDenied(t, "another label removed", labels(controller, outside, map[string]any{"nvidia.com/gpu.present": nil}), stackLabelDenial)
	wantDenied(t, "the managed label removed", labels(controller, outside, map[string]any{v1alpha1.LabelManaged: nil}), "")
	wantDenied(t, "gpu-stack set to another value", labels(controller, outside, map[string]any{v1alpha1.LabelGPUStack: "dra"}), stackValueDenial)
	wantDenied(t, "device plugin set to another value", labels(controller, outside, map[string]any{v1alpha1.LabelDevicePlugin: "maybe"}), stackValueDenial)
	wantDenied(t, "another annotation added", notes(controller, outside, map[string]any{"example.com/note": "b"}), stackAnnotationDenial)
	wantDenied(t, "another annotation removed", notes(controller, annotated.Name, map[string]any{"example.com/note": nil}), stackAnnotationDenial)
	spec := func(c client.Client, node, body string) error {
		return c.Patch(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}, client.RawPatch(types.MergePatchType, []byte(body)), dry)
	}
	wantDenied(t, "the node cordoned", spec(controller, outside, `{"spec":{"unschedulable":true}}`), stackFieldDenial)
	wantDenied(t, "a taint", spec(controller, outside, `{"spec":{"taints":[{"key":"example.com/x","effect":"NoSchedule"}]}}`), stackFieldDenial)
	wantDenied(t, "a finalizer", spec(controller, outside, `{"metadata":{"finalizers":["example.com/x"]}}`), stackFieldDenial)

	// Not the controller: never refused by this policy (E11).
	gpuOperator := clientAs(t, gpuOperatorIdentity)
	wantAllowed(t, "the GPU Operator's own labels", labels(gpuOperator, plain, map[string]any{"nvidia.com/gpu.count": "1",
		v1alpha1.LabelMIGConfigState: "success", v1alpha1.LabelMIGConfig: "all-1g.10gb"}))
	wantAllowed(t, "the GPU Operator's labels on a node outside", labels(gpuOperator, outside, map[string]any{v1alpha1.LabelMIGConfigState: "pending"}))
	kubelet := clientAs(t, nodeIdentity)
	status, _ := json.Marshal(map[string]any{"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True",
		"reason": "KubeletReady", "lastHeartbeatTime": metav1.Now(), "lastTransitionTime": metav1.Now()}}}})
	wantAllowed(t, "a kubelet's status update", kubelet.Status().Patch(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: outside}},
		client.RawPatch(types.MergePatchType, status), dry))
	wantAllowed(t, "a kubelet's own label", labels(kubelet, outside, map[string]any{"example.com/kubelet": "x"}))
	for _, node := range []string{plain, outside} {
		wantAllowed(t, node+": an administrator's gpu-stack", labels(adminClient, node, map[string]any{v1alpha1.LabelGPUStack: "anything"}))
		wantAllowed(t, node+": an administrator's other label", labels(adminClient, node, map[string]any{"example.com/other": "x"}))
		wantAllowed(t, node+": an administrator cordons", spec(adminClient, node, `{"spec":{"unschedulable":true}}`))
	}
}

// TestPolicyManagedLabelProtection (decision 90, security review M1 of F13
// part 1): a node identity and any ServiceAccount (the controller's
// included) may not add, change or remove opengpuaas.io/managed; an
// administrator may, and writes of other labels by those identities are not
// judged (E11, E20).
func TestPolicyManagedLabelProtection(t *testing.T) {
	ctx := testCtx(t)
	suffix := randomSuffix(t)
	out := createNode(t, "managed-out-"+suffix, map[string]string{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse}).Name
	in := createNode(t, "managed-in-"+suffix, nil).Name
	dry := client.DryRunAll
	set := func(c client.Client, node string, v any) error {
		return patchNodeAs(ctx, c, node, map[string]any{v1alpha1.LabelManaged: v}, nil, dry)
	}
	kubelet := clientAs(t, nodeIdentity)
	// A node identity with no group at all (an x509 user named so).
	bareNode := clientAs(t, rest.ImpersonationConfig{UserName: "system:node:" + in, Groups: []string{"system:masters"}})
	// The group alone, under another user name.
	nodesGroup := clientAs(t, rest.ImpersonationConfig{UserName: "node-agent", Groups: []string{"system:nodes", "system:masters"}})
	for name, c := range map[string]client.Client{"kubelet": kubelet, "node user": bareNode, "nodes group": nodesGroup} {
		wantDenied(t, name+" adds", set(c, in, v1alpha1.LabelManagedFalse), managedNodeDenial)
		wantDenied(t, name+" changes", set(c, out, "true"), managedNodeDenial)
		wantDenied(t, name+" removes", set(c, out, nil), managedNodeDenial)
		wantAllowed(t, name+" writes another label", patchNodeAs(ctx, c, out, map[string]any{"example.com/kubelet": "x"}, nil, dry))
	}
	gpuOperator := clientAs(t, gpuOperatorIdentity)
	controller := clientAs(t, controllerIdentity)
	for name, c := range map[string]client.Client{"GPU Operator": gpuOperator, "controller": controller} {
		wantDenied(t, name+" adds", set(c, in, v1alpha1.LabelManagedFalse), "")
		wantDenied(t, name+" changes", set(c, out, "true"), "")
		wantDenied(t, name+" removes", set(c, out, nil), "")
	}
	wantDenied(t, "GPU Operator removes (its message)", set(gpuOperator, out, nil), managedSADenial)
	// Through nodes/status too (security review H4 M1 of part 3): the status
	// strategy keeps the metadata, as a kubelet's own label sync uses it;
	// its heartbeats stay admitted.
	statusPatch := func(c client.Client, node string, body map[string]any) error {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		return c.Status().Patch(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}, client.RawPatch(types.MergePatchType, raw), dry)
	}
	labelsVia := func(v any) map[string]any {
		return map[string]any{"metadata": map[string]any{"labels": map[string]any{v1alpha1.LabelManaged: v}}}
	}
	wantDenied(t, "kubelet removes through nodes/status", statusPatch(kubelet, out, labelsVia(nil)), managedNodeDenial)
	wantDenied(t, "kubelet adds through nodes/status", statusPatch(kubelet, in, labelsVia(v1alpha1.LabelManagedFalse)), managedNodeDenial)
	wantDenied(t, "GPU Operator removes through nodes/status", statusPatch(gpuOperator, out, labelsVia(nil)), managedSADenial)
	wantAllowed(t, "kubelet heartbeat", statusPatch(kubelet, out, map[string]any{"status": map[string]any{"conditions": []any{
		map[string]any{"type": "Ready", "status": "True", "reason": "KubeletReady",
			"lastHeartbeatTime": metav1.Now(), "lastTransitionTime": metav1.Now()}}}}))
	wantAllowed(t, "an administrator removes through nodes/status", statusPatch(adminClient, out, labelsVia(nil)))
	// A node registered with the label (owner note of 18 Dec 2026 01:24,
	// item 4): the policy judges updates only; a create with false only
	// takes the node out, and one without the label cannot be refused.
	for _, v := range []string{v1alpha1.LabelManagedFalse, "true"} {
		reg := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "managed-registered-" + suffix, Labels: map[string]string{v1alpha1.LabelManaged: v}}}
		wantAllowed(t, "kubelet registers its node with managed="+v, kubelet.Create(ctx, reg, dry))
	}
	// Unrelated node operations keep working.
	cordon := func(c client.Client, node string) error {
		return c.Patch(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}, client.RawPatch(types.MergePatchType,
			[]byte(`{"spec":{"unschedulable":true}}`)), dry)
	}
	wantAllowed(t, "an administrator cordons a node outside", cordon(adminClient, out))
	wantAllowed(t, "the GPU Operator cordons a node outside", cordon(gpuOperator, out))
	wantAllowed(t, "an administrator deletes a node outside", adminClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: out}}, dry))
	wantAllowed(t, "GPU Operator writes its own label", patchNodeAs(ctx, gpuOperator, out, map[string]any{"nvidia.com/gpu.count": "1"}, nil, dry))
	wantAllowed(t, "an administrator adds", set(adminClient, in, v1alpha1.LabelManagedFalse))
	wantAllowed(t, "an administrator changes", set(adminClient, out, "true"))
	wantAllowed(t, "an administrator removes", set(adminClient, out, nil))
	wantAllowed(t, "an administrator writes the same value", set(adminClient, out, v1alpha1.LabelManagedFalse))
}

// TestPolicyManagedNodeDeleteProtection (security review M1 of the F13
// fixes, E20: the delete route of a trusted label): a node identity may not
// delete a Node labelled opengpuaas.io/managed, which it would register again
// without the label, back in every pool; an administrator and a
// ServiceAccount (the cloud node controller, the machine API, an
// autoscaler) may, and a node may delete a Node without the label.
func TestPolicyManagedNodeDeleteProtection(t *testing.T) {
	ctx := testCtx(t)
	suffix := randomSuffix(t)
	out := createNode(t, "delete-out-"+suffix, map[string]string{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse}).Name
	in := createNode(t, "delete-in-"+suffix, map[string]string{v1alpha1.LabelManaged: "true"}).Name
	plain := createNode(t, "delete-plain-"+suffix, map[string]string{"example.com/other": "a"}).Name
	// kubeletOf is the node's own kubelet.
	kubeletOf := func(node string) client.Client {
		return clientAs(t, rest.ImpersonationConfig{UserName: "system:node:" + node, Groups: []string{"system:nodes", "system:masters"}})
	}
	del := func(c client.Client, node string) error {
		return c.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}, client.DryRunAll)
	}
	wantDenied(t, "kubelet deletes its own node outside", del(kubeletOf(out), out), managedDeleteDenial)
	wantDenied(t, "kubelet deletes its own node labelled managed=true", del(kubeletOf(in), in), managedDeleteDenial)
	wantDenied(t, "another kubelet deletes a node outside", del(clientAs(t, nodeIdentity), out), managedDeleteDenial)
	nodesGroup := clientAs(t, rest.ImpersonationConfig{UserName: "node-agent", Groups: []string{"system:nodes", "system:masters"}})
	wantDenied(t, "the nodes group deletes a node outside", del(nodesGroup, out), managedDeleteDenial)
	wantAllowed(t, "kubelet deletes its own node without the label", del(kubeletOf(plain), plain))
	wantAllowed(t, "an administrator deletes a node outside", del(adminClient, out))
	nodeController := clientAs(t, rest.ImpersonationConfig{UserName: "system:serviceaccount:kube-system:node-controller",
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:kube-system", "system:masters"}})
	wantAllowed(t, "a ServiceAccount deletes a node outside", del(nodeController, out))
	wantAllowed(t, "a ServiceAccount deletes a node labelled managed=true", del(nodeController, in))
}
