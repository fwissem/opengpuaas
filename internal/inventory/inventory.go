package inventory

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/utils/ptr"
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
	// counters, but for a MIG device of static MIG (ParentAttribute). Empty,
	// or missing on a device: the device is its own card.
	CardAttribute string
	// FullCardOnly are the cards reserved for whole-card use, by the value
	// of the card attribute (Card.Attribute). Such a card offers only its
	// full size (Card.FullSize) for placement: its free devices of any other
	// size are held back (Size.Held) and not counted as free. Values that
	// match no card are ignored, and so are MIG cards of static MIG, which
	// cannot be taken whole.
	FullCardOnly map[string]bool
	// Maintenance are the cards in maintenance (GPUPool spec.maintenance),
	// by the value of the card attribute, each with the date it starts
	// (Card.Maintenance). A card whose date is before MaintenanceEnd is
	// withdrawn: none of its devices is free (Size.Maintenance). Values that
	// match no card are ignored.
	Maintenance map[string]time.Time
	// MaintenanceEnd is the end of the reservation being placed, or now for
	// a view of the pool. Zero: no card is withdrawn.
	MaintenanceEnd time.Time
	// PositionAttribute is the device attribute that gives a device's
	// position on its card (Device.Position), such as the simulated
	// driver's partition index. Empty, or missing on a device: the device
	// has no position.
	PositionAttribute string
	// TypeAttribute holds a device's type: "gpu" for a whole card, "mig"
	// for a pre-cut MIG slice (static MIG, decision 26). Empty:
	// DefaultTypeAttribute.
	TypeAttribute string
	// ParentAttribute names the card of a device of type "mig". Empty:
	// DefaultParentAttribute.
	ParentAttribute string
	// DriverVersionAttribute and CUDAVersionAttribute hold a device's
	// driver and CUDA versions (Pool.DriverVersion, Pool.CUDAVersion).
	// Empty: DefaultDriverVersionAttribute, DefaultCUDAVersionAttribute.
	DriverVersionAttribute, CUDAVersionAttribute string
	// UnmanagedNodes are the nodes outside OpenGPUaaS (label
	// v1alpha1.LabelManaged=false, ReadUnmanagedNodes). Their devices leave
	// the pool: they are in neither Pool.Cards nor Pool.Sizes, so neither
	// capacity nor placement counts them; their cards are in Pool.Unmanaged.
	UnmanagedNodes map[string]bool
	// Nodes are the only nodes of the pool, for a pool of chosen nodes: the
	// devices of every other node, and those the driver publishes for several
	// nodes, are in neither Pool.Cards nor Pool.Sizes; their cards are in
	// Pool.Unlisted. Nil: every node; empty: none. A node in UnmanagedNodes
	// is outside OpenGPUaaS, listed or not.
	Nodes map[string]bool
}

// Device is one device of the pool on its card, with what the choice of a
// position inside the card needs (Card.LargerAfter).
type Device struct {
	// Name is the device name.
	Name string
	// Pool is the resource pool of the driver that lists the device (the
	// slice's pool, not the GPU pool): a device is named by its driver,
	// resource pool and name, as in an allocation result.
	Pool string
	// Memory is the device's size.
	Memory resource.Quantity
	// Free tells that no allocated claim names the device and that what it
	// consumes fits in what remains of its counter set, as Size.Free counts
	// it, before any device is held back for whole-card use.
	Free bool
	// Health is the health of the device's card (Card.Health): a device of
	// an unhealthy card is never Free.
	Health Health
	// Position is the value of the position attribute
	// (Options.PositionAttribute), HasPosition whether the device carries
	// it, and PositionInt whether it is an integer attribute, which a CEL
	// selector compares as a number.
	Position    string
	PositionInt bool
	HasPosition bool
	// consumes is what the device consumes from the counter sets.
	consumes []resourcev1.DeviceCounterConsumption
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
	// devices of one card do not necessarily fit at the same time. Devices
	// held back on cards reserved for whole-card use are not free.
	Free int
	// Held is the number of devices that would be free but are held back
	// because their card is reserved for whole-card use and this is not the
	// card's full size (Options.FullCardOnly).
	Held int
	// HeldCards is, for a pool's size, the number of cards reserved for
	// whole-card use that hold back at least one device of the size. Zero
	// in a card's own sizes.
	HeldCards int
	// Unhealthy is the number of devices that would be free but whose card
	// is unhealthy (Card.Health). The size stays offered (Total), so a
	// request waits for capacity instead of being refused.
	Unhealthy int
	// Maintenance is the number of devices that would be free but whose
	// healthy card is withdrawn for maintenance (Card.Withdrawn).
	Maintenance int
}

