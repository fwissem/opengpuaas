package portal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

const (
	driverA = "gpu-a.example.com"
	driverB = "gpu-b.example.com"
	// modelB is hostile on purpose: it must be shown as text.
	modelB = "<script>alert(1)</script>"
)

// testPublicURL is the public URL of the test configuration. The test
// requests' Host is another (httptest's example.com), as behind the proxy.
const testPublicURL = "https://portal.apps.example.com"

// testConfig is a valid configuration with the two fixture pools.
func testConfig() Config {
	c := DefaultConfig()
	c.Pools = []string{"pool-a", "pool-b"}
	c.PublicURL = testPublicURL
	return c
}

// invReader is a client.Reader over a fixed set of objects.
type invReader struct {
	mu          sync.Mutex
	slices      []resourcev1.ResourceSlice
	assignments []v1alpha1.GPUReservation
	gpuPools    []v1alpha1.GPUPool
	classes     map[string]*resourcev1.DeviceClass
	params      *corev1.ConfigMap
	paramsErr   error
	// poolsErr fails the list of the GPUPools only.
	poolsErr error
	listErr  error
	lists    int
	// sliceLists counts the lists of ResourceSlices: one per build.
	sliceLists int
	// unmanaged are the nodes labelled opengpuaas.io/managed=false, which
	// a list of node metadata returns; nodesErr fails that list only.
	unmanaged []string
	nodesErr  error
	// poolClasses are the GPUPoolClasses by name; poolClassErr fails their
	// reads only.
	poolClasses  map[string]*v1alpha1.GPUPoolClass
	poolClassErr error
}

func (f *invReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch o := obj.(type) {
	case *resourcev1.DeviceClass:
		c, ok := f.classes[key.Name]
		if !ok {
			return apierrors.NewNotFound(schema.GroupResource{Group: "resource.k8s.io", Resource: "deviceclasses"}, key.Name)
		}
		*o = *c.DeepCopy()
	case *v1alpha1.GPUPoolClass:
		if f.poolClassErr != nil {
			return f.poolClassErr
		}
		c, ok := f.poolClasses[key.Name]
		if !ok {
			return apierrors.NewNotFound(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "gpupoolclasses"}, key.Name)
		}
		*o = *c.DeepCopy()
	case *corev1.ConfigMap:
		if f.paramsErr != nil {
			return f.paramsErr
		}
		if f.params == nil {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, key.Name)
		}
		*o = *f.params.DeepCopy()
	default:
		return fmt.Errorf("unexpected get of %T", obj)
	}
	return nil
}

func (f *invReader) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	if f.listErr != nil {
		return f.listErr
	}
	switch l := list.(type) {
	case *resourcev1.ResourceSliceList:
		f.sliceLists++
		l.Items = f.slices
	case *v1alpha1.GPUReservationList:
		l.Items = f.assignments
	case *v1alpha1.GPUPoolList:
		if f.poolsErr != nil {
			return f.poolsErr
		}
		l.Items = f.gpuPools
	case *resourcev1.DeviceClassList:
		l.Items = nil
		for _, c := range f.classes {
			l.Items = append(l.Items, *c.DeepCopy())
		}
	case *corev1.NamespaceList:
		return nil
	case *metav1.PartialObjectMetadataList:
		if f.nodesErr != nil {
			return f.nodesErr
		}
		l.Items = nil
		for _, n := range f.unmanaged {
			l.Items = append(l.Items, metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: n,
				Labels: map[string]string{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse}}})
		}
	default:
		return fmt.Errorf("unexpected list of %T", list)
	}
	return nil
}

func (f *invReader) listCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists
}

func qty(s string) resource.Quantity { return resource.MustParse(s) }

// sliceOf is a spec.memory of the given size.
func sliceOf(s string) *resource.Quantity { return ptr.To(qty(s)) }

func counters(memory string, compute int64) map[string]resourcev1.Counter {
	return map[string]resourcev1.Counter{
		"memory":  {Value: qty(memory)},
		"compute": {Value: *resource.NewQuantity(compute, resource.DecimalSI)},
	}
}

func dev(model, name, memory, card string, consumes ...resourcev1.DeviceCounterConsumption) resourcev1.Device {
	return resourcev1.Device{
		Name: name,
		Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			"productName": {StringValue: ptr.To(model)},
			"parentUUID":  {StringValue: ptr.To(card)},
		},
		Capacity:         map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: qty(memory)}},
		ConsumesCounters: consumes,
	}
}

