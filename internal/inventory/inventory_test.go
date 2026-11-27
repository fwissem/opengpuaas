package inventory

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// The fixtures follow the simulated driver (hack/sim-driver): devices
// gpu-<i>-partition-<j> and gpu-<i>-full with a memory capacity, consuming the
// memory and compute counters of the counter set gpu-<i>-counters, which a
// separate slice of the same resource pool publishes.
const (
	driver = "gpu-a.example.com"
	model  = "SIM-A-80GB"
	node   = "node-a"
)

var opts = Options{ProductAttribute: "model", CardAttribute: "uuid"}

func q(s string) resource.Quantity { return resource.MustParse(s) }

func class(exprs ...string) *resourcev1.DeviceClass {
	c := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "pool-a"}}
	for _, e := range exprs {
		c.Spec.Selectors = append(c.Spec.Selectors, resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: e}})
	}
	return c
}

// simClass is a pool class as deploy/base of the simulated driver has it.
func simClass() *resourcev1.DeviceClass {
	return class(fmt.Sprintf(`device.driver == %q && device.attributes[%q].model == %q`, driver, driver, model))
}

func counters(memory string, compute int64) map[string]resourcev1.Counter {
	return map[string]resourcev1.Counter{
		"memory":  {Value: q(memory)},
		"compute": {Value: *resource.NewQuantity(compute, resource.DecimalSI)},
	}
}

func device(name, memory, card string, consumes ...resourcev1.DeviceCounterConsumption) resourcev1.Device {
	d := resourcev1.Device{
		Name: name,
		Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			"model": {StringValue: ptr.To(model)},
		},
		Capacity:         map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: q(memory)}},
		ConsumesCounters: consumes,
	}
	if card != "" {
		d.Attributes["uuid"] = resourcev1.DeviceAttribute{StringValue: ptr.To(card)}
	}
	return d
}

// simCards returns the slices of a simulated pool: n cards of parts
// partitions of 80Gi/parts each plus the full card, with counters.
func simCards(n, parts int) []resourcev1.ResourceSlice {
	per := 80 / parts
	var sets []resourcev1.CounterSet
	var devs []resourcev1.Device
	for i := range n {
		set := fmt.Sprintf("gpu-%d-counters", i)
		uuid := fmt.Sprintf("GPU-%d", i)
		sets = append(sets, resourcev1.CounterSet{Name: set, Counters: counters("80Gi", int64(parts))})
		for j := range parts {
			devs = append(devs, device(fmt.Sprintf("gpu-%d-partition-%d", i, j), fmt.Sprintf("%dGi", per), uuid,
				resourcev1.DeviceCounterConsumption{CounterSet: set, Counters: counters(fmt.Sprintf("%dGi", per), 1)}))
		}
		devs = append(devs, device(fmt.Sprintf("gpu-%d-full", i), "80Gi", uuid,
			resourcev1.DeviceCounterConsumption{CounterSet: set, Counters: counters("80Gi", int64(parts))}))
	}
	return []resourcev1.ResourceSlice{
		{
			ObjectMeta: metav1.ObjectMeta{Name: node + "-counters"},
			Spec:       resourcev1.ResourceSliceSpec{Driver: driver, Pool: pool(1), NodeName: ptr.To(node), SharedCounters: sets},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: node + "-devices"},
			Spec:       resourcev1.ResourceSliceSpec{Driver: driver, Pool: pool(1), NodeName: ptr.To(node), Devices: devs},
		},
	}
}

func pool(gen int64) resourcev1.ResourcePool {
	return resourcev1.ResourcePool{Name: node, Generation: gen, ResourceSliceCount: 2}
}

func devicesSlice(name string, devs ...resourcev1.Device) resourcev1.ResourceSlice {
	return resourcev1.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       resourcev1.ResourceSliceSpec{Driver: driver, Pool: pool(1), AllNodes: ptr.To(true), Devices: devs},
	}
}

// allocated returns one allocated claim per device of the driver's pool node.
func allocated(devices ...string) []resourcev1.ResourceClaim {
	var claims []resourcev1.ResourceClaim
	for i, d := range devices {
		claims = append(claims, allocatedOn(fmt.Sprintf("claim-%d", i), driver, node, d))
	}
	return claims
}

func allocatedOn(name, drv, pool, dev string) resourcev1.ResourceClaim {
	return resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
			Results: []resourcev1.DeviceRequestAllocationResult{{Request: "gpu", Driver: drv, Pool: pool, Device: dev}},
		}}},
	}
}

// sizes renders the sizes as "memory:free/total", smallest first.
func sizes(p *Pool) string {
	var parts []string
	for _, s := range p.Sizes {
		parts = append(parts, fmt.Sprintf("%s:%d/%d", s.Memory.String(), s.Free, s.Total))
	}
	return strings.Join(parts, " ")
}

