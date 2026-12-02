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
func DevicesOf(results []resourcev1.DeviceRequestAllocationResult, slices []resourcev1.ResourceSlice, a Attributes) ([]Device, bool) {
	if len(results) == 0 {
		return nil, false
	}
	devs := make([]Device, 0, len(results))
	for _, res := range results {
		d := findDevice(slices, res.Driver, res.Pool, res.Device)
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

// findDevice returns the device of the driver's pool with the given name, as
// the newest generation of the pool's slices lists it, or nil (the
// controller's lookup of the same name).
func findDevice(slices []resourcev1.ResourceSlice, driver, pool, name string) *resourcev1.Device {
	var found *resourcev1.Device
	var generation int64
	for i := range slices {
		s := &slices[i]
		if s.Spec.Driver != driver || s.Spec.Pool.Name != pool || (found != nil && s.Spec.Pool.Generation <= generation) {
			continue
		}
		for j := range s.Spec.Devices {
			if s.Spec.Devices[j].Name == name {
				found, generation = &s.Spec.Devices[j], s.Spec.Pool.Generation
				break
			}
		}
	}
	return found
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