// partitionedCards returns the slices of n cards of the driver, each with
// four partitions of 20Gi and a full 80Gi device, consuming counters.
func partitionedCards(driver, node, model string, n int) []resourcev1.ResourceSlice {
	var sets []resourcev1.CounterSet
	var devs []resourcev1.Device
	for i := range n {
		set := fmt.Sprintf("card-%d-counters", i)
		uuid := fmt.Sprintf("GPU-%d", i)
		sets = append(sets, resourcev1.CounterSet{Name: set, Counters: counters("80Gi", 4)})
		for j := range 4 {
			devs = append(devs, dev(model, fmt.Sprintf("card-%d-part-%d", i, j), "20Gi", uuid,
				resourcev1.DeviceCounterConsumption{CounterSet: set, Counters: counters("20Gi", 1)}))
		}
		devs = append(devs, dev(model, fmt.Sprintf("card-%d-full", i), "80Gi", uuid,
			resourcev1.DeviceCounterConsumption{CounterSet: set, Counters: counters("80Gi", 4)}))
	}
	pool := resourcev1.ResourcePool{Name: node, Generation: 1, ResourceSliceCount: 2}
	return []resourcev1.ResourceSlice{
		{ObjectMeta: metav1.ObjectMeta{Name: node + "-counters"}, Spec: resourcev1.ResourceSliceSpec{Driver: driver, Pool: pool, NodeName: ptr.To(node), SharedCounters: sets}},
		{ObjectMeta: metav1.ObjectMeta{Name: node + "-devices"}, Spec: resourcev1.ResourceSliceSpec{Driver: driver, Pool: pool, NodeName: ptr.To(node), Devices: devs}},
	}
}

func class(name, driver string) *resourcev1.DeviceClass {
	return &resourcev1.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{
			{CEL: &resourcev1.CELDeviceSelector{Expression: fmt.Sprintf("device.driver == %q", driver)}},
		}},
	}
}

// assignment holds device on the node (the driver's resource pool); an empty
// node makes it one reserved before status.resourcePool existed.
func assignment(name, pool, node, device string, phase v1alpha1.GPUReservationPhase) v1alpha1.GPUReservation {
	return v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-a"},
		Spec:       v1alpha1.GPUReservationSpec{Pool: pool, Memory: sliceOf("20Gi")},
		Status:     v1alpha1.GPUReservationStatus{Phase: phase, Device: device, ResourcePool: node},
	}
}

// newInvReader is a cluster with two pools. pool-a has two cards of four
// 20Gi partitions and a full 80Gi device each, card GPU-0 with one
// partition and card GPU-1 with two held by assignments (one of them
// releasing, one failed and so not holding a device), and GPU-1 reserved for
// whole-card use. pool-b has one card, with a hostile product name.
func newInvReader() *invReader {
	sl := partitionedCards(driverA, "node-a", "SIM-A-80GB", 2)
	sl = append(sl, partitionedCards(driverB, "node-b", modelB, 1)...)
	return &invReader{
		slices:  sl,
		classes: map[string]*resourcev1.DeviceClass{"pool-a": class("pool-a", driverA), "pool-b": class("pool-b", driverB)},
		assignments: []v1alpha1.GPUReservation{
			assignment("one", "pool-a", "node-a", "card-0-part-0", v1alpha1.PhaseReserved),
			assignment("two", "pool-a", "node-a", "card-1-part-0", v1alpha1.PhaseReserved),
			assignment("three", "pool-a", "node-a", "card-1-part-1", v1alpha1.PhaseReleasing),
			assignment("failed", "pool-a", "node-a", "card-0-part-3", v1alpha1.PhaseFailed),
			assignment("pending", "pool-a", "", "", v1alpha1.PhasePending),
			// The same device name in another pool must not count here.
			assignment("other-pool", "pool-b", "node-b", "card-0-part-2", v1alpha1.PhaseReserved),
		},
		params: &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "opengpuaas", Name: "opengpuaas-policy-params"},
			Data:       map[string]string{teams.ParamLevels: "default,gold"},
		},
		gpuPools: []v1alpha1.GPUPool{reserving(gpuPool("pool-a", true, "20Gi", "80Gi"), "GPU-1", "GPU-9")},
	}
}

// taintDevices puts a NoSchedule taint of the value on the named devices of
// the driver, as a driver reports an unhealthy card.
func taintDevices(r *invReader, driver, value string, names ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.slices {
		if r.slices[i].Spec.Driver != driver {
			continue
		}
		for j := range r.slices[i].Spec.Devices {
			d := &r.slices[i].Spec.Devices[j]
			if slices.Contains(names, d.Name) {
				d.Taints = []resourcev1.DeviceTaint{{Key: driver + "/unhealthy", Value: value, Effect: resourcev1.DeviceTaintEffectNoSchedule}}
			}
		}
	}
}

// reserving is gp with the cards reserved for whole-card use.
func reserving(gp v1alpha1.GPUPool, cards ...string) v1alpha1.GPUPool {
	gp.Spec.WholeCardOnlyCards = cards
	return gp
}

// gpuPool is the GPUPool of a pool as the controller keeps it: switched on
// or off, with the sizes it publishes in the status.
func gpuPool(name string, enabled bool, sizes ...string) v1alpha1.GPUPool {
	gp := v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(enabled), Default: new(true)}}
	for _, s := range sizes {
		gp.Status.Sizes = append(gp.Status.Sizes, qty(s))
	}
	return gp
}

func quietLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