// Card is a physical card: a counter set of the driver, the parent of a MIG
// device of static MIG or, for other devices that consume no counters, the
// value of the card attribute. A Card from Build is read-only: Whole and
// Memory answer from what Build's layout computed. Only tests make one by
// hand, which then answers by the dynamic rules.
type Card struct {
	// ID is "<resource pool>/<counter set>" for a counter set (counter set
	// names are unique only within a resource pool), otherwise the card
	// attribute's value, or the device name when the device has neither.
	ID string
	// Node is the node of the slice that lists the card's first device
	// (spec.nodeName); "" for a slice published for several nodes (node
	// selector, all nodes or per-device selection).
	Node string
	// Remaining is what the counter set has left once the consumption of the
	// allocated devices is taken off. Nil for a card without counters.
	Remaining map[string]resource.Quantity
	// Capacity is what the counter set offers in all, as the driver
	// publishes it. Nil for a card without counters.
	Capacity map[string]resource.Quantity
	// Devices are the names of the pool's devices on the card, sorted.
	Devices []string
	// Members are the pool's devices on the card that have a size, sorted
	// by name.
	Members []Device
	// Sizes are the sizes of the pool's devices on the card, smallest first,
	// each with the card's total and free devices of that size (free as for
	// the pool, each device counted on its own).
	Sizes []Size
	// FullSize is the card's whole-card size: the size of a device that
	// consumes the whole counter set (all its counters, at what the set
	// offers), else the card's largest size; on static MIG the whole
	// device's size, else the sum of the card's slices. Zero when the card
	// has no device with a size.
	FullSize resource.Quantity
	// FullCardOnly tells that the card is reserved for whole-card use
	// (Options.FullCardOnly): it offers only FullSize for placement.
	FullCardOnly bool
	// Health is HealthOK, or why the card is unhealthy: the reason of the
	// first of its devices (by name) the driver taints. An unhealthy card
	// leaves the pool: none of its devices is free.
	Health Health
	// Maintenance is the date the card goes into maintenance
	// (Options.Maintenance); nil when it has none. Withdrawn tells that the
	// date is before Options.MaintenanceEnd: the card leaves the pool, none
	// of its devices is free.
	Maintenance *time.Time
	Withdrawn   bool
	// Unmanaged tells that the card's node is outside OpenGPUaaS
	// (Options.UnmanagedNodes): the card is in Pool.Unmanaged, never in
	// Pool.Cards.
	Unmanaged bool
	// Attribute is the value of the card attribute (Options.CardAttribute)
	// that every device of the card carries; empty when one lacks it or
	// they disagree. AttributeInt tells that it is an integer attribute,
	// which a CEL selector compares as a number.
	Attribute    string
	AttributeInt bool
	// attributeSeen records that Attribute was read from a first device.
	attributeSeen bool
	// unhealthyBy is the device that gave Health.
	unhealthyBy string
	// WholeDevice tells that a device of the card consumes its whole counter
	// set: FullSize is then that device's size (the largest such).
	WholeDevice bool
	// wholeSize is the largest size of a device that consumes the whole
	// counter set, when WholeDevice.
	wholeSize resource.Quantity
	// remaining is what remains of each counter set the card's devices
	// consume, by counter set name (within the card's resource pool).
	remaining map[string]map[string]resource.Quantity
	// finished records that Build's layout completed the card (layout.finish):
	// whole, memory and hasMemory are then its answers.
	finished  bool
	whole     bool
	memory    CardMemory
	hasMemory bool
}

// Whole tells that the card can be taken whole by one device. Build's layout
// decides it; a Card not made by Build answers by today's rule: a device that
// consumes its whole counter set, or its single sized device.
func (c *Card) Whole() bool {
	if !c.finished {
		return dynamicWhole(c)
	}
	return c.whole
}

