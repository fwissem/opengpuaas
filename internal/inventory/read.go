package inventory

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Read lists the ResourceSlices and the ResourceClaims through reader and
// builds the pool of class. With the controller's cache as reader the claims
// are the controller's own: the manager caches only claims labelled
// app.kubernetes.io/part-of=opengpuaas (controller.CacheOptions), so a
// claim of a pool made by anyone else is not counted and its device looks
// free. In normal operation there is none: gpu-claim-write-protection lets
// only the controller create claims of a pool, and the exempt kube-system
// resourceclaim controller creates claims only from templates, which
// gpu-claim-template-write-protection forbids for the pools. A claim from
// before the policies were installed, which an administrator must remove
// (docs/architecture.md, section 9), would be missed; the scheduler still
// refuses its device, and the assignment then reports Unschedulable.
func Read(ctx context.Context, reader client.Reader, class *resourcev1.DeviceClass, driver string, opts Options) (*Pool, error) {
	var slices resourcev1.ResourceSliceList
	if err := reader.List(ctx, &slices); err != nil {
		return nil, fmt.Errorf("list resource slices: %w", err)
	}
	var claims resourcev1.ResourceClaimList
	if err := reader.List(ctx, &claims); err != nil {
		return nil, fmt.Errorf("list resource claims: %w", err)
	}
	return Build(ctx, class, driver, slices.Items, claims.Items, opts)
}

// ReadUnmanagedNodes returns the nodes outside OpenGPUaaS, those labelled
// v1alpha1.LabelManaged=false (Options.UnmanagedNodes), and apart, by node,
// the values of that label other than true and false, which leave a node
// managed (for a warning: "False" is not false). It lists the metadata of
// the nodes that carry the label only, filtered by the API server, so that
// the caller needs list on nodes and never receives a node's addresses or
// status.
func ReadUnmanagedNodes(ctx context.Context, reader client.Reader) (outside map[string]bool, other map[string]string, err error) {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("NodeList"))
	if err := reader.List(ctx, list, client.HasLabels{v1alpha1.LabelManaged}); err != nil {
		return nil, nil, fmt.Errorf("list the nodes outside OpenGPUaaS: %w", err)
	}
	outside, other = map[string]bool{}, map[string]string{}
	for _, n := range list.Items {
		switch v := n.Labels[v1alpha1.LabelManaged]; v {
		case v1alpha1.LabelManagedFalse:
			outside[n.Name] = true
		case "true":
		default:
			other[n.Name] = v
		}
	}
	return outside, other, nil
}

// resourceGPU is the device plugin's whole-GPU resource, which a node outside
// OpenGPUaaS advertises (F13).
const resourceGPU corev1.ResourceName = "nvidia.com/gpu"

// ResourceGPU is resourceGPU, for the portal's node switch (decision 91).
const ResourceGPU = resourceGPU

// DevicePluginGPUNames are the GPU Operator device plugin's resource names,
// as the default devicePluginResourceNames of
// gpu-extended-resource-protection (operator.DefaultDevicePluginResourceNames;
// a test pins them together): a name ending in * is a prefix.
var DevicePluginGPUNames = []string{"nvidia.com/gpu", "nvidia.com/gpu.shared", "nvidia.com/mig-*"}

// IsDevicePluginGPU tells whether name is one of DevicePluginGPUNames.
func IsDevicePluginGPU(name corev1.ResourceName) bool {
	return slices.ContainsFunc(DevicePluginGPUNames, func(p string) bool {
		prefix, isPrefix := strings.CutSuffix(p, "*")
		return string(name) == p || (isPrefix && strings.HasPrefix(string(name), prefix))
	})
}

// ReadGPUPods returns, as sorted namespace/name, the pods on the node that
// request a device-plugin GPU (DevicePluginGPUNames: whole, shared or a MIG
// device) in a limit or a request of any container, init containers
// included, and have not finished. The API server selects them by
// spec.nodeName, so the caller needs list on pods.
func ReadGPUPods(ctx context.Context, reader client.Reader, node string) ([]string, error) {
	var list corev1.PodList
	if err := reader.List(ctx, &list, client.MatchingFields{"spec.nodeName": node}); err != nil {
		return nil, fmt.Errorf("list the pods on node %s: %w", node, err)
	}
	return GPUPods(list.Items), nil
}

