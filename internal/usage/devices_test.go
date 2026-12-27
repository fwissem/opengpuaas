package usage

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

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

// The phase H card (lab, 7 Dec 2026): an A100-SXM4-80GB cut all-balanced by
// MIG Manager, as the DRA driver v0.5.1 published it (uuid, parentUUID and
// profile; no GPU instance id) and as dcgm-exporter 4.9 served it (testdata).
const phaseHCard = "GPU-d27f47e7-e7f6-8719-4a4f-94de4adc7f2e"

func phaseHSlice(gen int64, extra ...resourcev1.Device) resourcev1.ResourceSlice {
	mig := func(name, profile, uuid string) resourcev1.Device {
		return dev(name, map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"type": str("mig"),
			"parentUUID": str(phaseHCard), "profile": str(profile), "uuid": str(uuid), "productName": str("NVIDIA A100-SXM4-80GB")})
	}
	devs := []resourcev1.Device{
		mig("gpu-0-mig-3g40gb-9-4", "3g.40gb", "MIG-ecf52c26-f5a8-5066-83e1-0a169dd736c1"),
		mig("gpu-0-mig-2g20gb-14-0", "2g.20gb", "MIG-6bfe4742-fc97-5262-a759-edc076934afe"),
		mig("gpu-0-mig-1g10gb-19-2", "1g.10gb", "MIG-aec14e34-b84c-5c58-af22-55aad446656a"),
		mig("gpu-0-mig-1g10gb-19-3", "1g.10gb", "MIG-270bc1f1-db57-52db-a6c2-5d6c7a51e2b3"),
	}
	return slice("gpu.nvidia.com", "node-gpu", gen, append(devs, extra...)...)
}

