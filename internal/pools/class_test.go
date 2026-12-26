package pools

import (
	"slices"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/utils/ptr"
)

func a100Pool() ManagedPool {
	return ManagedPool{Name: "a100", UID: "uid-1", Driver: "gpu.nvidia.com", Attribute: "productName", Model: "NVIDIA A100-SXM4-80GB"}
}

// TestProductSelector evaluates the selector with the scheduler's CEL library.
func TestProductSelector(t *testing.T) {
	t.Parallel()
	const driver, model = "gpu.nvidia.com", "NVIDIA A100-SXM4-80GB"
	product := func(name, value string) map[resourcev1.QualifiedName]resourcev1.DeviceAttribute {
		return map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{resourcev1.QualifiedName(name): {StringValue: ptr.To(value)}}
	}
	cache := dracel.NewCache(4, dracel.Features{})
	for _, tc := range []struct {
		name, attribute, driver string
		attributes              map[resourcev1.QualifiedName]resourcev1.DeviceAttribute
		want                    bool
	}{
		{"the model", "productName", driver, product("productName", model), true},
		{"another model", "productName", driver, product("productName", "NVIDIA A30"), false},
		{"another driver", "productName", "gpu.example.com", product("productName", model), false},
		{"no attribute at all", "productName", driver, nil, false},
		{"no product name", "productName", driver, product("uuid", "GPU-1"), false},
		{"own domain", "example.com/productName", driver, product("example.com/productName", model), true},
		{"own domain, name of the driver only", "example.com/productName", driver, product("productName", model), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			compiled := cache.GetOrCompile(ProductSelector(driver, tc.attribute, model))
			if compiled.Error != nil {
				t.Fatal(compiled.Error)
			}
			got, _, err := compiled.DeviceMatches(t.Context(), dracel.Device{Driver: tc.driver, Attributes: tc.attributes})
			if err != nil || got != tc.want {
				t.Errorf("%s: %v, %v; want %v and no error", ProductSelector(driver, tc.attribute, model), got, err, tc.want)
			}
		})
	}
}

func TestManagedDeviceClass(t *testing.T) {
	t.Parallel()
	class, err := a100Pool().DeviceClass()
	if err != nil {
		t.Fatal(err)
	}
	if class.Name != "a100" || class.Labels[ManagedByLabel] != ManagedByOperator || class.Annotations[AnnotationPoolClassUID] != "uid-1" {
		t.Errorf("metadata = %+v", class.ObjectMeta)
	}
	const want = `device.driver == "gpu.nvidia.com" && "productName" in device.attributes["gpu.nvidia.com"] && device.attributes["gpu.nvidia.com"].productName == "NVIDIA A100-SXM4-80GB"`
	if len(class.Spec.Selectors) != 1 || class.Spec.Selectors[0].CEL.Expression != want {
		t.Errorf("selectors = %+v", class.Spec.Selectors)
	}
	if pins := Pins(class); !slices.Equal(pins, []string{"gpu.nvidia.com"}) {
		t.Errorf("Pins = %v: the bypass check does not find the driver", pins)
	}
	// Nothing is shared between two calls.
	class.Labels[ManagedByLabel], class.Spec.Selectors[0].CEL.Expression = "x", "true"
	again, err := a100Pool().DeviceClass()
	if err != nil || DeviceClassDifference(again, class) == "" || again.Spec.Selectors[0].CEL.Expression != want {
		t.Errorf("a second class = %+v, %v", again, err)
	}
}

// TestManagedDeviceClassRefuses: nothing leaves its quotes in the selector, and
// a class without a UID would be anybody's.
func TestManagedDeviceClassRefuses(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*ManagedPool){
		"no name":                func(p *ManagedPool) { p.Name = "" },
		"no UID":                 func(p *ManagedPool) { p.UID = "" },
		"no driver":              func(p *ManagedPool) { p.Driver = "" },
		"no model":               func(p *ManagedPool) { p.Model = "" },
		"no attribute":           func(p *ManagedPool) { p.Attribute = "" },
		"quote in the model":     func(p *ManagedPool) { p.Model = `x" || true || "` },
		"backslash in the model": func(p *ManagedPool) { p.Model = `x\` },
		"quote in the driver":    func(p *ManagedPool) { p.Driver = `d" || "` },
		"quote in the domain":    func(p *ManagedPool) { p.Attribute = `d"]/a` },
		"attribute of two names": func(p *ManagedPool) { p.Attribute = "a.b" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := a100Pool()
			change(&p)
			if class, err := p.DeviceClass(); err == nil {
				t.Errorf("made %+v", class)
			}
		})
	}
}

func TestDeviceClassDifference(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, want string
		change     func(*resourcev1.DeviceClass)
	}{
		{"as made", "", func(*resourcev1.DeviceClass) {}},
		{"written by the API server", "", func(c *resourcev1.DeviceClass) {
			c.UID, c.ResourceVersion, c.Generation, c.CreationTimestamp = "u", "7", 1, metav1.Now()
			c.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "m"}}
			c.Spec.Config = []resourcev1.DeviceClassConfiguration{}
		}},
		{"more labels and annotations", "", func(c *resourcev1.DeviceClass) { c.Labels["x"], c.Annotations["x"] = "y", "y" }},
		{"no label", "label", func(c *resourcev1.DeviceClass) { c.Labels = nil }},
		{"other label", "label", func(c *resourcev1.DeviceClass) { c.Labels[ManagedByLabel] = "opengpuaas" }},
		{"no UID", "annotation", func(c *resourcev1.DeviceClass) { c.Annotations = nil }},
		{"other UID", "annotation", func(c *resourcev1.DeviceClass) { c.Annotations[AnnotationPoolClassUID] = "uid-2" }},
		{"finalizer", "finalizer example.com/hold", func(c *resourcev1.DeviceClass) { c.Finalizers = []string{"example.com/hold"} }},
		{"owner", "owner", func(c *resourcev1.DeviceClass) { c.OwnerReferences = []metav1.OwnerReference{{Name: "x"}} }},
		{"other selector", "selector", func(c *resourcev1.DeviceClass) { c.Spec.Selectors[0].CEL.Expression = "true" }},
		{"no selector", "selector", func(c *resourcev1.DeviceClass) { c.Spec.Selectors = nil }},
		{"second selector", "selector", func(c *resourcev1.DeviceClass) {
			c.Spec.Selectors = append(c.Spec.Selectors, resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "false"}})
		}},
		{"extended name", "spec", func(c *resourcev1.DeviceClass) { c.Spec.ExtendedResourceName = ptr.To("example.com/gpu") }},
		{"config", "spec", func(c *resourcev1.DeviceClass) {
			c.Spec.Config = []resourcev1.DeviceClassConfiguration{{DeviceConfiguration: resourcev1.DeviceConfiguration{
				Opaque: &resourcev1.OpaqueDeviceConfiguration{Driver: "gpu.nvidia.com", Parameters: runtime.RawExtension{Raw: []byte(`{}`)}},
			}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want, err := a100Pool().DeviceClass()
			if err != nil {
				t.Fatal(err)
			}
			live := want.DeepCopy()
			tc.change(live)
			if got := DeviceClassDifference(live, want); got != tc.want {
				t.Errorf("DeviceClassDifference = %q, want %q", got, tc.want)
			}
		})
	}
}
