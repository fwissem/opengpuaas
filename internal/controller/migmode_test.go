package controller

import (
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// TestMigGate is the table of design section 3: a new placement waits when
// the setting and the detected mode disagree, or the driver is Mixed; None
// (whole GPUs only) and Unknown (nothing readable) never wait.
func TestMigGate(t *testing.T) {
	const (
		toStatic  = "the cluster is set to Static MIG but the driver publishes dynamic MIG devices"
		toDynamic = "the cluster is set to Dynamic MIG but the driver publishes static MIG devices"
	)
	for _, tt := range []struct {
		setting, detected inventory.Mode
		want              string
	}{
		{inventory.ModeStatic, inventory.ModeNone, ""},
		{inventory.ModeStatic, inventory.ModeUnknown, ""},
		{inventory.ModeStatic, inventory.ModeStatic, ""},
		{inventory.ModeStatic, inventory.ModeDynamic, toStatic},
		{inventory.ModeStatic, inventory.ModeMixed, "the cluster is set to Static MIG but the driver publishes static and dynamic MIG devices at once"},
		{inventory.ModeDynamic, inventory.ModeNone, ""},
		{inventory.ModeDynamic, inventory.ModeUnknown, ""},
		{inventory.ModeDynamic, inventory.ModeStatic, toDynamic},
		{inventory.ModeDynamic, inventory.ModeDynamic, ""},
		{inventory.ModeDynamic, inventory.ModeMixed, "the cluster is set to Dynamic MIG but the driver publishes static and dynamic MIG devices at once"},
	} {
		if got := migGate(tt.setting, tt.detected); got != tt.want {
			t.Errorf("migGate(%q, %q) = %q, want %q", tt.setting, tt.detected, got, tt.want)
		}
	}
	// The message of a waiting reservation, verbatim from design section 3.
	want := "pool gpu-a.example.com: the cluster is set to Static MIG but the driver publishes dynamic MIG devices; " +
		"no new reservation on this pool until an administrator aligns the setting or the driver. Reservations already running are not affected."
	if got := migMismatchMessage("gpu-a.example.com", toStatic); got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
	// The pool condition's reason.
	for _, tt := range []struct {
		setting, detected inventory.Mode
		want              string
	}{
		{inventory.ModeStatic, inventory.ModeDynamic, "SettingStatic"},
		{inventory.ModeDynamic, inventory.ModeStatic, "SettingDynamic"},
		{inventory.ModeStatic, inventory.ModeMixed, "Mixed"},
		{inventory.ModeDynamic, inventory.ModeMixed, "Mixed"},
		{inventory.ModeStatic, inventory.ModeStatic, "Aligned"},
		{inventory.ModeDynamic, inventory.ModeNone, "Aligned"},
	} {
		if got := migMismatchReason(tt.setting, tt.detected); got != tt.want {
			t.Errorf("migMismatchReason(%q, %q) = %q, want %q", tt.setting, tt.detected, got, tt.want)
		}
	}
}

// TestDevicePublishedRule: a reserved device is published while the newest
// generation of its resource pool lists it with the memory reserved; gone,
// or there with another memory, it is not; with no slice of the resource
// pool, or its newest generation incomplete (a driver restarting), nothing
// is known.
func TestDevicePublishedRule(t *testing.T) {
	dev := func(name, memory string) resourcev1.Device {
		return resourcev1.Device{Name: name, Capacity: map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{
			"memory": {Value: resource.MustParse(memory)},
		}}
	}
	slice := func(pool string, gen, count int64, devs ...resourcev1.Device) resourcev1.ResourceSlice {
		return resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{
			Driver: "a", Pool: resourcev1.ResourcePool{Name: pool, Generation: gen, ResourceSliceCount: count}, Devices: devs,
		}}
	}
	all := []resourcev1.ResourceSlice{
		slice("n1", 1, 1, dev("d0", "40Gi"), dev("d1", "40Gi")),
		slice("n1", 2, 1, dev("d0", "20Gi"), dev("d2", "40Gi")),
		slice("n2", 3, 2, dev("d0", "40Gi")), // one slice of two: being published
		slice("n3", 1, 1, dev("d0", "40Gi")),
	}
	q := resource.MustParse("40Gi")
	for _, tt := range []struct {
		pool, device     string
		memory           resource.Quantity
		published, known bool
	}{
		{"n1", "d2", q, true, true},
		{"n1", "d1", q, false, true},                            // only in an older generation
		{"n1", "d0", q, false, true},                            // another memory now
		{"n1", "d0", resource.Quantity{}, true, true},           // no memory to compare
		{"n2", "d0", q, false, false},                           // incomplete
		{"n9", "d0", q, false, false},                           // no slice
		{"n3", "d0", resource.MustParse("40960Mi"), true, true}, // the same size written otherwise
	} {
		res := resourcev1.DeviceRequestAllocationResult{Driver: "a", Pool: tt.pool, Device: tt.device}
		published, known := devicePublished(all, res, tt.memory)
		if published != tt.published || known != tt.known {
			t.Errorf("devicePublished(%s/%s, %s) = %v, %v; want %v, %v", tt.pool, tt.device, tt.memory.String(), published, known, tt.published, tt.known)
		}
	}
}
