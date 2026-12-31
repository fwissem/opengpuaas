package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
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

// setNodeReady plays the kubelet: the node reports Ready.
func setNodeReady(t *testing.T, node string) {
	t.Helper()
	var n corev1.Node
	if err := adminClient.Get(testCtx(t), client.ObjectKey{Name: node}, &n); err != nil {
		t.Fatal(err)
	}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if err := adminClient.Status().Update(testCtx(t), &n); err != nil {
		t.Fatalf("set node %s Ready: %v", node, err)
	}
}

// pluginDaemonSet creates the DaemonSet of a DRA driver's kubelet plugin,
// with the node rule of the guide.
func pluginDaemonSet(t *testing.T, ns, name string) *appsv1.DaemonSet {
	t.Helper()
	ds := stackDaemonSet(name, "")
	labels := map[string]string{"app": name}
	ds.Namespace, ds.Generation = ns, 0
	ds.Spec.Selector, ds.Spec.Template.Labels = &metav1.LabelSelector{MatchLabels: labels}, labels
	ds.Spec.Template.Spec.Containers = []corev1.Container{{Name: "plugin", Image: testImage}}
	if err := adminClient.Create(testCtx(t), ds); err != nil {
		t.Fatal(err)
	}
	daemonSetObserved(t, ds)
	return ds
}

// daemonSetObserved plays the DaemonSet controller, which the API server of
// the tests does not have: the present generation is taken up.
func daemonSetObserved(t *testing.T, ds *appsv1.DaemonSet) {
	t.Helper()
	ds.Status.ObservedGeneration = ds.Generation
	if err := adminClient.Status().Update(testCtx(t), ds); err != nil {
		t.Fatalf("take the DaemonSet's generation up: %v", err)
	}
}

// grantPluginRight gives the controller what scripts/grant-rights.sh gives:
// get on the one DaemonSet; the function returned takes it away.
func grantPluginRight(t *testing.T, ns, ds string) (revoke func()) {
	t.Helper()
	meta := metav1.ObjectMeta{Namespace: ns, Name: "opengpuaas-plugin-reader"}
	role := &rbacv1.Role{ObjectMeta: meta, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{"apps"}, Resources: []string{"daemonsets"}, ResourceNames: []string{ds}, Verbs: []string{"get"}}}}
	binding := &rbacv1.RoleBinding{ObjectMeta: meta, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: meta.Name},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: "opengpuaas", Name: "opengpuaas-controller"}}}
	for _, o := range []client.Object{role, binding} {
		if err := adminClient.Create(testCtx(t), o); err != nil {
			t.Fatal(err)
		}
	}
	revoke = func() {
		for _, o := range []client.Object{binding, role} {
			if err := client.IgnoreNotFound(adminClient.Delete(context.Background(), o)); err != nil {
				t.Errorf("take the right on the DaemonSet away: %v", err)
			}
		}
	}
	t.Cleanup(revoke)
	return revoke
}