func newInventory(t *testing.T, r *invReader) (*Inventory, *fakeClock) {
	t.Helper()
	cfg := testConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	clk := newFakeClock()
	return NewInventory(r, cfg, quietLog(), clk.Now), clk
}

func poolNamed(t *testing.T, v *InventoryView, name string) PoolView {
	t.Helper()
	for _, p := range v.Pools {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("no pool %s in the view", name)
	return PoolView{}
}

func cardNamed(t *testing.T, p PoolView, attr string) CardView {
	t.Helper()
	for _, c := range p.Cards {
		if c.Attribute == attr {
			return c
		}
	}
	t.Fatalf("no card %s in pool %s", attr, p.Name)
	return CardView{}
}

func sizeOf(t *testing.T, sizes []SizeView, memory string) SizeView {
	t.Helper()
	for _, s := range sizes {
		if s.Memory == memory {
			return s
		}
	}
	t.Fatalf("no size %s in %v", memory, sizes)
	return SizeView{}
}

func TestInventoryView(t *testing.T) {
	t.Parallel()
	inv, _ := newInventory(t, newInvReader())
	v, err := inv.View(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !v.MarkingKnown || len(v.Pools) != 2 || v.Pools[0].Name != "pool-a" || v.Pools[1].Name != "pool-b" {
		t.Fatalf("view = %+v", v)
	}

	a := poolNamed(t, v, "pool-a")
	if a.Model != "SIM-A-80GB" || a.CardCount != 2 || a.Problem != "" {
		t.Fatalf("pool-a = %+v", a)
	}
	// GPU-1 is reserved: its two free partitions are held back, not free.
	// Free partitions: card 0 has three (one used), card 1 none that count.
	part := sizeOf(t, a.Sizes, "20Gi")
	if part.Total != 8 || part.Free != 3 || part.Held != 2 {
		t.Errorf("20Gi = %+v, want total 8, free 3, held 2", part)
	}
	full := sizeOf(t, a.Sizes, "80Gi")
	// Card 0's full device is blocked by its used partition; GPU-1's is
	// blocked too.
	if full.Total != 2 || full.Free != 0 {
		t.Errorf("80Gi = %+v, want total 2, free 0", full)
	}

	c0 := cardNamed(t, a, "GPU-0")
	if c0.FullCardOnly || c0.TotalDevices != 5 || c0.UsedMemory != "20Gi" || c0.FreeMemory != "60Gi" || c0.TotalMemory != "80Gi" || c0.UsedPercent != 25 {
		t.Errorf("GPU-0 = %+v", c0)
	}
	if c0.LargestFree != "20Gi" || !c0.Fragmented {
		t.Errorf("GPU-0 largest free %q fragmented %v, want 20Gi and true", c0.LargestFree, c0.Fragmented)
	}
	c1 := cardNamed(t, a, "GPU-1")
	// Two partitions held by assignments (reserved and releasing).
	if !c1.FullCardOnly || c1.UsedMemory != "40Gi" || c1.UsedPercent != 50 {
		t.Errorf("GPU-1 = %+v", c1)
	}
	if got := sizeOf(t, c1.Sizes, "20Gi"); got.Held != 2 || got.Free != 0 {
		t.Errorf("GPU-1 20Gi = %+v, want held 2, free 0", got)
	}
	if a.FragmentedCards != 2 {
		t.Errorf("fragmented cards = %d, want 2", a.FragmentedCards)
	}

	b := poolNamed(t, v, "pool-b")
	if b.Model != modelB || b.CardCount != 1 {
		t.Fatalf("pool-b = %+v", b)
	}
	// The assignment in pool-a with a device name of pool-b is not counted
	// there, and pool-b's own assignment (other-pool) is.
	cb := cardNamed(t, b, "GPU-0")
	if cb.UsedMemory != "20Gi" {
		t.Errorf("pool-b card = %+v", cb)
	}
}

// TestHeldWholeCards: a reservation of whole cards counts cards times the
// charged card memory; without one known, the figures shown count it 0 (the
// controller decides under its lock).
func TestHeldWholeCards(t *testing.T) {
	ga := assignment("two", "pool-a", "node-a", "card-0-full", v1alpha1.PhaseReserved)
	two := int32(2)
	ga.Spec.Memory, ga.Spec.Cards, ga.Status.Devices = nil, &two, []string{"card-0-full", "card-1-full"}
	items := []v1alpha1.GPUReservation{ga}
	known := map[string]*resource.Quantity{"pool-a": sliceOf("80Gi")}
	if q := quotaHeldBy(items, known)["pool-a"]; len(q) != 1 || q[0].Memory.String() != "160Gi" {
		t.Errorf("quotaHeldBy = %+v, want one holding of 160Gi", q)
	}
	if q := quotaHeldBy(items, nil)["pool-a"]; len(q) != 1 || !q[0].Memory.IsZero() {
		t.Errorf("quotaHeldBy without a card memory = %+v, want 0", q)
	}
}

func TestInventoryNoAssignments(t *testing.T) {
	t.Parallel()
	r := newInvReader()
	r.assignments = nil
	r.gpuPools[0] = gpuPool("pool-a", true, "20Gi", "80Gi") // no card reserved
	inv, _ := newInventory(t, r)
	v, err := inv.View(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !v.MarkingKnown {
		t.Error("an empty list is known: nothing is reserved")
	}
	c := cardNamed(t, poolNamed(t, v, "pool-a"), "GPU-1")
	if c.FullCardOnly || c.UsedMemory != "0" || c.UsedPercent != 0 || c.Fragmented || c.LargestFree != "80Gi" {
		t.Errorf("idle card = %+v", c)
	}
}

func TestInventoryMarkingUnreadable(t *testing.T) {
	t.Parallel()
	r := newInvReader()
	r.poolsErr = apierrors.NewForbidden(schema.GroupResource{Group: "opengpuaas.io", Resource: "gpupools"}, "", errors.New("no"))
	inv, _ := newInventory(t, r)
	v, err := inv.View(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if v.MarkingKnown {
		t.Error("marking reported known although the GPUPools are forbidden")
	}
	if c := cardNamed(t, poolNamed(t, v, "pool-a"), "GPU-1"); c.FullCardOnly {
		t.Error("a card is marked although the marking is unreadable")
	}
}

// TestInventoryMarkingNeedsNoParams: the marking is the GPUPools', so an
// unreadable or unnamed parameter ConfigMap changes nothing of it.
func TestInventoryMarkingNeedsNoParams(t *testing.T) {
	t.Parallel()
	r := newInvReader()
	r.paramsErr = errors.New("must not matter")
	cfg := testConfig()
	cfg.PolicyParams.Name, cfg.PolicyParams.Namespace = "", ""
	for _, inv := range []*Inventory{
		NewInventory(r, cfg, quietLog(), newFakeClock().Now),
		NewInventory(r, testConfig(), quietLog(), newFakeClock().Now),
	} {
		v, err := inv.View(context.Background(), false)
		if err != nil || !v.MarkingKnown {
			t.Fatalf("view %+v, err %v", v, err)
		}
		if c := cardNamed(t, poolNamed(t, v, "pool-a"), "GPU-1"); !c.FullCardOnly {
			t.Error("GPU-1 is not marked although the GPUPool lists it")
		}
	}
}

func TestInventoryMissingClass(t *testing.T) {
	t.Parallel()
	r := newInvReader()
	delete(r.classes, "pool-b")
	inv, _ := newInventory(t, r)
	v, err := inv.View(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if b := poolNamed(t, v, "pool-b"); b.Problem == "" || len(b.Cards) != 0 {
		t.Errorf("pool-b = %+v", b)
	}
	if a := poolNamed(t, v, "pool-a"); a.Problem != "" {
		t.Errorf("pool-a = %+v", a)
	}
}

func TestInventoryErrors(t *testing.T) {
	t.Parallel()
	r := newInvReader()
	r.listErr = errors.New("api down")
	inv, clk := newInventory(t, r)
	if _, err := inv.View(context.Background(), false); err == nil || !strings.Contains(err.Error(), "api down") {
		t.Fatalf("err = %v", err)
	}
	// An error is remembered for a short while only.
	r.listErr = nil
	clk.Advance(inventoryErrorTTL)
	if _, err := inv.View(context.Background(), false); err != nil {
		t.Fatalf("after recovery: %v", err)
	}
}

func TestInventoryCache(t *testing.T) {
	t.Parallel()
	r := newInvReader()
	inv, clk := newInventory(t, r)
	ctx := context.Background()
	first, err := inv.View(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	calls := r.listCount()
	clk.Advance(InventoryCacheTTL - time.Millisecond)
	if v, _ := inv.View(ctx, false); v != first || r.listCount() != calls {
		t.Fatal("the view was rebuilt inside the cache time")
	}
	clk.Advance(time.Millisecond)
	second, err := inv.View(ctx, false)
	if err != nil || second == first || r.listCount() == calls {
		t.Fatalf("the view was not rebuilt after the cache time (err %v)", err)
	}

	// A refresh within the minimum is served from the cache.
	calls = r.listCount()
	clk.Advance(inventoryMinRefresh - time.Millisecond)
	if v, _ := inv.View(ctx, true); v != second || r.listCount() != calls {
		t.Fatal("refresh rebuilt the view inside the minimum")
	}
	// After it, refresh rebuilds although the cache time has not run out.
	clk.Advance(time.Millisecond)
	if v, _ := inv.View(ctx, true); v == second || r.listCount() == calls {
		t.Fatal("refresh did not rebuild the view")
	}
}

// TestInventoryCatalogFollowsNewPoolsDefault: a listed pool with no GPUPool
// object takes the setting newPoolsDefault of the policy parameters, as the
// controller does: absent or empty is true, "false" is false.
func TestInventoryCatalogFollowsNewPoolsDefault(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		value *string
		want  bool
	}{
		{"absent", nil, true},
		{"empty means absent", ptrTo(""), true},
		{"true", ptrTo("true"), true},
		{"false", ptrTo("false"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newInvReader()
			if c.value != nil {
				r.params.Data[teams.ParamNewPoolsDefault] = *c.value
			}
			inv, _ := newInventory(t, r)
			v, err := inv.View(context.Background(), false)
			if err != nil {
				t.Fatal(err)
			}
			// pool-b has no GPUPool object in the fixture.
			if p, _ := v.catalog.Pool("pool-b"); p.Default != c.want {
				t.Errorf("pool-b default = %v, want %v", p.Default, c.want)
			}
		})
	}
}

// TestQuotaHeldByFlagsActiveLifetime: the holdings judged from the status
// mark an active Lifetime (approved, condition True), and only that one.
func TestQuotaHeldByFlagsActiveLifetime(t *testing.T) {
	t.Parallel()
	held := func(name string, kind v1alpha1.ReservationKind, approved, active bool) v1alpha1.GPUReservation {
		ga := v1alpha1.GPUReservation{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
			Spec:       v1alpha1.GPUReservationSpec{Pool: "pool-a", Memory: ptr.To(resource.MustParse("20Gi")), Kind: kind},
			Status:     v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved},
		}
		if approved {
			ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
		}
		if active {
			ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionLifetime, Status: metav1.ConditionTrue,
				Reason: v1alpha1.ReasonLifetimeActive}}
		}
		return ga
	}
	got := quotaHeldBy([]v1alpha1.GPUReservation{
		held("timed", v1alpha1.KindTimed, false, false),
		held("requested", v1alpha1.KindLifetime, false, false),
		held("active", v1alpha1.KindLifetime, true, true),
	}, nil)["pool-a"]
	if len(got) != 3 || got[0].Lifetime || got[1].Lifetime || !got[2].Lifetime {
		t.Errorf("holdings %+v, want only the active Lifetime flagged", got)
	}
}

// TestInventoryTiles: the Inventory's four tiles are counts over the view
// (decision 34): cards, free slices by published size, the share of memory
// in use, the largest free slice. A pool with a problem counts nowhere; the
// memory tile is left out when no card has a memory figure.
func TestInventoryTiles(t *testing.T) {
	t.Parallel()
	pools := func(memory bool) []PoolView {
		mem := func(used string) (string, string) {
			if !memory {
				return "", ""
			}
			return used, "80Gi"
		}
		a1Used, a1Total := mem("60Gi")
		a2Used, a2Total := mem("0")
		b1Used, b1Total := mem("0")
		return []PoolView{
			{ReadableName: "SIM-A 80 GB", CardCount: 2,
				Sizes: []SizeView{{Memory: "20Gi", Total: 8, Free: 1}, {Memory: "40Gi", Total: 4}},
				Cards: []CardView{
					{Number: 1, UsedMemory: a1Used, TotalMemory: a1Total, LargestFree: "20Gi"},
					{Number: 2, Health: "XID error", UsedMemory: a2Used, TotalMemory: a2Total},
				}},
			{ReadableName: "SIM-B 80 GB", CardCount: 1,
				Sizes: []SizeView{{Memory: "80Gi", Total: 1, Free: 1}, {Memory: "20Gi", Total: 4, Free: 2}},
				Cards: []CardView{{Number: 1, Maintenance: "2026-12-05T10:00:00Z", UsedMemory: b1Used, TotalMemory: b1Total, LargestFree: "80Gi"}}},
			{ReadableName: "gone", Problem: "The device class does not exist."},
		}
	}
	cards := tile{Label: "Cards", Figure: "3", Note: "in 2 pools; 1 unhealthy, 1 in maintenance"}
	free := tile{Label: "Free slices", Figure: "4", Note: "20" + nb + "GB ×3, 80" + nb + "GB ×1"}
	// SIM-B's only card is in maintenance: the largest free slice skips it (decision 42).
	largest := tile{Label: "Largest free slice", Figure: "20" + nb + "GB", Note: "SIM-A 80 GB, card 1"}
	tests := []struct {
		name  string
		pools []PoolView
		want  []tile
	}{
		{name: "no pool", pools: []PoolView{}, want: nil},
		{name: "every figure", pools: pools(true), want: []tile{
			cards, free,
			{Label: "In use", Figure: "25%", Note: "60" + nb + "GB of 240" + nb + "GB", Meter: true, Percent: 25},
			largest,
		}},
		{name: "no memory figure", pools: pools(false), want: []tile{cards, free, largest}},
		{name: "nothing free", pools: []PoolView{{ReadableName: "SIM-A 80 GB", CardCount: 1,
			Sizes: []SizeView{{Memory: "20Gi", Total: 4}}, Cards: []CardView{{Number: 1}}}}, want: []tile{
			{Label: "Cards", Figure: "1", Note: "in 1 pool"},
			{Label: "Free slices", Figure: "0"},
			{Label: "Largest free slice", Figure: "none"},
		}},
		// Decision 42: the free slices of a card in maintenance are counted
		// apart, "until" its date, and never the largest.
		{name: "free until maintenance", pools: []PoolView{{ReadableName: "SIM-A 80 GB", CardCount: 2,
			Sizes: []SizeView{{Memory: "20Gi", Total: 8, Free: 3}}, Cards: []CardView{
				{Number: 1, LargestFree: "20Gi", Sizes: []SizeView{{Memory: "20Gi", Total: 4, Free: 1}}},
				{Number: 2, Maintenance: "2026-12-09T09:00:00Z", LargestFree: "20Gi", Sizes: []SizeView{{Memory: "20Gi", Total: 4, Free: 2}}},
			}}}, want: []tile{
			{Label: "Cards", Figure: "2", Note: "in 1 pool; 1 in maintenance"},
			{Label: "Free slices", Figure: "1", Note: "20" + nb + "GB ×1; 2 go into maintenance 2026-12-09 09:00 UTC"},
			{Label: "Largest free slice", Figure: "20" + nb + "GB", Note: "SIM-A 80 GB, card 1"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := inventoryTiles(&InventoryView{Pools: tt.pools}); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("tiles\n got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

// TestCardsTile: the Cards tile of the Inventory and the Admin Reservations
// page, one rule for both: a pool with a problem counts nowhere, not its
// cards nor their states.
func TestCardsTile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		pools []PoolView
		want  tile
	}{
		{name: "one pool", pools: []PoolView{{CardCount: 1, Cards: []CardView{{}}}},
			want: tile{Label: "Cards", Figure: "1", Note: "in 1 pool"}},
		{name: "unhealthy and maintenance; a pool with a problem is skipped whole", pools: []PoolView{
			{CardCount: 3, Cards: []CardView{{Health: "memory errors"}, {Maintenance: "2026-12-05T10:43:00Z"}, {}}},
			{CardCount: 2, Cards: []CardView{{}, {Health: "off the bus"}}},
			{Problem: "the DeviceClass is missing", CardCount: 4, Cards: []CardView{{Health: "off the bus"}, {Maintenance: "2026-12-05T10:43:00Z"}}},
		}, want: tile{Label: "Cards", Figure: "5", Note: "in 2 pools; 2 unhealthy, 1 in maintenance"}},
		{name: "maintenance only", pools: []PoolView{{CardCount: 1, Cards: []CardView{{Maintenance: "2026-12-05T10:43:00Z"}}}},
			want: tile{Label: "Cards", Figure: "1", Note: "in 1 pool; 1 in maintenance"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := cardsTile(&InventoryView{Pools: tc.pools}); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("cardsTile = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// redactionServer is an administrator's server whose reservations belong to
// two teams: one and three of team-a (one idle for two days), two of
// team-b, alice's team (idle for two hours); pool-a has a team quota of 40Gi.
func redactionServer(t *testing.T) testServer {
	t.Helper()
	s := newAdminServer(t)
	now := s.clk.Now()
	idle := func(d time.Duration) []metav1.Condition {
		return []metav1.Condition{{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionTrue, Reason: "NoActivity", LastTransitionTime: metav1.NewTime(now.Add(-d))}}
	}
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	for i := range s.invr.assignments {
		a := &s.invr.assignments[i]
		switch a.Name {
		case "one":
			a.Status.Team, a.Status.Conditions = "team-a", idle(50*time.Hour)
		case "two":
			a.Namespace, a.Status.Team, a.Status.Conditions = "team-b", "team-b", idle(2*time.Hour)
		case "three", "other-pool":
			a.Status.Team = "team-a"
		}
	}
	q := qty("40Gi")
	s.invr.gpuPools[0].Spec.TeamQuota = &q
	return s
}

// segIdle is a slice block drawn idle.
var segIdle = regexp.MustCompile(`<li class="seg [^"]*\bseg-idle\b`)

// TestInventoryNamesOnlyTheReadersTeams (decision 37, finding F6): an
// administrator sees every team's slices by name, colour and idleness; a
// user sees those of his own teams only (the teams of the namespaces whose
// reservations he may list), every other held slice a grey "in use" with no
// name, reservation or idleness. The JSON routes that describe the cards
// carry no holder at all; the list names every such route, so that a new
// one is reviewed here.
func TestInventoryNamesOnlyTheReadersTeams(t *testing.T) {
	t.Parallel()
	s := redactionServer(t)
	admin := mainContent(s.do(http.MethodGet, "/inventory", "root").Body.String())
	for _, want := range []string{"<strong>20" + nb + "GB</strong>, team-a, idle 2 d</li>", "<strong>20" + nb + "GB</strong>, team-b, idle 2 h</li>", "team-7 seg-idle", "team-4 seg-idle"} {
		if !strings.Contains(admin, want) {
			t.Errorf("the administrator's Inventory lacks %q", want)
		}
	}
	user := s.do(http.MethodGet, "/inventory", "alice").Body.String()
	for _, bad := range []string{"team-a", "team-7", "/one", "/three"} {
		if strings.Contains(user, bad) {
			t.Errorf("alice's Inventory holds %q", bad)
		}
	}
	for _, want := range []string{"<strong>20" + nb + "GB</strong>, team-b, idle 2 h</li>", "<strong>20" + nb + "GB</strong>, in use</li>", segOtherClass} {
		if !strings.Contains(user, want) {
			t.Errorf("alice's Inventory lacks %q", want)
		}
	}
	if n := len(segIdle.FindAllString(user, -1)); n != 1 {
		t.Errorf("alice's Inventory draws %d idle slices, want her team's one", n)
	}
	for _, route := range []string{routeAPIInventory} {
		body := s.do(http.MethodGet, route, "alice").Body.String()
		for _, bad := range []string{"team-a", "team-b", "idle", "/one"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s holds %q for alice", route, bad)
			}
		}
	}
}

// TestInventoryFreeCardIsNeverIdle: idle is a held slice without GPU
// activity; a card with nothing reserved reads free, never "Idle", and
// without an idle slice the page says idle nowhere.
func TestInventoryFreeCardIsNeverIdle(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for _, user := range []string{"alice", "root"} {
		body := mainContent(s.do(http.MethodGet, "/inventory", user).Body.String())
		if strings.Contains(strings.ToLower(body), "idle") {
			t.Errorf("%s: the Inventory says idle with no idle slice", user)
		}
		if !strings.Contains(body, "slices free</span>") {
			t.Errorf("%s: no pool says its free slices", user)
		}
	}
	s = redactionServer(t)
	body := mainContent(s.do(http.MethodGet, "/inventory", "root").Body.String())
	rest := segIdle.ReplaceAllString(body, "")
	rest = regexp.MustCompile(`(?s)<ul class="slicebar".*?</ul>|<ul class="team-legend".*?</ul>`).ReplaceAllString(rest, "")
	if strings.Contains(strings.ToLower(rest), "idle") {
		t.Error("idle is said outside the idle slices and the legend")
	}
}

// TestInventoryTeamQuotaTile: the fourth tile is the reader's team quota
// (the first pool that limits it), the largest free slice for a reader
// without a team.
func TestInventoryTeamQuotaTile(t *testing.T) {
	t.Parallel()
	s := redactionServer(t)
	user := s.do(http.MethodGet, "/inventory", "alice").Body.String()
	if !strings.Contains(user, `<dt>My team&#39;s limit</dt><dd class="tile-figure">2 teams</dd><dd class="tile-note"><ul class="tile-lines"><li><a href="/namespaces#team-team-b">team-b</a>: SIM-A 80`+nb+`GB: 20 / 40`+nb+`GB, `) ||
		!strings.Contains(user, `<li><a href="/namespaces#team-team-c">team-c</a>: SIM-A 80`+nb+`GB: 0 / 40`+nb+`GB, `) {
		t.Errorf("alice has no team quota tile:\n%s", mainContent(user))
	}
	if root := s.do(http.MethodGet, "/inventory", "root").Body.String(); !strings.Contains(root, "<dt>Largest free slice</dt>") {
		t.Error("an administrator without a team has no Largest free slice tile")
	}
}

// TestPoolWordsAndCardLine (decision 37, review): a card counts only its
// free devices, never those held back for whole-card use; a default pool
// says "open at every access level" whatever level it also names, and
// never the MIG mode (F9 wording); a whole-card pool counts cards, never
// slices.
func TestPoolWordsAndCardLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		card CardView
		mode inventory.Mode
		hole bool
		want string
	}{
		{"whole-card only: held-back devices are not free", CardView{FullCardOnly: true, FreeDevices: 3,
			Sizes: []SizeView{{Memory: "20Gi", Total: 4, Held: 3}, {Memory: "80Gi", Total: 1}}}, inventory.ModeStatic, false, "full"},
		{"static: the free slices", CardView{FreeDevices: 2, Sizes: []SizeView{{Memory: "20Gi", Total: 4, Free: 1, Held: 1}}}, inventory.ModeStatic, false, "1 slice free"},
		{"whole-card pool: a card", CardView{FreeDevices: 1, Sizes: []SizeView{{Memory: "80Gi", Total: 1, Free: 1}}}, inventory.ModeNone, true, "1 card free"},
	} {
		if got := cardLine(tc.card, tc.mode, tc.hole); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	meta, free, _, sizes := poolWords(pools.Pool{Default: true, Level: "gold"},
		PoolView{CardCount: 2, wholeCard: true, migMode: inventory.ModeStatic, Sizes: []SizeView{{Memory: "80Gi", Total: 2, Free: 1}}})
	if meta != "2 cards, open at every access level" || free != "1 card free" || !slices.Equal(sizes, []string{"Whole card 80" + nb + "GB: 1 of 2 free"}) {
		t.Errorf("a default whole-card pool: %q, %q, %q", meta, free, sizes)
	}
	for _, tc := range []struct {
		pool pools.Pool
		want string
	}{{pools.Pool{Level: "gold"}, "1 card, from level gold"}, {pools.Pool{}, "1 card, granted teams only"}} {
		if meta, _, _, _ := poolWords(tc.pool, PoolView{CardCount: 1}); meta != tc.want {
			t.Errorf("meta of %+v: %q, want %q", tc.pool, meta, tc.want)
		}
	}
	if _, free, _, _ := poolWords(pools.Pool{}, PoolView{wholeCard: true, Sizes: []SizeView{{Memory: "80Gi", Total: 3, Free: 2}}}); free != "2 cards free" {
		t.Errorf("two free whole cards: %q", free)
	}
}

// TestInventoryBarAgreesWithTheClaims (review): a reservation made before
// status.resourcePool existed, whose status.card names no card of the pool,
// is matched by its device name as the inventory counts it: its slice is in
// the bar as "in use", never missing beside a card line that counts it.
func TestInventoryBarAgreesWithTheClaims(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.invr.mu.Lock()
	for i := range s.invr.assignments {
		if a := &s.invr.assignments[i]; a.Name == "one" {
			a.Status.ResourcePool, a.Status.Card = "", "GPU-9"
		}
	}
	s.invr.mu.Unlock()
	body := s.do(http.MethodGet, "/inventory", "alice").Body.String()
	_, bar, _ := strings.Cut(body, `<ul class="slicebar" aria-label="Card 1, 80`+nb+`GB:`)
	bar, _, _ = strings.Cut(bar, "</ul>")
	if !strings.Contains(bar, "<strong>20"+nb+"GB</strong>, in use</li>") {
		t.Errorf("card 1's bar lacks the legacy reservation's slice:\n%s", bar)
	}
}

// TestInventoryLegendNamesOwnTeamOnUnhealthyCard (review): the legend lists a
// team the reader may see even when its only slice is on an unhealthy card,
// whose block keeps the words but not the colour.
func TestInventoryLegendNamesOwnTeamOnUnhealthyCard(t *testing.T) {
	t.Parallel()
	s := redactionServer(t)
	taintDevices(s.invr, driverA, "memoryErrors", "card-1-part-3")
	body := s.do(http.MethodGet, "/inventory", "alice").Body.String()
	if !strings.Contains(body, `<li><span class="swatch team-4"></span>team-b</li>`) {
		t.Errorf("the legend lacks team-b:\n%s", mainContent(body))
	}
}

// Decision 42: a pool's free badge counts the slices of a card in
// maintenance apart, "until" its date.
func TestInventoryBadgeSaysFreeUntilMaintenance(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	from := s.clk.Now().Add(72 * time.Hour)
	s.invr.mu.Lock()
	s.invr.gpuPools[0].Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-0", From: metav1.NewTime(from)}}
	s.invr.mu.Unlock()
	body := s.do(http.MethodGet, "/inventory", "alice").Body.String()
	badge := regexp.MustCompile(`pool-free">(\d+) slices? free, (\d+) until <time[^<]*</time> \(maintenance\)</span>`).FindStringSubmatch(body)
	if badge == nil || badge[2] == "0" {
		t.Errorf("no badge counting the free slices of the card in maintenance apart:\n%s", textOf(mainContent(body)))
	}
	// One count everywhere (round 5): the per-size line and the form's option.
	if !regexp.MustCompile(`pool-sizes"><span class="label">[^<]*of \d+ free, \d+ free until 20\d\d-\d\d-\d\d \d\d:\d\d UTC`).MatchString(body) {
		t.Errorf("the per-size line does not count the slices free until the maintenance apart:\n%s", textOf(mainContent(body)))
	}
	form := s.do(http.MethodGet, "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	if !regexp.MustCompile(`<option value="[^"]+"[^>]*>[^<]* - \d+ of \d+ free, \d+ free until 20\d\d-\d\d-\d\d \d\d:\d\d UTC</option>`).MatchString(form) {
		t.Errorf("the form's option does not say free until the maintenance:\n%s", textOf(mainContent(form)))
	}
}

// TestAllocatedByIgnoresAdminAccess (decision 48): a device a claim holds
// with admin access is not "in use" on the card (Kubernetes does not count
// it), so the GPU Operator's DCGM exporter, which holds every GPU that way,
// greys no block.
func TestAllocatedByIgnoresAdminAccess(t *testing.T) {
	t.Parallel()
	claim := func(admin bool, dev string) resourcev1.ResourceClaim {
		r := resourcev1.DeviceRequestAllocationResult{Request: "r", Driver: driverA, Pool: "node-a", Device: dev}
		if admin {
			r.AdminAccess = ptr.To(true)
		}
		return resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
			Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{r}}}}}
	}
	got := allocatedBy([]resourcev1.ResourceClaim{claim(true, "gpu-0"), claim(false, "gpu-1")})
	if got[[2]string{"node-a", "gpu-0"}] || !got[[2]string{"node-a", "gpu-1"}] {
		t.Errorf("allocatedBy = %v, want gpu-1 only", got)
	}
}
