package inventory

import (
	"context"
	"fmt"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/utils/ptr"
)

// versioned returns a device of the pool with the two version attributes;
// an empty value leaves the attribute out.
func versioned(name, driverVersion, cudaVersion string) resourcev1.Device {
	d := device(name, "40Gi", name)
	if driverVersion != "" {
		d.Attributes["driverVersion"] = resourcev1.DeviceAttribute{VersionValue: ptr.To(driverVersion)}
	}
	if cudaVersion != "" {
		d.Attributes["cudaDriverVersion"] = resourcev1.DeviceAttribute{VersionValue: ptr.To(cudaVersion)}
	}
	return d
}

func TestBuildVersions(t *testing.T) {
	t.Parallel()
	// A valid semantic version: the scheduler's CEL library refuses a
	// device whose version attribute does not parse.
	long := "1.0.0-" + strings.Repeat("a", 40)
	for _, tc := range []struct {
		name         string
		devices      []resourcev1.Device
		driver, cuda string
	}{
		{name: "all agree", devices: []resourcev1.Device{versioned("d-0", "580.65.6", "13.0.0"), versioned("d-1", "580.65.6", "13.0.0")},
			driver: "580.65.6", cuda: "13.0.0"},
		{name: "not published", devices: []resourcev1.Device{versioned("d-0", "", ""), versioned("d-1", "", "")}},
		{name: "mixed", devices: []resourcev1.Device{versioned("d-0", "580.65.6", "13.0.0"), versioned("d-1", "570.172.8", "13.0.0")},
			driver: "mixed: 570.172.8 / 580.65.6", cuda: "13.0.0"},
		{name: "missing on one device", devices: []resourcev1.Device{versioned("d-0", "580.65.6", "13.0.0"), versioned("d-1", "580.65.6", "")},
			driver: "580.65.6", cuda: "mixed: 13.0.0 / not published"},
		{name: "over-long value truncated", devices: []resourcev1.Device{versioned("d-0", long, "13.0.0")},
			driver: long[:maxVersionLength], cuda: "13.0.0"},
		{name: "mixed list bounded", devices: []resourcev1.Device{versioned("d-0", "1.0.0", ""), versioned("d-1", "2.0.0", ""),
			versioned("d-2", "3.0.0", ""), versioned("d-3", "4.0.0", ""), versioned("d-4", "5.0.0", ""), versioned("d-5", "6.0.0", "")},
			driver: "mixed: 1.0.0 / 2.0.0 / 3.0.0 / 4.0.0 and 2 more"},
		{name: "not published kept beyond the bound", devices: []resourcev1.Device{versioned("d-0", "1.0.0", ""), versioned("d-1", "2.0.0", ""),
			versioned("d-2", "3.0.0", ""), versioned("d-3", "4.0.0", ""), versioned("d-4", "5.0.0", ""), versioned("d-5", "", "")},
			driver: "mixed: 1.0.0 / 2.0.0 / 3.0.0 / 4.0.0 and 1 more, some not published"},
		{name: "four values and not published", devices: []resourcev1.Device{versioned("d-0", "1.0.0", ""), versioned("d-1", "2.0.0", ""),
			versioned("d-2", "3.0.0", ""), versioned("d-3", "4.0.0", ""), versioned("d-4", "", "")},
			driver: "mixed: 1.0.0 / 2.0.0 / 3.0.0 / 4.0.0, some not published"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := build(t, simClass(), []resourcev1.ResourceSlice{devicesSlice("s", tc.devices...)}, nil)
			if p.DriverVersion != tc.driver || p.CUDAVersion != tc.cuda {
				t.Errorf("versions = %q, %q, want %q, %q", p.DriverVersion, p.CUDAVersion, tc.driver, tc.cuda)
			}
			if len(p.DriverVersion) > MaxVersionsLength || len(p.CUDAVersion) > MaxVersionsLength {
				t.Errorf("versions longer than %d: %q, %q", MaxVersionsLength, p.DriverVersion, p.CUDAVersion)
			}
		})
	}
}

// TestBuildVersionsAttributes: a string attribute counts as well, names come
// from the options, and devices outside the pool do not count.
func TestBuildVersionsAttributes(t *testing.T) {
	t.Parallel()
	d := device("d-0", "40Gi", "GPU-0")
	d.Attributes["drv"] = resourcev1.DeviceAttribute{StringValue: ptr.To("535.1")}
	d.Attributes["cuda"] = resourcev1.DeviceAttribute{StringValue: ptr.To("12.2")}
	outside := versioned("d-1", "999.0.0", "99.0.0")
	outside.Attributes["model"] = resourcev1.DeviceAttribute{StringValue: ptr.To("OTHER")}
	o := opts
	o.DriverVersionAttribute, o.CUDAVersionAttribute = "drv", "cuda"
	p, err := Build(context.Background(), simClass(), driver, []resourcev1.ResourceSlice{devicesSlice("s", d, outside)}, nil, o)
	if err != nil {
		t.Fatal(err)
	}
	if p.DriverVersion != "535.1" || p.CUDAVersion != "12.2" {
		t.Errorf("versions = %q, %q, want 535.1, 12.2", p.DriverVersion, p.CUDAVersion)
	}
}

func TestVersionAttributeDefaults(t *testing.T) {
	t.Parallel()
	if got := fmt.Sprint(Options{}.driverVersionAttribute(), " ", Options{}.cudaVersionAttribute()); got != "driverVersion cudaDriverVersion" {
		t.Errorf("defaults = %q", got)
	}
	if DefaultDriverVersionAttribute != "driverVersion" || DefaultCUDAVersionAttribute != "cudaDriverVersion" {
		t.Errorf("default names %q, %q", DefaultDriverVersionAttribute, DefaultCUDAVersionAttribute)
	}
}