func build(t *testing.T, c *resourcev1.DeviceClass, sl []resourcev1.ResourceSlice, claims []resourcev1.ResourceClaim) *Pool {
	t.Helper()
	p, err := Build(context.Background(), c, driver, sl, claims, opts)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return p
}

func TestBuildSizesAndFree(t *testing.T) {
	other := device("other-model", "40Gi", "GPU-X")
	other.Attributes["model"] = resourcev1.DeviceAttribute{StringValue: ptr.To("SIM-B-80GB")}
	noModel := device("no-model", "40Gi", "GPU-Y")
	delete(noModel.Attributes, "model")
	foreign := devicesSlice("foreign", device("foreign-0", "40Gi", "GPU-Z"))
	foreign.Spec.Driver = "gpu-b.example.com"
	old := devicesSlice("old", device("old-0", "10Gi", "GPU-OLD"))
	old.Spec.Pool.Name = "node-old"
	newer := devicesSlice("newer", device("new-0", "20Gi", "GPU-NEW"))
	newer.Spec.Pool.Name, newer.Spec.Pool.Generation = "node-old", 2

	tests := []struct {
		name   string
		slices []resourcev1.ResourceSlice
		claims []resourcev1.ResourceClaim
		want   string
	}{
		{"two cards of four partitions, nothing allocated", simCards(2, 4), nil, "20Gi:8/8 80Gi:2/2"},
		{"one card of two partitions", simCards(1, 2), nil, "40Gi:2/2 80Gi:1/1"},
		{"full device allocated: its card has no free partition",
			simCards(2, 4), allocated("gpu-0-full"), "20Gi:4/8 80Gi:1/2"},
		{"three of four partitions allocated: one partition free, no full card",
			simCards(1, 4), allocated("gpu-0-partition-0", "gpu-0-partition-1", "gpu-0-partition-3"), "20Gi:1/4 80Gi:0/1"},
		{"one partition allocated blocks the full device only",
			simCards(1, 2), allocated("gpu-0-partition-0"), "40Gi:1/2 80Gi:0/1"},
		{"full device of the only card allocated: no partition free although none is allocated",
			simCards(1, 2), allocated("gpu-0-full"), "40Gi:0/2 80Gi:0/1"},
		{"a device named by two claims is counted once",
			simCards(1, 4), allocated("gpu-0-partition-0", "gpu-0-partition-0"), "20Gi:3/4 80Gi:0/1"},
		{"allocation of another driver or resource pool is ignored",
			simCards(1, 2), []resourcev1.ResourceClaim{
				allocatedOn("b", "gpu-b.example.com", node, "gpu-0-full"),
				allocatedOn("c", driver, "node-z", "gpu-0-full"),
			}, "40Gi:2/2 80Gi:1/1"},
		{"claim without allocation is ignored",
			simCards(1, 2), []resourcev1.ResourceClaim{{ObjectMeta: metav1.ObjectMeta{Name: "pending"}}}, "40Gi:2/2 80Gi:1/1"},
		{"devices without counters",
			[]resourcev1.ResourceSlice{devicesSlice("plain", device("d-0", "40Gi", "GPU-0"), device("d-1", "40Gi", "GPU-0"), device("d-2", "80Gi", "GPU-1"))},
			allocated("d-0"), "40Gi:1/2 80Gi:1/1"},
		{"devices of another model, without the model attribute or of another driver are not in the pool",
			[]resourcev1.ResourceSlice{devicesSlice("mixed", device("d-0", "20Gi", "GPU-0"), other, noModel), foreign},
			nil, "20Gi:1/1"},
		{"only the newest generation of a resource pool counts",
			[]resourcev1.ResourceSlice{old, newer}, nil, "20Gi:1/1"},
		{"no slices", nil, nil, ""},
		{"one size written in several ways is one size",
			[]resourcev1.ResourceSlice{devicesSlice("spellings", device("d-0", "40Gi", "GPU-0"), device("d-1", "40960Mi", "GPU-0"),
				device("d-2", "42949672960", "GPU-0"), device("d-3", "80Gi", "GPU-1"))},
			nil, "40Gi:3/3 80Gi:1/1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := build(t, simClass(), tt.slices, tt.claims)
			if got := sizes(p); got != tt.want {
				t.Errorf("sizes = %q, want %q", got, tt.want)
			}
		})
	}
}

