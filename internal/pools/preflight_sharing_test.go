package pools

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// sharingFixture is a cluster as check 17 of scripts/preflight.sh sees it:
// the DeviceClasses (a configuration is an entry of Spec.Config) and, per
// driver, its slices (resource pool, generation and devices with their
// allowMultipleAllocations), in the order oc lists them.
type sharingFixture struct {
	name    string
	pools   []string
	classes []resourcev1.DeviceClass
	slices  map[string][]resourcev1.ResourceSlice
}

// slice is one slice of resource pool pool at generation gen of count slices.
func slice(pool string, gen, count int64, devs ...resourcev1.Device) resourcev1.ResourceSlice {
	return resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{
		Pool: resourcev1.ResourcePool{Name: pool, Generation: gen, ResourceSliceCount: count}, AllNodes: ptr.To(true), Devices: devs,
	}}
}

// soleSlice is the only slice of a resource pool.
func soleSlice(devs ...resourcev1.Device) []resourcev1.ResourceSlice {
	return []resourcev1.ResourceSlice{slice("p", 1, 1, devs...)}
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
		{"clean", []string{a.Name}, []resourcev1.DeviceClass{a, other}, map[string][]resourcev1.ResourceSlice{
			"gpu-a.example.com": soleSlice(dev("d-0", nil), dev("d-1", ptr.To(false))),
		}},
		{"a class with config", []string{a.Name, b.Name}, []resourcev1.DeviceClass{a, withConfig(b)}, map[string][]resourcev1.ResourceSlice{
			"gpu-a.example.com": soleSlice(dev("d-0", nil)), "gpu-b.example.com": soleSlice(dev("d-1", nil)),
		}},
		{"a device with allowMultipleAllocations", []string{a.Name}, []resourcev1.DeviceClass{a}, map[string][]resourcev1.ResourceSlice{
			"gpu-a.example.com": soleSlice(dev("d-0", ptr.To(true)), dev("d-1", nil), dev("d-2", ptr.To(true))),
		}},
		{"a class outside the pools with config, and shared devices of another driver", []string{a.Name}, []resourcev1.DeviceClass{a, withConfig(other)}, map[string][]resourcev1.ResourceSlice{
			"gpu-a.example.com": soleSlice(dev("d-0", nil)), "other.example.com": soleSlice(dev("o-0", ptr.To(true))),
		}},
		{"both on two drivers", []string{a.Name, b.Name}, []resourcev1.DeviceClass{withConfig(a), b}, map[string][]resourcev1.ResourceSlice{
			"gpu-a.example.com": soleSlice(dev("d-0", ptr.To(true))), "gpu-b.example.com": soleSlice(dev("d-1", ptr.To(true)), dev("d-2", ptr.To(true))),
		}},
		// The newest generation of a resource pool counts, and a device named
		// twice in it once (the first); another resource pool is counted on its own.
		{"two generations and a duplicate", []string{a.Name}, []resourcev1.DeviceClass{a}, map[string][]resourcev1.ResourceSlice{
			"gpu-a.example.com": {
				slice("p", 1, 1, dev("old-0", ptr.To(true)), dev("old-1", ptr.To(true))),
				slice("p", 2, 2, dev("d-0", ptr.To(true)), dev("d-1", nil)),
				slice("p", 2, 2, dev("d-0", ptr.To(true)), dev("d-2", ptr.To(true))),
				slice("q", 1, 1, dev("d-0", ptr.To(true))),
			},
		}},
		{"a shared device only in an older generation", []string{a.Name}, []resourcev1.DeviceClass{a}, map[string][]resourcev1.ResourceSlice{
			"gpu-a.example.com": {slice("p", 1, 1, dev("d-0", ptr.To(true))), slice("p", 2, 1, dev("d-0", nil))},
		}},
		{"a duplicate whose first is not shared", []string{a.Name}, []resourcev1.DeviceClass{a}, map[string][]resourcev1.ResourceSlice{
			"gpu-a.example.com": {slice("p", 1, 2, dev("d-0", nil)), slice("p", 1, 2, dev("d-0", ptr.To(true)))},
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
	for _, d := range slices.Sorted(maps.Keys(f.slices)) {
		for _, s := range f.slices[d] {
			fmt.Fprintf(&b, "@@slice %s %s %d\n", d, s.Spec.Pool.Name, s.Spec.Pool.Generation)
			for _, dv := range s.Spec.Devices {
				// jsonpath prints a field that is absent as nothing.
				allow := ""
				if dv.AllowMultipleAllocations != nil {
					allow = strconv.FormatBool(*dv.AllowMultipleAllocations)
				}
				b.WriteString("@@dev " + dv.Name + " " + allow + "\n")
			}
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
		var sl []resourcev1.ResourceSlice
		for j, s := range f.slices[drivers[0]] {
			s = *s.DeepCopy()
			s.Name, s.Spec.Driver = fmt.Sprintf("s%02d", j), drivers[0]
			sl = append(sl, s)
		}
		p, err := inventory.Build(t.Context(), &f.classes[i], drivers[0], sl, nil, inventory.Options{})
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
