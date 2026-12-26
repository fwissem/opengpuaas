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
	// OutsideClaims are ResourceClaims that are not proven to be the claim of
	// a reservation of the pool: by its name and namespace, and by their
	// controlling owner.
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
	byClaim := map[types.NamespacedName]*v1alpha1.GPUReservation{}
	for i := range reservations {
		if ga := &reservations[i]; ga.Spec.Pool == pool && ga.Status.ClaimName != "" {
			byClaim[types.NamespacedName{Namespace: ga.Namespace, Name: ga.Status.ClaimName}] = ga
		}
	}
	// hasCard says, for every reservation with a claim, whether it has a card.
	hasCard := map[types.UID]bool{}
	for i := range claims {
		claim := &claims[i]
		if !claimNames(claim, pool) {
			continue
		}
		ga := byClaim[types.NamespacedName{Namespace: claim.Namespace, Name: claim.Name}]
		if ga == nil || !controls(ga, claim) {
			count.OutsideClaims++
			continue
		}
		hasCard[ga.UID] = claim.Status.Allocation != nil
	}
	for i := range reservations {
		ga := &reservations[i]
		if ga.Spec.Pool != pool {
			continue
		}
		card, claimed := hasCard[ga.UID]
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

// controls tells whether the reservation is the controlling owner of the claim
// with its name. Labels prove nothing: a claim from before the installation
// can carry them, and the policies then keep them. A claim that is not proven
// is outside, and so holds the pool: a mistake here only makes a removal wait.
func controls(ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim) bool {
	owner := metav1.GetControllerOf(claim)
	return owner != nil && owner.Kind == "GPUReservation" && owner.Name == ga.Name && owner.UID == ga.UID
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