// A device allocated through another class still consumes its card's
// counters: here a 40Gi device of another model on the same counter set,
// which with one partition fills the card.
func TestBuildCountsConsumptionOfDevicesOutsideThePool(t *testing.T) {
	sl := simCards(1, 2)
	outside := device("gpu-0-other", "40Gi", "GPU-0",
		resourcev1.DeviceCounterConsumption{CounterSet: "gpu-0-counters", Counters: counters("40Gi", 1)})
	outside.Attributes["model"] = resourcev1.DeviceAttribute{StringValue: ptr.To("OTHER")}
	sl[1].Spec.Devices = append(sl[1].Spec.Devices, outside)

	p := build(t, simClass(), sl, allocated("gpu-0-other"))
	if got, want := sizes(p), "40Gi:2/2 80Gi:0/1"; got != want {
		t.Errorf("sizes = %q, want %q", got, want)
	}
	p = build(t, simClass(), sl, allocated("gpu-0-other", "gpu-0-partition-0"))
	if got, want := sizes(p), "40Gi:0/2 80Gi:0/1"; got != want {
		t.Errorf("sizes = %q, want %q", got, want)
	}
}

func TestBuildCards(t *testing.T) {
	p := build(t, simClass(), simCards(2, 2), allocated("gpu-0-partition-1"))
	if len(p.Cards) != 2 {
		t.Fatalf("cards = %+v, want 2", p.Cards)
	}
	c := p.Cards[0]
	if c.ID != node+"/gpu-0-counters" || !slices.Equal(c.Devices, []string{"gpu-0-full", "gpu-0-partition-0", "gpu-0-partition-1"}) {
		t.Errorf("card 0 = %s %v", c.ID, c.Devices)
	}
	if mem := c.Remaining["memory"]; mem.Cmp(q("40Gi")) != 0 {
		t.Errorf("card 0 remaining memory = %s, want 40Gi", mem.String())
	}
	if comp := c.Remaining["compute"]; comp.Value() != 1 {
		t.Errorf("card 0 remaining compute = %s, want 1", comp.String())
	}
	if mem := p.Cards[1].Remaining["memory"]; mem.Cmp(q("80Gi")) != 0 {
		t.Errorf("card 1 remaining memory = %s, want 80Gi", mem.String())
	}

	// Without counters the card attribute groups the devices, and a device
	// without it is its own card.
	plain := []resourcev1.ResourceSlice{devicesSlice("plain", device("d-0", "40Gi", "GPU-0"), device("d-1", "40Gi", "GPU-0"), device("d-2", "40Gi", ""))}
	p = build(t, simClass(), plain, nil)
	var got []string
	for _, c := range p.Cards {
		got = append(got, fmt.Sprintf("%s=%v remaining=%v", c.ID, c.Devices, c.Remaining != nil))
	}
	want := []string{"GPU-0=[d-0 d-1] remaining=false", "d-2=[d-2] remaining=false"}
	if !slices.Equal(got, want) {
		t.Errorf("cards = %v, want %v", got, want)
	}
}

func TestPoolHelpers(t *testing.T) {
	p := build(t, simClass(), simCards(1, 2), allocated("gpu-0-partition-0"))
	if p.Name != "pool-a" || p.Driver != driver || p.Model != model {
		t.Errorf("name, driver, model = %q, %q, %q", p.Name, p.Driver, p.Model)
	}
	if got := strings.Join(p.SizeNames(), ", "); got != "40Gi, 80Gi" {
		t.Errorf("SizeNames = %q", got)
	}
	tests := []struct {
		size    string
		offers  bool
		nearest string // "" when none
		free    int
	}{
		{"40Gi", true, "80Gi", 1},
		{"80Gi", true, "", 0},
		{"30Gi", false, "40Gi", 0},
		{"10Gi", false, "40Gi", 0},
		{"120Gi", false, "", 0},
		{"40960Mi", true, "80Gi", 1}, // the same quantity, written otherwise
	}
	for _, tt := range tests {
		t.Run(tt.size, func(t *testing.T) {
			size := q(tt.size)
			if got := p.Offers(size); got != tt.offers {
				t.Errorf("Offers = %v, want %v", got, tt.offers)
			}
			n, ok := p.NearestLarger(size)
			if got := map[bool]string{true: n.String(), false: ""}[ok]; got != tt.nearest {
				t.Errorf("NearestLarger = %q, want %q", got, tt.nearest)
			}
			if got := p.FreeFor(size); got != tt.free {
				t.Errorf("FreeFor = %d, want %d", got, tt.free)
			}
		})
	}
}

func TestBuildModel(t *testing.T) {
	other := device("d-1", "40Gi", "GPU-1")
	other.Attributes["model"] = resourcev1.DeviceAttribute{StringValue: ptr.To("OTHER")}
	sl := []resourcev1.ResourceSlice{devicesSlice("s", device("d-0", "40Gi", "GPU-0"), other)}
	// A class that selects by driver only takes both models: no single model.
	p := build(t, class(fmt.Sprintf("device.driver == %q", driver)), sl, nil)
	if p.Model != "" || sizes(p) != "40Gi:2/2" {
		t.Errorf("model = %q, sizes = %q, want no model and 40Gi:2/2", p.Model, sizes(p))
	}
}

