package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// deviceDetails is what the status records about an allocated device.
type deviceDetails struct {
	model, card string
}

// deviceInfo reads the product name and the parent card of an allocated
// device from the ResourceSlices of its driver. found is false when no slice
// lists the device (yet). An attribute the device lacks is left empty and
// logged once per device and attribute.
func (r *GPUAssignmentReconciler) deviceInfo(ctx context.Context, res resourcev1.DeviceRequestAllocationResult) (deviceDetails, bool, error) {
	var slices resourcev1.ResourceSliceList
	if err := r.client.List(ctx, &slices); err != nil {
		return deviceDetails{}, false, fmt.Errorf("list resource slices: %w", err)
	}
	dev := findDevice(slices.Items, res.Driver, res.Pool, res.Device)
	if dev == nil {
		return deviceDetails{}, false, nil
	}
	var d deviceDetails
	var ok bool
	if d.model, ok = attributeString(dev.Attributes, res.Driver, r.cfg.ProductAttribute); !ok {
		r.warnMissingAttribute(ctx, res, r.cfg.ProductAttribute)
	}
	if d.card, ok = attributeString(dev.Attributes, res.Driver, r.cfg.CardAttribute); !ok {
		r.warnMissingAttribute(ctx, res, r.cfg.CardAttribute)
	}
	return d, true, nil
}

// warnMissingAttribute logs, once per device and attribute, that the device
// does not carry the attribute.
func (r *GPUAssignmentReconciler) warnMissingAttribute(ctx context.Context, res resourcev1.DeviceRequestAllocationResult, attr string) {
	key := strings.Join([]string{res.Driver, res.Pool, res.Device, attr}, "/")
	if _, seen := r.warned.LoadOrStore(key, struct{}{}); seen {
		return
	}
	logf.FromContext(ctx).Info("allocated device has no such string or integer attribute; check --product-attribute and --card-attribute",
		"driver", res.Driver, "pool", res.Pool, "device", res.Device, "attribute", attr)
}

// findDevice returns the device of the driver's pool with the given name, as
// listed by the newest generation of the pool's slices, or nil.
func findDevice(slices []resourcev1.ResourceSlice, driver, pool, name string) *resourcev1.Device {
	var found *resourcev1.Device
	var generation int64
	for i := range slices {
		s := &slices[i]
		if s.Spec.Driver != driver || s.Spec.Pool.Name != pool {
			continue
		}
		if found != nil && s.Spec.Pool.Generation <= generation {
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

// attributeString returns a device attribute as a string. name may be
// qualified with a domain; an unqualified name also matches the attribute
// qualified with the driver's name, which is what an unqualified attribute
// in a slice means. Integers are formatted; other types do not match.
func attributeString(attrs map[resourcev1.QualifiedName]resourcev1.DeviceAttribute, driver, name string) (string, bool) {
	a, ok := attrs[resourcev1.QualifiedName(name)]
	if !ok && !strings.Contains(name, "/") {
		a, ok = attrs[resourcev1.QualifiedName(driver+"/"+name)]
	}
	if !ok {
		return "", false
	}
	switch {
	case a.StringValue != nil:
		return *a.StringValue, true
	case a.IntValue != nil:
		return strconv.FormatInt(*a.IntValue, 10), true
	}
	return "", false
}
