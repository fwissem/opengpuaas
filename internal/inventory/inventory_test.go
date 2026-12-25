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
		Spec:       resourcev1.ResourceSliceSpec{Driver: driver, Pool: resourcev1.ResourcePool{Name: node, Generation: 1, ResourceSliceCount: 1}, AllNodes: ptr.To(true), Devices: devs},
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

// adminOn is a claim whose results hold the devices of the driver's pool
// node with admin access.
func adminOn(name string, devs ...string) resourcev1.ResourceClaim {
	c := resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "nvidia-gpu-operator"},
		Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{}}}
	for _, d := range devs {
		c.Status.Allocation.Devices.Results = append(c.Status.Allocation.Devices.Results,
			resourcev1.DeviceRequestAllocationResult{Request: "admin-gpus", Driver: driver, Pool: node, Device: d, AdminAccess: ptr.To(true)})
	}
	return c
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
	t.Parallel()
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
		// Kubernetes does not count an admin-access allocation as in use
		// (the GPU Operator's DCGM exporter holds every GPU that way).
		{"admin-access allocations are not in use",
			simCards(1, 2), []resourcev1.ResourceClaim{adminOn("dcgm", "gpu-0-full", "gpu-0-partition-0")}, "40Gi:2/2 80Gi:1/1"},
		{"an admin-access result next to a plain one: only the plain one counts",
			simCards(1, 2), []resourcev1.ResourceClaim{adminOn("dcgm", "gpu-0-full"), allocatedOn("mine", driver, node, "gpu-0-partition-0")}, "40Gi:1/2 80Gi:0/1"},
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
			t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	want := []string{"GPU-0=[d-0 d-1] remaining=false", "node-a/device/d-2=[d-2] remaining=false"}
	if !slices.Equal(got, want) {
		t.Errorf("cards = %v, want %v", got, want)
	}
}