func TestBuildSelectors(t *testing.T) {
	sl := simCards(1, 2)
	tests := []struct {
		name  string
		class *resourcev1.DeviceClass
		want  string
	}{
		{"no selector selects every device of the driver", class(), "40Gi:2/2 80Gi:1/1"},
		{"two selectors must both match", class(fmt.Sprintf("device.driver == %q", driver), `device.capacity["`+driver+`"].memory == quantity("40Gi")`), "40Gi:2/2"},
		{"a selector on another driver matches nothing", class(`device.driver == "gpu-b.example.com"`), ""},
		{"an attribute lookup that fails matches nothing", class(`device.attributes["` + driver + `"].missing == "x"`), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sizes(build(t, tt.class, sl, nil)); got != tt.want {
				t.Errorf("sizes = %q, want %q", got, tt.want)
			}
		})
	}

	if _, err := Build(context.Background(), class(`device.driver ==`), driver, sl, nil, opts); err == nil {
		t.Error("a selector that does not compile: no error")
	}
}

// A counter set that is not published, or a counter missing from it, does
// not fit.
func TestBuildUnpublishedCounters(t *testing.T) {
	sl := simCards(1, 2)
	sl[0].Spec.SharedCounters[0].Counters = map[string]resourcev1.Counter{"memory": {Value: q("80Gi")}} // no compute
	if got, want := sizes(build(t, simClass(), sl, nil)), "40Gi:0/2 80Gi:0/1"; got != want {
		t.Errorf("without the compute counter: sizes = %q, want %q", got, want)
	}
	if got, want := sizes(build(t, simClass(), sl[1:], nil)), "40Gi:0/2 80Gi:0/1"; got != want {
		t.Errorf("without the counter slice: sizes = %q, want %q", got, want)
	}
}

// TestBuildCardSizesAndAttribute checks what a card reports for placement:
// its free devices per size, what its counter set offers, and the card
// attribute its devices share, as a string or an integer, or none when they
// disagree.
func TestBuildCardSizesAndAttribute(t *testing.T) {
	p := build(t, simClass(), simCards(2, 4), allocated("gpu-1-partition-0", "gpu-1-partition-2"))
	if len(p.Cards) != 2 {
		t.Fatalf("cards = %d, want 2", len(p.Cards))
	}
	c0, c1 := p.Cards[0], p.Cards[1]
	if c0.Attribute != "GPU-0" || c0.AttributeInt || c1.Attribute != "GPU-1" {
		t.Errorf("attributes = %q (int %v), %q; want GPU-0, GPU-1", c0.Attribute, c0.AttributeInt, c1.Attribute)
	}
	if got, want := c1.FreeFor(q("20Gi")), 2; got != want {
		t.Errorf("card 1 free 20Gi = %d, want %d", got, want)
	}
	if got := c1.FreeFor(q("80Gi")); got != 0 {
		t.Errorf("card 1 free 80Gi = %d, want 0 (its partitions are in use)", got)
	}
	if got, want := c0.FreeDevices(), 5; got != want || c0.TotalDevices() != 5 {
		t.Errorf("card 0 devices = %d free of %d, want %d of 5", got, c0.TotalDevices(), want)
	}
	if got, want := c1.FreeDevices(), 2; got != want {
		t.Errorf("card 1 free devices = %d, want %d", got, want)
	}
	if mem := c1.Capacity["memory"]; mem.Cmp(q("80Gi")) != 0 {
		t.Errorf("card 1 memory offered = %s, want 80Gi", mem.String())
	}
	if mem := c1.Remaining["memory"]; mem.Cmp(q("40Gi")) != 0 {
		t.Errorf("card 1 memory remaining = %s, want 40Gi", mem.String())
	}

	// An integer card attribute, and devices that disagree.
	sl := simCards(2, 2)
	for i := range sl[1].Spec.Devices {
		d := &sl[1].Spec.Devices[i]
		if strings.HasPrefix(d.Name, "gpu-0-") {
			d.Attributes["uuid"] = resourcev1.DeviceAttribute{IntValue: ptr.To(int64(7))}
		}
	}
	sl[1].Spec.Devices[len(sl[1].Spec.Devices)-1].Attributes["uuid"] = resourcev1.DeviceAttribute{StringValue: ptr.To("GPU-other")}
	p = build(t, simClass(), sl, nil)
	if c := p.Cards[0]; c.Attribute != "7" || !c.AttributeInt {
		t.Errorf("card 0 attribute = %q (int %v), want the integer 7", c.Attribute, c.AttributeInt)
	}
	if c := p.Cards[1]; c.Attribute != "" {
		t.Errorf("card 1 attribute = %q, want none: its devices disagree", c.Attribute)
	}
}
