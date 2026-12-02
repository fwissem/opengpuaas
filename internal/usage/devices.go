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
	// partition). Empty: not known (the NVIDIA driver, until verified on
	// real GPUs), so a slice of a card reads as unknown.
	Instance string
}

// DevicesOf maps a claim's allocation results to monitoring devices through
// the attributes the devices carry in the driver's ResourceSlices. ok is false
// when no device is allocated or one of them cannot be named: it is in no
// slice, carries none of the UUID attributes, has an instance attribute that
// is neither a string nor an integer, or is a slice of a card whose instance
// is not known. The reservation is then unknown: never idle.
func DevicesOf(results []resourcev1.DeviceRequestAllocationResult, devices DeviceIndex, a Attributes) ([]Device, bool) {
	if len(results) == 0 {
		return nil, false
	}
	devs := make([]Device, 0, len(results))
	for _, res := range results {
		d := devices[deviceKey{res.Driver, res.Pool, res.Device}].device
		if d == nil {
			return nil, false
		}
		var out Device
		found := -1
		for i, name := range a.UUID {
			if v, present, ok := attribute(d.Attributes, res.Driver, name); present && ok && v != "" {
				out.UUID, found = v, i
				break
			}
		}
		if found < 0 {
			return nil, false
		}
		if a.Instance != "" {
			v, present, ok := attribute(d.Attributes, res.Driver, a.Instance)
			if present && !ok {
				return nil, false
			}
			out.Instance = v
		}
		if found < len(a.UUID)-1 && out.Instance == "" {
			return nil, false
		}
		devs = append(devs, out)
	}
	return devs, true
}

type deviceKey struct{ driver, pool, name string }

type indexedDevice struct {
	device     *resourcev1.Device
	generation int64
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
				idx[k] = indexedDevice{&s.Spec.Devices[j], s.Spec.Pool.Generation}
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
