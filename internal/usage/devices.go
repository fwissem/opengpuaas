package usage

import (
	"strconv"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
)

// Attributes say which device attributes carry the monitoring identity.
type Attributes struct {
	// UUID are tried in order; the first one present gives the card's UUID.
	// Any but the last names the card of a slice (NVIDIA's parentUUID on a
	// MIG device), whose instance must then be known. The simulated
	// driver's devices carry uuid.
	UUID []string
	// Instance gives the GPU instance id of a slice (the simulated driver's
	// partition). Empty, or absent on a device: not known (NVIDIA's DRA
	// driver v0.5.1 publishes none), so the slice is matched by its profile
	// or reads as unknown.
	Instance string
	// Profile gives the MIG profile of a slice (NVIDIA's profile, as
	// 1g.10gb), by which MatchProfiles matches a slice whose instance no
	// attribute gives. Empty: no such match.
	Profile string
}

// DevicesOf maps a claim's allocation results to monitoring devices through
// the attributes the devices carry in the driver's ResourceSlices, or the
// instance MatchProfiles found. ok is false when no device is allocated or
// one of them cannot be named: it is in no slice, carries none of the UUID
// attributes, has an instance attribute that is neither a string nor an
// integer, or is a slice of a card whose instance is not known. The
// reservation is then unknown: never idle.
func DevicesOf(results []resourcev1.DeviceRequestAllocationResult, devices DeviceIndex, a Attributes) ([]Device, bool) {
	if len(results) == 0 {
		return nil, false
	}
	devs := make([]Device, 0, len(results))
	for _, res := range results {
		e := devices[deviceKey{res.Driver, res.Pool, res.Device}]
		if e.device == nil {
			return nil, false
		}
		out, isSlice, ok := monitored(e.device, res.Driver, a)
		if !ok {
			return nil, false
		}
		if isSlice && out.Instance == "" {
			out.Instance = e.instance
		}
		if isSlice && out.Instance == "" {
			return nil, false
		}
		devs = append(devs, out)
	}
	return devs, true
}

// CardUUID is the monitoring UUID of the card a device sits on, whole or
// slice: unlike DevicesOf it needs no GPU instance, because a card's figure is
// built from every instance the exporter reads for the UUID. ok is false when
// the device is in no slice or carries no UUID attribute.
func (idx DeviceIndex) CardUUID(driver, pool, name string, a Attributes) (string, bool) {
	e := idx[deviceKey{driver, pool, name}]
	if e.device == nil {
		return "", false
	}
	d, _, ok := monitored(e.device, driver, a)
	return d.UUID, ok
}

// monitored is a device as its attributes name it: the first UUID attribute
// present, isSlice when that is any but the last (the card of a slice), and
// the instance attribute's value. ok is false without a UUID, or with an
// instance attribute of another type than a string or an integer.
func monitored(d *resourcev1.Device, driver string, a Attributes) (out Device, isSlice, ok bool) {
	found := -1
	for i, name := range a.UUID {
		if v, present, ok := attribute(d.Attributes, driver, name); present && ok && v != "" {
			out.UUID, found = v, i
			break
		}
	}
	if found < 0 {
		return Device{}, false, false
	}
	if a.Instance != "" {
		v, present, ok := attribute(d.Attributes, driver, a.Instance)
		if present && !ok {
			return Device{}, false, false
		}
		out.Instance = v
	}
	return out, found < len(a.UUID)-1, true
}

