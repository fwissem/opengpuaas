//go:build e2e && !dynamic

// The GPU stack switch of a node outside OpenGPUaaS (F13 part 3, decision
// 90) on the simulated driver's static base, and scripts/grant-rights.sh on
// an installed product. One node is left to simulated driver b, the scenario
// gives the controller the right to read that driver's DaemonSet, and plays
// MIG Manager. It proves nothing about NVIDIA's plugin, chart or DaemonSet,
// nor that the script creates the right there: only a real card does. What
// it puts on the cluster is in gpustack_fixture_test.go.

package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// simDriverB is the DaemonSet of simulated driver b.
const simDriverB = "dra-sim-driver-b"

// stackLook is a node as the scenario sees it: driver b's slices read first,
// so that a MIG or device plugin label seen with one was written with it.
type stackLook struct {
	b     simOnNode
	node  corev1.Node
	entry *v1alpha1.UnmanagedNodeStatus
}

func lookAtStack(ctx context.Context, node string) (stackLook, error) {
	var l stackLook
	on, err := simDriversOn(ctx, node)
	if err != nil {
		return l, err
	}
	l.b = on["b"]
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: node}, &l.node); err != nil {
		return l, err
	}
	var gp v1alpha1.GPUPool
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: secondPool}, &gp); err != nil {
		return l, err
	}
	if i := slices.IndexFunc(gp.Status.UnmanagedNodes, func(e v1alpha1.UnmanagedNodeStatus) bool { return e.Node == node }); i >= 0 {
		l.entry = &gp.Status.UnmanagedNodes[i]
	}
	return l, nil
}

func (l stackLook) String() string {
	return fmt.Sprintf("driver b %+v, labels %v, annotations %v, entry %+v", l.b, l.node.Labels, l.node.Annotations, l.entry)
}

// untouched tells whether neither MIG nor the device plugin was written.
func (l stackLook) untouched() bool {
	_, mig := l.node.Labels[v1alpha1.LabelMIGConfig]
	_, plugin := l.node.Labels[v1alpha1.LabelDevicePlugin]
	_, saved := l.node.Annotations[v1alpha1.AnnotationSavedMIGConfig]
	return !mig && !plugin && !saved
}

// heldForRight tells whether the step waits for the right on driver b's
// DaemonSet, and says so.
func (l stackLook) heldForRight(step v1alpha1.GPUStackStep) bool {
	return l.entry != nil && l.entry.GPUStack == step &&
		strings.Contains(l.entry.GPUStackMessage, "scripts/grant-rights.sh") &&
		strings.Contains(l.entry.GPUStackMessage, simNamespace+"/"+simDriverB)
}

// pollStack waits until cond holds of the node.
func pollStack(t *testing.T, timeout time.Duration, node, what string, cond func(stackLook) bool) stackLook {
	t.Helper()
	var last stackLook
	poll(t, timeout, what+" on node "+node, func(ctx context.Context) (bool, string) {
		l, err := lookAtStack(ctx, node)
		if err != nil {
			return false, err.Error()
		}
		last = l
		return cond(l), l.String()
	})
	return last
}

// keepStack fails the test when cond stops to hold of the node during three
// of the switch's 15-second polls.
func keepStack(t *testing.T, node, what string, cond func(stackLook) bool) {
	t.Helper()
	for deadline := time.Now().Add(50 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Second) {
		l, err := lookAtStack(opContext(t), node)
		if err != nil {
			t.Fatal(err)
		}
		if !cond(l) {
			t.Fatalf("%s: no longer so: %s", what, l)
		}
	}
}

// simulatedNode returns the first node, by name, where every simulated
// driver runs and that carries nothing of the scenario or of NVIDIA: with a
// real GPU, the MIG label would reach a real MIG Manager.
func simulatedNode(t *testing.T) string {
	t.Helper()
	var list corev1.NodeList
	if err := k8sClient.List(opContext(t), &list); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(list.Items, func(a, b corev1.Node) int { return strings.Compare(a.Name, b.Name) })
	var why []string
	for _, n := range list.Items {
		used := ""
		for k := range n.Labels {
			if slices.Contains(stackKeys, k) || strings.HasPrefix(k, "nvidia.com/") {
				used = k
			}
		}
		if _, saved := n.Annotations[v1alpha1.AnnotationSavedMIGConfig]; saved {
			used = v1alpha1.AnnotationSavedMIGConfig
		}
		if used != "" {
			why = append(why, n.Name+" carries "+used)
			continue
		}
		ok, seen := simDriversBack(opContext(t), n.Name)
		if ok {
			return n.Name
		}
		why = append(why, seen)
	}
	t.Fatalf("no node runs every simulated driver and is free of NVIDIA's labels and the switch's: %s", strings.Join(why, "; "))
	return ""
}

