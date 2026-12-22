package attach

import (
	"context"
	"errors"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/openshiftai"
)

// ReadTimeout bounds one read of the reservations. It is under the webhook's
// timeout (3 s), so that a late API server gives a failed call with its cause
// in the log, not a call cut off.
const ReadTimeout = 2 * time.Second

// FromCluster reads the reservations through reader, which must not cache: a
// cache would attach a claim to a reservation released a moment ago.
func FromCluster(reader client.Reader, timeout time.Duration) Reservations {
	return func(ctx context.Context, namespace string) ([]openshiftai.Reservation, error) {
		if namespace == "" {
			return nil, errors.New("no namespace")
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		var list v1alpha1.GPUReservationList
		if err := reader.List(ctx, &list, client.InNamespace(namespace)); err != nil {
			return nil, err
		}
		reservations := make([]openshiftai.Reservation, 0, len(list.Items))
		for i := range list.Items {
			r := &list.Items[i]
			reservations = append(reservations, openshiftai.Reservation{
				ClaimName: r.Status.ClaimName,
				Marked:    r.Spec.OpenShiftAI,
				Reserved:  r.Status.Phase == v1alpha1.PhaseReserved,
				Deleted: !r.DeletionTimestamp.IsZero() ||
					r.Status.Phase == v1alpha1.PhaseExpired || r.Status.Phase == v1alpha1.PhaseReleasing,
			})
		}
		return reservations, nil
	}
}
