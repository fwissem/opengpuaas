package inventory

import (
	"maps"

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

// CardMemory is a card's memory as the pages show it.
type CardMemory struct {
	Total, Free resource.Quantity
	// Fragmented tells that the card has free memory that no free device can
	// take whole.
	Fragmented bool
}

// layout is the one seam between the MIG modes: what Build must ask about a
// device or a card whose answer depends on how the driver publishes capacity.
// Today's (dynamic) rules are its only implementation; the static one comes
// next (decision 26, step 8s-b).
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
}

var _ layout = dynamicLayout{}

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