func TestPoolHelpers(t *testing.T) {
	t.Parallel()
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
			t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	sl := simCards(1, 2)
	tests := []struct {
		name  string
		class *resourcev1.DeviceClass
		want  string
	}{
		{"no selector selects every device of the driver", class(), "40Gi:2/2 80Gi:1/1"},
		{"two selectors must both match", class(fmt.Sprintf("device.driver == %q", driver), `device.capacity["`+driver+`"].memory == quantity("40Gi")`), "40Gi:2/2"},
		{"a whole-card class selects the full devices only", class(fmt.Sprintf(`device.driver == %q && device.attributes[%q].model == %q && device.capacity[%q].memory == quantity("80Gi")`,
			driver, driver, model, driver)), "80Gi:1/1"},
		{"a selector on another driver matches nothing", class(`device.driver == "gpu-b.example.com"`), ""},
		{"an attribute lookup that fails matches nothing", class(`device.attributes["` + driver + `"].missing == "x"`), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// serial: one slice fixture shared by the rows; Quantity.String caches in place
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
	t.Parallel()
	sl := simCards(1, 2)
	sl[0].Spec.SharedCounters[0].Counters = map[string]resourcev1.Counter{"memory": {Value: q("80Gi")}} // no compute
	if got, want := sizes(build(t, simClass(), sl, nil)), "40Gi:0/2 80Gi:0/1"; got != want {
		t.Errorf("without the compute counter: sizes = %q, want %q", got, want)
	}
	// The devices slice alone, published as the whole generation.
	devices := sl[1].DeepCopy()
	devices.Spec.Pool.ResourceSliceCount = 1
	if got, want := sizes(build(t, simClass(), []resourcev1.ResourceSlice{*devices}, nil)), "40Gi:0/2 80Gi:0/1"; got != want {
		t.Errorf("without the counter slice: sizes = %q, want %q", got, want)
	}
}

// TestBuildCardSizesAndAttribute checks what a card reports for placement:
// its free devices per size, what its counter set offers, and the card
// attribute its devices share, as a string or an integer, or none when they
// disagree.
func TestBuildCardSizesAndAttribute(t *testing.T) {
	t.Parallel()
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

// TestBuildFullCardOnly: a card reserved for whole-card use offers only its
// full size. Its free partitions are held back, on the card and in the
// pool's free counts, which name the cards holding them back; its full
// device stays free. The published sizes do not change. A reserved identity
// that names no card changes nothing.
func TestBuildFullCardOnly(t *testing.T) {
	t.Parallel()
	marked := opts
	marked.FullCardOnly = map[string]bool{"GPU-1": true, "GPU-404": true}
	p, err := Build(context.Background(), simClass(), driver, simCards(2, 4), allocated("gpu-0-partition-0"), marked)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := sizes(p), "20Gi:3/8 80Gi:1/2"; got != want {
		t.Errorf("sizes = %q, want %q (card 1's partitions held back, its full device free)", got, want)
	}
	if s, _ := p.Size(q("20Gi")); s.Held != 4 || s.HeldCards != 1 {
		t.Errorf("20Gi held = %d on %d cards, want 4 on 1", s.Held, s.HeldCards)
	}
	if s, _ := p.Size(q("80Gi")); s.Held != 0 || s.HeldCards != 0 {
		t.Errorf("80Gi held = %d on %d cards, want none: it is the full size", s.Held, s.HeldCards)
	}
	if got := strings.Join(p.SizeNames(), ","); got != "20Gi,80Gi" {
		t.Errorf("size names = %q, want 20Gi,80Gi unchanged", got)
	}
	c0, c1 := p.Cards[0], p.Cards[1]
	if c0.FullCardOnly || !c1.FullCardOnly {
		t.Errorf("reserved = %v, %v; want card 1 only", c0.FullCardOnly, c1.FullCardOnly)
	}
	for _, c := range []Card{c0, c1} {
		if c.FullSize.Cmp(q("80Gi")) != 0 || !c.IsFullSize(q("80Gi")) || c.IsFullSize(q("20Gi")) {
			t.Errorf("card %s full size = %s, want 80Gi", c.ID, c.FullSize.String())
		}
	}
	if got := c1.FreeFor(q("20Gi")); got != 0 {
		t.Errorf("reserved card free 20Gi = %d, want 0", got)
	}
	if got := c1.FreeFor(q("80Gi")); got != 1 {
		t.Errorf("reserved card free 80Gi = %d, want 1", got)
	}
	if got := c1.FreeDevices(); got != 5 {
		t.Errorf("reserved card free devices = %d, want 5: held back devices are unused", got)
	}
	if !c1.Offers(q("20Gi")) || c1.Offers(q("40Gi")) {
		t.Errorf("Offers(20Gi) = %v, Offers(40Gi) = %v; want true, false", c1.Offers(q("20Gi")), c1.Offers(q("40Gi")))
	}

	// The full device of the reserved card in use: nothing to hold back.
	p, err = Build(context.Background(), simClass(), driver, simCards(2, 4), allocated("gpu-1-full"), marked)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := p.Size(q("20Gi")); s.Free != 4 || s.Held != 0 || s.HeldCards != 0 {
		t.Errorf("reserved card full: 20Gi free %d, held %d on %d cards; want 4, 0, 0", s.Free, s.Held, s.HeldCards)
	}

	// Without the marking, nothing is held back.
	p = build(t, simClass(), simCards(2, 4), nil)
	if got, want := sizes(p), "20Gi:8/8 80Gi:2/2"; got != want || p.Cards[1].FullCardOnly {
		t.Errorf("unmarked: sizes = %q, reserved %v; want %q, false", got, p.Cards[1].FullCardOnly, want)
	}
}

// TestFullSizeWithoutWholeDevice: without counters the full size is the
// card's largest; with counters but no device that consumes the whole set,
// it is the largest too.
func TestFullSizeWithoutWholeDevice(t *testing.T) {
	t.Parallel()
	sl := []resourcev1.ResourceSlice{devicesSlice("plain",
		device("p-0", "20Gi", "GPU-P"), device("p-1", "20Gi", "GPU-P"), device("p-full", "80Gi", "GPU-P"))}
	marked := opts
	marked.FullCardOnly = map[string]bool{"GPU-P": true}
	p, err := Build(context.Background(), simClass(), driver, sl, nil, marked)
	if err != nil {
		t.Fatal(err)
	}
	if c := p.Cards[0]; c.FullSize.Cmp(q("80Gi")) != 0 || !c.FullCardOnly {
		t.Errorf("card without counters: full size %s, reserved %v; want 80Gi, true", c.FullSize.String(), c.FullCardOnly)
	}
	if got, want := sizes(p), "20Gi:0/2 80Gi:1/1"; got != want {
		t.Errorf("sizes = %q, want %q", got, want)
	}

	cards := simCards(1, 2)
	cards[1].Spec.Devices = cards[1].Spec.Devices[:2] // partitions only
	p, err = Build(context.Background(), simClass(), driver, cards, nil, marked)
	if err != nil {
		t.Fatal(err)
	}
	if c := p.Cards[0]; c.FullSize.Cmp(q("40Gi")) != 0 {
		t.Errorf("card without a whole device: full size %s, want 40Gi, its largest", c.FullSize.String())
	}
}

// poolSlice is one slice of generation gen of the resource pool node, which
// its driver publishes in count slices.
func poolSlice(name string, gen int64, count int64, devs ...resourcev1.Device) resourcev1.ResourceSlice {
	s := devicesSlice(name, devs...)
	s.Spec.Pool = resourcev1.ResourcePool{Name: node, Generation: gen, ResourceSliceCount: count}
	return s
}

// A resource pool counts by its newest generation only, as in the scheduler:
// complete, it is what the pool offers.
func TestBuildNewestGenerationComplete(t *testing.T) {
	t.Parallel()
	sl := []resourcev1.ResourceSlice{
		poolSlice("g1-a", 1, 2, device("old-0", "20Gi", "GPU-0")),
		poolSlice("g1-b", 1, 2, device("old-1", "40Gi", "GPU-1")),
		poolSlice("g2-a", 2, 2, device("new-0", "80Gi", "GPU-2")),
		poolSlice("g2-b", 2, 2, device("new-1", "10Gi", "GPU-3")),
	}
	if got, want := sizes(build(t, simClass(), sl, nil)), "10Gi:1/1 80Gi:1/1"; got != want {
		t.Errorf("sizes = %q, want %q", got, want)
	}
}

// The scheduler refuses a resource pool whose newest generation is not
// published in full ("still being updated"), and an older generation is not
// a fallback: the pool is unreadable until the driver has finished.
func TestBuildNewestGenerationIncompleteIsAnError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		slices []resourcev1.ResourceSlice
		want   string // what the error says was found
	}{
		{"1 of 2 slices of generation 2, generation 1 complete", []resourcev1.ResourceSlice{
			poolSlice("g1-a", 1, 2, device("old-0", "20Gi", "GPU-0")),
			poolSlice("g1-b", 1, 2, device("old-1", "40Gi", "GPU-1")),
			poolSlice("g2-a", 2, 2, device("new-0", "80Gi", "GPU-2")),
		}, "generation 2 has 1 slices, ResourceSliceCount says 2"},
		{"no generation complete", []resourcev1.ResourceSlice{
			poolSlice("g1-a", 1, 2, device("old-0", "20Gi", "GPU-0")),
			poolSlice("g2-a", 2, 2, device("new-0", "80Gi", "GPU-2")),
		}, "generation 2 has 1 slices, ResourceSliceCount says 2"},
		{"more slices than the count", []resourcev1.ResourceSlice{
			poolSlice("g1-a", 1, 1, device("d-0", "20Gi", "GPU-0")),
			poolSlice("g1-b", 1, 1, device("d-1", "20Gi", "GPU-0")),
		}, "generation 1 has 2 slices, ResourceSliceCount says 1"},
		{"slices of one generation state different counts", []resourcev1.ResourceSlice{
			poolSlice("g1-a", 1, 2, device("d-0", "20Gi", "GPU-0")),
			poolSlice("g1-b", 1, 1, device("d-1", "20Gi", "GPU-0")),
		}, "generation 1 has 2 slices, ResourceSliceCount says 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Build(context.Background(), simClass(), driver, tt.slices, nil, opts)
			if err == nil || !strings.Contains(err.Error(), node) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Build error = %v, want one naming the resource pool %s and saying %q", err, node, tt.want)
			}
		})
	}
}