// Memory returns the card's memory figures as the pages show them; ok is
// false when the card has none. Build's layout computes them; a Card not made
// by Build answers by today's rule.
func (c *Card) Memory() (CardMemory, bool) {
	if !c.finished {
		return dynamicMemory(c)
	}
	m := c.memory
	m.Total, m.Free = m.Total.DeepCopy(), m.Free.DeepCopy()
	return m, c.hasMemory
}

// LargerAfter returns, for each size of the card larger than the named
// device's, largest first, how many free devices of that size would remain
// allocatable once that device is taken: a free device of the larger size
// still counts when what it consumes fits in what remains of its counter
// sets after the named device's consumption is taken off as well (two
// devices conflict when their consumptions cannot both be satisfied). Each
// larger device is counted on its own, as Size.Free counts them. Total is
// the card's number of devices of the size. ok is false when the card has
// no such device.
func (c *Card) LargerAfter(name string) (sizes []Size, ok bool) {
	var taken *Device
	for i := range c.Members {
		if c.Members[i].Name == name {
			taken = &c.Members[i]
			break
		}
	}
	if taken == nil {
		return nil, false
	}
	for i := len(c.Sizes) - 1; i >= 0 && c.Sizes[i].Memory.Cmp(taken.Memory) > 0; i-- {
		s := Size{Memory: c.Sizes[i].Memory.DeepCopy(), Total: c.Sizes[i].Total}
		for j := range c.Members {
			d := &c.Members[j]
			if d.Name != taken.Name && d.Free && d.Memory.Cmp(s.Memory) == 0 && c.fitsAfter(taken, d) {
				s.Free++
			}
		}
		sizes = append(sizes, s)
	}
	return sizes, true
}

// fitsAfter reports whether what d consumes fits in what remains of its
// counter sets once taken's consumption is taken off too. A counter set or
// a counter the slices do not publish does not fit.
func (c *Card) fitsAfter(taken, d *Device) bool {
	for _, cc := range d.consumes {
		set, ok := c.remaining[cc.CounterSet]
		if !ok {
			return false
		}
		for name, want := range cc.Counters {
			rem, ok := set[name]
			if !ok {
				return false
			}
			rem = rem.DeepCopy()
			for _, tc := range taken.consumes {
				if tc.CounterSet != cc.CounterSet {
					continue
				}
				if v, ok := tc.Counters[name]; ok {
					rem.Sub(v.Value)
				}
			}
			if want.Value.Cmp(rem) > 0 {
				return false
			}
		}
	}
	return true
}

// noteCounters records what remains of the counter sets the device
// consumes, the first time the card sees each.
func (c *Card) noteCounters(sd sliceDevice, counters map[counterKey]map[string]resource.Quantity) {
	for _, cc := range sd.dev.ConsumesCounters {
		if _, seen := c.remaining[cc.CounterSet]; seen {
			continue
		}
		rem, ok := counters[counterKey{sd.pool, cc.CounterSet}]
		if !ok {
			continue
		}
		if c.remaining == nil {
			c.remaining = map[string]map[string]resource.Quantity{}
		}
		set := make(map[string]resource.Quantity, len(rem))
		for k, v := range rem {
			set[k] = v.DeepCopy()
		}
		c.remaining[cc.CounterSet] = set
	}
}

// FreeFor returns how many devices of this size the card could take now,
// each counted on its own. On a card reserved for whole-card use it is zero
// for every size but the full one.
func (c *Card) FreeFor(memory resource.Quantity) int {
	for _, s := range c.Sizes {
		if s.Memory.Cmp(memory) == 0 {
			return s.Free
		}
	}
	return 0
}

// FreeDevices returns how many devices of the card, of any size, could be
// allocated now, each counted on its own. Devices held back for whole-card
// use count: they are unused, which is what the card's fullness measures.
func (c *Card) FreeDevices() int {
	n := 0
	for _, s := range c.Sizes {
		n += s.Free + s.Held
	}
	return n
}

// Offers reports whether the card has a device of this size.
func (c *Card) Offers(memory resource.Quantity) bool {
	for _, s := range c.Sizes {
		if s.Memory.Cmp(memory) == 0 {
			return s.Total > 0
		}
	}
	return false
}

