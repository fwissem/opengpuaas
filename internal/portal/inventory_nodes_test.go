package portal

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// twoNodes is a pool of two nodes whose devices have the same names, as a
// node-local driver publishes them, with one assignment on the given node
// (empty: reserved before status.resourcePool existed).
func twoNodes(node string) *invReader {
	sl := partitionedCards(driverA, "node-1", "SIM-A-80GB", 1)
	sl = append(sl, partitionedCards(driverA, "node-2", "SIM-A-80GB", 1)...)
	// The second node's card has its own identity.
	for k := range sl[3].Spec.Devices {
		sl[3].Spec.Devices[k].Attributes["parentUUID"] = resourcev1.DeviceAttribute{StringValue: ptr.To("GPU-N2")}
	}
	return &invReader{
		slices:      sl,
		classes:     map[string]*resourcev1.DeviceClass{"pool-a": class("pool-a", driverA)},
		assignments: []v1alpha1.GPUReservation{assignment("one", "pool-a", node, "card-0-part-0", v1alpha1.PhaseReserved)},
	}
}

func TestInventoryNodesReuseDeviceNames(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.Pools = []string{"pool-a"}
	// With the resource pool, only that node's device is busy.
	v, err := NewInventory(twoNodes("node-1"), cfg, quietLog(), newFakeClock().Now).View(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	p := poolNamed(t, v, "pool-a")
	if got := cardNamed(t, p, "GPU-0").UsedMemory; got != "20Gi" {
		t.Errorf("node-1 card used %s, want 20Gi", got)
	}
	if got := cardNamed(t, p, "GPU-N2").UsedMemory; got != "0" {
		t.Errorf("node-2 card used %s, want 0: the same device name on another node is free", got)
	}
	if got := sizeOf(t, p.Sizes, "20Gi"); got.Free != 7 || got.Total != 8 {
		t.Errorf("20Gi = %+v, want free 7 of 8", got)
	}
	// Without it, the name alone counts on every node, and the log says so.
	logs := &strings.Builder{}
	inv := NewInventory(twoNodes(""), cfg, slog.New(slog.NewTextHandler(logs, nil)), newFakeClock().Now)
	if v, err = inv.View(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	p = poolNamed(t, v, "pool-a")
	if a, b := cardNamed(t, p, "GPU-0").UsedMemory, cardNamed(t, p, "GPU-N2").UsedMemory; a != "20Gi" || b != "20Gi" {
		t.Errorf("fallback used %s and %s, want 20Gi on both", a, b)
	}
	if !strings.Contains(logs.String(), "no status.resourcePool") {
		t.Errorf("no log line for the fallback: %q", logs.String())
	}
}

func TestInventoryCardIDs(t *testing.T) {
	t.Parallel()
	inv, _ := newInventory(t, newInvReader())
	v, err := inv.View(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range poolNamed(t, v, "pool-a").Cards {
		if c.Attribute == "" || c.ID != "" {
			t.Errorf("card %+v: the id must be omitted when the attribute is set", c)
		}
	}
	// Without the attribute, an opaque index, never the node's name.
	r := newInvReader()
	for k := range r.slices {
		for d := range r.slices[k].Spec.Devices {
			delete(r.slices[k].Spec.Devices[d].Attributes, "parentUUID")
		}
	}
	inv, _ = newInventory(t, r)
	if v, err = inv.View(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	for _, c := range poolNamed(t, v, "pool-a").Cards {
		if !strings.HasPrefix(c.ID, "card-") || strings.Contains(c.ID, "node") {
			t.Errorf("card id %q is not opaque", c.ID)
		}
	}
}

func TestInventoryFailedBuildIsRateLimited(t *testing.T) {
	t.Parallel()
	r := newInvReader()
	r.listErr = errors.New("api down")
	inv, clk := newInventory(t, r)
	ctx := context.Background()
	if _, err := inv.View(ctx, false); err == nil {
		t.Fatal("no error")
	}
	calls := r.listCount()
	clk.Advance(time.Second)
	for _, refresh := range []bool{false, true} {
		if _, err := inv.View(ctx, refresh); err == nil || !strings.Contains(err.Error(), "api down") {
			t.Fatalf("refresh %v: err = %v, want the remembered error", refresh, err)
		}
	}
	if r.listCount() != calls {
		t.Fatalf("a request within the floor listed again (%d calls, was %d)", r.listCount(), calls)
	}
	// A plain request after the error time tries again; a refresh waits for
	// the floor.
	clk.Advance(inventoryErrorTTL - time.Second/2)
	if _, err := inv.View(ctx, true); err == nil || r.listCount() != calls {
		t.Fatalf("refresh before the floor listed again: %v", err)
	}
	if _, err := inv.View(ctx, false); err == nil || r.listCount() == calls {
		t.Fatal("a plain request after the error time did not try again")
	}
}

func TestInventorySharesConcurrentBuilds(t *testing.T) {
	t.Parallel()
	r := newInvReader()
	inv, _ := newInventory(t, r)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := inv.View(context.Background(), false); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	// A build lists twice; the cache and the shared build keep 20 requests
	// far from 20 builds.
	if n := r.listCount(); n > 10 {
		t.Errorf("%d LISTs for 20 concurrent requests", n)
	}
}

// A caller that passed the gate while another build was finishing must find
// that build's view, or its remembered failure, instead of building again.
func TestInventoryLateWaiterDoesNotBuildAgain(t *testing.T) {
	t.Parallel()
	t.Run("view", func(t *testing.T) {
		t.Parallel()
		r := newInvReader()
		inv, clk := newInventory(t, r)
		view := &InventoryView{GeneratedAt: clk.Now(), Pools: []PoolView{}}
		var once sync.Once
		inv.beforeFlight = func() {
			once.Do(func() {
				inv.mu.Lock()
				inv.view, inv.built = view, clk.Now()
				inv.mu.Unlock()
			})
		}
		got, err := inv.View(context.Background(), false)
		if err != nil || got != view || r.listCount() != 0 {
			t.Fatalf("view %p (want %p), err %v, lists %d", got, view, err, r.listCount())
		}
	})
	t.Run("remembered failure", func(t *testing.T) {
		t.Parallel()
		r := newInvReader()
		inv, clk := newInventory(t, r)
		down := errors.New("api down")
		var once sync.Once
		inv.beforeFlight = func() {
			once.Do(func() {
				inv.mu.Lock()
				inv.lastErr, inv.attempt = down, clk.Now()
				inv.mu.Unlock()
			})
		}
		if _, err := inv.View(context.Background(), false); !errors.Is(err, down) || r.listCount() != 0 {
			t.Fatalf("err %v, lists %d; want the remembered error and no list", err, r.listCount())
		}
	})
}

// TestInventoryLeavesUnmanagedNodesOut: a node labelled
// opengpuaas.io/managed=false leaves the pool in the portal too: its card is
// not shown and its devices count in no size. A failed list of the nodes
// leaves every node in (the controller's claims and the admission policy
// still keep reservations off it) and is logged once per build.
func TestInventoryLeavesUnmanagedNodesOut(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.Pools = []string{"pool-a"}
	r := twoNodes("node-1")
	r.unmanaged = []string{"node-2"}
	v, err := NewInventory(r, cfg, quietLog(), newFakeClock().Now).View(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	p := poolNamed(t, v, "pool-a")
	for _, c := range p.Cards {
		if c.Attribute == "GPU-N2" {
			t.Errorf("card GPU-N2 of node-2 is shown: %+v", c)
		}
	}
	if got := sizeOf(t, p.Sizes, "20Gi"); got.Free != 3 || got.Total != 4 {
		t.Errorf("20Gi = %+v, want free 3 of 4 (node-1 only)", got)
	}

	r = twoNodes("node-1")
	r.unmanaged, r.nodesErr = []string{"node-2"}, errors.New("nodes is forbidden")
	logs := &strings.Builder{}
	if v, err = NewInventory(r, cfg, slog.New(slog.NewTextHandler(logs, nil)), newFakeClock().Now).View(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if got := sizeOf(t, poolNamed(t, v, "pool-a").Sizes, "20Gi"); got.Total != 8 {
		t.Errorf("with the nodes never read: 20Gi = %+v, want both nodes (8)", got)
	}
	if !strings.Contains(logs.String(), "nodes outside OpenGPUaaS") {
		t.Errorf("no log line for the unreadable nodes: %q", logs.String())
	}
}

// TestInventoryKeepsTheLastNodesOutside (E13): once read, the nodes outside
// OpenGPUaaS stay out of the pools while a later list fails, which is logged
// once until the nodes are read again.
func TestInventoryKeepsTheLastNodesOutside(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.Pools = []string{"pool-a"}
	r := twoNodes("node-1")
	r.unmanaged = []string{"node-2"}
	logs := &strings.Builder{}
	inv := NewInventory(r, cfg, slog.New(slog.NewTextHandler(logs, nil)), newFakeClock().Now)
	if _, err := inv.View(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.nodesErr = errors.New("connection refused")
	r.mu.Unlock()
	for range 2 {
		inv.Expire()
		v, err := inv.View(context.Background(), false)
		if err != nil {
			t.Fatal(err)
		}
		if got := sizeOf(t, poolNamed(t, v, "pool-a").Sizes, "20Gi"); got.Total != 4 {
			t.Errorf("with the nodes unreadable: 20Gi = %+v, want node-1 only (4): node-2 was read outside", got)
		}
	}
	if n := strings.Count(logs.String(), "cannot be read"); n != 1 {
		t.Errorf("%d log lines for two failed lists, want one: %q", n, logs.String())
	}
}

// TestInventoryOfChosenNodes: a managed pool shows the cards of the nodes the
// operator accepted for it, not those its GPUPoolClass asks for, and none
// before anything is accepted. A class that cannot be read is a problem of
// that pool alone, never every node. A pool that is not managed never has its
// class read.
func TestInventoryOfChosenNodes(t *testing.T) {
	t.Parallel()
	accepted := func(a *v1alpha1.PoolClassNodes, spec ...string) *v1alpha1.GPUPoolClass {
		return &v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: "pool-a"}, Spec: v1alpha1.GPUPoolClassSpec{Nodes: spec},
			Status: v1alpha1.GPUPoolClassStatus{Accepted: a}}
	}
	for _, tt := range []struct {
		name       string
		notManaged bool
		class      *v1alpha1.GPUPoolClass
		err        error
		want       []string
		problem    string
		noClass    bool
	}{
		{name: "its device class is absent", class: accepted(&v1alpha1.PoolClassNodes{AllNodes: true}), noClass: true, problem: problemPreparing},
		{name: "a pool made by hand without its device class", notManaged: true, noClass: true, problem: problemNoClass},
		{name: "one node, two asked for", class: accepted(&v1alpha1.PoolClassNodes{Nodes: []string{"node-1"}}, "node-1", "node-2"), want: []string{"node-1"}},
		{name: "every node", class: accepted(&v1alpha1.PoolClassNodes{AllNodes: true}), want: []string{"node-1", "node-2"}},
		{name: "nothing accepted yet", class: accepted(nil, "node-1")},
		{name: "accepted empty", class: accepted(&v1alpha1.PoolClassNodes{}, "node-1")},
		{name: "no class"},
		{name: "class unreadable", err: errors.New("forbidden"), problem: problemPoolClassUnreadable},
		{name: "not managed", notManaged: true, err: errors.New("forbidden"), want: []string{"node-1", "node-2"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := testConfig()
			cfg.Pools = []string{"pool-a"}
			if !tt.notManaged {
				cfg.ManagedPools = cfg.Pools
			}
			r := twoNodes("node-1")
			r.poolClassErr = tt.err
			if tt.noClass {
				r.classes = nil
			}
			if tt.class != nil {
				r.poolClasses = map[string]*v1alpha1.GPUPoolClass{"pool-a": tt.class}
			}
			v, err := NewInventory(r, cfg, quietLog(), newFakeClock().Now).View(context.Background(), false)
			if err != nil {
				t.Fatal(err)
			}
			p := poolNamed(t, v, "pool-a")
			var got []string
			for _, c := range p.Cards {
				got = append(got, c.NodeName())
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) || p.Problem != tt.problem {
				t.Errorf("cards of %v with problem %q, want %v with %q", got, p.Problem, tt.want, tt.problem)
			}
		})
	}
}

// TestInventoryManagedPoolWithoutSettings: like the controller, the portal
// takes a managed pool whose settings are missing or cannot be read as
// switched off and not default, and one that is not ready as closed. A pool
// made by hand is on without them.
func TestInventoryManagedPoolWithoutSettings(t *testing.T) {
	t.Parallel()
	settings := gpuPool("pool-a", true, "20Gi")
	settings.Spec.Default = new(true)
	settings.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: "0"}}}
	for _, tt := range []struct {
		name     string
		managed  bool
		settings []v1alpha1.GPUPool
		err      error
		open     bool
	}{
		{name: "managed, no settings", managed: true},
		{name: "managed, settings unreadable", managed: true, settings: []v1alpha1.GPUPool{settings}, err: errors.New("forbidden")},
		{name: "managed, settings open", managed: true, settings: []v1alpha1.GPUPool{settings}, open: true},
		{name: "made by hand, no settings", open: true},
		{name: "made by hand, settings unreadable", err: errors.New("forbidden"), open: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := testConfig()
			cfg.Pools = []string{"pool-a"}
			if tt.managed {
				cfg.ManagedPools = cfg.Pools
			}
			r := twoNodes("node-1")
			r.gpuPools, r.poolsErr = tt.settings, tt.err
			r.poolClasses = map[string]*v1alpha1.GPUPoolClass{"pool-a": readyClass("pool-a")}
			v, err := NewInventory(r, cfg, quietLog(), newFakeClock().Now).View(context.Background(), false)
			if err != nil {
				t.Fatal(err)
			}
			p, ok := v.catalog.Pool("pool-a")
			if !ok || p.Enabled != tt.open || p.Default != tt.open {
				t.Errorf("listed %v, enabled %v, default %v; want listed, and both %v", ok, p.Enabled, p.Default, tt.open)
			}
		})
	}
}
