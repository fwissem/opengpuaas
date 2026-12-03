package controller

import (
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/utils/ptr"
)

func versionedDevice(name, driverVersion, cudaVersion string) resourcev1.Device {
	d := testDevice(name, testModelA, "GPU-0", "20Gi")
	d.Attributes["driverVersion"] = resourcev1.DeviceAttribute{VersionValue: ptr.To(driverVersion)}
	d.Attributes["cudaDriverVersion"] = resourcev1.DeviceAttribute{VersionValue: ptr.To(cudaVersion)}
	return d
}

// The status carries the pool's versions, keeps them inside the start-up
// grace, and is unchanged (so not written, writePoolStatus) while they are.
func TestListedPoolStatusVersions(t *testing.T) {
	obj := gpuPool("pool-x", "", 1)
	same := fakePool(t, versionedDevice("d-0", "580.65.6", "13.0.0"))
	obj.Status = listedStatus(obj, same)
	if obj.Status.DriverVersion != "580.65.6" || obj.Status.CUDAVersion != "13.0.0" {
		t.Fatalf("versions = %q, %q", obj.Status.DriverVersion, obj.Status.CUDAVersion)
	}
	if again := listedStatus(obj, fakePool(t, versionedDevice("d-0", "580.65.6", "13.0.0"))); !equality.Semantic.DeepEqual(again, obj.Status) {
		t.Errorf("status changed with the same versions:\n%+v\n%+v", again, obj.Status)
	}
	if st := listedStatus(obj, fakePool(t, versionedDevice("d-0", "580.65.6", "13.0.0"), versionedDevice("d-1", "570.172.8", "13.0.0"))); st.DriverVersion != "mixed: 570.172.8 / 580.65.6" {
		t.Errorf("mixed driver version = %q", st.DriverVersion)
	}
	if st := protectedStatus(obj, fakePool(t)); st.DriverVersion != "580.65.6" || st.CUDAVersion != "13.0.0" {
		t.Errorf("inside the grace the versions were not kept: %q, %q", st.DriverVersion, st.CUDAVersion)
	}
	if st := listedStatus(obj, fakePool(t, testDevice("d-0", testModelA, "GPU-0", "20Gi"))); st.DriverVersion != "" || st.CUDAVersion != "" {
		t.Errorf("versions no longer published still written: %q, %q", st.DriverVersion, st.CUDAVersion)
	}
	if st := listedStatus(obj, nil); st.DriverVersion != "" || st.CUDAVersion != "" {
		t.Errorf("versions written without a DeviceClass: %q, %q", st.DriverVersion, st.CUDAVersion)
	}
}

func TestConfigVersionAttributeDefaults(t *testing.T) {
	c := Config{Pools: []string{"a"}, AllocationPodImage: "img"}
	if err := c.Validate(); err != nil || c.DriverVersionAttribute != "driverVersion" || c.CUDAVersionAttribute != "cudaDriverVersion" {
		t.Errorf("defaults = %q, %q, %v", c.DriverVersionAttribute, c.CUDAVersionAttribute, err)
	}
	c.DriverVersionAttribute = "not an attribute!"
	if err := c.Validate(); err == nil {
		t.Error("an invalid driver version attribute name is accepted")
	}
}