// A node-local driver names its devices the same on every node: without
// counters or a card attribute each node's device is a card of its own.
func TestBuildSameDeviceNameOnTwoNodesIsTwoCards(t *testing.T) {
	t.Parallel()
	a := poolSlice("a", 1, 1, device("gpu-0", "40Gi", ""))
	b := poolSlice("b", 1, 1, device("gpu-0", "40Gi", ""))
	b.Spec.Pool.Name = "node-b"
	p := build(t, simClass(), []resourcev1.ResourceSlice{a, b}, nil)
	var got []string
	for _, c := range p.Cards {
		got = append(got, c.ID)
	}
	if want := []string{"node-a/device/gpu-0", "node-b/device/gpu-0"}; !slices.Equal(got, want) {
		t.Errorf("cards = %v, want %v", got, want)
	}
}

// A counter-less device named like a counter set of its resource pool is not
// on that set's card: the two ids are in different namespaces.
func TestBuildFallbackCardIDDoesNotCollideWithACounterSet(t *testing.T) {
	t.Parallel()
	sl := simCards(1, 2)
	sl[1].Spec.Devices = append(sl[1].Spec.Devices, device("gpu-0-counters", "40Gi", ""))
	p := build(t, simClass(), sl, nil)
	var got []string
	for _, c := range p.Cards {
		got = append(got, c.ID)
	}
	if want := []string{node + "/device/gpu-0-counters", node + "/gpu-0-counters"}; !slices.Equal(got, want) {
		t.Errorf("cards = %v, want %v", got, want)
	}
}

