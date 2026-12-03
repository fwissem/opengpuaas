package inventory

import (
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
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
	// HealthUnknown: a taint that names neither.
	HealthUnknown Health = "Unknown"
	// HealthGone: the reserved device is no longer published (CardHealth
	// only: a device that left the slices has no card in a Pool).
	HealthGone Health = "Gone"
)

// deviceHealth reads the driver's taints of a device (Device.Taints, the
// standard DRA mechanism): one of effect NoSchedule or NoExecute makes it
// unhealthy. None is informational and an unknown effect counts as None, as
// the API requires. The reason comes from the taint's value, then the last
// segment of its key; a known reason wins over an unknown one.
func deviceHealth(d *resourcev1.Device) Health {
	h := HealthOK
	for _, t := range d.Taints {
		if t.Effect != resourcev1.DeviceTaintEffectNoSchedule && t.Effect != resourcev1.DeviceTaintEffectNoExecute {
			continue
		}
		key := t.Key[strings.LastIndex(t.Key, "/")+1:]
		switch {
		case t.Value == "memoryErrors" || key == "memoryErrors":
			return HealthMemoryErrors
		case t.Value == "offBus" || key == "offBus":
			return HealthOffBus
		}
		h = HealthUnknown
	}
	return h
}

// markUnhealthy takes an unhealthy card out of the pool: its devices that
// would be free stop being free and are counted unhealthy, on the card and in
// the pool's sizes; every member carries the card's health. Its free memory
// is zero. Run before holdBack, which looks at free devices only.
func (c *Card) markUnhealthy(sizes map[string]*Size) {
	for i := range c.Members {
		m := &c.Members[i]
		m.Health = c.Health
		if !m.Free {
			continue
		}
		m.Free = false
		cs, ps := c.size(m.Memory), sizes[sizeKey(m.Memory)]
		cs.Free--
		cs.Unhealthy++
		ps.Free--
		ps.Unhealthy++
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
// from the newest generation of that resource pool: HealthGone when the
// device is no longer published, else the first unhealthy device of its card
// (cards are found as Build finds them). known is false while nothing can be
// said: the resource pool has no slice or is still being published.
func CardHealth(all []resourcev1.ResourceSlice, driver, resourcePool, device string, opts Options) (h Health, known bool) {
	var own []resourcev1.ResourceSlice
	for i := range all {
		if all[i].Spec.Driver == driver && all[i].Spec.Pool.Name == resourcePool {
			own = append(own, all[i])
		}
	}
	current, err := newestSlices(own, driver)
	if err != nil || len(current) == 0 {
		return HealthOK, false
	}
	var lay layout = dynamicLayout{driver: driver, opts: opts}
	if detect(current, driver, opts) == ModeStatic {
		lay = staticLayout{driver: driver, opts: opts}
	}
	var devices []sliceDevice
	id, found := "", false
	for _, s := range current {
		for j := range s.Spec.Devices {
			sd := sliceDevice{pool: resourcePool, dev: &s.Spec.Devices[j]}
			devices = append(devices, sd)
			if sd.dev.Name == device {
				id, found = lay.card(sd).ID, true
			}
		}
	}
	if !found {
		return HealthGone, true
	}
	for _, sd := range devices {
		if h := deviceHealth(sd.dev); h != HealthOK && lay.card(sd).ID == id {
			return h, true
		}
	}
	return HealthOK, true
}

// zeroFree reports a card's memory as having nothing free, for an unhealthy
// card.
func zeroFree(m CardMemory) CardMemory {
	m.Free, m.Fragmented = resource.Quantity{}, false
	return m
}