// IsFullSize reports whether memory is the card's full size.
func (c *Card) IsFullSize(memory resource.Quantity) bool {
	return !c.FullSize.IsZero() && c.FullSize.Cmp(memory) == 0
}

// TotalDevices returns how many devices with a size the card has.
func (c *Card) TotalDevices() int {
	n := 0
	for _, s := range c.Sizes {
		n += s.Total
	}
	return n
}

// size returns the card's entry for a memory size, adding it when missing.
func (c *Card) size(memory resource.Quantity) *Size {
	for i := range c.Sizes {
		if c.Sizes[i].Memory.Cmp(memory) == 0 {
			return &c.Sizes[i]
		}
	}
	c.Sizes = append(c.Sizes, Size{Memory: memory.DeepCopy()})
	return &c.Sizes[len(c.Sizes)-1]
}

// noteAttribute folds the card attribute of one more device of the card into
// Attribute: kept while every device agrees, cleared otherwise.
func (c *Card) noteAttribute(attrs map[resourcev1.QualifiedName]resourcev1.DeviceAttribute, driver, name string) {
	v, isInt, ok := typedAttribute(attrs, driver, name)
	if !ok || v == "" {
		v, isInt = "", false
	}
	switch {
	case !c.attributeSeen:
		c.Attribute, c.AttributeInt, c.attributeSeen = v, isInt, true
	case c.Attribute != v || c.AttributeInt != isInt:
		c.Attribute, c.AttributeInt = "", false
	}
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
	// DriverVersion and CUDAVersion are the versions the pool's devices
	// publish (Options.DriverVersionAttribute, CUDAVersionAttribute): the
	// one value they agree on, "mixed: a / b" when they differ, empty when
	// none publishes it. At most MaxVersionsLength. Informational: they
	// never decide fit (Rule 2).
	DriverVersion, CUDAVersion string
	// Sizes are the distinct memory capacities of the pool's devices,
	// smallest first. A device without a memory capacity has no size.
	Sizes []Size
	// Cards are the cards that hold the pool's devices, sorted by ID.
	Cards []Card
	// Unmanaged are the cards the class selects on nodes outside OpenGPUaaS
	// (Options.UnmanagedNodes), sorted by ID: in no size and no count, kept
	// only so that a claim can rule them out (placement.Excluded).
	Unmanaged []Card
	// Unlisted are the cards the class selects that are on no node of
	// Options.Nodes, sorted by ID: in no size and no count, and not outside
	// OpenGPUaaS either. Always empty for a pool of every node.
	Unlisted []Card
	// ClassHasConfig tells that the DeviceClass carries a device
	// configuration (time-slicing or MPS, for instance): the sharing policy
	// (decision 15) allows none on a pool class.
	ClassHasConfig bool
	// SharedDevices is the number of devices of the driver, whether the
	// class selects them or not, that the driver lets several requests
	// allocate (Device.AllowMultipleAllocations). A cluster without the
	// feature gate publishes none.
	SharedDevices int
	// Mode is how the pool's driver publishes capacity (Detect).
	Mode Mode
	// layout is the capacity layout Build used; nil for a Pool not made by
	// Build, which behaves as today (dynamic).
	layout layout
}

