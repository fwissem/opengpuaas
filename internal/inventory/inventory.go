package inventory

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	dracel "k8s.io/dynamic-resource-allocation/cel"
)

// MemoryCapacity is the device capacity that gives a device's size.
const MemoryCapacity = "memory"

// selectors caches the compiled CEL selectors of the DeviceClasses. The cache
// is safe for concurrent use. List attributes and consumable capacity are
// enabled so that every expression the API server accepts compiles here.
var selectors = dracel.NewCache(64, dracel.Features{EnableConsumableCapacity: true, EnableListTypeAttributes: true})

// Options names the device attributes the inventory reads.
type Options struct {
	// ProductAttribute holds the product name (Pool.Model). Empty: no model.
	ProductAttribute string
	// CardAttribute identifies the parent card of a device that consumes no
	// counters. Empty, or missing on a device: the device is its own card.
	CardAttribute string
}

// Size is one memory size a pool offers.
type Size struct {
	// Memory is the device memory capacity.
	Memory resource.Quantity
	// Total is the number of devices of the pool with this capacity.
	Total int
	// Free is the number of those devices that could be allocated now: no
	// allocated claim names them and the counters they consume fit in what
	// remains of their counter set. Each is counted on its own: two free
	// devices of one card do not necessarily fit at the same time.
	Free int
}

// Card is a physical card: a counter set of the driver or, for devices that
// consume no counters, the value of the card attribute.
type Card struct {
	// ID is "<resource pool>/<counter set>" for a counter set (counter set
	// names are unique only within a resource pool), otherwise the card
	// attribute's value, or the device name when the device has neither.
	ID string
	// Remaining is what the counter set has left once the consumption of the
	// allocated devices is taken off. Nil for a card without counters.
	Remaining map[string]resource.Quantity
	// Devices are the names of the pool's devices on the card, sorted.
	Devices []string
}

// Pool is what a GPU pool (a DeviceClass) offers.
type Pool struct {
	// Name is the DeviceClass name.
	Name string
	// Driver is the DRA driver the class selects.
	Driver string
	// Model is the product name shared by every device of the pool; empty
	// when the devices disagree or do not all carry the product attribute.
	Model string
	// Sizes are the distinct memory capacities of the pool's devices,
	// smallest first. A device without a memory capacity has no size.
	Sizes []Size
	// Cards are the cards that hold the pool's devices, sorted by ID.
	Cards []Card
}

// Size returns the pool's entry for a memory size.
func (p *Pool) Size(memory resource.Quantity) (Size, bool) {
	for _, s := range p.Sizes {
		if s.Memory.Cmp(memory) == 0 {
			return s, true
		}
	}
	return Size{}, false
}

// Offers reports whether some device of the pool has exactly this memory.
func (p *Pool) Offers(memory resource.Quantity) bool {
	_, ok := p.Size(memory)
	return ok
}

// NearestLarger returns the smallest size of the pool larger than memory.
func (p *Pool) NearestLarger(memory resource.Quantity) (resource.Quantity, bool) {
	for _, s := range p.Sizes { // smallest first
		if s.Memory.Cmp(memory) > 0 {
			return s.Memory, true
		}
	}
	return resource.Quantity{}, false
}

// FreeFor returns how many devices of this size could be allocated now.
func (p *Pool) FreeFor(memory resource.Quantity) int {
	s, _ := p.Size(memory)
	return s.Free
}

// SizeNames returns the sizes as strings, smallest first.
func (p *Pool) SizeNames() []string {
	names := make([]string, 0, len(p.Sizes))
	for _, s := range p.Sizes {
		names = append(names, s.Memory.String())
	}
	return names
}

// deviceKey identifies a device of the driver: its resource pool and name.
type deviceKey struct{ pool, device string }

// counterKey identifies a counter set of the driver.
type counterKey struct{ pool, set string }

// sliceDevice is a device with the resource pool of its slice.
type sliceDevice struct {
	pool string
	dev  *resourcev1.Device
}

