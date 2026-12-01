package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// maxDisplayLength bounds status.model and status.card (the CRD allows 64):
// they are display data the driver supplies.
const maxDisplayLength = 64

// truncate cuts s to at most n bytes without splitting a UTF-8 sequence.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// deviceDetails is what the status records about an allocated device.
type deviceDetails struct {
	model, card string
}

// deviceInfo reads the product name and the parent card of an allocated
// device from the ResourceSlices of its driver. The card attribute must name
// the parent card, shared by every device of the card: the NVIDIA driver's
// parentUUID does, and so does the simulated driver's uuid (every partition of
// a card carries its card's uuid, verified on the cluster). found is false
// when no slice lists the device (yet). An attribute the device lacks is left
// empty and logged once per device and attribute. Both values are cut to
// maxDisplayLength.
func (r *GPUReservationReconciler) deviceInfo(ctx context.Context, res resourcev1.DeviceRequestAllocationResult) (deviceDetails, bool, error) {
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
	d.model, d.card = truncate(d.model, maxDisplayLength), truncate(d.card, maxDisplayLength)
	return d, true, nil
}

// readableDevice names the allocated device as the portal does (pools.Catalog),
// from the pool's GPUPool (a missing one has the defaults) and the pool's
// current inventory. When the device cannot be named now (the class or the
// device left the slices, or a read failed) prev is kept: the name is display
// data and never blocks a reservation.
func (r *GPUReservationReconciler) readableDevice(ctx context.Context, pool string, res resourcev1.DeviceRequestAllocationResult, prev string) string {
	name, err := r.deviceName(ctx, pool, res)
	if err != nil {
		logf.FromContext(ctx).Error(err, "name the allocated device; keeping the previous readable name", "pool", pool, "device", res.Device)
		return prev
	}
	if name == "" {
		return prev
	}
	return truncate(name, maxReadableLength)
}

func (r *GPUReservationReconciler) deviceName(ctx context.Context, pool string, res resourcev1.DeviceRequestAllocationResult) (string, error) {
	var class resourcev1.DeviceClass
	if err := r.client.Get(ctx, client.ObjectKey{Name: pool}, &class); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	inv, err := inventory.Read(ctx, r.client, &class, DriverName(&class), r.inventoryOptions())
	if err != nil {
		return "", fmt.Errorf("read the inventory of pool %s: %w", pool, err)
	}
	obj := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool}, Spec: v1alpha1.GPUPoolSpec{Enabled: true}}
	if err := r.client.Get(ctx, client.ObjectKey{Name: pool}, obj); err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("get GPUPool %s: %w", pool, err)
	}
	name, _ := catalogOf(obj, inv).DeviceName(pool, res.Pool, res.Device)
	return name, nil
}

// warnMissingAttribute logs, once per device and attribute, that the device
// does not carry the attribute.
func (r *GPUReservationReconciler) warnMissingAttribute(ctx context.Context, res resourcev1.DeviceRequestAllocationResult, attr string) {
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
