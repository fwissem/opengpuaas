package pools

import (
	"cmp"
	"fmt"
	"slices"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// RemovalBlockers lists the existing objects that still refer to a pool.
// A reservation and its claim are distinct blockers: either can outlive the
// other during release. The lists are sorted by namespace and name.
type RemovalBlockers struct {
	Reservations []types.NamespacedName
	Claims       []types.NamespacedName
}

// Empty reports whether both lists are empty in the supplied snapshot.
func (b RemovalBlockers) Empty() bool {
	return len(b.Reservations) == 0 && len(b.Claims) == 0
}

// PoolRemovalBlockers selects reservations and resource claims referring to
// the exact pool name, which is also its immutable DeviceClass name. It counts
// even waiting, failed and terminating objects: an object that has not gone
// can still hold a device, need release, or be placed once room is available.
// A claim mentioning a class in any request alternative is a blocker too.
//
// Callers must supply fresh, complete lists and fence admissions before
// acting on the result; an empty or stale observation alone does not permit
// cleanup. This function never mutates objects or authorizes removal.
func PoolRemovalBlockers(pool string, reservations []v1alpha1.GPUReservation, claims []resourcev1.ResourceClaim) (RemovalBlockers, error) {
	if pool == "" {
		return RemovalBlockers{}, fmt.Errorf("pool name is required")
	}
	var blockers RemovalBlockers
	for _, reservation := range reservations {
		if reservation.Spec.Pool == pool {
			blockers.Reservations = append(blockers.Reservations, types.NamespacedName{Namespace: reservation.Namespace, Name: reservation.Name})
		}
	}
	for _, claim := range claims {
		if slices.ContainsFunc(claim.Spec.Devices.Requests, func(request resourcev1.DeviceRequest) bool {
			if request.Exactly != nil && request.Exactly.DeviceClassName == pool {
				return true
			}
			return slices.ContainsFunc(request.FirstAvailable, func(alternative resourcev1.DeviceSubRequest) bool {
				return alternative.DeviceClassName == pool
			})
		}) {
			blockers.Claims = append(blockers.Claims, types.NamespacedName{Namespace: claim.Namespace, Name: claim.Name})
		}
	}
	byName := func(a, b types.NamespacedName) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	}
	slices.SortFunc(blockers.Reservations, byName)
	slices.SortFunc(blockers.Claims, byName)
	return blockers, nil
}
