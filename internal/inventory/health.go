package inventory

import (
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
)

// Health is why a card is unhealthy, as the driver reports it (Part B, card
// health); HealthOK when it is healthy. The values are the reasons of the
// GPUReservation condition CardHealthy.
type Health string

const (
	// HealthOK: no device of the card carries a NoSchedule or NoExecute
	// taint.
	HealthOK Health = ""
	// HealthMemoryErrors: a taint whose value or key names memoryErrors.
	HealthMemoryErrors Health = "MemoryErrors"
	// HealthOffBus: a taint whose value or key names offBus.
	HealthOffBus Health = "OffBus"
	// HealthOther: a taint that names neither.
	HealthOther Health = "Other"
	// HealthGone: no device of the reservation's card is published any more,
	// as a card off the bus (CardHealth only: such a card is not in a Pool).
	// A re-cut keeps or republishes some of the card's devices and is not
	// Gone.
	HealthGone Health = "Gone"
)

// deviceHealth reads the driver's taints of a device (Device.Taints, the
// standard DRA mechanism): one of effect NoSchedule or NoExecute makes it
// unhealthy. None is informational and an unknown effect counts as None, as
// the API requires. The reason comes from the taint's value, then the last
// segment of its key; a known reason wins over another one. noExecute tells
// that one of the taints has effect NoExecute: Kubernetes then evicts the
// pods that use the device.
func deviceHealth(d *resourcev1.Device) (h Health, noExecute bool) {
	for _, t := range d.Taints {
		if t.Effect != resourcev1.DeviceTaintEffectNoSchedule && t.Effect != resourcev1.DeviceTaintEffectNoExecute {
			continue
		}
		noExecute = noExecute || t.Effect == resourcev1.DeviceTaintEffectNoExecute
		key := t.Key[strings.LastIndex(t.Key, "/")+1:]
		switch {
		case t.Value == "memoryErrors" || key == "memoryErrors":
			h = HealthMemoryErrors
		case t.Value == "offBus" || key == "offBus":
			if h != HealthMemoryErrors {
				h = HealthOffBus
			}
		case h == HealthOK:
			h = HealthOther
		}
	}
	return h, noExecute
}

// markUnhealthy takes an unhealthy card out of the pool (withdraw), its
// devices counted unhealthy; every member carries the card's health.
func (c *Card) markUnhealthy(sizes map[string]*Size) {
	for i := range c.Members {
		c.Members[i].Health = c.Health
	}
	c.withdraw(sizes, func(s *Size) *int { return &s.Unhealthy })
}

// withdraw takes the card out of the pool: its devices that would be free
// stop being free and are counted in the field counter returns, on the card
// and in the pool's sizes. Its memory figures stay those of the card
// (layout.finish ran first), but none of its free memory is said to be
// split. Run before holdBack, which looks at free devices only.
func (c *Card) withdraw(sizes map[string]*Size, counter func(*Size) *int) {
	c.memory.Fragmented = false
	for i := range c.Members {
		m := &c.Members[i]
		if !m.Free {
			continue
		}
		m.Free = false
		cs, ps := c.size(m.Memory), sizes[sizeKey(m.Memory)]
		cs.Free--
		*counter(cs)++
		ps.Free--
		*counter(ps)++
	}
}

// Unhealthy returns the pool's unhealthy cards, sorted by ID.
func (p *Pool) Unhealthy() []Card {
	var out []Card
	for _, c := range p.Cards {
		if c.Health != HealthOK {
			out = append(out, c)
		}
	}
	return out
}

// CardHealth returns the health of the card that holds a device of the
// driver, named by its resource pool and name as in an allocation result,
// from the newest generation of that resource pool: the reason of the
// lowest-named unhealthy device of its card (cards are found as Build finds
// them), and whether a NoExecute taint evicts its pods. When the device is no
// longer published its card is found by card, the value the reservation
// recorded of the card attribute (or the parent attribute): HealthGone only
// when no device of that card is published any more; a card that keeps or
// republishes devices (a re-cut) is judged by their taints; without card
// nothing is said against the card. known is false while nothing can be
// said: the resource pool has no slice or is still being published.
func CardHealth(all []resourcev1.ResourceSlice, driver, resourcePool, device, card string, opts Options) (h Health, noExecute, known bool) {
	var own []resourcev1.ResourceSlice
	for i := range all {
		if all[i].Spec.Driver == driver && all[i].Spec.Pool.Name == resourcePool {
			own = append(own, all[i])
		}
	}
	current, err := newestSlices(own, driver)
	if err != nil || len(current) == 0 {
		return HealthOK, false, false
	}
	var lay layout = dynamicLayout{driver: driver, opts: opts}
	if detect(current, driver, opts) == ModeStatic {
		lay = staticLayout{driver: driver, opts: opts}
	}
	var devices []sliceDevice
	id, byCard := "", ""
	for _, s := range current {
		for j := range s.Spec.Devices {
			sd := sliceDevice{pool: resourcePool, dev: &s.Spec.Devices[j]}
			devices = append(devices, sd)
			switch {
			case sd.dev.Name == device:
				id = lay.card(sd).ID
			case byCard == "" && card != "" && onCard(sd, driver, card, opts):
				byCard = lay.card(sd).ID
			}
		}
	}
	switch {
	case id == "" && card == "":
		return HealthOK, false, true
	case id == "" && byCard == "":
		return HealthGone, false, true
	case id == "":
		id = byCard
	}
	first := ""
	for _, sd := range devices {
		dh, ne := deviceHealth(sd.dev)
		if dh == HealthOK || lay.card(sd).ID != id {
			continue
		}
		if first == "" || sd.dev.Name < first {
			h, first = dh, sd.dev.Name
		}
		noExecute = noExecute || ne
	}
	return h, noExecute, true
}

// onCard reports whether the device names the card in its card attribute or
// its parent attribute.
func onCard(sd sliceDevice, driver, card string, opts Options) bool {
	for _, name := range []string{opts.CardAttribute, opts.parentAttribute()} {
		if v, ok := attribute(sd.dev.Attributes, driver, name); ok && v == card {
			return true
		}
	}
	return false
}

// CardAttribute returns the card attribute's value of the card that holds a
// device of the driver, as Build gives it (Card.Attribute), from the newest
// generation of its resource pool: "" when the device is no longer published
// or its card's devices disagree. known is false while the resource pool has
// no slice or is still being published.
func CardAttribute(all []resourcev1.ResourceSlice, driver, resourcePool, device string, opts Options) (attribute string, known bool) {
	var own []resourcev1.ResourceSlice
	for i := range all {
		if all[i].Spec.Driver == driver && all[i].Spec.Pool.Name == resourcePool {
			own = append(own, all[i])
		}
	}
	current, err := newestSlices(own, driver)
	if err != nil || len(current) == 0 {
		return "", false
	}
	var lay layout = dynamicLayout{driver: driver, opts: opts}
	if detect(current, driver, opts) == ModeStatic {
		lay = staticLayout{driver: driver, opts: opts}
	}
	var devices []sliceDevice
	id := ""
	for _, s := range current {
		for j := range s.Spec.Devices {
			sd := sliceDevice{pool: resourcePool, dev: &s.Spec.Devices[j]}
			devices = append(devices, sd)
			if sd.dev.Name == device {
				id = lay.card(sd).ID
			}
		}
	}
	var c Card
	for _, sd := range devices {
		if id != "" && lay.card(sd).ID == id {
			c.noteAttribute(sd.dev.Attributes, driver, opts.CardAttribute)
		}
	}
	return c.Attribute, true
}
