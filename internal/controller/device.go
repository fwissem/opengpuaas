package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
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
func (r *GPUReservationReconciler) deviceInfo(ctx context.Context, slices []resourcev1.ResourceSlice, res resourcev1.DeviceRequestAllocationResult) (deviceDetails, bool) {
	dev := findDevice(slices, res.Driver, res.Pool, res.Device)
	if dev == nil {
		return deviceDetails{}, false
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
	return d, true
}

// readableDevice names the allocated device as the portal does (pools.Catalog),
// from the pool's GPUPool (a missing one has the defaults) and the pool's
// slices, which the caller has already listed. The name is kept without
// building the inventory when prev (empty when the device changed) still
// starts with the pool's current short name (readableCurrent): only a changed
// device or display name recomputes it, and a card renumbered by a new card
// shows after the next such change. When the device cannot be named now (the
// class or the device left the slices, its node left the pool, or a build
// failed) prev is kept: the name is display data and never blocks a
// reservation.
// devices lists every device of a reservation of whole cards (nil: res
// alone), named together.
func (r *GPUReservationReconciler) readableDevice(ctx context.Context, slices []resourcev1.ResourceSlice, pool, model string,
	res resourcev1.DeviceRequestAllocationResult, devices []string, prev string) string {
	name, err := r.deviceName(ctx, slices, pool, model, res, devices, prev)
	if err != nil {
		logf.FromContext(ctx).Error(err, "name the allocated device; keeping the previous readable name", "pool", pool, "device", res.Device)
		return prev
	}
	if name == "" {
		return prev
	}
	return truncate(name, maxReadableLength)
}

// readableCurrent tells that a stored device name still carries the pool's
// short name: the display name, else the model, else the pool name.
func readableCurrent(prev, displayName, model, pool string) bool {
	if prev == "" {
		return false
	}
	if displayName != "" {
		return strings.HasPrefix(prev, displayName+" #")
	}
	return strings.HasPrefix(prev, model+" #") || strings.HasPrefix(prev, pool+" #")
}

func (r *GPUReservationReconciler) deviceName(ctx context.Context, slices []resourcev1.ResourceSlice, pool, model string,
	res resourcev1.DeviceRequestAllocationResult, devices []string, prev string) (string, error) {
	obj := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool}, Spec: v1alpha1.GPUPoolSpec{Enabled: true}}
	if err := r.client.Get(ctx, client.ObjectKey{Name: pool}, obj); err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("get GPUPool %s: %w", pool, err)
	}
	if readableCurrent(prev, obj.Spec.DisplayName, model, pool) {
		return prev, nil
	}
	var class resourcev1.DeviceClass
	if err := r.client.Get(ctx, client.ObjectKey{Name: pool}, &class); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	// Claims only change the free counts, which a name does not use.
	opts := r.inventoryOptions()
	if r.slots.manages(pool) {
		nodes, err := PoolNodes(ctx, r.client, pool)
		if err != nil {
			return "", err
		}
		opts.Nodes = nodes
	}
	inv, err := inventory.Build(ctx, &class, DriverName(&class), slices, nil, opts)
	if err != nil {
		return "", fmt.Errorf("build the inventory of pool %s: %w", pool, err)
	}
	if len(devices) == 0 {
		devices = []string{res.Device}
	}
	name, _ := catalogOf(obj, inv).DevicesName(pool, res.Pool, devices)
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
	d, _ := findDeviceSlice(slices, driver, pool, name)
	return d
}

// nodeOf is the node of an allocated device, the first that applies: the
// slice's nodeName; the device's own nodeName when the slice selects nodes
// per device; the allocation's node selector when it is one term naming one
// node by metadata.name; else "" (a device published for several nodes, or
// gone from the slices). Every device of a claim is on one node. Cut to 253.
func nodeOf(slices []resourcev1.ResourceSlice, res resourcev1.DeviceRequestAllocationResult, alloc *resourcev1.AllocationResult) string {
	dev, s := findDeviceSlice(slices, res.Driver, res.Pool, res.Device)
	switch {
	case s != nil && s.Spec.NodeName != nil && *s.Spec.NodeName != "":
		return truncate(*s.Spec.NodeName, maxNodeLength)
	case dev != nil && dev.NodeName != nil && *dev.NodeName != "":
		return truncate(*dev.NodeName, maxNodeLength)
	}
	if alloc == nil || alloc.NodeSelector == nil || len(alloc.NodeSelector.NodeSelectorTerms) != 1 {
		return ""
	}
	term := alloc.NodeSelector.NodeSelectorTerms[0]
	if len(term.MatchExpressions) != 0 || len(term.MatchFields) != 1 {
		return ""
	}
	if f := term.MatchFields[0]; f.Key == "metadata.name" && f.Operator == corev1.NodeSelectorOpIn && len(f.Values) == 1 {
		return truncate(f.Values[0], maxNodeLength)
	}
	return ""
}

// maxNodeLength bounds status.node (the CRD allows 253).
const maxNodeLength = 253

// clearDevice takes a reservation off its device: every field that names
// the device, its node and the pods that used it. The one place for it, so
// no path leaves a stale node.
func clearDevice(st *v1alpha1.GPUReservationStatus) {
	st.Device, st.ResourcePool, st.Node, st.Model, st.Card, st.ReadableDevice = "", "", "", "", "", ""
	st.Devices, st.Consumers = nil, nil
}

// findDeviceSlice is findDevice with the slice that lists the device.
func findDeviceSlice(slices []resourcev1.ResourceSlice, driver, pool, name string) (*resourcev1.Device, *resourcev1.ResourceSlice) {
	var found *resourcev1.Device
	var foundIn *resourcev1.ResourceSlice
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
				found, foundIn, generation = &s.Spec.Devices[j], s, s.Spec.Pool.Generation
				break
			}
		}
	}
	return found, foundIn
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
