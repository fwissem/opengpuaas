package controller

import (
	"context"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Envtest test of the driver and CUDA versions in the GPUPool status: empty
// (not published) while the slices carry no version attribute, the values
// once pool a's driver publishes them, and empty again when it stops.
func TestGPUPoolDriverVersions(t *testing.T) {
	versionsAre := func(driverVersion, cudaVersion string) func(*v1alpha1.GPUPool) bool {
		return func(gp *v1alpha1.GPUPool) bool {
			return gp.Status.DriverVersion == driverVersion && gp.Status.CUDAVersion == cudaVersion && sizesAre(gp, "20Gi", "80Gi")
		}
	}
	waitGPUPool(t, testDeviceClass, "pool a published without versions", versionsAre("", ""))

	var orig resourcev1.ResourceSlice
	if err := k8sClient.Get(testCtx(t), client.ObjectKey{Name: testDriver + "-" + testSlicePool}, &orig); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := setPoolASlice(ctx, orig.Spec.Devices); err != nil {
			t.Errorf("restore the slice of pool a: %v", err)
			return
		}
		waitGPUPool(t, testDeviceClass, "pool a's versions not published again", versionsAre("", ""))
	})
	devs := make([]resourcev1.Device, 0, len(orig.Spec.Devices))
	for _, d := range orig.Spec.Devices {
		d = *d.DeepCopy()
		d.Attributes["driverVersion"] = resourcev1.DeviceAttribute{VersionValue: ptr.To("580.65.6")}
		d.Attributes["cudaDriverVersion"] = resourcev1.DeviceAttribute{VersionValue: ptr.To("13.0.0")}
		devs = append(devs, d)
	}
	if err := setPoolASlice(testCtx(t), devs); err != nil {
		t.Fatalf("publish the versions on pool a: %v", err)
	}
	waitGPUPool(t, testDeviceClass, "pool a's versions published", versionsAre("580.65.6", "13.0.0"))
	if gp, err := getGPUPool(testCtx(t), testPoolB); err != nil || gp.Status.DriverVersion != "" || gp.Status.CUDAVersion != "" {
		t.Errorf("pool b, whose slices carry no version: %+v, %v", gp.Status, err)
	}
}