// Build computes the pool of class. driver is the DRA driver the class
// selects; only its slices count, and of each of its resource pools only the
// newest generation. A device belongs to the pool when every CEL selector of
// the class matches it, evaluated with the scheduler's CEL library; a device
// on which a selector fails at run time (an attribute it lacks, for example)
// does not belong. A selector that does not compile is an error.
//
// claims are the claims to account for. Each allocation result naming a
// device of the driver marks the device allocated and takes what it consumes
// off its counter set, whatever class it was allocated through. A device
// named by several claims is counted once.
func Build(ctx context.Context, class *resourcev1.DeviceClass, driver string, allSlices []resourcev1.ResourceSlice, claims []resourcev1.ResourceClaim, opts Options) (*Pool, error) {
	var compiled []dracel.CompilationResult
	for i, sel := range class.Spec.Selectors {
		if sel.CEL == nil {
			continue
		}
		c := selectors.GetOrCompile(sel.CEL.Expression)
		if c.Error != nil {
			return nil, fmt.Errorf("device class %s, selector %d: %s", class.Name, i, c.Error.Error())
		}
		compiled = append(compiled, c)
	}

	// Counter sets and devices of the driver, in a stable order. Names are
	// unique within a resource pool; a duplicate is ignored.
	counters := map[counterKey]map[string]resource.Quantity{}
	var devices []sliceDevice
	index := map[deviceKey]*resourcev1.Device{}
	for _, s := range newestSlices(allSlices, driver) {
		pool := s.Spec.Pool.Name
		for _, cs := range s.Spec.SharedCounters {
			k := counterKey{pool, cs.Name}
			if _, dup := counters[k]; dup {
				continue
			}
			set := make(map[string]resource.Quantity, len(cs.Counters))
			for name, c := range cs.Counters {
				set[name] = c.Value.DeepCopy()
			}
			counters[k] = set
		}
		for j := range s.Spec.Devices {
			d := &s.Spec.Devices[j]
			k := deviceKey{pool, d.Name}
			if _, dup := index[k]; dup {
				continue
			}
			index[k] = d
			devices = append(devices, sliceDevice{pool: pool, dev: d})
		}
	}

	allocated := map[deviceKey]bool{}
	for i := range claims {
		a := claims[i].Status.Allocation
		if a == nil {
			continue
		}
		for _, r := range a.Devices.Results {
			if r.Driver == driver {
				allocated[deviceKey{r.Pool, r.Device}] = true
			}
		}
	}
	for k := range allocated {
		d, ok := index[k]
		if !ok {
			continue
		}
		for _, cc := range d.ConsumesCounters {
			set, ok := counters[counterKey{k.pool, cc.CounterSet}]
			if !ok {
				continue
			}
			for name, c := range cc.Counters {
				if rem, ok := set[name]; ok {
					rem.Sub(c.Value)
					set[name] = rem
				}
			}
		}
	}

	p := &Pool{Name: class.Name, Driver: driver}
	sizes := map[string]*Size{}
	cards := map[string]*Card{}
	models := map[string]bool{}
	missingModel := false
	for _, sd := range devices {
		if !matches(ctx, compiled, driver, sd.dev) {
			continue
		}
		if m, ok := attribute(sd.dev.Attributes, driver, opts.ProductAttribute); ok && m != "" {
			models[m] = true
		} else {
			missingModel = true
		}

		card := cardOf(sd, driver, opts, counters)
		c, ok := cards[card.ID]
		if !ok {
			c = &card
			cards[card.ID] = c
		}
		c.Devices = append(c.Devices, sd.dev.Name)

		mem, ok := capacity(sd.dev.Capacity, driver, MemoryCapacity)
		if !ok {
			continue
		}
		// The same size may be written in several ways (40Gi, 40960Mi or
		// 42949672960 bytes): keyed by its exact value, it is one size. Its
		// name is the canonical quantity (Quantity.String()) of the first
		// device that has it, which keeps that device's format: 40960Mi
		// shows as 40Gi, 42949672960 stays in bytes.
		key := sizeKey(mem)
		s, ok := sizes[key]
		if !ok {
			s = &Size{Memory: mem.DeepCopy()}
			sizes[key] = s
		}
		s.Total++
		if !allocated[deviceKey{sd.pool, sd.dev.Name}] && fits(sd, counters) {
			s.Free++
		}
	}

	if len(models) == 1 && !missingModel {
		for m := range models {
			p.Model = m
		}
	}
	for _, s := range sizes {
		p.Sizes = append(p.Sizes, *s)
	}
	slices.SortFunc(p.Sizes, func(a, b Size) int { return a.Memory.Cmp(b.Memory) })
	for _, c := range cards {
		slices.Sort(c.Devices)
		c.Devices = slices.Compact(c.Devices)
		p.Cards = append(p.Cards, *c)
	}
	slices.SortFunc(p.Cards, func(a, b Card) int { return cmp.Compare(a.ID, b.ID) })
	return p, nil
}