// Which generation is newest does not depend on the order of the slices.
func TestBuildOlderGenerationListedAfterTheNewer(t *testing.T) {
	t.Parallel()
	sl := []resourcev1.ResourceSlice{
		poolSlice("g2-a", 2, 2, device("new-0", "80Gi", "GPU-2")),
		poolSlice("g2-b", 2, 2, device("new-1", "10Gi", "GPU-3")),
		poolSlice("g1-a", 1, 1, device("old-0", "20Gi", "GPU-0")),
	}
	if got, want := sizes(build(t, simClass(), sl, nil)), "10Gi:1/1 80Gi:1/1"; got != want {
		t.Errorf("sizes = %q, want %q", got, want)
	}
}

// One resource pool that is not published in full makes the class unreadable,
// and the error names that pool, not a complete one.
func TestBuildSeveralPoolsOneIncomplete(t *testing.T) {
	t.Parallel()
	ok := poolSlice("a", 1, 1, device("d-0", "20Gi", "GPU-0"))
	bad := poolSlice("b", 3, 2, device("d-1", "20Gi", "GPU-1"))
	bad.Spec.Pool.Name = "node-b"
	_, err := Build(context.Background(), simClass(), driver, []resourcev1.ResourceSlice{ok, bad}, nil, opts)
	if err == nil || !strings.Contains(err.Error(), "resource pool node-b ") || strings.Contains(err.Error(), "node-a") {
		t.Fatalf("Build error = %v, want one naming node-b only", err)
	}
}

// The sharing check reads two facts the driver and the class publish: a
// class with a device configuration, and the devices of the driver that may
// be allocated more than once, whether or not the class selects them.
func TestBuildSharingFacts(t *testing.T) {
	t.Parallel()
	shared := device("shared-0", "20Gi", "GPU-0")
	shared.AllowMultipleAllocations = ptr.To(true)
	off := device("off-0", "20Gi", "GPU-0")
	off.AllowMultipleAllocations = ptr.To(false)
	configured := simClass()
	configured.Spec.Config = []resourcev1.DeviceClassConfiguration{{}}
	// The selector excludes the shared device: it still counts, as the driver publishes it.
	other := shared.DeepCopy()
	other.Name, other.Attributes["model"] = "other-0", resourcev1.DeviceAttribute{StringValue: ptr.To("OTHER")}

	cases := []struct {
		name       string
		class      *resourcev1.DeviceClass
		devices    []resourcev1.Device
		wantConfig bool
		wantShared int
	}{
		{"clean", simClass(), []resourcev1.Device{device("d-0", "20Gi", "GPU-0"), off}, false, 0},
		{"class with config", configured, []resourcev1.Device{device("d-0", "20Gi", "GPU-0")}, true, 0},
		{"shared device", simClass(), []resourcev1.Device{device("d-0", "20Gi", "GPU-0"), shared}, false, 1},
		{"shared device outside the class", simClass(), []resourcev1.Device{device("d-0", "20Gi", "GPU-0"), *other}, false, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p := build(t, c.class, []resourcev1.ResourceSlice{devicesSlice("s", c.devices...)}, nil)
			if p.ClassHasConfig != c.wantConfig || p.SharedDevices != c.wantShared {
				t.Errorf("ClassHasConfig %v, SharedDevices %d, want %v, %d", p.ClassHasConfig, p.SharedDevices, c.wantConfig, c.wantShared)
			}
		})
	}
}

