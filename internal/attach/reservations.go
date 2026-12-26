package attach

import (
	"context"
	"errors"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/openshiftai"
)

// ReadTimeout bounds one read of the reservations. It is under the webhook's
// timeout (3 s), so that a late API server gives a failed call with its cause
// in the log, not a call cut off.
const ReadTimeout = 2 * time.Second

// maxPerClaim is far above what one claim name can match, one reservation.
const maxPerClaim = 5

// FromCluster reads the reservations through reader, which must not cache: a
// cache would attach a claim to a reservation released a moment ago. The API
// server selects by claim (a selectable field of the CRD), so the answer
// does not grow with the namespace, whose users choose how many reservations
// it holds and how large they are.
func FromCluster(reader client.Reader, timeout time.Duration) Reservations {
	return func(ctx context.Context, namespace, claim string) ([]openshiftai.Reservation, error) {
		if namespace == "" || claim == "" {
			return nil, errors.New("no namespace or no claim")
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		var list v1alpha1.GPUReservationList
		if err := reader.List(ctx, &list, client.InNamespace(namespace),
			client.MatchingFields{"status.claimName": claim}, client.Limit(maxPerClaim)); err != nil {
			return nil, err
		}
		if list.Continue != "" {
			// Never an answer from part of the list.
			return nil, errors.New("too many reservations hold the claim")
		}
		reservations := make([]openshiftai.Reservation, 0, len(list.Items))
		for i := range list.Items {
			r := &list.Items[i]
			reservations = append(reservations, openshiftai.Reservation{
				ClaimName: r.Status.ClaimName,
				Marked:    r.Spec.OpenShiftAI,
				Reserved:  r.Status.Phase == v1alpha1.PhaseReserved,
				// Both: the name stays while the profile could not be disabled.
				Offered: r.Status.ClaimName != "" && r.Status.OpenShiftAIProfile == r.Status.ClaimName &&
					meta.IsStatusConditionTrue(r.Status.Conditions, v1alpha1.ConditionOpenShiftAIReady),
				Deleted: !r.DeletionTimestamp.IsZero() ||
					r.Status.Phase == v1alpha1.PhaseExpired || r.Status.Phase == v1alpha1.PhaseReleasing,
			})
		}
		return reservations, nil
	}
}