// GPUPods returns, as sorted namespace/name, the pods of pods that request
// a device-plugin GPU (ReadGPUPods' rule), for a caller that lists them itself.
func GPUPods(pods []corev1.Pod) []string {
	var out []string
	for i := range pods {
		p := &pods[i]
		if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed && requestsGPU(p) {
			out = append(out, p.Namespace+"/"+p.Name)
		}
	}
	slices.Sort(out)
	return out
}

// requestsGPU reports whether a container of the pod, init containers
// included, has a device-plugin GPU in its limits or requests: a MIG device
// or a shared GPU holds the node's device plugin as a whole GPU does
// (security review L1 of the F13 fixes).
func requestsGPU(p *corev1.Pod) bool {
	for _, c := range slices.Concat(p.Spec.InitContainers, p.Spec.Containers) {
		for _, l := range []corev1.ResourceList{c.Resources.Limits, c.Resources.Requests} {
			for name := range l {
				if IsDevicePluginGPU(name) {
					return true
				}
			}
		}
	}
	return false
}

// NVIDIADriver is the name of NVIDIA's DRA driver, fixed in its program.
const NVIDIADriver = "gpu.nvidia.com"

// PluginOwner is the DaemonSet that made a pod of a DRA driver's kubelet plugin.
type PluginOwner struct {
	Namespace, Name string
	UID             types.UID
}

// DRAPlugins returns, by driver of drivers, the DaemonSets whose pods among
// pods are that driver's kubelet plugin: a DaemonSet controls the pod, and
// one container both mounts a hostPath and names the driver (namesDriver).
// Any phase counts. A heuristic, not an identity check: the caller holds on
// anything unclear.
func DRAPlugins(pods []corev1.Pod, drivers []string) map[string][]PluginOwner {
	out := map[string][]PluginOwner{}
	for i := range pods {
		p := &pods[i]
		ds := metav1.GetControllerOf(p)
		if ds == nil || ds.Kind != "DaemonSet" || !strings.HasPrefix(ds.APIVersion, "apps/") {
			continue
		}
		hostPaths := map[string]bool{}
		for _, v := range p.Spec.Volumes {
			hostPaths[v.Name] = v.HostPath != nil
		}
		owner := PluginOwner{Namespace: p.Namespace, Name: ds.Name, UID: ds.UID}
		for _, c := range p.Spec.Containers {
			if !slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return hostPaths[m.Name] }) {
				continue
			}
			for _, d := range drivers {
				if namesDriver(&c, d) && !slices.Contains(out[d], owner) {
					out[d] = append(out[d], owner)
				}
			}
		}
	}
	return out
}

// namesDriver tells whether the container runs driver's kubelet plugin: its
// DRIVER_NAME is driver (the simulated driver), or, for NVIDIA's, its
// command runs gpu-kubelet-plugin, in a shell script or not. Both are fixed
// by the program; the chart's names and paths are not.
func namesDriver(c *corev1.Container, driver string) bool {
	if slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == "DRIVER_NAME" && e.Value == driver }) {
		return true
	}
	return driver == NVIDIADriver && slices.ContainsFunc(slices.Concat(c.Command, c.Args), func(s string) bool {
		return slices.ContainsFunc(strings.Fields(s), func(word string) bool { return path.Base(word) == "gpu-kubelet-plugin" })
	})
}

// StaysOff tells whether ds cannot place its pod on a node labelled
// opengpuaas.io/gpu-stack=whole: it requires a node affinity, and every term
// of it, any of which is enough to place a pod, excludes that label. A rule
// that would do so in another way counts as missing.
func StaysOff(ds *appsv1.DaemonSet) bool {
	a := ds.Spec.Template.Spec.Affinity
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return false
	}
	terms := a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	open := func(t corev1.NodeSelectorTerm) bool {
		return !slices.ContainsFunc(t.MatchExpressions, func(r corev1.NodeSelectorRequirement) bool {
			return r.Key == v1alpha1.LabelGPUStack && (r.Operator == corev1.NodeSelectorOpDoesNotExist ||
				r.Operator == corev1.NodeSelectorOpNotIn && slices.Contains(r.Values, v1alpha1.GPUStackWhole))
		})
	}
	return len(terms) > 0 && !slices.ContainsFunc(terms, open)
}
