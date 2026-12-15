package inventory

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
