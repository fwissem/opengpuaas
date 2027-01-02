//go:build e2e

// What the GPU stack switch scenario (gpustack_test.go) puts on the cluster,
// and how it is taken away: at its end, or, after an interrupted run, when
// the next suite starts, whichever suite that is.

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const (
	// simNamespace is the simulated driver's namespace.
	simNamespace = "dra-sim-driver"
	// simPoolLabel names the simulated driver (a, b, c or d) on its DaemonSet
	// and pods.
	simPoolLabel = "opengpuaas/pool"
	// onlyBLabel keeps every simulated driver but b off a node (their
	// DaemonSets' affinity). Only the scenario writes it, so it also marks the
	// node of an interrupted run.
	onlyBLabel = "dra-sim-driver/only-b"
	// stackFixtureLabel marks the objects the scenario makes.
	stackFixtureLabel = "opengpuaas.io/test-gpu-stack"
)

// stackKeys are the node labels of the scenario: what it writes itself, as
// an administrator and as MIG Manager, and what the switch writes. The node
// it takes has none of them.
var stackKeys = []string{onlyBLabel, v1alpha1.LabelManaged, v1alpha1.LabelGPUStack,
	v1alpha1.LabelMIGConfig, v1alpha1.LabelMIGConfigState, v1alpha1.LabelDevicePlugin}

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

// clearStackNode removes everything of the scenario from the node, at once.
func clearStackNode(ctx context.Context, node string) error {
	labels := map[string]any{}
	for _, k := range stackKeys {
		labels[k] = nil
	}
	return patchStackNode(ctx, node, labels, map[string]any{v1alpha1.AnnotationSavedMIGConfig: nil})
}

// stackFixtures are the objects the scenario made in the simulated driver's
// namespace, the RoleBindings first.
func stackFixtures(ctx context.Context, r client.Reader) ([]client.Object, error) {
	var objs []client.Object
	for _, list := range []client.ObjectList{&rbacv1.RoleBindingList{}, &rbacv1.RoleList{}, &appsv1.DaemonSetList{}} {
		if err := r.List(ctx, list, client.InNamespace(simNamespace), client.MatchingLabels{stackFixtureLabel: "true"}); err != nil {
			return nil, err
		}
		switch l := list.(type) {
		case *rbacv1.RoleBindingList:
			for i := range l.Items {
				objs = append(objs, &l.Items[i])
			}
		case *rbacv1.RoleList:
			for i := range l.Items {
				objs = append(objs, &l.Items[i])
			}
		case *appsv1.DaemonSetList:
			for i := range l.Items {
				objs = append(objs, &l.Items[i])
			}
		}
	}
	return objs, nil
}

// deleteStackFixtures deletes them and tells how many. An object without the
// scenario's label is not touched.
func deleteStackFixtures(ctx context.Context) (int, error) {
	objs, err := stackFixtures(ctx, k8sClient)
	if err != nil {
		return 0, err
	}
	for n, o := range objs {
		uid := o.GetUID()
		if err := k8sClient.Delete(ctx, o, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
			return n, fmt.Errorf("delete %T %s: %w", o, o.GetName(), err)
		}
	}
	return len(objs), nil
}

// simOnNode is what one simulated driver has on a node.
type simOnNode struct {
	pods, slices, devices int
	ready                 bool
}

// simDriversOn returns what each simulated driver (a to d) has on the node.
func simDriversOn(ctx context.Context, node string) (map[string]simOnNode, error) {
	out := map[string]simOnNode{}
	var pods corev1.PodList
	if err := k8sClient.List(ctx, &pods, client.InNamespace(simNamespace), client.HasLabels{simPoolLabel}); err != nil {
		return nil, err
	}
	for _, p := range pods.Items {
		if p.Spec.NodeName != node {
			continue
		}
		s := out[p.Labels[simPoolLabel]]
		s.pods++
		s.ready = s.ready || p.DeletionTimestamp.IsZero() && slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		})
		out[p.Labels[simPoolLabel]] = s
	}
	var list resourcev1.ResourceSliceList
	if err := k8sClient.List(ctx, &list); err != nil {
		return nil, err
	}
	for _, sl := range list.Items {
		letter, ok := strings.CutSuffix(strings.TrimPrefix(sl.Spec.Driver, "gpu-"), ".example.com")
		if !ok || sl.Spec.NodeName == nil || *sl.Spec.NodeName != node {
			continue
		}
		s := out[letter]
		s.slices++
		s.devices += len(sl.Spec.Devices)
		out[letter] = s
	}
	return out, nil
}

// simDriversBack tells whether every simulated driver of the cluster has a
// ready pod on the node and publishes devices for it.
func simDriversBack(ctx context.Context, node string) (bool, string) {
	var sets appsv1.DaemonSetList
	if err := k8sClient.List(ctx, &sets, client.InNamespace(simNamespace), client.HasLabels{simPoolLabel}); err != nil {
		return false, err.Error()
	}
	on, err := simDriversOn(ctx, node)
	if err != nil {
		return false, err.Error()
	}
	back := len(sets.Items) > 0
	for _, ds := range sets.Items {
		s := on[ds.Labels[simPoolLabel]]
		back = back && s.ready && s.devices > 0
	}
	return back, fmt.Sprintf("%d simulated drivers, on node %s: %+v", len(sets.Items), node, on)
}

// sweepStackSwitch takes away what an interrupted run of the scenario left:
// the switch on, its objects, and its labels on the node, whose drivers it
// then waits for. Without a trace of such a run it changes nothing.
func sweepStackSwitch() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var nodes corev1.NodeList
	if err := k8sClient.List(ctx, &nodes, client.HasLabels{onlyBLabel}); err != nil {
		return fmt.Errorf("look for the node of an interrupted GPU stack switch scenario: %w", err)
	}
	if len(nodes.Items) > 0 {
		fmt.Fprintln(os.Stderr, "e2e: warning: an interrupted run left the GPU stack switch scenario on the cluster: taking it away first")
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: policyNamespace, Name: policyParams}}
		if err := k8sClient.Patch(ctx, cm, client.RawPatch(types.MergePatchType, []byte(`{"data":{"switchGPUStack":"false"}}`))); err != nil {
			return fmt.Errorf("turn the GPU stack switch off: %w", err)
		}
	}
	for _, n := range nodes.Items {
		if err := clearStackNode(ctx, n.Name); err != nil {
			return fmt.Errorf("clear node %s: %w", n.Name, err)
		}
	}
	if _, err := deleteStackFixtures(ctx); err != nil {
		return fmt.Errorf("delete what an interrupted GPU stack switch scenario left in %s: %w", simNamespace, err)
	}
	for _, n := range nodes.Items {
		if err := waitUntil(5*time.Minute, "the simulated drivers back on node "+n.Name, func(ctx context.Context) (bool, string) {
			return simDriversBack(ctx, n.Name)
		}); err != nil {
			return err
		}
	}
	return nil
}