// onNode moves simulated slices to another node: their resource pool, node
// name and slice names.
func onNode(sl []resourcev1.ResourceSlice, n string) []resourcev1.ResourceSlice {
	for i := range sl {
		sl[i].Name = strings.Replace(sl[i].Name, node, n, 1)
		sl[i].Spec.Pool.Name, sl[i].Spec.NodeName = n, ptr.To(n)
	}
	return sl
}

// TestWholeCards: per node, the cards whose whole device is free. A card
// with one slice allocated is not free; a card published for all nodes has
// no node and is never counted; most is the largest card count on one node,
// best the largest free count.
func TestWholeCards(t *testing.T) {
	t.Parallel()
	shared := devicesSlice("shared", device("gpu-s", "80Gi", "GPU-S"))
	shared.Spec.Pool.Name = "shared"
	sl := append(simCards(2, 4), onNode(simCards(1, 4), "node-b")...)
	sl = append(sl, shared)

	for _, tt := range []struct {
		name       string
		claims     []resourcev1.ResourceClaim
		best, most int
	}{
		{"all free", nil, 2, 2},
		{"a slice of card 0 on node-a taken", allocated("gpu-0-partition-0"), 1, 2},
		{"both cards of node-a taken whole", allocated("gpu-0-full", "gpu-1-full"), 1, 2},
		{"every card taken", append(allocated("gpu-0-full", "gpu-1-partition-3"),
			allocatedOn("b", driver, "node-b", "gpu-0-full")), 0, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := build(t, simClass(), sl, tt.claims)
			if best, most := p.WholeCards(); best != tt.best || most != tt.most {
				t.Errorf("WholeCards() = %d, %d, want %d, %d", best, most, tt.best, tt.most)
			}
		})
	}

	p := build(t, simClass(), sl, nil)
	nodes := map[string]string{}
	for _, c := range p.Cards {
		nodes[c.ID] = c.Node
	}
	want := map[string]string{node + "/gpu-0-counters": node, node + "/gpu-1-counters": node,
		"node-b/gpu-0-counters": "node-b", "GPU-S": ""}
	if fmt.Sprint(nodes) != fmt.Sprint(want) {
		t.Errorf("card nodes = %v, want %v", nodes, want)
	}
}

// TestWholeCardsNeedAWholeDevice: a card is taken whole through a device that
// consumes its whole counter set, or its single sized device. A card of two
// 40Gi devices and no counters (grouped by the card attribute) has neither:
// it is never counted as a whole card, and the pool has no card memory for
// whole cards, though its largest size is still the card's full size.
func TestWholeCardsNeedAWholeDevice(t *testing.T) {
	t.Parallel()
	static := devicesSlice("static", device("gpu-p0", "40Gi", "GPU-P"), device("gpu-p1", "40Gi", "GPU-P"))
	static.Spec.Pool.Name, static.Spec.AllNodes, static.Spec.NodeName = "node-p", nil, ptr.To(node)
	p := build(t, simClass(), append(simCards(1, 4), static), nil)
	for _, c := range p.Cards {
		if want := c.ID != "GPU-P"; c.Whole() != want {
			t.Errorf("card %s: Whole() = %v, want %v", c.ID, c.Whole(), want)
		}
	}
	if best, most := p.WholeCards(); best != 1 || most != 1 {
		t.Errorf("WholeCards() = %d, %d, want 1, 1: the card of two 40Gi devices is not a whole card", best, most)
	}
	if _, ok := p.WholeCardMemory(); ok {
		t.Error("a card memory for whole cards while one card cannot be taken whole")
	}
	single := build(t, simClass(), []resourcev1.ResourceSlice{devicesSlice("one", device("gpu-x", "80Gi", "GPU-X"))}, nil)
	if m, ok := single.WholeCardMemory(); !ok || m.Cmp(q("80Gi")) != 0 || !single.Cards[0].Whole() {
		t.Errorf("a single sized device: WholeCardMemory = %s, %v; Whole %v", m.String(), ok, single.Cards[0].Whole())
	}
}

