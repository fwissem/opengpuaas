package pools

import (
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

func TestMemoryLabel(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"80Gi", "80 GB"},
		{"20Gi", "20 GB"},
		{"4864Mi", "4.8 GB"},
		{"40192Mi", "39 GB"},
		{"10Gi", "10 GB"},
		{"10239Mi", "10 GB"}, // 9.999 GiB: one decimal would read 10.0
		{"5Gi", "5 GB"},
		{"0", "0 GB"},
	} {
		if got := MemoryLabel(resource.MustParse(tt.in)); got != tt.want {
			t.Errorf("MemoryLabel(%s) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// card is a card of resource pool rp with the given attribute and devices
// (name -> size); full is its whole-card size.
func card(rp, set, attr, full string, devices map[string]string) inventory.Card {
	c := inventory.Card{ID: rp + "/" + set, Attribute: attr, FullSize: resource.MustParse(full)}
	for name, size := range devices {
		c.Members = append(c.Members, inventory.Device{Name: name, Pool: rp, Memory: resource.MustParse(size)})
	}
	return c
}

func slicedCard(rp, set, attr string) inventory.Card {
	c := card(rp, set, attr, "80Gi", map[string]string{
		set + "-full": "80Gi", set + "-p0": "20Gi", set + "-p1": "20Gi",
	})
	c.Capacity = map[string]resource.Quantity{"memory": resource.MustParse("80Gi")} // a counter set
	c.WholeDevice = true                                                            // its full device consumes the whole set
	return c
}

func poolOf(model string, cards ...inventory.Card) *inventory.Pool {
	return &inventory.Pool{Name: "gpu-a.example.com", Model: model, Cards: cards}
}

func obj(name, display string, enabled bool) v1alpha1.GPUPool {
	return v1alpha1.GPUPool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.GPUPoolSpec{DeviceClassName: name, DisplayName: display, Enabled: new(enabled), Default: new(false)},
	}
}

func one(t *testing.T, listed []string, objs []v1alpha1.GPUPool, invs map[string]*inventory.Pool, name string) Pool {
	t.Helper()
	p, ok := NewCatalog(listed, objs, invs, CatalogOptions{NewPoolsDefault: true}).Pool(name)
	if !ok {
		t.Fatalf("pool %s not in the catalog", name)
	}
	return p
}

func TestTitle(t *testing.T) {
	const name = "gpu-a.example.com"
	same := poolOf("SIM-A-80GB", slicedCard("n1", "gpu-0", "u0"), slicedCard("n1", "gpu-1", "u1"))
	differ := poolOf("SIM-A-80GB", slicedCard("n1", "gpu-0", "u0"), card("n1", "gpu-1", "u1", "40Gi", map[string]string{"x": "40Gi"}))
	noModel := poolOf("", slicedCard("n1", "gpu-0", "u0"))
	for _, tt := range []struct {
		desc    string
		display string
		inv     *inventory.Pool
		want    string
	}{
		{"model and card memory", "", same, "SIM-A-80GB 80 GB"},
		{"the display name wins", "Sim A", same, "Sim A"},
		{"cards that differ give the model alone", "", differ, "SIM-A-80GB"},
		{"no model gives the name", "", noModel, name},
		{"no inventory gives the name", "", nil, name},
		{"no inventory, display name", "Sim A", nil, "Sim A"},
	} {
		t.Run(tt.desc, func(t *testing.T) {
			p := one(t, []string{name}, []v1alpha1.GPUPool{obj(name, tt.display, true)}, map[string]*inventory.Pool{name: tt.inv}, name)
			if p.Title != tt.want {
				t.Errorf("Title = %q, want %q", p.Title, tt.want)
			}
		})
	}
	if p := one(t, []string{name}, nil, map[string]*inventory.Pool{name: same}, name); p.CardMemory.Cmp(resource.MustParse("80Gi")) != 0 || p.Cards != 2 || p.Model != "SIM-A-80GB" {
		t.Errorf("figures %+v", p)
	}
	if p := one(t, []string{name}, nil, map[string]*inventory.Pool{name: differ}, name); !p.CardMemory.IsZero() {
		t.Errorf("cards that differ have no card memory, got %s", p.CardMemory.String())
	}
}

// TestTitleNumberUntitled (F15 c): with NumberUntitled, a pool with neither a
// display name nor a model is "GPU pool <n>", n its place in the list, and
// its devices are named so; a display name or a model still wins.
func TestTitleNumberUntitled(t *testing.T) {
	const a, b, c = "gpu-a.example.com", "gpu-b.example.com", "gpu-c.example.com"
	invs := map[string]*inventory.Pool{
		a: poolOf("SIM-A-80GB", slicedCard("n1", "gpu-0", "u0")),
		b: poolOf("", slicedCard("n1", "gpu-0", "u0")),
	}
	listed := []string{a, b, c}
	cat := NewCatalog(listed, []v1alpha1.GPUPool{obj(c, "", true)}, invs, CatalogOptions{NumberUntitled: true})
	want := map[string]string{a: "SIM-A-80GB 80 GB", b: "GPU pool 2", c: "GPU pool 3"}
	for _, p := range cat.Pools() {
		if p.Title != want[p.Name] || p.Numbered != (p.Name != a) {
			t.Errorf("%s: Title = %q, Numbered %v, want %q", p.Name, p.Title, p.Numbered, want[p.Name])
		}
	}
	if got, ok := cat.DeviceName(b, "n1", "gpu-0-p0"); !ok || got != "GPU pool 2 #1, 20 GB slice" {
		t.Errorf("device of an untitled pool: %q, %v", got, ok)
	}
	named := NewCatalog(listed, []v1alpha1.GPUPool{obj(c, "Training", true)}, invs, CatalogOptions{NumberUntitled: true})
	if p, _ := named.Pool(c); p.Title != "Training" {
		t.Errorf("the display name wins: %q", p.Title)
	}
	// Without the option (the controller), the title stays the class name.
	if p, _ := NewCatalog(listed, nil, invs, CatalogOptions{}).Pool(b); p.Title != b {
		t.Errorf("without NumberUntitled: %q", p.Title)
	}
}

func TestMissingAndUnlistedObjects(t *testing.T) {
	const a, b = "gpu-a.example.com", "gpu-b.example.com"
	inv := map[string]*inventory.Pool{a: poolOf("SIM-A-80GB", slicedCard("n1", "gpu-0", "u0"))}
	c := NewCatalog([]string{a, b}, []v1alpha1.GPUPool{obj("gpu-z.example.com", "Unlisted", false), obj(b, "B", false)}, inv, CatalogOptions{NewPoolsDefault: true})
	ps := c.Pools()
	if len(ps) != 2 || ps[0].Name != a || ps[1].Name != b {
		t.Fatalf("pools %+v, want %s and %s in list order", ps, a, b)
	}
	if !ps[0].Enabled || ps[0].Title != "SIM-A-80GB 80 GB" {
		t.Errorf("a missing object gives the defaults, got enabled=%v title=%q", ps[0].Enabled, ps[0].Title)
	}
	if ps[1].Enabled || ps[1].Title != "B" || ps[1].Inventory != nil {
		t.Errorf("b: %+v", ps[1])
	}
	if _, ok := c.Pool("gpu-z.example.com"); ok {
		t.Error("an unlisted object is in the catalog")
	}
}

func numbers(p Pool) map[string]int {
	out := map[string]int{}
	for i := range p.Inventory.Cards {
		out[p.Inventory.Cards[i].Attribute+p.Inventory.Cards[i].ID] = p.CardNumber(&p.Inventory.Cards[i])
	}
	return out
}

func TestCardNumbers(t *testing.T) {
	const name = "gpu-a.example.com"
	build := func(cards ...inventory.Card) Pool {
		return one(t, []string{name}, nil, map[string]*inventory.Pool{name: poolOf("M", cards...)}, name)
	}
	// Uuids that disagree with the order of the nodes.
	n1a, n1b := slicedCard("node-1", "gpu-0", "uuid-9"), slicedCard("node-1", "gpu-1", "uuid-3")
	n2a, n2b := slicedCard("node-2", "gpu-0", "uuid-5"), slicedCard("node-2", "gpu-1", "uuid-1")
	base := build(n1a, n1b, n2a, n2b)
	want := map[string]int{"uuid-3node-1/gpu-1": 1, "uuid-9node-1/gpu-0": 2, "uuid-1node-2/gpu-1": 3, "uuid-5node-2/gpu-0": 4}
	for k, v := range want {
		if got := numbers(base)[k]; got != v {
			t.Errorf("card %s = %d, want %d", k, got, v)
		}
	}
	// The order the cards come in does not matter.
	for k, v := range numbers(build(n2b, n1a, n2a, n1b)) {
		if want[k] != v {
			t.Errorf("shuffled: card %s = %d, want %d", k, v, want[k])
		}
	}
	// A node that sorts later keeps the earlier numbers.
	later := numbers(build(n1a, n1b, n2a, n2b, slicedCard("node-3", "gpu-0", "uuid-0")))
	for k, v := range want {
		if later[k] != v {
			t.Errorf("a later node moved card %s from %d to %d", k, v, later[k])
		}
	}
	// A missing attribute falls back to the card identity.
	p := build(slicedCard("node-1", "gpu-1", ""), slicedCard("node-1", "gpu-0", ""))
	if a, b := p.CardNumber(&p.Inventory.Cards[0]), p.CardNumber(&p.Inventory.Cards[1]); a != 2 || b != 1 {
		t.Errorf("without the attribute the cards are %d and %d, want 2 and 1 (by ID)", a, b)
	}
	if got := p.CardNumber(&inventory.Card{ID: "unknown"}); got != 0 {
		t.Errorf("an unknown card is %d, want 0", got)
	}
}

func TestDeviceName(t *testing.T) {
	const name = "gpu-a.example.com"
	inv := poolOf("SIM-A-80GB", slicedCard("node-1", "gpu-0", "u0"), slicedCard("node-1", "gpu-1", "u1"))
	cat := func(display string) *Catalog {
		return NewCatalog([]string{name}, []v1alpha1.GPUPool{obj(name, display, true)}, map[string]*inventory.Pool{name: inv}, CatalogOptions{NewPoolsDefault: true})
	}
	for _, tt := range []struct {
		display, pool, rp, dev, want string
		ok                           bool
	}{
		{"", name, "node-1", "gpu-1-p0", "SIM-A-80GB #2, 20 GB slice", true},
		{"", name, "node-1", "gpu-0-full", "SIM-A-80GB #1, whole card", true},
		{"Sim A", name, "node-1", "gpu-1-p1", "Sim A #2, 20 GB slice", true},
		{"", name, "", "gpu-0-p0", "SIM-A-80GB #1, 20 GB slice", true}, // reserved before status.resourcePool existed
		{"", name, "node-2", "gpu-0-p0", "", false},
		{"", name, "node-1", "nope", "", false},
		{"", "other.example.com", "node-1", "gpu-0-p0", "", false},
	} {
		got, ok := cat(tt.display).DeviceName(tt.pool, tt.rp, tt.dev)
		if got != tt.want || ok != tt.ok {
			t.Errorf("DeviceName(%s, %s, %s) with display %q = %q, %v; want %q, %v", tt.pool, tt.rp, tt.dev, tt.display, got, ok, tt.want, tt.ok)
		}
	}
	var none *Catalog
	if _, ok := none.DeviceName(name, "node-1", "gpu-0-p0"); ok {
		t.Error("a nil catalog names a device")
	}
	// With no model the short name is the pool name.
	noModel := NewCatalog([]string{name}, nil, map[string]*inventory.Pool{name: poolOf("", slicedCard("node-1", "gpu-0", "u0"))}, CatalogOptions{NewPoolsDefault: true})
	if got, _ := noModel.DeviceName(name, "node-1", "gpu-0-p0"); got != fmt.Sprintf("%s #1, 20 GB slice", name) {
		t.Errorf("without a model: %q", got)
	}
}

// TestDevicesName: one device is named as DeviceName names it; several
// whole cards of one reservation read "#1 and #2, whole cards", in card
// order; an unknown device, or a slice among several, names nothing.
func TestDevicesName(t *testing.T) {
	const name = "gpu-c.example.com"
	inv := poolOf("SIM-C-80GB", slicedCard("node-1", "gpu-0", "u0"), slicedCard("node-1", "gpu-1", "u1"),
		slicedCard("node-1", "gpu-2", "u2"))
	cat := NewCatalog([]string{name}, nil, map[string]*inventory.Pool{name: inv}, CatalogOptions{NewPoolsDefault: true})
	for _, tt := range []struct {
		devices []string
		want    string
		ok      bool
	}{
		{[]string{"gpu-1-full"}, "SIM-C-80GB #2, whole card", true},
		{[]string{"gpu-1-full", "gpu-0-full"}, "SIM-C-80GB #1 and #2, whole cards", true},
		{[]string{"gpu-2-full", "gpu-0-full", "gpu-1-full"}, "SIM-C-80GB #1, #2 and #3, whole cards", true},
		{[]string{"gpu-0-full", "gpu-1-p0"}, "", false},
		{[]string{"gpu-0-full", "nope"}, "", false},
		{nil, "", false},
	} {
		got, ok := cat.DevicesName(name, "node-1", tt.devices)
		if got != tt.want || ok != tt.ok {
			t.Errorf("DevicesName(%v) = %q, %v; want %q, %v", tt.devices, got, ok, tt.want, tt.ok)
		}
	}
}

// TestPoolMode: the catalog carries the GPUPool's mode; an empty or missing
// one is Sliced.
func TestPoolMode(t *testing.T) {
	const name = "gpu-c.example.com"
	whole := obj(name, "", true)
	whole.Spec.Mode = v1alpha1.PoolModeWholeCard
	if p := one(t, []string{name}, []v1alpha1.GPUPool{whole}, nil, name); p.Mode != v1alpha1.PoolModeWholeCard {
		t.Errorf("mode = %q, want WholeCard", p.Mode)
	}
	for _, objs := range [][]v1alpha1.GPUPool{nil, {obj(name, "", true)}} {
		if p := one(t, []string{name}, objs, nil, name); p.Mode != v1alpha1.PoolModeSliced {
			t.Errorf("mode = %q, want Sliced", p.Mode)
		}
	}
}

func TestCardNumbersIntegerAttribute(t *testing.T) {
	const name = "gpu-a.example.com"
	var cards []inventory.Card
	for i := 11; i >= 0; i-- { // text order would put 10 and 11 before 2
		c := slicedCard("node-1", fmt.Sprintf("gpu-%d", i), fmt.Sprint(i))
		c.AttributeInt = true
		cards = append(cards, c)
	}
	p := one(t, []string{name}, nil, map[string]*inventory.Pool{name: poolOf("M", cards...)}, name)
	for i := range p.Inventory.Cards {
		c := &p.Inventory.Cards[i]
		if got, want := p.CardNumber(c), 12-i; got != want {
			t.Errorf("card %s = %d, want %d", c.Attribute, got, want)
		}
	}
}

func TestDeviceNameWithoutCounters(t *testing.T) {
	const name = "gpu-a.example.com"
	devs := map[string]string{"d0": "20Gi", "d1": "20Gi", "d2": "20Gi", "d3": "20Gi"}
	cat := NewCatalog([]string{name}, nil, map[string]*inventory.Pool{name: poolOf("M", card("n1", "gpu-0", "u0", "20Gi", devs))}, CatalogOptions{NewPoolsDefault: true})
	for d := range devs {
		if got, _ := cat.DeviceName(name, "n1", d); got != "M #1, 20 GB slice" {
			t.Errorf("%s = %q, want a slice", d, got)
		}
	}
	single := NewCatalog([]string{name}, nil, map[string]*inventory.Pool{name: poolOf("M", card("n1", "gpu-0", "u0", "20Gi", map[string]string{"d0": "20Gi"}))}, CatalogOptions{NewPoolsDefault: true})
	if got, _ := single.DeviceName(name, "n1", "d0"); got != "M #1, whole card" {
		t.Errorf("a single device = %q, want whole card", got)
	}
}

func TestDeviceNameAmbiguousWithoutResourcePool(t *testing.T) {
	const name = "gpu-a.example.com"
	inv := poolOf("M", slicedCard("node-1", "gpu-0", "u0"), slicedCard("node-2", "gpu-0", "u1"))
	cat := NewCatalog([]string{name}, nil, map[string]*inventory.Pool{name: inv}, CatalogOptions{NewPoolsDefault: true})
	if got, ok := cat.DeviceName(name, "", "gpu-0-p0"); ok {
		t.Errorf("two nodes publish the name, got %q", got)
	}
	if got, ok := cat.DeviceName(name, "node-2", "gpu-0-p0"); !ok || got != "M #2, 20 GB slice" {
		t.Errorf("with the resource pool: %q, %v", got, ok)
	}
}
