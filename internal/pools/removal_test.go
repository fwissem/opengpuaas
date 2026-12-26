package pools

import (
	"reflect"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func TestPoolRemovalBlockers(t *testing.T) {
	t.Parallel()
	reservation := func(ns, name, pool string) v1alpha1.GPUReservation {
		return v1alpha1.GPUReservation{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec:       v1alpha1.GPUReservationSpec{Pool: pool},
		}
	}
	claim := func(ns, name string, requests ...resourcev1.DeviceRequest) resourcev1.ResourceClaim {
		return resourcev1.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec:       resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: requests}},
		}
	}
	exact := func(pool string) resourcev1.DeviceRequest {
		return resourcev1.DeviceRequest{Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: pool}}
	}
	alternative := resourcev1.DeviceRequest{FirstAvailable: []resourcev1.DeviceSubRequest{
		{DeviceClassName: "pool-ab"}, {DeviceClassName: "pool-a"}, {DeviceClassName: "pool-a"},
	}}
	reservations := []v1alpha1.GPUReservation{
		reservation("ns-b", "waiting", "pool-a"),
		reservation("ns-a", "releasing", "pool-a"),
		reservation("ns-a", "unrelated", "pool-ab"),
	}
	now := metav1.Now()
	reservations[0].Status.Phase = v1alpha1.PhasePending
	reservations[1].Status.Phase = v1alpha1.PhaseReleasing
	reservations[1].DeletionTimestamp = &now
	claims := []resourcev1.ResourceClaim{
		claim("ns-b", "alternatives", alternative),
		claim("ns-a", "exact", exact("pool-a")),
		claim("ns-z", "multiple", exact("pool-ab"), exact("pool-a")),
		claim("ns-a", "other", exact("pool-ab")),
		claim("ns-b", "empty"),
	}
	claims[1].DeletionTimestamp = &now
	got, err := PoolRemovalBlockers("pool-a", reservations, claims)
	if err != nil {
		t.Fatal(err)
	}
	wantReservations := []types.NamespacedName{{Namespace: "ns-a", Name: "releasing"}, {Namespace: "ns-b", Name: "waiting"}}
	wantClaims := []types.NamespacedName{{Namespace: "ns-a", Name: "exact"}, {Namespace: "ns-b", Name: "alternatives"}, {Namespace: "ns-z", Name: "multiple"}}
	if !reflect.DeepEqual(got.Reservations, wantReservations) || !reflect.DeepEqual(got.Claims, wantClaims) {
		t.Fatalf("blockers = %#v, want reservations %#v and claims %#v", got, wantReservations, wantClaims)
	}
	if got.Empty() {
		t.Fatal("pool with blockers reported empty")
	}
	for _, tc := range []struct {
		name         string
		reservations []v1alpha1.GPUReservation
		claims       []resourcev1.ResourceClaim
	}{
		{"reservation alone", reservations[:1], nil},
		{"claim alone", nil, claims[:1]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PoolRemovalBlockers("pool-a", tc.reservations, tc.claims)
			if err != nil || got.Empty() {
				t.Fatalf("pool with one remaining object reported empty: %#v, %v", got, err)
			}
		})
	}
	for _, phase := range []v1alpha1.GPUReservationPhase{
		v1alpha1.PhaseReserved, v1alpha1.PhaseExpired, v1alpha1.PhaseFailed,
	} {
		t.Run(string(phase), func(t *testing.T) {
			remaining := reservation("ns-a", "still-exists", "pool-a")
			remaining.Status.Phase = phase
			got, err := PoolRemovalBlockers("pool-a", []v1alpha1.GPUReservation{remaining}, nil)
			if err != nil || len(got.Reservations) != 1 || got.Empty() {
				t.Fatalf("existing reservation in phase %s did not block removal: %#v, %v", phase, got, err)
			}
		})
	}
	got, err = PoolRemovalBlockers("pool-a", reservations[2:], claims[3:])
	if err != nil || !got.Empty() {
		t.Fatalf("unrelated objects block the drained pool: %#v, %v", got, err)
	}
	if _, err := PoolRemovalBlockers("", nil, nil); err == nil {
		t.Fatal("empty pool identity accepted")
	}
}
