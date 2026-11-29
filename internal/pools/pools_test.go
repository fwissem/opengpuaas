package pools

import (
	"slices"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func class(name string, exprs ...string) resourcev1.DeviceClass {
	dc := resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: name}}
	for _, e := range exprs {
		dc.Spec.Selectors = append(dc.Spec.Selectors, resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: e}})
	}
	return dc
}

func classPtr(name string, exprs ...string) *resourcev1.DeviceClass {
	c := class(name, exprs...)
	return &c
}

func TestDriverName(t *testing.T) {
	tests := []struct {
		name  string
		class *resourcev1.DeviceClass
		want  string
	}{
		{"double quotes", classPtr("gpu.example.com", `device.driver == "gpu.nvidia.com"`), "gpu.nvidia.com"},
		{"single quotes", classPtr("gpu.example.com", `device.driver == 'sim.example.com'`), "sim.example.com"},
		{"no spaces", classPtr("c", `device.driver=="d.example.com"`), "d.example.com"},
		{"inside a conjunction", classPtr("c", `device.attributes["x"].a == 1 && device.driver == "d.example.com"`), "d.example.com"},
		{"second selector", classPtr("c", `device.attributes["x"].a == 1`, `device.driver == "d.example.com"`), "d.example.com"},
		{"no selector", classPtr("gpu.example.com"), "gpu.example.com"},
		{"selector without driver", classPtr("gpu.example.com", `device.attributes["x"].a == 1`), "gpu.example.com"},
		{"not equals is ignored", classPtr("gpu.example.com", `device.driver != "other"`), "gpu.example.com"},
		{"other field ending in driver", classPtr("gpu.example.com", `my.device.driver == "other"`), "gpu.example.com"},
		{"nil cel", &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "n"}, Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{}}}}, "n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DriverName(tt.class); got != tt.want {
				t.Errorf("DriverName = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBypassing(t *testing.T) {
	classes := []resourcev1.DeviceClass{
		class("gpu-a.example.com", `device.driver == "gpu-a.example.com"`),
		class("gpu-b.example.com", `device.driver == "drv-b.example.com"`),
		class("raw-a", `device.driver == 'gpu-a.example.com'`),
		class("by-attribute", `device.attributes["drv-b.example.com"].model == "X"`),
		class("by-qualified-name", `device.attributes["drv-b.example.com/model"] == "X"`),
		class("everything"),
		class("other-driver", `device.driver == "nic.example.com"`),
		class("prefix-only", `device.driver == "gpu-a.example.com.evil"`),
	}
	got := Bypassing(classes, []string{"gpu-a.example.com", "gpu-b.example.com"})
	want := []Bypass{
		{"raw-a", "gpu-a.example.com"},
		{"by-attribute", "drv-b.example.com"},
		{"by-qualified-name", "drv-b.example.com"},
		{"everything", "drv-b.example.com"},
		{"everything", "gpu-a.example.com"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("Bypassing = %v, want %v", got, want)
	}
	wantMsg := "DeviceClass raw-a selects devices of pool driver gpu-a.example.com but is not a pool; claims through it bypass the GPU portal"
	if len(got) > 0 && got[0].Message() != wantMsg {
		t.Errorf("message = %q, want %q", got[0].Message(), wantMsg)
	}
	if names := Classes(got); !slices.Equal(names, []string{"by-attribute", "by-qualified-name", "everything", "raw-a"}) {
		t.Errorf("Classes = %v", names)
	}
}

// TestBypassingDefaultClasses: default classes of a GPU driver next to a
// pool that selects one product of the same driver.
func TestBypassingDefaultClasses(t *testing.T) {
	classes := []resourcev1.DeviceClass{
		class("a100-80gb", `device.driver == "gpu.nvidia.com" && device.attributes["gpu.nvidia.com"].productName == "A100-80GB"`),
		class("gpu.nvidia.com", `device.driver == 'gpu.nvidia.com' && device.attributes['gpu.nvidia.com'].type == 'gpu'`),
		class("mig.nvidia.com", `device.driver == 'gpu.nvidia.com' && device.attributes['gpu.nvidia.com'].type == 'mig'`),
		class("compute-domain.example.com", `device.driver == "compute-domain.example.com"`),
	}
	if got := Classes(Bypassing(classes, []string{"a100-80gb"})); !slices.Equal(got, []string{"gpu.nvidia.com", "mig.nvidia.com"}) {
		t.Errorf("Classes = %v, want the two default GPU classes", got)
	}
	// Once they are pools, nothing bypasses.
	if got := Bypassing(classes, []string{"a100-80gb", "gpu.nvidia.com", "mig.nvidia.com"}); len(got) != 0 {
		t.Errorf("Bypassing = %v, want none", got)
	}
	// A pool without a DeviceClass has no driver, so it names none.
	if got := Bypassing(classes, []string{"missing.example.com"}); len(got) != 0 {
		t.Errorf("Bypassing = %v with no pool class, want none", got)
	}
}