// MatchProfiles finds the GPU instance of each slice whose instance no
// attribute gives, by its MIG profile (decision 59). NVIDIA's DRA driver
// (v0.5.1) publishes a slice's card (parentUUID) and profile but no GPU
// instance id; the exporter names an instance by its card (UUID), id
// (GPU_I_ID) and profile (GPU_I_PROFILE). The id follows the order the
// instances were created, not their place on the card (the same layout cut
// twice got other ids), so no rule derives it from the device name. A slice
// is matched only when its card shows the same profiles, as many of each, in
// the newest generation of the slices and in readings, and its profile is
// the only one of its kind on the card: both sides then name the same
// instance. Two slices of one profile on a card, a card whose two sides
// differ (a re-cut, a plugin that has not republished), an instance read
// with two profiles in the window or a device without a profile leave the
// card's slices unmatched: unknown, never idle. So does a slice of a pool in
// unsettled (its generation changed within the window, so the window may
// still hold series of the layout before). Call it once per read, on the
// index of the same poll.
func (idx DeviceIndex) MatchProfiles(readings map[Device]Reading, a Attributes, unsettled map[PoolRef]bool) {
	if a.Profile == "" {
		return
	}
	newest := idx.Generations()
	// unsure are the cards one side cannot describe.
	unsure := map[string]bool{}
	published := map[string]map[string][]deviceKey{} // card, profile: its slices
	for k, e := range idx {
		d, isSlice, ok := monitored(e.device, k.driver, a)
		pool := PoolRef{Driver: k.driver, Pool: k.pool}
		if !ok || !isSlice || e.generation != newest[pool] {
			continue
		}
		if unsettled[pool] {
			unsure[d.UUID] = true
			continue
		}
		profile, present, ok := attribute(e.device.Attributes, k.driver, a.Profile)
		if !present || !ok || profile == "" {
			unsure[d.UUID] = true
			continue
		}
		if published[d.UUID] == nil {
			published[d.UUID] = map[string][]deviceKey{}
		}
		published[d.UUID][profile] = append(published[d.UUID][profile], k)
	}
	read := map[string]map[string][]string{} // card, profile: its instances
	for d, r := range readings {
		if d.UUID == "" || d.Instance == "" {
			continue
		}
		// None, or two (an id reused by a re-cut in the window): the
		// instance cannot stand for one slice.
		if len(r.Profiles) != 1 {
			unsure[d.UUID] = true
		}
		for _, p := range r.Profiles {
			if read[d.UUID] == nil {
				read[d.UUID] = map[string][]string{}
			}
			read[d.UUID][p] = append(read[d.UUID][p], d.Instance)
		}
	}
	for card, byProfile := range published {
		if unsure[card] || len(read[card]) != len(byProfile) {
			continue
		}
		same := true
		for p, keys := range byProfile {
			same = same && len(read[card][p]) == len(keys)
		}
		if !same {
			continue
		}
		for p, keys := range byProfile {
			if len(keys) == 1 {
				e := idx[keys[0]]
				e.instance = read[card][p][0]
				idx[keys[0]] = e
			}
		}
	}
}

// PoolRef names a resource pool of a driver.
type PoolRef struct{ Driver, Pool string }

// Generations are the newest generation of each pool in the index.
func (idx DeviceIndex) Generations() map[PoolRef]int64 {
	out := map[PoolRef]int64{}
	for k, e := range idx {
		p := PoolRef{Driver: k.driver, Pool: k.pool}
		out[p] = max(out[p], e.generation)
	}
	return out
}

type deviceKey struct{ driver, pool, name string }

type indexedDevice struct {
	device     *resourcev1.Device
	generation int64
	// instance is the GPU instance MatchProfiles found; "" when none.
	instance string
}

// DeviceIndex holds the devices of the ResourceSlices by driver, resource
// pool and name. Build it once per poll with IndexDevices.
type DeviceIndex map[deviceKey]indexedDevice

// IndexDevices indexes the devices of the slices; a device listed by several
// generations of its pool is taken from the newest (the controller's lookup
// of the same name). The index points into slices, which must outlive it.
func IndexDevices(slices []resourcev1.ResourceSlice) DeviceIndex {
	idx := DeviceIndex{}
	for i := range slices {
		s := &slices[i]
		for j := range s.Spec.Devices {
			k := deviceKey{s.Spec.Driver, s.Spec.Pool.Name, s.Spec.Devices[j].Name}
			if cur, ok := idx[k]; !ok || s.Spec.Pool.Generation > cur.generation {
				idx[k] = indexedDevice{device: &s.Spec.Devices[j], generation: s.Spec.Pool.Generation}
			}
		}
	}
	return idx
}

// attribute returns a device attribute as a string: present tells whether the
// device carries it, ok whether it is a string or an integer. An unqualified
// name also matches the name qualified with the driver.
func attribute(attrs map[resourcev1.QualifiedName]resourcev1.DeviceAttribute, driver, name string) (v string, present, ok bool) {
	a, present := attrs[resourcev1.QualifiedName(name)]
	if !present && !strings.Contains(name, "/") {
		a, present = attrs[resourcev1.QualifiedName(driver+"/"+name)]
	}
	switch {
	case !present:
		return "", false, false
	case a.StringValue != nil:
		return *a.StringValue, true, true
	case a.IntValue != nil:
		return strconv.FormatInt(*a.IntValue, 10), true, true
	}
	return "", true, false
}