// TestBuildUnmanagedNodes: a node outside OpenGPUaaS (Options.UnmanagedNodes,
// the label opengpuaas.io/managed=false) leaves the pool. Its cards are in
// neither the cards nor the sizes, so the pool's capacity and placement
// ignore them, and an allocation on it counts nowhere; they are listed apart
// (Pool.Unmanaged) so that claims can rule them out.
func TestBuildUnmanagedNodes(t *testing.T) {
	t.Parallel()
	sl := append(simCards(2, 4), onNode(simCards(1, 4), "node-b")...)
	unmanaged := opts
	unmanaged.UnmanagedNodes = map[string]bool{"node-b": true}
	p, err := Build(context.Background(), simClass(), driver, sl, append(allocated("gpu-0-partition-0"),
		allocatedOn("b", driver, "node-b", "gpu-0-partition-1")), unmanaged)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if got, want := sizes(p), "20Gi:7/8 80Gi:1/2"; got != want {
		t.Errorf("sizes = %s, want %s (node-b left out)", got, want)
	}
	var ids []string
	for _, c := range p.Cards {
		ids = append(ids, c.ID)
	}
	if want := []string{node + "/gpu-0-counters", node + "/gpu-1-counters"}; !slices.Equal(ids, want) {
		t.Errorf("cards = %v, want %v", ids, want)
	}
	if best, most := p.WholeCards(); best != 1 || most != 2 {
		t.Errorf("WholeCards() = %d, %d, want 1, 2", best, most)
	}
	if len(p.Unmanaged) != 1 || p.Unmanaged[0].Node != "node-b" || p.Unmanaged[0].Attribute != "GPU-0" ||
		!p.Unmanaged[0].Unmanaged || !p.Unmanaged[0].Offers(q("20Gi")) {
		t.Errorf("unmanaged cards = %+v, want the card GPU-0 of node-b, marked, offering 20Gi", p.Unmanaged)
	}

	// Every node managed: the pool is the same as without the option.
	all := build(t, simClass(), sl, nil)
	if got, want := sizes(all), "20Gi:12/12 80Gi:3/3"; got != want || len(all.Unmanaged) != 0 {
		t.Errorf("without unmanaged nodes: sizes = %s, unmanaged = %d; want %s, 0", got, len(all.Unmanaged), want)
	}
}

// TestBuildChosenNodes: a pool of chosen nodes (Options.Nodes) offers the
// cards of those nodes only. The others are listed apart, not as cards of a
// node outside OpenGPUaaS; a node that is both chosen and outside is outside.
func TestBuildChosenNodes(t *testing.T) {
	t.Parallel()
	perDevice := devicesSlice("per-device", device("own-b", "10Gi", "GPU-B9"), device("own-c", "10Gi", "GPU-C9"), device("nowhere", "10Gi", "GPU-N9"))
	perDevice.Spec.Pool.Name, perDevice.Spec.AllNodes, perDevice.Spec.PerDeviceNodeSelection = "per-device", nil, ptr.To(true)
	perDevice.Spec.Devices[0].NodeName, perDevice.Spec.Devices[1].NodeName = ptr.To("node-b"), ptr.To("node-c")
	perDevice.Spec.Devices[2].AllNodes = ptr.To(true)
	everywhere := devicesSlice("everywhere", device("gpu-s", "80Gi", "GPU-S"))
	everywhere.Spec.Pool.Name = "everywhere"
	sl := slices.Concat(simCards(2, 4), onNode(simCards(1, 4), "node-b"), onNode(simCards(3, 4), "node-c"),
		[]resourcev1.ResourceSlice{perDevice, everywhere})
	claims := []resourcev1.ResourceClaim{allocatedOn("b", driver, "node-b", "gpu-0-partition-1"), allocatedOn("c", driver, "node-c", "gpu-0-partition-1")}
	set := func(names ...string) map[string]bool {
		m := map[string]bool{}
		for _, n := range names {
			m[n] = true
		}
		return m
	}
	tests := []struct {
		name                       string
		nodes, outside             map[string]bool
		sizes                      string
		cards, unlisted, unmanaged int
	}{
		{name: "every node", sizes: "10Gi:3/3 20Gi:22/24 80Gi:5/7", cards: 10},
		{name: "one node", nodes: set("node-b"), sizes: "10Gi:1/1 20Gi:3/4 80Gi:0/1", cards: 2, unlisted: 8},
		{name: "two nodes", nodes: set("node-b", "node-c"), sizes: "10Gi:2/2 20Gi:14/16 80Gi:2/4", cards: 6, unlisted: 4},
		{name: "a name that is no node", nodes: set("node-b", "node-z"), sizes: "10Gi:1/1 20Gi:3/4 80Gi:0/1", cards: 2, unlisted: 8},
		{name: "no name matches", nodes: set("node-z"), unlisted: 10},
		{name: "an empty list is no node, never every node", nodes: set(), unlisted: 10},
		{name: "chosen and outside", nodes: set("node-b", "node-c"), outside: set("node-b"), sizes: "10Gi:1/1 20Gi:11/12 80Gi:2/3", cards: 4, unlisted: 4, unmanaged: 2},
		{name: "not chosen and outside", nodes: set("node-b"), outside: set("node-c"), sizes: "10Gi:1/1 20Gi:3/4 80Gi:0/1", cards: 2, unlisted: 4, unmanaged: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o := opts
			o.Nodes, o.UnmanagedNodes = tt.nodes, tt.outside
			p, err := Build(context.Background(), simClass(), driver, sl, claims, o)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			if got := sizes(p); got != tt.sizes {
				t.Errorf("sizes = %q, want %q", got, tt.sizes)
			}
			if len(p.Cards) != tt.cards || len(p.Unlisted) != tt.unlisted || len(p.Unmanaged) != tt.unmanaged {
				t.Errorf("%d cards, %d not chosen, %d outside; want %d, %d, %d", len(p.Cards), len(p.Unlisted), len(p.Unmanaged), tt.cards, tt.unlisted, tt.unmanaged)
			}
			for _, c := range p.Unlisted {
				if c.Unmanaged || tt.nodes[c.Node] {
					t.Errorf("card %s of node %q, outside %t: not a card of an unchosen node", c.ID, c.Node, c.Unmanaged)
				}
			}
		})
	}
}