// sizeKey is the exact decimal value of a quantity, whatever its format.
func sizeKey(q resource.Quantity) string {
	c := q.DeepCopy()
	return c.AsDec().String()
}

// newestSlices returns the slices of the driver that belong to the newest
// generation of their resource pool, sorted by pool and name.
func newestSlices(all []resourcev1.ResourceSlice, driver string) []*resourcev1.ResourceSlice {
	newest := map[string]int64{}
	for i := range all {
		s := &all[i]
		if s.Spec.Driver != driver {
			continue
		}
		if g, ok := newest[s.Spec.Pool.Name]; !ok || s.Spec.Pool.Generation > g {
			newest[s.Spec.Pool.Name] = s.Spec.Pool.Generation
		}
	}
	var out []*resourcev1.ResourceSlice
	for i := range all {
		s := &all[i]
		if s.Spec.Driver == driver && s.Spec.Pool.Generation == newest[s.Spec.Pool.Name] {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b *resourcev1.ResourceSlice) int {
		return cmp.Or(cmp.Compare(a.Spec.Pool.Name, b.Spec.Pool.Name), cmp.Compare(a.Name, b.Name))
	})
	return out
}

// matches reports whether every compiled selector matches the device. A run
// time error is no match: the scheduler does not allocate such a device.
func matches(ctx context.Context, compiled []dracel.CompilationResult, driver string, d *resourcev1.Device) bool {
	in := dracel.Device{
		Driver:                   driver,
		AllowMultipleAllocations: d.AllowMultipleAllocations,
		Attributes:               d.Attributes,
		Capacity:                 d.Capacity,
	}
	for _, c := range compiled {
		ok, _, err := c.DeviceMatches(ctx, in)
		if err != nil || !ok {
			return false
		}
	}
	return true
}

// fits reports whether every counter the device consumes is available in
// what remains of its counter set. A counter set or a counter the slices do
// not publish does not fit.
func fits(sd sliceDevice, counters map[counterKey]map[string]resource.Quantity) bool {
	for _, cc := range sd.dev.ConsumesCounters {
		set, ok := counters[counterKey{sd.pool, cc.CounterSet}]
		if !ok {
			return false
		}
		for name, c := range cc.Counters {
			rem, ok := set[name]
			if !ok || c.Value.Cmp(rem) > 0 {
				return false
			}
		}
	}
	return true
}

// cardOf returns the card of a device, with no devices listed yet. A device
// that consumes counters is on the card of its first counter set.
func cardOf(sd sliceDevice, driver string, opts Options, counters map[counterKey]map[string]resource.Quantity) Card {
	if len(sd.dev.ConsumesCounters) > 0 {
		set := sd.dev.ConsumesCounters[0].CounterSet
		card := Card{ID: sd.pool + "/" + set}
		if rem, ok := counters[counterKey{sd.pool, set}]; ok {
			card.Remaining = maps.Clone(rem)
		}
		return card
	}
	if id, ok := attribute(sd.dev.Attributes, driver, opts.CardAttribute); ok && id != "" {
		return Card{ID: id}
	}
	return Card{ID: sd.dev.Name}
}

// lookup finds a qualified name in a map: the name as given or, when it has
// no domain, qualified with the driver's name, which is what an unqualified
// name in a slice means.
func lookup[V any](m map[resourcev1.QualifiedName]V, driver, name string) (V, bool) {
	v, ok := m[resourcev1.QualifiedName(name)]
	if !ok && !strings.Contains(name, "/") {
		v, ok = m[resourcev1.QualifiedName(driver+"/"+name)]
	}
	return v, ok
}

func capacity(m map[resourcev1.QualifiedName]resourcev1.DeviceCapacity, driver, name string) (resource.Quantity, bool) {
	c, ok := lookup(m, driver, name)
	return c.Value, ok
}

// attribute returns a string or integer attribute as a string.
func attribute(m map[resourcev1.QualifiedName]resourcev1.DeviceAttribute, driver, name string) (string, bool) {
	if name == "" {
		return "", false
	}
	a, ok := lookup(m, driver, name)
	switch {
	case !ok:
		return "", false
	case a.StringValue != nil:
		return *a.StringValue, true
	case a.IntValue != nil:
		return strconv.FormatInt(*a.IntValue, 10), true
	}
	return "", false
}
