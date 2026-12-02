package pools

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// sharingFixture is a cluster as check 17 of scripts/preflight.sh sees it:
// the DeviceClasses (a configuration is an entry of Spec.Config) and, per
// driver, the devices with their allowMultipleAllocations.
type sharingFixture struct {
	name    string
	pools   []string
	classes []resourcev1.DeviceClass
	devices map[string][]resourcev1.Device
}

func withConfig(c resourcev1.DeviceClass) resourcev1.DeviceClass {
	c.Spec.Config = []resourcev1.DeviceClassConfiguration{{}}
	return c
}

func dev(name string, allow *bool) resourcev1.Device {
	return resourcev1.Device{Name: name, AllowMultipleAllocations: allow}
}

func sharingFixtures() []sharingFixture {
	a, b := class("gpu-a.example.com", `device.driver == "gpu-a.example.com"`), class("gpu-b.example.com", `device.driver == "gpu-b.example.com"`)
	other := class("other-vendor", `device.driver == "other.example.com"`)
	return []sharingFixture{
		{"clean", []string{a.Name}, []resourcev1.DeviceClass{a, other}, map[string][]resourcev1.Device{
			"gpu-a.example.com": {dev("d-0", nil), dev("d-1", ptr.To(false))},
		}},
		{"a class with config", []string{a.Name, b.Name}, []resourcev1.DeviceClass{a, withConfig(b)}, map[string][]resourcev1.Device{
			"gpu-a.example.com": {dev("d-0", nil)}, "gpu-b.example.com": {dev("d-1", nil)},
		}},
		{"a device with allowMultipleAllocations", []string{a.Name}, []resourcev1.DeviceClass{a}, map[string][]resourcev1.Device{
			"gpu-a.example.com": {dev("d-0", ptr.To(true)), dev("d-1", nil), dev("d-2", ptr.To(true))},
		}},
		{"a class outside the pools with config, and shared devices of another driver", []string{a.Name}, []resourcev1.DeviceClass{a, withConfig(other)}, map[string][]resourcev1.Device{
			"gpu-a.example.com": {dev("d-0", nil)}, "other.example.com": {dev("o-0", ptr.To(true))},
		}},
		{"both on two drivers", []string{a.Name, b.Name}, []resourcev1.DeviceClass{withConfig(a), b}, map[string][]resourcev1.Device{
			"gpu-a.example.com": {dev("d-0", ptr.To(true))}, "gpu-b.example.com": {dev("d-1", ptr.To(true)), dev("d-2", ptr.To(true))},
		}},
		{"a pool without a class and no slices", []string{a.Name, "missing"}, []resourcev1.DeviceClass{a}, nil},
	}
}

// dump is the input of the check's awk program: what the script prints from
// the cluster (check 17), one pool list and driver list first.
func (f sharingFixture) dump() string {
	drivers, _ := PoolDrivers(f.classes, f.pools)
	var b strings.Builder
	fmt.Fprintf(&b, "@@pools %s\n@@drivers %s\n", strings.Join(f.pools, ","), strings.Join(drivers, ","))
	for _, c := range f.classes {
		b.WriteString("@@class " + c.Name + "\n")
		for range c.Spec.Config {
			b.WriteString("@@config\n")
		}
	}
	b.WriteString("@@slices\n")
	for _, d := range slices.Sorted(maps.Keys(f.devices)) {
		b.WriteString("@@slice " + d + "\n")
		for _, dv := range f.devices[d] {
			// jsonpath prints a field that is absent as nothing.
			allow := ""
			if dv.AllowMultipleAllocations != nil {
				allow = strconv.FormatBool(*dv.AllowMultipleAllocations)
			}
			b.WriteString("@@dev " + dv.Name + " " + allow + "\n")
		}
	}
	return b.String()
}

// want is what check 17 must print for the fixture, from the Go rule: the
// inventory's reading of each pool class and of its driver's devices.
func (f sharingFixture) want(t *testing.T) []string {
	t.Helper()
	var out []string
	shared := map[string]int{}
	for _, name := range f.pools {
		i := slices.IndexFunc(f.classes, func(c resourcev1.DeviceClass) bool { return c.Name == name })
		if i < 0 {
			continue
		}
		drivers, _ := PoolDrivers(f.classes[i:i+1], []string{name})
		if len(drivers) != 1 {
			t.Fatalf("fixture %s: class %s must pin one driver", f.name, name)
		}
		sl := resourcev1.ResourceSlice{
			ObjectMeta: metav1.ObjectMeta{Name: "s"},
			Spec: resourcev1.ResourceSliceSpec{
				Driver: drivers[0], Pool: resourcev1.ResourcePool{Name: "p", Generation: 1, ResourceSliceCount: 1},
				AllNodes: ptr.To(true), Devices: f.devices[drivers[0]],
			},
		}
		p, err := inventory.Build(t.Context(), &f.classes[i], drivers[0], []resourcev1.ResourceSlice{sl}, nil, inventory.Options{})
		if err != nil {
			t.Fatalf("fixture %s: %v", f.name, err)
		}
		if p.ClassHasConfig {
			out = append(out, "@@config "+name)
		}
		shared[drivers[0]] = p.SharedDevices
	}
	for _, d := range slices.Sorted(maps.Keys(shared)) {
		if shared[d] > 0 {
			out = append(out, fmt.Sprintf("@@shared %s %d", d, shared[d]))
		}
	}
	return out
}

// TestPreflightSharingParity runs the awk program of check 17 of
// scripts/preflight.sh on the fixtures and requires what the inventory, which
// sets the GPUPool condition SharingSafe, reads from the same cluster.
func TestPreflightSharingParity(t *testing.T) {
	program := awkProgram(t, "IFS= read -r -d '' sh_awk <<'AWK' || true")
	for _, f := range sharingFixtures() {
		t.Run(f.name, func(t *testing.T) {
			var lines []string
			if out := strings.TrimSpace(runAwk(t, program, f.dump())); out != "" {
				lines = strings.Split(out, "\n")
			}
			if want := f.want(t); !slices.Equal(lines, want) {
				t.Errorf("awk printed\n%q\nwant\n%q", lines, want)
			}
		})
	}
}