// TestBuildUnchosenNodeLeavesModeAndSharing: what a node publishes that is
// not chosen (another MIG layout, a device several requests may allocate)
// changes neither the pool's mode nor its sharing facts, model or versions.
func TestBuildUnchosenNodeLeavesModeAndSharing(t *testing.T) {
	t.Parallel()
	other := onNode(simCards(1, 4), "node-b")
	other[1].Spec.Devices[0].AllowMultipleAllocations = ptr.To(true)
	shared := devicesSlice("for-all", device("gpu-s", "80Gi", "GPU-S", resourcev1.DeviceCounterConsumption{CounterSet: "s", Counters: counters("80Gi", 4)}))
	shared.Spec.Pool.Name = "for-all"
	o := opts
	o.Nodes = map[string]bool{node: true}
	p := buildStatic(t, slices.Concat(staticCards(), other, []resourcev1.ResourceSlice{shared}), nil, o)
	if p.Mode != ModeStatic || p.SharedDevices != 0 {
		t.Errorf("mode %s, shared %d; want Static, 0", p.Mode, p.SharedDevices)
	}
	if got, want := sizes(p), "20Gi:6/6 40Gi:1/1"; got != want {
		t.Errorf("sizes = %s, want %s", got, want)
	}
}

// TestBuildUnmanagedNodeLeavesModeAndSharing (decision 88, review L2): a
// node outside OpenGPUaaS that publishes another layout (dynamic MIG beside a
// static pool, as while its GPU stack is switched) or a device that allows
// several allocations changes neither the pool's mode nor its sharing facts.
func TestBuildUnmanagedNodeLeavesModeAndSharing(t *testing.T) {
	t.Parallel()
	outside := onNode(simCards(1, 4), "node-b")
	outside[1].Spec.Devices[0].AllowMultipleAllocations = ptr.To(true)
	sl := append(staticCards(), outside...)
	if p := buildStatic(t, sl, nil, opts); p.Mode != ModeMixed || p.SharedDevices != 1 {
		t.Fatalf("every node managed: mode %s, shared %d; want Mixed, 1 (the test's premise)", p.Mode, p.SharedDevices)
	}
	o := opts
	o.UnmanagedNodes = map[string]bool{"node-b": true}
	p := buildStatic(t, sl, nil, o)
	if p.Mode != ModeStatic || p.SharedDevices != 0 {
		t.Errorf("node-b outside: mode %s, shared %d; want Static, 0", p.Mode, p.SharedDevices)
	}
	if got, want := sizes(p), "20Gi:6/6 40Gi:1/1"; got != want {
		t.Errorf("sizes = %s, want %s", got, want)
	}
}