// TestPluginRightIsOneRead: with the right, the controller's ServiceAccount
// reads that DaemonSet by name, and nothing else of any namespace.
func TestPluginRightIsOneRead(t *testing.T) {
	ns, other := newNamespaceWithoutPools(t, false), newNamespaceWithoutPools(t, false)
	may := func(ns, name, verb string) bool {
		t.Helper()
		r := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: controllerSA,
			Groups:             []string{"system:serviceaccounts", "system:serviceaccounts:opengpuaas", "system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: ns, Name: name, Verb: verb, Group: "apps", Resource: "daemonsets"}}}
		if err := adminClient.Create(testCtx(t), r); err != nil {
			t.Fatal(err)
		}
		return r.Status.Allowed
	}
	if may(ns, "dra-plugin", "get") {
		t.Fatal("the controller reads the DaemonSet without the right: this test proves nothing")
	}
	grantPluginRight(t, ns, "dra-plugin")
	eventually(t, waitTimeout, "the right in force", func(context.Context) (bool, string) { return may(ns, "dra-plugin", "get"), "refused" })
	for _, c := range []struct{ ns, name, verb string }{
		{ns, "dra-plugin", "list"}, {ns, "dra-plugin", "watch"}, {ns, "dra-plugin", "patch"}, {ns, "dra-plugin", "delete"},
		{ns, "", "list"}, {ns, "", "watch"}, {ns, "other", "get"}, {other, "dra-plugin", "get"}, {"", "", "list"},
	} {
		if may(c.ns, c.name, c.verb) {
			t.Errorf("the controller may %s DaemonSet %q in %q", c.verb, c.name, c.ns)
		}
	}

	// The same right, as the switch uses it: the DaemonSet installed again
	// under its name is not the one the node's plugin came from.
	p := &SizesPublisher{nodeReader: clientAs(t, controllerIdentity)}
	ds := pluginDaemonSet(t, ns, "dra-plugin")
	owner := inventory.PluginOwner{Namespace: ns, Name: ds.Name, UID: ds.UID}
	hold := func(what, want string) {
		t.Helper()
		problem, note, err := p.pluginHold(testCtx(t), map[string]inventory.PluginOwner{testDriverB: owner})
		if err != nil || note != "" || (want == "") != (problem == "") || !strings.Contains(problem, want) {
			t.Errorf("%s: problem %q, note %q, error %v, want %q", what, problem, note, err, want)
		}
	}
	hold("with the rule", "")
	if err := adminClient.Delete(testCtx(t), ds); err != nil {
		t.Fatal(err)
	}
	hold("deleted", "was deleted or installed again")
	pluginDaemonSet(t, ns, "dra-plugin")
	hold("installed again", "was deleted or installed again")
	owner.Namespace = other
	hold("in a namespace without the right", "scripts/grant-rights.sh")
}

// pluginPodOn puts a pod of ds, a driver's kubelet plugin, on the node; the
// function returned takes it away.
func pluginPodOn(t *testing.T, ds *appsv1.DaemonSet, node, driver string) (remove func()) {
	t.Helper()
	pod := createPod(t, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{GenerateName: "dra-plugin-", Namespace: ds.Namespace,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: ds.Name, UID: ds.UID, Controller: new(true)}}},
		Spec: corev1.PodSpec{NodeName: node,
			Containers: []corev1.Container{{Name: "plugin", Image: testImage, Env: []corev1.EnvVar{{Name: "DRIVER_NAME", Value: driver}},
				VolumeMounts: []corev1.VolumeMount{{Name: "plugins", MountPath: "/plugins"}}}},
			Volumes: []corev1.Volume{{Name: "plugins", VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: "/var/lib/kubelet/plugins"}}}}}})
	remove = func() {
		if err := client.IgnoreNotFound(adminClient.Delete(context.Background(), pod, client.GracePeriodSeconds(0))); err != nil {
			t.Errorf("delete the plugin pod: %v", err)
		}
	}
	t.Cleanup(remove)
	return remove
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
// label is removed. The way out waits for the right to read the plugin's
// DaemonSet and for its node rule; the way back needs neither. A claim
// allocated on the node holds the first step; MIG and the device plugin wait
// while a slice names the node; after a restart of the controller the node is
// held until it is brought back, where a claim holds the MIG restore, and
// taken out again; the controller writes as its ServiceAccount, through
// gpu-stack-node-writes.
func TestGPUStackSwitch(t *testing.T) {
	// The whole walk takes longer than testCtx's 30 seconds.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	node := createNode(t, "pool-b-stack-"+randomSuffix(t), map[string]string{
		v1alpha1.LabelMIGConfig: "all-3g.40gb", v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
		v1alpha1.LabelDevicePlugin: "false"}).Name
	setNodeReady(t, node)
	ns := newNamespaceWithoutPools(t, false)
	ds := pluginDaemonSet(t, ns, "dra-plugin")
	removePlugin := pluginPodOn(t, ds, node, testDriverB)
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

	// Nor without the right to read the plugin's DaemonSet.
	waitGPUPool(t, testPoolB, "no right on the DaemonSet", func(gp *v1alpha1.GPUPool) bool {
		e := stackEntry(gp, node)
		return e != nil && e.GPUStack == v1alpha1.GPUStackDRAPluginOff && strings.Contains(e.GPUStackMessage, ns+"/dra-plugin") &&
			strings.Contains(e.GPUStackMessage, "scripts/grant-rights.sh")
	})
	if err := adminClient.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
		t.Fatal(err)
	}
	if _, ok := obj.Labels[v1alpha1.LabelGPUStack]; ok {
		t.Errorf("no right on the DaemonSet, yet the node got the label %s", v1alpha1.LabelGPUStack)
	}
	revoke := grantPluginRight(t, ns, ds.Name)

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

	// 2. The plugin leaves and stays away: the layout is saved, MIG off.
	migOff := func() {
		t.Helper()
		unpublish()
		removePlugin()
		waitNode(t, node, "the layout saved and MIG off", func(n *corev1.Node) bool {
			return n.Labels[v1alpha1.LabelMIGConfig] == v1alpha1.MIGConfigAllDisabled &&
				n.Annotations[v1alpha1.AnnotationSavedMIGConfig] == "all-3g.40gb"
		})
	}
	// Not while the DaemonSet has lost its node rule, nor while its return is
	// not taken up yet.
	update := func(affinity *corev1.Affinity) {
		t.Helper()
		if err := adminClient.Get(ctx, client.ObjectKeyFromObject(ds), ds); err != nil {
			t.Fatal(err)
		}
		ds.Spec.Template.Spec.Affinity = affinity
		if err := adminClient.Update(ctx, ds); err != nil {
			t.Fatal(err)
		}
	}
	rule := ds.Spec.Template.Spec.Affinity
	update(nil)
	unpublish()
	removePlugin()
	for _, want := range []string{"does not exclude", "was just changed"} {
		waitGPUPool(t, testPoolB, "MIG waits: the DaemonSet "+want, func(gp *v1alpha1.GPUPool) bool {
			e := stackEntry(gp, node)
			return e != nil && e.GPUStack == v1alpha1.GPUStackMIGOff && strings.Contains(e.GPUStackMessage, want)
		})
		if err := adminClient.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
			t.Fatal(err)
		}
		if obj.Labels[v1alpha1.LabelMIGConfig] != "all-3g.40gb" {
			t.Errorf("the DaemonSet %s, yet MIG was written: %v", want, obj.Labels)
		}
		update(rule)
	}
	daemonSetObserved(t, ds)
	migOff()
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

	// A restart loses what the controller knew of the plugin: held.
	restartManager(t)
	migManager(t, node)
	waitGPUPool(t, testPoolB, "held after the restart", func(gp *v1alpha1.GPUPool) bool {
		e := stackEntry(gp, node)
		return e != nil && strings.Contains(e.GPUStackMessage, "then take it out again")
	})
	time.Sleep(pluginSettle + 2*gpuStackPoll)
	if err := adminClient.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
		t.Fatal(err)
	}
	if obj.Labels[v1alpha1.LabelDevicePlugin] != "false" || obj.Labels[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
		t.Errorf("held after the restart, yet written: %v", obj.Labels)
	}

	// Back: a claim still allocated on the node holds the MIG restore until
	// its allocation is gone.
	late := otherClassClaim(ns, "late")
	if err := adminClient.Create(ctx, late); err != nil {
		t.Fatal(err)
	}
	late.Status.Allocation = onNode(late, testDriverB, node, "gpu-b-0")
	if err := adminClient.Status().Update(ctx, late); err != nil {
		t.Fatalf("allocate the claim on the node: %v", err)
	}
	setManaged(t, node, "")
	waitGPUPool(t, testPoolB, "the claim holds the MIG restore", func(gp *v1alpha1.GPUPool) bool {
		e := stackEntry(gp, node)
		return e != nil && e.GPUStack == v1alpha1.GPUStackMIGRestore && strings.Contains(e.GPUStackMessage, "MIG was changed")
	})
	if err := adminClient.Get(ctx, client.ObjectKey{Name: node}, &obj); err != nil {
		t.Fatal(err)
	}
	if obj.Labels[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		t.Errorf("MIG restored while a claim is allocated: %v", obj.Labels)
	}
	if err := adminClient.Delete(ctx, late); err != nil {
		t.Fatal(err)
	}
	pluginBack := func() {
		t.Helper()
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
		removePlugin = pluginPodOn(t, ds, node, testDriverB)
		publish()
		waitNode(t, node, "the saved layout removed", func(n *corev1.Node) bool {
			_, ok := n.Annotations[v1alpha1.AnnotationSavedMIGConfig]
			return !ok
		})
	}
	pluginBack()

	// Out again, now to the end.
	setManaged(t, node, v1alpha1.LabelManagedFalse)
	waitNode(t, node, "the DRA plugin taken off again", func(n *corev1.Node) bool { return n.Labels[v1alpha1.LabelGPUStack] == v1alpha1.GPUStackWhole })
	migOff()
	migManager(t, node)
	waitNode(t, node, "the device plugin on", func(n *corev1.Node) bool { return n.Labels[v1alpha1.LabelDevicePlugin] == "true" })
	setNodeGPUs(t, node, 2)
	waitGPUPool(t, testPoolB, "whole cards", func(gp *v1alpha1.GPUPool) bool {
		e := stackEntry(gp, node)
		return e != nil && e.Phase == v1alpha1.NodePhaseUnmanaged && e.GPUStack == v1alpha1.GPUStackWholeCards
	})

	// The rest needs no right.
	revoke()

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
	pluginBack()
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
	// Written, the node has a new version: a second move computed for the
	// first one is refused as a conflict.
	if err := p.patchNodeStack(ctx, again, move); !apierrors.IsConflict(err) {
		t.Errorf("a move computed for an older version of the node: %v, want a conflict", err)
	}
}
