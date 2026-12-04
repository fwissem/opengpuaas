package controller

import (
	"context"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

func versionedDevice(name, driverVersion, cudaVersion string) resourcev1.Device {
	d := testDevice(name, testModelA, "GPU-0", "20Gi")
	d.Attributes["driverVersion"] = resourcev1.DeviceAttribute{VersionValue: ptr.To(driverVersion)}
	d.Attributes["cudaDriverVersion"] = resourcev1.DeviceAttribute{VersionValue: ptr.To(cudaVersion)}
	return d
}

// versionPatchCounter is a writer that only counts status patches: writePoolStatus
// calls nothing else (any other call panics on the nil embedded client).
type versionPatchCounter struct {
	client.Client
	patches int
}

func (c *versionPatchCounter) Status() client.SubResourceWriter { return countingStatus{c: c} }

type countingStatus struct {
	client.SubResourceWriter
	c *versionPatchCounter
}

func (s countingStatus) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	s.c.patches++
	return nil
}

// TestListedPoolStatusVersions: the status carries the pool's versions, keeps
// them inside the start-up grace, clears them when no longer published, and is
// written only when it changes.
func TestListedPoolStatusVersions(t *testing.T) {
	stored := []resourcev1.Device{versionedDevice("d-0", "580.65.6", "13.0.0")}
	for _, tc := range []struct {
		name                 string
		devices              []resourcev1.Device
		noClass, protected   bool
		wantDriver, wantCUDA string
		wantWrites           int
	}{
		{name: "unchanged is not written", devices: stored, wantDriver: "580.65.6", wantCUDA: "13.0.0"},
		{name: "mixed", devices: append(stored[:1:1], versionedDevice("d-1", "570.172.8", "13.0.0")),
			wantDriver: "mixed: 570.172.8 / 580.65.6", wantCUDA: "13.0.0", wantWrites: 1},
		{name: "kept inside the grace", protected: true, wantDriver: "580.65.6", wantCUDA: "13.0.0"},
		{name: "no longer published", devices: []resourcev1.Device{testDevice("d-0", testModelA, "GPU-0", "20Gi")}, wantWrites: 1},
		{name: "no device class", noClass: true, wantWrites: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := gpuPool("pool-x", "", 1)
			obj.Status = listedStatus(obj, fakePool(t, stored...))
			var inv *inventory.Pool
			if !tc.noClass {
				inv = fakePool(t, tc.devices...)
			}
			want := listedStatus
			if tc.protected {
				want = protectedStatus
			}
			st := want(obj, inv)
			if st.DriverVersion != tc.wantDriver || st.CUDAVersion != tc.wantCUDA {
				t.Errorf("versions = %q, %q, want %q, %q", st.DriverVersion, st.CUDAVersion, tc.wantDriver, tc.wantCUDA)
			}
			w := &versionPatchCounter{}
			p := &SizesPublisher{writer: w}
			if err := p.writePoolStatus(t.Context(), obj, st); err != nil {
				t.Fatal(err)
			}
			if w.patches != tc.wantWrites {
				t.Errorf("%d status writes, want %d", w.patches, tc.wantWrites)
			}
		})
	}
}

func TestConfigVersionAttributeDefaults(t *testing.T) {
	c := Config{Pools: []string{"a"}, AllocationPodImage: "img"}
	if err := c.Validate(); err != nil || c.DriverVersionAttribute != "driverVersion" || c.CUDAVersionAttribute != "cudaDriverVersion" {
		t.Errorf("defaults = %q, %q, %v", c.DriverVersionAttribute, c.CUDAVersionAttribute, err)
	}
	c.DriverVersionAttribute = "not an attribute!"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "driver version attribute") {
		t.Errorf("an invalid driver version attribute name: %v, want refused", err)
	}
}
