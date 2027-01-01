package operator

import (
	"context"
	"errors"
	"fmt"
	"time"

	resourcev1 "k8s.io/api/resource/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// usesLimit is the time for all pages of claimsNaming, reservationsOf,
// reservationProfiles or countAssignments: as long as the API server gives the
// one request for a whole list. Users choose how many pages there are, and
// everything else the operator does waits. It also bounds the memory, as it
// bounds how many small copies are kept: never raise it alone.
const usesLimit = 60 * time.Second

// countLimit is the time for both lists of countNamesBack, which only a number in
// the log waits for.
const countLimit = 5 * time.Second

// cannotRead is what could not be read, for the status, with the limit of time
// when that is why: then somebody has to delete objects.
func cannotRead(what string, err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		what += " within its limit of time (very many or very large objects, or a slow API server)"
	}
	return what
}

// claimsNaming reads what CountRemoval and PoolBypass need of all ResourceClaims
// that name one of these DeviceClasses (pools.KeepClaims).
//
// It is complete or an error, never a part: a page that is missing could have
// the one claim that holds a pool. All pages are of the moment of the first one
// (metav1.ListOptions.Limit promises it), so a claim made or deleted meanwhile
// is as after one whole list. A token that expired is an error too: the caller
// looks again later, from the first page.
func (r *Reconciler) claimsNaming(ctx context.Context, classes []string) ([]resourcev1.ResourceClaim, error) {
	ctx, cancel := context.WithTimeout(ctx, usesLimit)
	defer cancel()
	var kept []resourcev1.ResourceClaim
	if err := eachPage(ctx, r.Kube, func(l *resourcev1.ResourceClaimList) { kept = pools.KeepClaims(kept, l.Items, classes) }); err != nil {
		return nil, fmt.Errorf("list the ResourceClaims: %w", err)
	}
	return kept, nil
}

// reservationsOf is claimsNaming for the reservations of these pools. A cluster
// that does not serve the kind has none (readServed).
func (r *Reconciler) reservationsOf(ctx context.Context, names []string) ([]v1alpha1.GPUReservation, error) {
	ctx, cancel := context.WithTimeout(ctx, usesLimit)
	defer cancel()
	var kept []v1alpha1.GPUReservation
	var cut error
	pages := 0
	err := r.readServed("GPUReservation", func() error {
		err := eachPage(ctx, r.Kube, func(l *v1alpha1.GPUReservationList) {
			pages++
			kept = pools.KeepReservations(kept, l.Items, names)
		})
		if pages > 0 {
			// The kind was served a moment ago: "not found" is no proof now that
			// there are no reservations.
			cut, err = err, nil
		}
		return err
	})
	if err = errors.Join(err, cut); err != nil {
		return nil, fmt.Errorf("list the GPUReservations: %w", err)
	}
	return kept, nil
}
