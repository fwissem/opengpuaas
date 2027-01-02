package pools

import (
	"slices"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// KeepClaims adds to kept what CountRemoval and PoolBypass read of the claims of
// a page that name one of these DeviceClasses. Both decide on it as on the whole
// claims, but only about these classes. Users choose how large a claim is, so
// nothing else stays: no text of theirs but names of a limited length.
func KeepClaims(kept, page []resourcev1.ResourceClaim, classes []string) []resourcev1.ResourceClaim {
	for i := range page {
		claim := &page[i]
		var admin *bool // for a claim that only watches (monitorsOnly)
		if monitorsOnly(&claim.Spec.Devices) {
			admin = new(true)
		}
		var requests []resourcev1.DeviceRequest
		for _, class := range classes {
			if claimNames(claim, class) {
				requests = append(requests, resourcev1.DeviceRequest{Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: class, AdminAccess: admin}})
			}
		}
		if len(requests) == 0 {
			continue
		}
		var c resourcev1.ResourceClaim
		c.Namespace, c.Name = claim.Namespace, claim.Name
		c.Spec.Devices.Requests = requests
		// The texts of an owner are the user's, of any length. One that cannot be
		// a reservation proves nothing (controls), so the claim is outside without it.
		if owner := metav1.GetControllerOf(claim); owner != nil && owner.Kind == "GPUReservation" &&
			len(owner.Name) <= maxOwnerText && len(owner.UID) <= maxOwnerText {
			c.OwnerReferences = []metav1.OwnerReference{{Kind: owner.Kind, Name: owner.Name, UID: owner.UID, Controller: new(true)}}
		}
		if claim.Status.Allocation != nil {
			c.Status.Allocation = &resourcev1.AllocationResult{}
		}
		kept = append(kept, c)
	}
	return kept
}

// KeepReservations adds to kept what CountRemoval reads of the reservations of a
// page that are of one of these pools.
func KeepReservations(kept, page []v1alpha1.GPUReservation, pools []string) []v1alpha1.GPUReservation {
	for i := range page {
		ga := &page[i]
		if !slices.Contains(pools, ga.Spec.Pool) {
			continue
		}
		var k v1alpha1.GPUReservation
		k.Namespace, k.Name, k.UID, k.DeletionTimestamp = ga.Namespace, ga.Name, ga.UID, ga.DeletionTimestamp
		k.Spec.Pool, k.Status.ClaimName, k.Status.Phase = ga.Spec.Pool, ga.Status.ClaimName, ga.Status.Phase
		if reservation.LifetimeActive(ga) {
			k.Spec.Kind, k.Spec.Approval = ga.Spec.Kind, &v1alpha1.Approval{Decision: ga.Spec.Approval.Decision}
			k.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionLifetime, Status: metav1.ConditionTrue}}
		}
		kept = append(kept, k)
	}
	return kept
}
