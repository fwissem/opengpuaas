package pools

import (
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

func TestMaintenanceSet(t *testing.T) {
	from := time.Date(2026, time.December, 12, 10, 0, 0, 0, time.UTC)
	if MaintenanceSet(nil) != nil {
		t.Error("MaintenanceSet(nil) is not nil")
	}
	got := MaintenanceSet([]v1alpha1.CardMaintenance{{Card: "GPU-1", From: metav1.NewTime(from)}})
	if len(got) != 1 || !got["GPU-1"].Equal(from) {
		t.Errorf("MaintenanceSet = %v", got)
	}
	gps := []v1alpha1.GPUPool{
		{ObjectMeta: metav1.ObjectMeta{Name: "pool-a"}, Spec: v1alpha1.GPUPoolSpec{Maintenance: []v1alpha1.CardMaintenance{{Card: "GPU-1", From: metav1.NewTime(from)}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "pool-b"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "unlisted"}, Spec: v1alpha1.GPUPoolSpec{Maintenance: []v1alpha1.CardMaintenance{{Card: "GPU-9", From: metav1.NewTime(from)}}}},
	}
	all := MaintenanceCards(gps, []string{"pool-a", "pool-b"})
	if len(all) != 1 || len(all["pool-a"]) != 1 {
		t.Errorf("MaintenanceCards = %v, want pool-a only", all)
	}
}

// TestCardHolders: the reservations of the pool that hold a device of the
// card, whole-card reservations on every card they hold, matched by resource
// pool and device; one of another pool, of another resource pool or that no
// longer holds its device is not a holder.
func TestCardHolders(t *testing.T) {
	card := &inventory.Card{Attribute: "GPU-1", Members: []inventory.Device{
		{Name: "gpu-1-p0", Pool: "node-1", Memory: resource.MustParse("40Gi")},
		{Name: "gpu-1-full", Pool: "node-1", Memory: resource.MustParse("80Gi")},
	}}
	ga := func(name, pool, phase, rp string, devices ...string) v1alpha1.GPUReservation {
		a := v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}, Spec: v1alpha1.GPUReservationSpec{Pool: pool}}
		a.Status.Phase, a.Status.ResourcePool, a.Status.Device = v1alpha1.GPUReservationPhase(phase), rp, devices[0]
		if len(devices) > 1 {
			a.Status.Devices = devices
		}
		return a
	}
	gas := []v1alpha1.GPUReservation{
		ga("slice", "pool-a", "Reserved", "node-1", "gpu-1-p0"),
		ga("whole", "pool-a", "Expired", "node-1", "gpu-0-full", "gpu-1-full"),
		ga("releasing", "pool-a", "Releasing", "node-1", "gpu-1-p0"),
		ga("pending", "pool-a", "Pending", "node-1", "gpu-1-p0"),
		ga("other-node", "pool-a", "Reserved", "node-2", "gpu-1-p0"),
		ga("other-pool", "pool-b", "Reserved", "node-1", "gpu-1-p0"),
		ga("other-card", "pool-a", "Reserved", "node-1", "gpu-0-p0"),
	}
	var names []string
	for _, h := range CardHolders(card, "pool-a", gas) {
		names = append(names, h.Name)
	}
	if want := []string{"slice", "whole", "releasing"}; !slices.Equal(names, want) {
		t.Errorf("CardHolders = %v, want %v", names, want)
	}
}