// waitSimulatedPoolsFree waits until no claim holds a device of a simulated
// driver: the scenario takes the plugins off a node.
func waitSimulatedPoolsFree(t *testing.T) {
	t.Helper()
	poll(t, 3*time.Minute, "no device of the simulated drivers allocated (delete the reservations from outside the suite)", func(ctx context.Context) (bool, string) {
		var claims resourcev1.ResourceClaimList
		if err := k8sClient.List(ctx, &claims); err != nil {
			return false, err.Error()
		}
		var held []string
		for _, c := range claims.Items {
			if c.Status.Allocation == nil {
				continue
			}
			for _, r := range c.Status.Allocation.Devices.Results {
				if strings.HasPrefix(r.Driver, "gpu-") && strings.HasSuffix(r.Driver, ".example.com") {
					held = append(held, c.Namespace+"/"+c.Name+"="+r.Device)
				}
			}
		}
		return len(held) == 0, strings.Join(held, ", ")
	})
}

// pluginReader is the Role and RoleBinding of scripts/grant-rights.sh.
const pluginReader = "opengpuaas-plugin-reader"

// givePluginRight creates the Role and RoleBinding of scripts/grant-rights.sh
// for driver b's DaemonSet, with the scenario's label: the script itself only
// gives the right on NVIDIA's.
func givePluginRight(t *testing.T) {
	t.Helper()
	m := metav1.ObjectMeta{Namespace: simNamespace, Name: pluginReader, Labels: map[string]string{
		"app.kubernetes.io/part-of": "opengpuaas", "opengpuaas.io/plugin-reader": policyNamespace, stackFixtureLabel: "true"}}
	role := &rbacv1.Role{ObjectMeta: m, Rules: []rbacv1.PolicyRule{{
		APIGroups: []string{"apps"}, Resources: []string{"daemonsets"}, ResourceNames: []string{simDriverB}, Verbs: []string{"get"}}}}
	binding := &rbacv1.RoleBinding{ObjectMeta: m,
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: pluginReader},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: policyNamespace, Name: controllerDeployment}}}
	for _, o := range []client.Object{role, binding} {
		if err := k8sClient.Create(opContext(t), o); err != nil {
			t.Fatalf("create %T %s: %v", o, pluginReader, err)
		}
	}
}

// takeStackFixtures deletes the scenario's objects.
func takeStackFixtures(t *testing.T, want int) {
	t.Helper()
	n, err := deleteStackFixtures(opContext(t))
	if err != nil {
		t.Fatal(err)
	}
	if n != want {
		t.Fatalf("%d objects of the scenario deleted in %s, want %d", n, simNamespace, want)
	}
}