// Packs reports whether choosing a card changes what stays free for others,
// so that packing and the position preference apply.
func (p *Pool) Packs() bool {
	return p.layout == nil || p.layout.packs()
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

// CardMemory is the whole-card size (Card.FullSize) every card of the pool
// shares; ok is false when the cards differ or the pool has none.
func (p *Pool) CardMemory() (resource.Quantity, bool) {
	if len(p.Cards) == 0 || slices.ContainsFunc(p.Cards, func(c Card) bool { return c.FullSize.Cmp(p.Cards[0].FullSize) != 0 }) {
		return resource.Quantity{}, false
	}
	return p.Cards[0].FullSize.DeepCopy(), true
}

// WholeCardMemory is CardMemory for whole cards: ok is false also when a card
// cannot be taken whole (Card.Whole), since a request of whole cards could
// then get one of its partitions.
func (p *Pool) WholeCardMemory() (resource.Quantity, bool) {
	if slices.ContainsFunc(p.Cards, func(c Card) bool { return !c.Whole() }) {
		return resource.Quantity{}, false
	}
	return p.CardMemory()
}

// WholeCards counts, per node, the cards that can be taken whole
// (Card.Whole) and whose devices are all free, which for a card with a
// counter set means its whole device fits. best is the largest such count on
// one node, most the largest number of whole-able cards on one node. A card
// without a node is never counted: nothing promises that it shares a node
// with another.
func (p *Pool) WholeCards() (best, most int) {
	cards, free := map[string]int{}, map[string]int{}
	for i := range p.Cards {
		c := &p.Cards[i]
		if c.Node == "" || !c.Whole() {
			continue
		}
		cards[c.Node]++
		most = max(most, cards[c.Node])
		if !slices.ContainsFunc(c.Members, func(d Device) bool { return !d.Free }) {
			free[c.Node]++
			best = max(best, free[c.Node])
		}
	}
	return best, most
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
	// node is the slice's spec.nodeName, "" when it has none; for a pool of
	// chosen nodes the device's own node name counts too (Options.home).
	node string
	dev  *resourcev1.Device
}

// home is the node a device of the slice is on, "" when it is on none or on
// several. The node a driver names on the device itself is read for a pool of
// chosen nodes only: the figures of the other pools stay as they are.
func (o *Options) home(s *resourcev1.ResourceSlice, d *resourcev1.Device) string {
	node := ptr.Deref(s.Spec.NodeName, "")
	if node == "" && o.Nodes != nil {
		node = ptr.Deref(d.NodeName, "")
	}
	return node
}

// unlisted reports whether a device whose home is node belongs to no chosen
// node of the pool. A device without one node is on no chosen node.
func (o *Options) unlisted(node string) bool {
	return o.Nodes != nil && !o.UnmanagedNodes[node] && !o.Nodes[node]
}

// deciding returns the slices that decide the pool's mode: those of the nodes
// in OpenGPUaaS and, for a pool of chosen nodes, only what is on them. Another
// node may publish another layout while its GPU stack is switched (decision
// 88). The slices given are not changed.
func (o *Options) deciding(current []*resourcev1.ResourceSlice) []*resourcev1.ResourceSlice {
	out := make([]*resourcev1.ResourceSlice, 0, len(current))
	for _, s := range current {
		node := ptr.Deref(s.Spec.NodeName, "")
		switch {
		case o.UnmanagedNodes[node]:
		case o.Nodes == nil || o.Nodes[node]:
			out = append(out, s)
		case node == "":
			c := *s
			c.Spec.SharedCounters, c.Spec.Devices = nil, nil
			for i := range s.Spec.Devices {
				if d := &s.Spec.Devices[i]; o.Nodes[ptr.Deref(d.NodeName, "")] && !o.UnmanagedNodes[*d.NodeName] {
					c.Spec.Devices = append(c.Spec.Devices, *d)
				}
			}
			out = append(out, &c)
		}
	}
	return out
}

// Build computes the pool of class. driver is the DRA driver the class
// selects; only its slices count, and of each of its resource pools only the
// newest generation, which must be published in full (otherwise the resource
// pool is an error, like a selector that does not compile). A device belongs
// to the pool when every CEL selector of the class matches it, evaluated with
// the scheduler's CEL library; a device on which a selector fails at run time
// (an attribute it lacks, for example) does not belong. A selector that does
// not compile is an error.
//
// claims are the claims to account for. Each allocation result naming a
// device of the driver marks the device allocated and takes what it consumes
// off its counter set, whatever class it was allocated through. A device
// named by several claims is counted once. A result with admin access is
// not: Kubernetes does not count such an allocation as in use (a monitoring
// agent's claim on every device, decision 48), so neither does the pool.
func Build(ctx context.Context, class *resourcev1.DeviceClass, driver string, allSlices []resourcev1.ResourceSlice, claims []resourcev1.ResourceClaim, opts Options) (*Pool, error) {
	compiled, err := compile(class)
	if err != nil {
		return nil, err
	}

	// Counter sets and devices of the driver, in a stable order. Names are
	// unique within a resource pool; a duplicate is ignored.
	counters := map[counterKey]map[string]resource.Quantity{}
	totals := map[counterKey]map[string]resource.Quantity{}
	var devices []sliceDevice
	index := map[deviceKey]*resourcev1.Device{}
	current, err := newestSlices(allSlices, driver)
	if err != nil {
		return nil, fmt.Errorf("device class %s: %w", class.Name, err)
	}
	for _, s := range current {
		pool := s.Spec.Pool.Name
		for _, cs := range s.Spec.SharedCounters {
			k := counterKey{pool, cs.Name}
			if _, dup := counters[k]; dup {
				continue
			}
			set := make(map[string]resource.Quantity, len(cs.Counters))
			total := make(map[string]resource.Quantity, len(cs.Counters))
			for name, c := range cs.Counters {
				set[name] = c.Value.DeepCopy()
				total[name] = c.Value.DeepCopy()
			}
			counters[k] = set
			totals[k] = total
		}
		for j := range s.Spec.Devices {
			d := &s.Spec.Devices[j]
			k := deviceKey{pool, d.Name}
			if _, dup := index[k]; dup {
				continue
			}
			index[k] = d
			devices = append(devices, sliceDevice{pool: pool, node: opts.home(s, d), dev: d})
		}
	}

	allocated := map[deviceKey]bool{}
	for i := range claims {
		a := claims[i].Status.Allocation
		if a == nil {
			continue
		}
		for _, r := range a.Devices.Results {
			if r.Driver == driver && !ptr.Deref(r.AdminAccess, false) {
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

	// The nodes outside OpenGPUaaS, and those not chosen for the pool, decide
	// neither the mode nor the sharing facts.
	mode := detect(opts.deciding(current), driver, opts)
	var lay layout = dynamicLayout{driver: driver, opts: opts, counters: counters, totals: totals}
	if mode == ModeStatic {
		lay = staticLayout{driver: driver, opts: opts}
	}
	p := &Pool{Name: class.Name, Driver: driver, ClassHasConfig: len(class.Spec.Config) > 0, Mode: mode, layout: lay}
	for _, sd := range devices {
		if ptr.Deref(sd.dev.AllowMultipleAllocations, false) && !opts.UnmanagedNodes[sd.node] && !opts.unlisted(sd.node) {
			p.SharedDevices++
		}
	}
	sizes := map[string]*Size{}
	// A card is listed or not as a whole: the devices of one identity on a
	// chosen and on another node stay two cards.
	type cardKey struct {
		id       string
		unlisted bool
	}
	cards := map[cardKey]*Card{}
	models := map[string]bool{}
	missingModel := false
	driverVersions, cudaVersions := versionSet{}, versionSet{}
	for _, sd := range devices {
		if !matches(ctx, compiled, driver, sd.dev) {
			continue
		}
		// A device of a node outside OpenGPUaaS goes to its card only, and
		// the card to Pool.Unmanaged: the pool's sizes, model and versions
		// never see it. One of a node not chosen goes to Pool.Unlisted alike.
		poolSizes, unmanaged, unlisted := sizes, opts.UnmanagedNodes[sd.node], opts.unlisted(sd.node)
		if unmanaged || unlisted {
			poolSizes = map[string]*Size{}
		} else {
			if m, ok := attribute(sd.dev.Attributes, driver, opts.ProductAttribute); ok && m != "" {
				models[m] = true
			} else {
				missingModel = true
			}
			driverVersions.add(sd.dev.Attributes, driver, opts.driverVersionAttribute())
			cudaVersions.add(sd.dev.Attributes, driver, opts.cudaVersionAttribute())
		}

		card := lay.card(sd)
		key := cardKey{card.ID, unlisted}
		c, ok := cards[key]
		if !ok {
			c = &card
			c.Unmanaged = unmanaged
			cards[key] = c
		}
		c.Devices = append(c.Devices, sd.dev.Name)
		c.noteAttribute(sd.dev.Attributes, driver, opts.CardAttribute)
		if h, _ := deviceHealth(sd.dev); h != HealthOK && (c.Health == HealthOK || sd.dev.Name < c.unhealthyBy) {
			c.Health, c.unhealthyBy = h, sd.dev.Name
		}

		mem, ok := capacity(sd.dev.Capacity, driver, MemoryCapacity)
		if !ok {
			continue
		}
		// The same size may be written in several ways (40Gi, 40960Mi or
		// 42949672960 bytes): keyed by its exact value, it is one size. Its
		// name is the canonical quantity (Quantity.String()) of the first
		// device that has it, which keeps that device's format: 40960Mi
		// shows as 40Gi, 42949672960 stays in bytes.
		sizeName := sizeKey(mem)
		s, ok := poolSizes[sizeName]
		if !ok {
			s = &Size{Memory: mem.DeepCopy()}
			poolSizes[sizeName] = s
		}
		if lay.wholeDevice(sd) && (!c.WholeDevice || mem.Cmp(c.wholeSize) > 0) {
			c.wholeSize, c.WholeDevice = mem.DeepCopy(), true
		}
		free := !allocated[deviceKey{sd.pool, sd.dev.Name}] && fits(sd, counters)
		cs := c.size(mem)
		s.Total++
		cs.Total++
		if free {
			s.Free++
			cs.Free++
		}
		member := Device{Name: sd.dev.Name, Pool: sd.pool, Memory: mem.DeepCopy(), Free: free, consumes: sd.dev.ConsumesCounters}
		member.Position, member.PositionInt, member.HasPosition = typedAttribute(sd.dev.Attributes, driver, opts.PositionAttribute)
		c.Members = append(c.Members, member)
		c.noteCounters(sd, counters)
	}

	if len(models) == 1 && !missingModel {
		for m := range models {
			p.Model = m
		}
	}
	p.DriverVersion, p.CUDAVersion = driverVersions.String(), cudaVersions.String()
	for key, c := range cards {
		slices.Sort(c.Devices)
		c.Devices = slices.Compact(c.Devices)
		slices.SortFunc(c.Members, func(a, b Device) int { return cmp.Compare(a.Name, b.Name) })
		slices.SortFunc(c.Sizes, func(a, b Size) int { return a.Memory.Cmp(b.Memory) })
		lay.finish(c)
		if c.Unmanaged {
			p.Unmanaged = append(p.Unmanaged, *c)
			continue
		}
		if key.unlisted {
			p.Unlisted = append(p.Unlisted, *c)
			continue
		}
		if c.Health != HealthOK {
			// After finish: the memory figures describe the card as it is.
			c.markUnhealthy(sizes)
		}
		if from, ok := opts.Maintenance[c.Attribute]; ok && c.Attribute != "" {
			c.Maintenance = &from
			if from.Before(opts.MaintenanceEnd) {
				c.Withdrawn = true
				c.withdraw(sizes, func(s *Size) *int { return &s.Maintenance })
			}
		}
		if c.Attribute != "" && opts.FullCardOnly[c.Attribute] && lay.marks(c) {
			c.holdBack(sizes)
		}
		p.Cards = append(p.Cards, *c)
	}
	for _, s := range sizes {
		p.Sizes = append(p.Sizes, *s)
	}
	slices.SortFunc(p.Sizes, func(a, b Size) int { return a.Memory.Cmp(b.Memory) })
	slices.SortFunc(p.Cards, func(a, b Card) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(p.Unmanaged, func(a, b Card) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(p.Unlisted, func(a, b Card) int { return cmp.Compare(a.ID, b.ID) })
	return p, nil
}

// holdBack reserves the card for whole-card use: its free devices of every
// size but the full one are held back, on the card and in the pool's sizes.
func (c *Card) holdBack(sizes map[string]*Size) {
	c.FullCardOnly = true
	for i := range c.Sizes {
		cs := &c.Sizes[i]
		if c.IsFullSize(cs.Memory) || cs.Free == 0 {
			continue
		}
		ps := sizes[sizeKey(cs.Memory)]
		ps.Free -= cs.Free
		ps.Held += cs.Free
		ps.HeldCards++
		cs.Held, cs.Free = cs.Free, 0
	}
}

// sizeKey is the exact decimal value of a quantity, whatever its format.
func sizeKey(q resource.Quantity) string {
	c := q.DeepCopy()
	return c.AsDec().String()
}

// NewestSlices returns the complete newest generations of a driver's resource
// pools. Callers must not use a partial or older generation as evidence.
func NewestSlices(all []resourcev1.ResourceSlice, driver string) ([]*resourcev1.ResourceSlice, error) {
	return newestSlices(all, driver)
}

// newestSlices returns the slices of the driver that belong to the newest
// generation of their resource pool, sorted by pool and name. It mirrors the
// scheduler: only the newest generation counts, and a pool whose newest
// generation has a number of slices other than the ResourceSliceCount they
// state ("!=", not "<") is still being updated and is refused. An older
// generation is no fallback (the scheduler drops it, and a driver that
// updates slices in place leaves it incomplete as well). Such a resource pool
// is an error, so the pool is unreadable until the driver has published it in
// full: the sizes already published stay as they are, which is intended.
func newestSlices(all []resourcev1.ResourceSlice, driver string) ([]*resourcev1.ResourceSlice, error) {
	type newest struct {
		gen    int64
		slices []*resourcev1.ResourceSlice
	}
	pools := map[string]*newest{}
	for i := range all {
		s := &all[i]
		if s.Spec.Driver != driver {
			continue
		}
		n := pools[s.Spec.Pool.Name]
		switch {
		case n == nil || s.Spec.Pool.Generation > n.gen:
			pools[s.Spec.Pool.Name] = &newest{gen: s.Spec.Pool.Generation, slices: []*resourcev1.ResourceSlice{s}}
		case s.Spec.Pool.Generation == n.gen:
			n.slices = append(n.slices, s)
		}
	}
	var out []*resourcev1.ResourceSlice
	for _, name := range slices.Sorted(maps.Keys(pools)) {
		for _, s := range pools[name].slices {
			if s.Spec.Pool.ResourceSliceCount != int64(len(pools[name].slices)) {
				return nil, &BeingPublishedError{Driver: driver, Pool: name, Node: ptr.Deref(s.Spec.NodeName, ""), slices: len(pools[name].slices), said: s.Spec.Pool}
			}
		}
		out = append(out, pools[name].slices...)
	}
	slices.SortFunc(out, func(a, b *resourcev1.ResourceSlice) int {
		return cmp.Or(cmp.Compare(a.Spec.Pool.Name, b.Spec.Pool.Name), cmp.Compare(a.Name, b.Name))
	})
	return out, nil
}

// BeingPublishedError says that the newest generation of a resource pool is
// not complete, so nothing can be said about its cards.
type BeingPublishedError struct {
	Driver, Pool string
	// Node publishes it; empty for a resource pool of several nodes.
	Node   string
	slices int
	said   resourcev1.ResourcePool
}

func (e *BeingPublishedError) Error() string {
	return fmt.Sprintf("resource pool %s of driver %s: generation %d has %d slices, ResourceSliceCount says %d (still being published)",
		e.Pool, e.Driver, e.said.Generation, e.slices, e.said.ResourceSliceCount)
}

// matches reports whether every compiled selector matches the device. A run
// time error is no match: the scheduler does not allocate such a device.
func matches(ctx context.Context, compiled []dracel.CompilationResult, driver string, d *resourcev1.Device) bool {
	ok, err := evaluate(ctx, compiled, driver, d)
	return ok && err == nil
}

// evaluate is matches with the run time error.
func evaluate(ctx context.Context, compiled []dracel.CompilationResult, driver string, d *resourcev1.Device) (bool, error) {
	in := dracel.Device{
		Driver:                   driver,
		AllowMultipleAllocations: d.AllowMultipleAllocations,
		Attributes:               d.Attributes,
		Capacity:                 d.Capacity,
	}
	for _, c := range compiled {
		ok, _, err := c.DeviceMatches(ctx, in)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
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
	v, _, ok := typedAttribute(m, driver, name)
	return v, ok
}

// typedAttribute returns a string or integer attribute as a string, and
// whether it is an integer.
func typedAttribute(m map[resourcev1.QualifiedName]resourcev1.DeviceAttribute, driver, name string) (value string, isInt, ok bool) {
	if name == "" {
		return "", false, false
	}
	a, found := lookup(m, driver, name)
	switch {
	case !found:
		return "", false, false
	case a.StringValue != nil:
		return *a.StringValue, false, true
	case a.IntValue != nil:
		return strconv.FormatInt(*a.IntValue, 10), true, true
	}
	return "", false, false
}