// phaseHReadings are the readings of the testdata series, plus extra series.
func phaseHReadings(t *testing.T, extra string) map[Device]Reading {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "dcgm-exporter-4.9-a100-mig.prom"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := parseSeries(string(raw)+extra, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestMatchProfiles: with no GPU instance attribute, a slice is matched to
// the exporter's GPU instance by its MIG profile when that profile is the
// only one of its kind on the card and both sides show the same layout
// (decision 59). The two 1g.10gb slices of the phase H layout cannot be told
// apart (the GPU instance id does not follow the placement), so they stay
// unknown; so does every slice of a card whose two sides differ.
func TestMatchProfiles(t *testing.T) {
	const driver = "gpu.nvidia.com"
	a := Attributes{UUID: []string{"parentUUID", "uuid"}, Profile: "profile"}
	of := func(idx DeviceIndex, name string) (Device, bool) {
		devs, ok := DevicesOf([]resourcev1.DeviceRequestAllocationResult{result(driver, "node-gpu", name)}, idx, a)
		if !ok {
			return Device{}, false
		}
		return devs[0], true
	}
	t.Run("phase H layout", func(t *testing.T) {
		idx := IndexDevices([]resourcev1.ResourceSlice{phaseHSlice(1)})
		readings := phaseHReadings(t, "")
		idx.MatchProfiles(readings, a, nil)
		for name, gi := range map[string]string{"gpu-0-mig-3g40gb-9-4": "1", "gpu-0-mig-2g20gb-14-0": "5"} {
			d, ok := of(idx, name)
			if !ok || d != (Device{UUID: phaseHCard, Instance: gi}) {
				t.Errorf("%s = %+v, %v; want GPU instance %s of its card", name, d, ok, gi)
			}
			if _, ok := Lookup(readings, []Device{d}); !ok {
				t.Errorf("%s: no reading for %+v", name, d)
			}
		}
		for _, name := range []string{"gpu-0-mig-1g10gb-19-2", "gpu-0-mig-1g10gb-19-3"} {
			if d, ok := of(idx, name); ok {
				t.Errorf("%s = %+v; want unknown: two 1g.10gb instances on the card", name, d)
			}
		}
	})
	t.Run("before MatchProfiles", func(t *testing.T) {
		idx := IndexDevices([]resourcev1.ResourceSlice{phaseHSlice(1)})
		if d, ok := of(idx, "gpu-0-mig-3g40gb-9-4"); ok {
			t.Errorf("3g.40gb = %+v; want unknown until matched", d)
		}
	})
	for _, tc := range []struct {
		name   string
		slices []resourcev1.ResourceSlice
		extra  string
	}{
		{"the exporter shows an instance the slices do not", []resourcev1.ResourceSlice{phaseHSlice(1)},
			`DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID="` + phaseHCard + `",GPU_I_ID="9",GPU_I_PROFILE="MIG 1g.10gb"} 0` + "\n"},
		{"an instance read with two profiles (a re-cut in the window)", []resourcev1.ResourceSlice{phaseHSlice(1)},
			`DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID="` + phaseHCard + `",GPU_I_ID="1",GPU_I_PROFILE="MIG 2g.20gb"} 0` + "\n"},
		{"an instance without a profile", []resourcev1.ResourceSlice{phaseHSlice(1)},
			`DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID="` + phaseHCard + `",GPU_I_ID="2"} 0` + "\n"},
		{"the slices show a device the exporter does not", []resourcev1.ResourceSlice{phaseHSlice(1,
			dev("gpu-0-mig-1g10gb-19-6", map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
				"parentUUID": str(phaseHCard), "profile": str("1g.20gb"), "uuid": str("MIG-X")}))}, ""},
		{"a slice of the card without a profile", []resourcev1.ResourceSlice{phaseHSlice(1,
			dev("gpu-0-mig-x", map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
				"parentUUID": str(phaseHCard), "uuid": str("MIG-Y")}))}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := IndexDevices(tc.slices)
			idx.MatchProfiles(phaseHReadings(t, tc.extra), a, nil)
			if d, ok := of(idx, "gpu-0-mig-3g40gb-9-4"); ok {
				t.Errorf("3g.40gb = %+v; want unknown: the two sides of the card differ", d)
			}
		})
	}
	t.Run("one instance read with the two profiles of the layout", func(t *testing.T) {
		// A re-cut reused id 1: its old and new series fill the new layout's
		// two profiles while the second instance has no series yet.
		two := slice(driver, "node-gpu", 1,
			dev("gpu-0-mig-3g40gb-9-4", map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
				"parentUUID": str(phaseHCard), "profile": str("3g.40gb"), "uuid": str("MIG-A")}),
			dev("gpu-0-mig-2g20gb-14-0", map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
				"parentUUID": str(phaseHCard), "profile": str("2g.20gb"), "uuid": str("MIG-B")}))
		readings, err := parseSeries(`DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID="`+phaseHCard+`",GPU_I_ID="1",GPU_I_PROFILE="MIG 3g.40gb"} 0
DCGM_FI_DEV_FB_USED_BYTES{UUID="`+phaseHCard+`",GPU_I_ID="1",GPU_I_PROFILE="MIG 2g.20gb"} 0
`, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		idx := IndexDevices([]resourcev1.ResourceSlice{two})
		idx.MatchProfiles(readings, a, nil)
		for _, name := range []string{"gpu-0-mig-3g40gb-9-4", "gpu-0-mig-2g20gb-14-0"} {
			if d, ok := of(idx, name); ok {
				t.Errorf("%s = %+v; want unknown: one instance cannot be two slices", name, d)
			}
		}
	})
	t.Run("a pool whose generation just changed is not matched", func(t *testing.T) {
		idx := IndexDevices([]resourcev1.ResourceSlice{phaseHSlice(3)})
		if g := idx.Generations(); g[PoolRef{Driver: driver, Pool: "node-gpu"}] != 3 {
			t.Errorf("Generations = %v, want node-gpu at 3", g)
		}
		idx.MatchProfiles(phaseHReadings(t, ""), a, map[PoolRef]bool{{Driver: driver, Pool: "node-gpu"}: true})
		if d, ok := of(idx, "gpu-0-mig-3g40gb-9-4"); ok {
			t.Errorf("3g.40gb = %+v; want unknown while the pool's new generation is younger than the window", d)
		}
	})
	t.Run("an older generation of the pool is not counted", func(t *testing.T) {
		old := slice(driver, "node-gpu", 1, dev("gpu-0-mig-7g80gb-0-0", map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			"parentUUID": str(phaseHCard), "profile": str("7g.80gb"), "uuid": str("MIG-OLD")}))
		idx := IndexDevices([]resourcev1.ResourceSlice{old, phaseHSlice(2)})
		idx.MatchProfiles(phaseHReadings(t, ""), a, nil)
		if d, ok := of(idx, "gpu-0-mig-3g40gb-9-4"); !ok || d.Instance != "1" {
			t.Errorf("3g.40gb = %+v, %v; want GPU instance 1", d, ok)
		}
	})
	t.Run("an instance attribute wins", func(t *testing.T) {
		idx := IndexDevices([]resourcev1.ResourceSlice{phaseHSlice(1)})
		idx.MatchProfiles(phaseHReadings(t, ""), a, nil)
		withAttr := a
		withAttr.Instance = "productName" // any attribute the device carries
		devs, ok := DevicesOf([]resourcev1.DeviceRequestAllocationResult{result(driver, "node-gpu", "gpu-0-mig-3g40gb-9-4")}, idx, withAttr)
		if !ok || devs[0].Instance != "NVIDIA A100-SXM4-80GB" {
			t.Errorf("DevicesOf = %+v, %v; want the attribute's value", devs, ok)
		}
	})
	t.Run("no profile attribute configured", func(t *testing.T) {
		idx := IndexDevices([]resourcev1.ResourceSlice{phaseHSlice(1)})
		noProfile := Attributes{UUID: a.UUID}
		idx.MatchProfiles(phaseHReadings(t, ""), noProfile, nil)
		if devs, ok := DevicesOf([]resourcev1.DeviceRequestAllocationResult{result(driver, "node-gpu", "gpu-0-mig-3g40gb-9-4")}, idx, noProfile); ok {
			t.Errorf("DevicesOf = %+v; want unknown", devs)
		}
	})
}