// TestGPUStackSwitchSimulated takes a node of pool b out of OpenGPUaaS and
// back, with switchGPUStack on. Without the right to read the plugin's
// DaemonSet nothing is written. With it the plugin goes off; while its pod
// or a slice is still there, neither MIG nor the device plugin is touched;
// then MIG goes off. The right taken away again holds the switch half way,
// before the device plugin, and the way back needs no right. About ten
// minutes; the node is put back at the end, also after a failure.
func TestGPUStackSwitchSimulated(t *testing.T) {
	requireAssignmentAPI(t)
	waitSimulatedPoolsFree(t)
	node := simulatedNode(t)
	// Registered before the first write, so it runs last: the setting goes
	// back first, and nothing writes the node any more.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := deleteStackFixtures(ctx); err != nil {
			t.Errorf("the scenario's Role and RoleBinding %s stay in %s: %v; delete them by hand", pluginReader, simNamespace, err)
		}
		if err := clearStackNode(ctx, node); err != nil {
			t.Errorf("clear node %s: %v; remove by hand: oc label node %s %s-; oc annotate node %s %s-",
				node, err, node, strings.Join(stackKeys, "- "), node, v1alpha1.AnnotationSavedMIGConfig)
		}
		if err := waitUntil(5*time.Minute, "every simulated driver back on node "+node, func(ctx context.Context) (bool, string) {
			return simDriversBack(ctx, node)
		}); err != nil {
			t.Error(err)
		}
	})

	if err := patchStackNode(opContext(t), node, map[string]any{onlyBLabel: ""}, nil); err != nil {
		t.Fatalf("label node %s: %v", node, err)
	}
	poll(t, 5*time.Minute, "driver b alone on node "+node, func(ctx context.Context) (bool, string) {
		on, err := simDriversOn(ctx, node)
		if err != nil {
			return false, err.Error()
		}
		alone := on["b"].ready && on["b"].devices > 0
		for letter, s := range on {
			alone = alone && (letter == "b" || s.pods+s.slices == 0)
		}
		return alone, fmt.Sprintf("%+v", on)
	})
	setParam(t, "switchGPUStack", "true")

	// Out, without the right: held, and nothing written.
	if err := patchStackNode(opContext(t), node, map[string]any{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse}, nil); err != nil {
		t.Fatalf("take node %s out: %v", node, err)
	}
	held := func(l stackLook) bool {
		return l.heldForRight(v1alpha1.GPUStackDRAPluginOff) && l.node.Labels[v1alpha1.LabelGPUStack] == "" && l.untouched()
	}
	pollStack(t, 3*time.Minute, node, "the switch held for the right", held)
	keepStack(t, node, "the switch held for the right", held)

	// With the right: the plugin off, and MIG only once it is gone.
	givePluginRight(t)
	both := false
	l := pollStack(t, 6*time.Minute, node, "MIG off", func(l stackLook) bool {
		if l.b.pods+l.b.slices > 0 {
			both = both || l.node.Labels[v1alpha1.LabelGPUStack] == v1alpha1.GPUStackWhole
			if !l.untouched() {
				t.Fatalf("MIG or the device plugin touched while driver b is still on the node: %s", l)
			}
		}
		return l.node.Labels[v1alpha1.LabelMIGConfig] == v1alpha1.MIGConfigAllDisabled
	})
	if !both {
		t.Errorf("driver b was never seen on the node with %s=whole: the wait for it is not shown", v1alpha1.LabelGPUStack)
	}
	_, plugin := l.node.Labels[v1alpha1.LabelDevicePlugin]
	if saved, ok := l.node.Annotations[v1alpha1.AnnotationSavedMIGConfig]; !ok || saved != "" || plugin {
		t.Fatalf("with MIG off, want an empty saved layout and no device plugin label: %s", l)
	}

	// The right taken away, then MIG Manager answers: held half way.
	takeStackFixtures(t, 2)
	for _, state := range []string{"pending", v1alpha1.MIGConfigStateSuccess} {
		if err := patchStackNode(opContext(t), node, map[string]any{v1alpha1.LabelMIGConfigState: state}, nil); err != nil {
			t.Fatalf("answer as MIG Manager on node %s: %v", node, err)
		}
		if state == "pending" {
			time.Sleep(35 * time.Second) // two polls: the switch must see it leave success
		}
	}
	halfway := func(l stackLook) bool {
		_, plugin := l.node.Labels[v1alpha1.LabelDevicePlugin]
		return l.heldForRight(v1alpha1.GPUStackDevicePluginOn) && !plugin
	}
	pollStack(t, 3*time.Minute, node, "the switch held half way for the right", halfway)
	keepStack(t, node, "the switch held half way for the right", halfway)

	// Back, still without the right.
	if err := patchStackNode(opContext(t), node, map[string]any{v1alpha1.LabelManaged: nil}, nil); err != nil {
		t.Fatalf("bring node %s back: %v", node, err)
	}
	pollStack(t, 8*time.Minute, node, "everything back", func(l stackLook) bool {
		_, stack := l.node.Labels[v1alpha1.LabelGPUStack]
		_, mig := l.node.Labels[v1alpha1.LabelMIGConfig]
		_, saved := l.node.Annotations[v1alpha1.AnnotationSavedMIGConfig]
		return !stack && !mig && !saved && l.entry == nil && l.b.ready && l.b.devices > 0
	})
}

