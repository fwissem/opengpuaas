package controller

import (
	"context"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/utils/ptr"

	"github.com/fwissem/dra-gpu-portal/internal/inventory"
	"github.com/fwissem/dra-gpu-portal/internal/placement"
)

// TestCardSelectorGuard: a 20Gi device of the pool that lacks the card
// attribute (as a non-MIG device lacks parentUUID on NVIDIA) is not part of
// the preferred card in the inventory, and the preferred selector, evaluated
// with the scheduler's CEL library, does not match it rather than failing:
// the claim can still fall back to "any". Without the presence guard the
// evaluation fails. To re-check on the real scheduler with real GPUs.
func TestCardSelectorGuard(t *testing.T) {
	const driver = "gpu.example.com"
	dev := func(name string, card *string) resourcev1.Device {
		d := resourcev1.Device{
			Name:     name,
			Capacity: map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse("20Gi")}},
		}
		if card != nil {
			d.Attributes = map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"uuid": {StringValue: card}}
		}
		return d
	}
	slices := []resourcev1.ResourceSlice{{
		ObjectMeta: metav1.ObjectMeta{Name: "s"},
		Spec: resourcev1.ResourceSliceSpec{
			Driver: driver, AllNodes: ptr.To(true),
			Pool:    resourcev1.ResourcePool{Name: "node", Generation: 1, ResourceSliceCount: 1},
			Devices: []resourcev1.Device{dev("gpu-0-a", ptr.To("GPU-0")), dev("gpu-0-b", ptr.To("GPU-0")), dev("plain", nil)},
		},
	}}
	class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "pool"}}
	// One device of GPU-0 is taken, so GPU-0 is the fuller card.
	taken := resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
		Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Request: "gpu", Driver: driver, Pool: "node", Device: "gpu-0-a"}}},
	}}}
	pool, err := inventory.Build(context.Background(), class, driver, slices, []resourcev1.ResourceClaim{taken}, inventory.Options{CardAttribute: "uuid"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range pool.Cards {
		if c.ID == "GPU-0" && (len(c.Devices) != 2 || c.Attribute != "GPU-0") {
			t.Errorf("card GPU-0 = %+v, want devices gpu-0-a and gpu-0-b only", c)
		}
		if c.ID == "plain" && c.Attribute != "" {
			t.Errorf("the device without the attribute is a card with attribute %q, want none", c.Attribute)
		}
	}
	choice, ok := placement.Choose(pool, resource.MustParse("20Gi"))
	if !ok || choice.Card.Attribute != "GPU-0" {
		t.Fatalf("Choose = %+v, %v; want GPU-0", choice.Card, ok)
	}

	size := CELSelector(driver, resource.MustParse("20Gi"))
	guarded := preferredSelector(driver, &cardPreference{Attribute: "uuid", Value: choice.Card.Attribute}, size)
	if want := `"uuid" in device.attributes["gpu.example.com"] && device.attributes["gpu.example.com"].uuid == "GPU-0" && ` + size; guarded != want {
		t.Errorf("preferred selector = %s, want %s", guarded, want)
	}
	unguarded := `device.attributes["gpu.example.com"].uuid == "GPU-0" && ` + size

	cache := dracel.NewCache(4, dracel.Features{EnableConsumableCapacity: true, EnableListTypeAttributes: true})
	eval := func(expr string, d resourcev1.Device) (bool, error) {
		c := cache.GetOrCompile(expr)
		if c.Error != nil {
			t.Fatalf("compile %s: %v", expr, c.Error)
		}
		ok, _, err := c.DeviceMatches(context.Background(), dracel.Device{Driver: driver, Attributes: d.Attributes, Capacity: d.Capacity})
		return ok, err
	}
	devs := slices[0].Spec.Devices
	if ok, err := eval(guarded, devs[1]); err != nil || !ok {
		t.Errorf("guarded selector on a free device of GPU-0: %v, %v; want a match", ok, err)
	}
	if ok, err := eval(guarded, devs[2]); err != nil || ok {
		t.Errorf("guarded selector on the device without the attribute: %v, %v; want no match and no error", ok, err)
	}
	if _, err := eval(unguarded, devs[2]); err == nil {
		t.Error("unguarded selector on the device without the attribute: no error; the guard would not be needed")
	}
	intGuarded := CardSelector(driver, "index", "3", true)
	if ok, err := eval(intGuarded, devs[2]); err != nil || ok {
		t.Errorf("guarded integer selector on the device without the attribute: %v, %v; want no match and no error", ok, err)
	}
}
