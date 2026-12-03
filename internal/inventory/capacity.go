package inventory

import (
	"cmp"
	"fmt"
	"maps"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Mode is how a DRA driver publishes GPU capacity (decision 26).
type Mode string

const (
	// ModeUnknown: nothing readable yet (a resource pool still being
	// published), or not detected.
	ModeUnknown Mode = ""
	// ModeNone: whole GPUs only, no counter and no MIG device.
	ModeNone Mode = "None"
	// ModeStatic: pre-cut MIG devices, no counters.
	ModeStatic Mode = "Static"
	// ModeDynamic: devices consume shared counters.
	ModeDynamic Mode = "Dynamic"
	// ModeMixed: both signals, or a MIG device beside a whole device of its
	// own card.
	ModeMixed Mode = "Mixed"
)

// The type attribute's values (NVIDIA: attribute "type", step 9) and the
// default attribute names, those of the NVIDIA driver.
const (
	typeWhole              = "gpu"
	typeMIG                = "mig"
	DefaultTypeAttribute   = "type"
	DefaultParentAttribute = "parentUUID"
)

// The keys of the MIG setting in the policy parameters (decision 26), which
// the operator renders from OpenGPUaaS spec.mig and the controller reads live.
const (
	ParamMIGMode                          = "migMode"
	ParamMIGTechnologyPreviewAcknowledged = "migTechnologyPreviewAcknowledged"
)

// ParseSetting reads the cluster's MIG setting from the values of the two
// parameter keys: Dynamic only when mode is "Dynamic" and ack is "true",
// Static otherwise. A value that is neither empty nor a valid setting, or
// Dynamic without the acknowledgment, is Static with an error saying why: it
// fails safe, since the setting only holds new reservations (a Static
// setting on a dynamic driver closes its pools), never opens capacity.
func ParseSetting(mode, ack string) (Mode, error) {
	switch Mode(mode) {
	case ModeUnknown, ModeStatic:
		return ModeStatic, nil
	case ModeDynamic:
		if ack == "true" {
			return ModeDynamic, nil
		}
		return ModeStatic, fmt.Errorf("%s is Dynamic but %s is %q, not \"true\": Dynamic MIG is a Technology Preview; Static applies",
			ParamMIGMode, ParamMIGTechnologyPreviewAcknowledged, ack)
	}
	return ModeStatic, fmt.Errorf("%s is %q, want Static or Dynamic; Static applies", ParamMIGMode, mode)
}

func (o Options) typeAttribute() string   { return cmp.Or(o.TypeAttribute, DefaultTypeAttribute) }
func (o Options) parentAttribute() string { return cmp.Or(o.ParentAttribute, DefaultParentAttribute) }

// Detect reads how the driver publishes capacity, from the newest generation
// of each of its resource pools, every device of the driver (not only those
// a class selects). Dynamic: a counter set, or a device that consumes one.
// Static: a device of type "mig" (Options.TypeAttribute) that consumes
// nothing. Mixed: both, or a whole device (type "gpu") beside MIG devices
// whose parent (Options.ParentAttribute) names it, which is what a dynamic
// driver looks like when the API server dropped its counters. None: neither.
// A resource pool still being published is an error (ModeUnknown).
func Detect(slices []resourcev1.ResourceSlice, driver string, opts Options) (Mode, error) {
	current, err := newestSlices(slices, driver)
	if err != nil {
		return ModeUnknown, err
	}
	return detect(current, driver, opts), nil
}

func detect(current []*resourcev1.ResourceSlice, driver string, opts Options) Mode {
	counters, mig := false, false
	parents := map[string]bool{} // "<resource pool>/<parent>" of the MIG devices
	cards := map[string]bool{}   // the bare parents: the static layout's MIG card IDs
	var whole []sliceDevice
	for _, s := range current {
		counters = counters || len(s.Spec.SharedCounters) > 0
		for i := range s.Spec.Devices {
			d := &s.Spec.Devices[i]
			if len(d.ConsumesCounters) > 0 {
				counters = true
				continue
			}
			switch t, _ := attribute(d.Attributes, driver, opts.typeAttribute()); t {
			case typeMIG:
				mig = true
				if p, _ := attribute(d.Attributes, driver, opts.parentAttribute()); p != "" {
					parents[s.Spec.Pool.Name+"/"+p] = true
					cards[p] = true
				}
			case typeWhole:
				whole = append(whole, sliceDevice{pool: s.Spec.Pool.Name, dev: d})
			}
		}
	}
	switch {
	case counters && mig:
		return ModeMixed
	case counters:
		return ModeDynamic
	case !mig:
		return ModeNone
	}
	// The parent holds the card's own identity (NVIDIA: its uuid), whatever
	// the attribute of the whole device that carries it. A whole device the
	// static layout would put on a MIG card (its card attribute, compared as
	// staticLayout.card does, whatever the resource pool) is the same case.
	for _, w := range whole {
		if id, ok := attribute(w.dev.Attributes, driver, opts.CardAttribute); ok && cards[id] {
			return ModeMixed
		}
		for _, a := range w.dev.Attributes {
			if a.StringValue != nil && parents[w.pool+"/"+*a.StringValue] {
				return ModeMixed
			}
		}
	}
	return ModeStatic
}

// CardMemory is a card's memory as the pages show it.
type CardMemory struct {
	Total, Free resource.Quantity
	// Fragmented tells that the card has free memory that no free device can
	// take whole.
	Fragmented bool
}

// layout is the one seam between the MIG modes: what Build must ask about a
// device or a card whose answer depends on how the driver publishes capacity.
// Build picks the adapter from the driver's own slices (Detect), never from a
// setting (Rule 2): staticLayout for Static, dynamicLayout (today's rules)
// otherwise.
type layout interface {
	// card returns the card the device is on, with no devices listed yet.
	card(sd sliceDevice) Card
	// wholeDevice reports whether the device is its card taken whole.
	wholeDevice(sd sliceDevice) bool
	// finish completes a card once all its devices are read, before any is
	// held back: FullSize, whether it can be taken whole (Card.Whole) and
	// its memory figures (Card.Memory).
	finish(c *Card)
	// packs reports whether the card or position a slice takes changes what
	// stays free for others (packing and the position preference apply).
	packs() bool
	// marks reports whether the whole-card-only marking applies to the card
	// (Options.FullCardOnly), once finished.
	marks(c *Card) bool
}

var (
	_ layout = dynamicLayout{}
	_ layout = staticLayout{}
)

// dynamicLayout is how a driver with shared counters publishes capacity:
// partitions and the full device of a card consume its counter set.
type dynamicLayout struct {
	driver           string
	opts             Options
	counters, totals map[counterKey]map[string]resource.Quantity
}

// card returns the card of a device, with no devices listed yet. A device
// that consumes counters is on the card of its first counter set,
// "<resource pool>/<set>"; one with neither counters nor a card attribute is a
// card of its own, "<resource pool>/device/<name>": qualified by the pool
// because a node-local driver reuses device names on every node, and with
// "device/" because a device named like a counter set of its pool must not
// land on that set's card (a set name has no slash).
func (l dynamicLayout) card(sd sliceDevice) Card {
	if len(sd.dev.ConsumesCounters) > 0 {
		set := sd.dev.ConsumesCounters[0].CounterSet
		card := Card{ID: sd.pool + "/" + set, Node: sd.node}
		if rem, ok := l.counters[counterKey{sd.pool, set}]; ok {
			card.Remaining = maps.Clone(rem)
			card.Capacity = maps.Clone(l.totals[counterKey{sd.pool, set}])
		}
		return card
	}
	if id, ok := attribute(sd.dev.Attributes, l.driver, l.opts.CardAttribute); ok && id != "" {
		return Card{ID: id, Node: sd.node}
	}
	return Card{ID: sd.pool + "/device/" + sd.dev.Name, Node: sd.node}
}

// wholeDevice reports whether the device consumes, from the counter set of
// its card (its first counter set), every counter the set offers, at exactly
// what the set offers: it is the whole card.
func (l dynamicLayout) wholeDevice(sd sliceDevice) bool {
	if len(sd.dev.ConsumesCounters) == 0 {
		return false
	}
	cc := sd.dev.ConsumesCounters[0]
	total, ok := l.totals[counterKey{sd.pool, cc.CounterSet}]
	if !ok || len(total) == 0 {
		return false
	}
	for name, t := range total {
		c, ok := cc.Counters[name]
		if !ok || c.Value.Cmp(t) != 0 {
			return false
		}
	}
	return true
}

// finish sets FullSize, the size of the device that consumes the whole
// counter set, else the largest size (c.Sizes is sorted), and the card's
// whole flag and memory figures.
func (dynamicLayout) finish(c *Card) {
	switch {
	case c.WholeDevice:
		c.FullSize = c.wholeSize.DeepCopy()
	case len(c.Sizes) > 0:
		c.FullSize = c.Sizes[len(c.Sizes)-1].Memory.DeepCopy()
	}
	c.whole = dynamicWhole(c)
	c.memory, c.hasMemory = dynamicMemory(c)
	c.finished = true
}

// packs reports true: a slice consumes its card's counters, so the card it
// takes changes what stays free for others.
func (dynamicLayout) packs() bool { return true }

// marks reports true: a marked card offers only its full size.
func (dynamicLayout) marks(*Card) bool { return true }

// staticLayout is how a driver with static MIG publishes capacity: pre-cut
// slices of type "mig" naming their card in the parent attribute, and cards
// not in MIG mode as one device of type "gpu"; no counters, a fixed layout.
type staticLayout struct {
	driver string
	opts   Options
}

func (l staticLayout) isMIG(sd sliceDevice) bool {
	t, _ := attribute(sd.dev.Attributes, l.driver, l.opts.typeAttribute())
	return t == typeMIG
}

// card returns the card of a device, with no devices listed yet. A MIG device
// is on the card its parent attribute names, never the card attribute's
// (with uuid as card attribute each NVIDIA slice would be a card of its
// own); without a parent it is a card of its own. Another device follows
// today's rule: the card attribute, else a card of its own.
func (l staticLayout) card(sd sliceDevice) Card {
	if !l.isMIG(sd) {
		return dynamicLayout{driver: l.driver, opts: l.opts}.card(sd)
	}
	if id, ok := attribute(sd.dev.Attributes, l.driver, l.opts.parentAttribute()); ok && id != "" {
		return Card{ID: id, Node: sd.node}
	}
	return Card{ID: sd.pool + "/device/" + sd.dev.Name, Node: sd.node}
}

// wholeDevice reports whether the device is a card not in MIG mode: type
// "gpu", consuming nothing.
func (l staticLayout) wholeDevice(sd sliceDevice) bool {
	t, _ := attribute(sd.dev.Attributes, l.driver, l.opts.typeAttribute())
	return t == typeWhole && len(sd.dev.ConsumesCounters) == 0
}

// finish sets the card's figures. It is whole only through a whole device,
// never by its number of devices (a MIG card cut as one slice is not whole).
// FullSize is the whole device's size, else the sum of the card's slices (O1:
// for the title and status.cardMemory only, never for fit). Memory is the
// sum of the slices and of the free ones; a fixed layout is not fragmented.
func (staticLayout) finish(c *Card) {
	var total, free resource.Quantity
	for _, m := range c.Members {
		total.Add(m.Memory)
		if m.Free {
			free.Add(m.Memory)
		}
	}
	c.FullSize = total.DeepCopy()
	if c.WholeDevice {
		c.FullSize = c.wholeSize.DeepCopy()
	}
	c.whole = c.WholeDevice
	c.memory, c.hasMemory = CardMemory{Total: total, Free: free}, len(c.Members) > 0
	c.finished = true
}

// packs reports false: the card a slice takes leaves the others as they are.
func (staticLayout) packs() bool { return false }

// marks reports whether the card is whole: a MIG card cannot be taken whole,
// so the marking means nothing there and is ignored (O6).
func (staticLayout) marks(c *Card) bool { return c.whole }

// dynamicWhole reports whether the card can be taken whole by one device:
// one that consumes its whole counter set, or its single sized device. A card of several
// devices without such a one (static partitions grouped by the card
// attribute) has a FullSize, its largest size, but no whole device.
func dynamicWhole(c *Card) bool {
	return c.WholeDevice || len(c.Members) == 1
}

// dynamicMemory returns the card's memory figures: from the memory counter
// when the card has one, else the card is its own device, free when no device of it is busy. Fragmented compares
// the free memory with the largest free device, held-back ones included
// (this is about the card, not about what may be placed on it).
func dynamicMemory(c *Card) (CardMemory, bool) {
	busy := false
	for _, m := range c.Members {
		busy = busy || !m.Free
	}
	var largest resource.Quantity
	for _, s := range c.Sizes {
		if s.Free+s.Held > 0 && s.Memory.Cmp(largest) > 0 {
			largest = s.Memory
		}
	}
	var m CardMemory
	if capQ, ok := c.Capacity[MemoryCapacity]; ok && !capQ.IsZero() {
		m.Total = capQ.DeepCopy()
		m.Free = c.Remaining[MemoryCapacity].DeepCopy()
	} else if !c.FullSize.IsZero() {
		m.Total = c.FullSize.DeepCopy()
		if !busy {
			m.Free = c.FullSize.DeepCopy()
		}
	} else {
		return CardMemory{}, false
	}
	if m.Free.Cmp(m.Total) > 0 {
		m.Free = m.Total.DeepCopy()
	}
	if m.Free.Sign() < 0 {
		m.Free = resource.Quantity{}
	}
	m.Fragmented = m.Free.Sign() > 0 && m.Free.Cmp(largest) > 0
	return m, true
}