// grantRightsScript runs scripts/grant-rights.sh with args and returns its
// exit status and output.
func grantRightsScript(t *testing.T, args ...string) (int, string) {
	t.Helper()
	const why = "scripts/grant-rights.sh runs through bash and asks the cluster"
	bash, oc := toolPath(t, bashEnv, "bash", why), toolPath(t, ocEnv, "oc", why)
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "grant-rights.sh"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, append([]string{filepath.ToSlash(script)}, args...)...)
	cmd.Env = append(os.Environ(), "OC="+oc)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("grant-rights.sh %v: %v", args, err)
	}
	return cmd.ProcessState.ExitCode(), string(out)
}

// TestGrantRightsLive runs scripts/grant-rights.sh against the installed
// product without creating a right: --print looking for the plugin, refusing another
// driver's DaemonSet, and --print, which finds the product protected, for a
// stand-in of NVIDIA's DaemonSet that no node can run.
func TestGrantRightsLive(t *testing.T) {
	requireAssignmentAPI(t)
	labels := map[string]string{stackFixtureLabel: "true", "app": "plugin-stand-in"}
	standIn := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: simNamespace, Name: "plugin-stand-in", Labels: labels},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "plugin-stand-in"}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
				NodeSelector: map[string]string{"opengpuaas.io/no-such-node": "true"},
				Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{
						Key: v1alpha1.LabelGPUStack, Operator: corev1.NodeSelectorOpNotIn, Values: []string{v1alpha1.GPUStackWhole}}}}}}}},
				Volumes: []corev1.Volume{{Name: "plugins", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/lib/kubelet/plugins"}}}},
				Containers: []corev1.Container{{Name: "gpus", Image: "example.invalid/none:none", Command: []string{"gpu-kubelet-plugin"},
					VolumeMounts: []corev1.VolumeMount{{Name: "plugins", MountPath: "/plugins"}}}}}}},
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := deleteStackFixtures(ctx); err != nil {
			t.Errorf("the DaemonSet plugin-stand-in stays in %s: %v; delete it by hand", simNamespace, err)
		}
	})
	if err := k8sClient.Create(opContext(t), standIn); err != nil {
		t.Fatalf("create the stand-in: %v", err)
	}
	for _, c := range []struct {
		name string
		args []string
		exit int
		want []string
	}{
		// The stand-in has no pod, so it is not found by itself. 3: neither is
		// another; a cluster with NVIDIA's own answers 0. Always --print: without
		// it the script would give the right.
		{"look", []string{"--print", policyNamespace}, 3, []string{"Nothing was created"}},
		{"another driver", []string{"--daemonset", simNamespace + "/" + simDriverB, policyNamespace}, 1,
			[]string{"does not run NVIDIA's GPU plugin", "nothing was created"}},
		{"print", []string{"--print", "--daemonset", simNamespace + "/plugin-stand-in@" + string(standIn.UID), policyNamespace}, 0,
			[]string{"Node rule for the GPU stack switch: present", "kind: RoleBinding", "Nothing was created (--print)."}},
	} {
		exit, out := grantRightsScript(t, c.args...)
		if exit != c.exit && (c.name != "look" || exit != 0) {
			t.Errorf("%s: exit %d, want %d:\n%s", c.name, exit, c.exit, out)
		}
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s: no %q in:\n%s", c.name, w, out)
			}
		}
		if strings.Contains(out, "Not to be given yet") || strings.Contains(out, "plugin-stand-in@") && c.name == "look" {
			t.Errorf("%s: the installed product counts as not protected, or the stand-in as a plugin that runs:\n%s", c.name, out)
		}
	}
	var roles rbacv1.RoleList
	if err := k8sClient.List(opContext(t), &roles, client.InNamespace(simNamespace)); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(roles.Items, func(r rbacv1.Role) bool { return r.Name == pluginReader }) {
		t.Errorf("the script created the Role %s in %s", pluginReader, simNamespace)
	}
}
