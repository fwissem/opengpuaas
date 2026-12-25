package pools

import (
	"errors"
	"slices"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// RemovalCount says, in numbers and without names, what still refers to a
// pool. Every object that holds the removal is in one of the numbers.
type RemovalCount struct {
	// Running reservations have a GPU, or are past their end and not released
	// yet. NoEndDate of them are an active Lifetime.
	Running, NoEndDate int
	// Releasing reservations are on their way out.
	Releasing int
	// Waiting reservations have no GPU yet.
	Waiting int
	// OutsideClaims are ResourceClaims that belong to no reservation of the
	// pool.
	OutsideClaims int
	// Failed reservations have no claim of their own, and can get none: they
	// are listed and hold nothing.
	Failed int
}

// Held tells whether something still holds the pool.
func (c RemovalCount) Held() bool {
	return c.Running+c.Releasing+c.Waiting+c.OutsideClaims > 0
}

// CountRemoval counts the reservations of the pool and the claims that name
// its DeviceClass, which has the same name, exactly or as an alternative.
//
// The numbers are only as good as the lists: the caller reads them complete
// and fresh from the API server. A count of zero is the final one only when
// no older request can still arrive (NextRemovalStep).
func CountRemoval(pool string, reservations []v1alpha1.GPUReservation, claims []resourcev1.ResourceClaim) (RemovalCount, error) {
	if pool == "" {
		return RemovalCount{}, errors.New("the pool name is required")
	}
	var count RemovalCount
	type owner struct {
		namespace string
		uid       types.UID
	}
	// own holds, per reservation of the pool, whether one of its claims has a
	// card; a reservation without a claim is not in it.
	own := map[owner]bool{}
	ofPool := map[owner]bool{}
	for i := range reservations {
		if reservations[i].Spec.Pool == pool {
			ofPool[owner{reservations[i].Namespace, reservations[i].UID}] = true
		}
	}
	for i := range claims {
		claim := &claims[i]
		if !claimNames(claim, pool) {
			continue
		}
		by := owner{claim.Namespace, claimReservation(claim)}
		if !ofPool[by] {
			// A claim that lost its owner is still kept for its reservation.
			by.uid = ""
			for _, ref := range claim.Status.ReservedFor {
				if ofPool[owner{claim.Namespace, ref.UID}] {
					by.uid = ref.UID
				}
			}
		}
		if by.uid == "" {
			count.OutsideClaims++
			continue
		}
		own[by] = own[by] || claim.Status.Allocation != nil
	}
	for i := range reservations {
		ga := &reservations[i]
		if ga.Spec.Pool != pool {
			continue
		}
		card, claimed := own[owner{ga.Namespace, ga.UID}]
		switch phase := ga.Status.Phase; {
		case ga.DeletionTimestamp != nil || phase == v1alpha1.PhaseReleasing:
			count.Releasing++
		case card || phase == v1alpha1.PhaseReserved || phase == v1alpha1.PhaseExpired:
			count.Running++
			if reservation.LifetimeActive(ga) {
				count.NoEndDate++
			}
		case phase == v1alpha1.PhaseFailed && !claimed:
			count.Failed++
		default:
			count.Waiting++
		}
	}
	return count, nil
}

// claimReservation is the UID of the claim's controlling owner.
func claimReservation(claim *resourcev1.ResourceClaim) types.UID {
	if ref := metav1.GetControllerOf(claim); ref != nil {
		return ref.UID
	}
	return ""
}

// claimNames tells whether a request of the claim, or one of its
// alternatives, names the DeviceClass.
func claimNames(claim *resourcev1.ResourceClaim, class string) bool {
	return slices.ContainsFunc(claim.Spec.Devices.Requests, func(r resourcev1.DeviceRequest) bool {
		return r.Exactly != nil && r.Exactly.DeviceClassName == class ||
			slices.ContainsFunc(r.FirstAvailable, func(s resourcev1.DeviceSubRequest) bool {
				return s.DeviceClassName == class
			})
	})
}
