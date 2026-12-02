package usage

import (
	"slices"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/utils/ptr"
)

func str(s string) resourcev1.DeviceAttribute {
	return resourcev1.DeviceAttribute{StringValue: ptr.To(s)}
}

func num(n int64) resourcev1.DeviceAttribute {
	return resourcev1.DeviceAttribute{IntValue: ptr.To(n)}
}

func slice(driver, pool string, gen int64, devs ...resourcev1.Device) resourcev1.ResourceSlice {
	return resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{
		Driver: driver, Pool: resourcev1.ResourcePool{Name: pool, Generation: gen}, Devices: devs,
	}}
}

func dev(name string, attrs map[resourcev1.QualifiedName]resourcev1.DeviceAttribute) resourcev1.Device {
	return resourcev1.Device{Name: name, Attributes: attrs}
}

func result(driver, pool, device string) resourcev1.DeviceRequestAllocationResult {
	return resourcev1.DeviceRequestAllocationResult{Request: "gpu", Driver: driver, Pool: pool, Device: device}
}

func TestDevicesOfSimulated(t *testing.T) {
	const driver = "gpu-a.example.com"
	idx := IndexDevices([]resourcev1.ResourceSlice{slice(driver, "node-a", 1,
		dev("gpu-0-partition-2", map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"uuid": str("GPU-A-0"), "partition": num(2)}),
		// The full device carries no partition: a whole card.
		dev("gpu-0-full", map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{driver + "/uuid": str("GPU-A-0")}),
	)})
	a := Attributes{UUID: []string{"uuid"}, Instance: "partition"}
	got, ok := DevicesOf([]resourcev1.DeviceRequestAllocationResult{result(driver, "node-a", "gpu-0-partition-2")}, idx, a)
	if !ok || len(got) != 1 || got[0] != (Device{UUID: "GPU-A-0", Instance: "2"}) {
		t.Errorf("partition: %v, %v; want GPU-A-0 instance 2", got, ok)
	}
	got, ok = DevicesOf([]resourcev1.DeviceRequestAllocationResult{result(driver, "node-a", "gpu-0-full")}, idx, a)
	if !ok || len(got) != 1 || got[0] != (Device{UUID: "GPU-A-0"}) {
		t.Errorf("full device: %v, %v; want GPU-A-0, whole card", got, ok)
	}
}

func TestDevicesOfNVIDIA(t *testing.T) {
	const driver = "gpu.nvidia.com"
	idx := IndexDevices([]resourcev1.ResourceSlice{
		// A newer generation of the same pool replaces the older one, in
		// whatever order the slices come.
		slice(driver, "node-1", 2,
			dev("mig-1g", map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
				"parentUUID": str("GPU-P"), "uuid": str("MIG-1"), "gpuInstance": num(3)}),
			dev("gpu-1", map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"uuid": str("GPU-W")})),
		slice(driver, "node-1", 1, dev("mig-1g", map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			"parentUUID": str("GPU-P"), "uuid": str("MIG-1"), "gpuInstance": num(7)})),
	})
	withInstance := Attributes{UUID: []string{"parentUUID", "uuid"}, Instance: "gpuInstance"}
	results := []resourcev1.DeviceRequestAllocationResult{result(driver, "node-1", "mig-1g"), result(driver, "node-1", "gpu-1")}
	got, ok := DevicesOf(results, idx, withInstance)
	want := []Device{{UUID: "GPU-P", Instance: "3"}, {UUID: "GPU-W"}}
	if !ok || !slicesEqual(got, want) {
		t.Errorf("MIG and whole GPU: %v, %v; want %v", got, ok, want)
	}
	// No instance attribute known (O6): a MIG slice cannot be told from its
	// card, so it is unknown; a whole GPU is still known.
	noInstance := Attributes{UUID: []string{"parentUUID", "uuid"}}
	if got, ok := DevicesOf(results[:1], idx, noInstance); ok {
		t.Errorf("MIG without an instance attribute: %v, want unknown", got)
	}
	if got, ok := DevicesOf(results[1:], idx, noInstance); !ok || !slicesEqual(got, []Device{{UUID: "GPU-W"}}) {
		t.Errorf("whole GPU without an instance attribute: %v, %v; want GPU-W", got, ok)
	}
}

func TestDevicesOfUnknown(t *testing.T) {
	const driver = "gpu-a.example.com"
	idx := IndexDevices([]resourcev1.ResourceSlice{slice(driver, "node-a", 1,
		dev("no-uuid", map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"partition": num(0)}),
		dev("bool-part", map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			"uuid": str("GPU-A"), "partition": {BoolValue: ptr.To(true)}}),
	)})
	a := Attributes{UUID: []string{"uuid"}, Instance: "partition"}
	for _, tc := range []struct {
		name    string
		results []resourcev1.DeviceRequestAllocationResult
	}{
		{"no allocation", nil},
		{"device not in any slice", []resourcev1.DeviceRequestAllocationResult{result(driver, "node-a", "gone")}},
		{"other driver", []resourcev1.DeviceRequestAllocationResult{result("other.example.com", "node-a", "no-uuid")}},
		{"no uuid attribute", []resourcev1.DeviceRequestAllocationResult{result(driver, "node-a", "no-uuid")}},
		{"instance attribute of an unknown type", []resourcev1.DeviceRequestAllocationResult{result(driver, "node-a", "bool-part")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := DevicesOf(tc.results, idx, a); ok {
				t.Errorf("DevicesOf = %v, want unknown", got)
			}
		})
	}
}

func slicesEqual(a, b []Device) bool { return slices.Equal(a, b) }
