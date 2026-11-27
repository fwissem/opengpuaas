package inventory

import (
	"context"
	"fmt"

	resourcev1 "k8s.io/api/resource/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Read lists the ResourceSlices and the ResourceClaims through reader and
// builds the pool of class. With the controller's cache as reader the claims
// are the controller's own (the cache holds only those), which are all the
// GPU claims: users cannot create any.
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
