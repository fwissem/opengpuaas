package inventory

import (
	"context"
	"fmt"

	resourcev1 "k8s.io/api/resource/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Read lists the ResourceSlices and the ResourceClaims through reader and
// builds the pool of class. With the controller's cache as reader the claims
// are the controller's own: the manager caches only claims labelled
// app.kubernetes.io/part-of=dra-gpu-portal (controller.CacheOptions), so a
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
