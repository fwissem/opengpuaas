package portal

import (
	"context"
	"slices"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// TestPoolsPageStaticLayout: the figures the pages show for a static MIG
// pool (decision 26). A card's memory is the sum of its slices (the title
// uses it), free is the free slices, nothing is fragmented, no card is whole
// (the one cut as a single slice included), and a marked MIG card is not
// reserved for whole-card use.
func TestPoolsPageStaticLayout(t *testing.T) {
	t.Parallel()
	mig := func(name, memory, card string) resourcev1.Device {
		d := dev("M", name, memory, card)
		d.Attributes["type"] = resourcev1.DeviceAttribute{StringValue: ptr.To("mig")}
		return d
	}
	sl := []resourcev1.ResourceSlice{{
		ObjectMeta: metav1.ObjectMeta{Name: "node-s-devices"},
		Spec: resourcev1.ResourceSliceSpec{
			Driver: driverA, NodeName: ptr.To("node-s"),
			Pool:    resourcev1.ResourcePool{Name: "node-s", Generation: 1, ResourceSliceCount: 1},
			Devices: []resourcev1.Device{mig("c0-0", "20Gi", "GPU-0"), mig("c0-1", "20Gi", "GPU-0"), mig("c0-2", "40Gi", "GPU-0"), mig("c1-0", "80Gi", "GPU-1")},
		},
	}}
	held := resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "c0-0", Namespace: "team-a"},
		Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
			Results: []resourcev1.DeviceRequestAllocationResult{{Request: "gpu", Driver: driverA, Pool: "node-s", Device: "c0-0"}},
		}}},
	}
	opts := inventory.Options{ProductAttribute: "productName", CardAttribute: "parentUUID", FullCardOnly: map[string]bool{"GPU-0": true}}
	p, err := inventory.Build(context.Background(), class("pool-a", driverA), driverA, sl, []resourcev1.ResourceClaim{held}, opts)
	if err != nil {
		t.Fatal(err)
	}
	cp, _ := pools.NewCatalog([]string{"pool-a"}, nil, map[string]*inventory.Pool{"pool-a": p}, pools.CatalogOptions{NewPoolsDefault: true}).Pool("pool-a")
	v := poolView(cp)
	if v.ReadableName != "M 80 GB" || v.FragmentedCards != 0 || v.perNode != 0 || v.cardMemory != nil {
		t.Errorf("pool: name %q, fragmented cards %d, cards per node %d, whole-card memory %v; want M 80 GB, 0, 0, none",
			v.ReadableName, v.FragmentedCards, v.perNode, v.cardMemory)
	}
	wantSizes := []SizeView{{Memory: "20Gi", Total: 2, Free: 1}, {Memory: "40Gi", Total: 1, Free: 1}, {Memory: "80Gi", Total: 1, Free: 1}}
	if !slices.Equal(v.Sizes, wantSizes) {
		t.Errorf("sizes %+v, want %+v", v.Sizes, wantSizes)
	}
	type figures struct {
		fullSize, total, free, used string
		percent                     int
		fragmented, reserved        bool
	}
	want := map[string]figures{
		"GPU-0": {fullSize: "80Gi", total: "80Gi", free: "60Gi", used: "20Gi", percent: 25},
		"GPU-1": {fullSize: "80Gi", total: "80Gi", free: "80Gi", used: "0"},
	}
	for _, c := range v.Cards {
		got := figures{c.FullSize, c.TotalMemory, c.FreeMemory, c.UsedMemory, c.UsedPercent, c.Fragmented, c.FullCardOnly}
		if got != want[c.Attribute] {
			t.Errorf("card %s: %+v, want %+v", c.Attribute, got, want[c.Attribute])
		}
	}
}

// TestCardMemoryMatchesCardView pins the memory figures and the
// fragmentation flag the pages show for a card, on the portal's fixtures:
// cards with a memory counter (used, free, an overcommitted set clamped at
// zero) and cards without one (the full size, busy or not, and a card with
// no sized device). Written before the figures moved behind the inventory's
// capacity seam (decision 26), it must stay green unchanged.
func TestCardMemoryMatchesCardView(t *testing.T) {
	t.Parallel()
	type figures struct {
		total, free, used string
		percent           int
		fragmented        bool
	}
	claim := func(pool, device string) resourcev1.ResourceClaim {
		return resourcev1.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: device, Namespace: "team-a"},
			Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
				Results: []resourcev1.DeviceRequestAllocationResult{{Request: "gpu", Driver: driverA, Pool: pool, Device: device}},
			}}},
		}
	}
	plain := []resourcev1.ResourceSlice{{
		ObjectMeta: metav1.ObjectMeta{Name: "node-p-devices"},
		Spec: resourcev1.ResourceSliceSpec{
			Driver: driverA, NodeName: ptr.To("node-p"),
			Pool: resourcev1.ResourcePool{Name: "node-p", Generation: 1, ResourceSliceCount: 1},
			Devices: []resourcev1.Device{
				dev("M", "p-0", "40Gi", "GPU-P"), dev("M", "p-1", "40Gi", "GPU-P"),
				dev("M", "w-0", "80Gi", "GPU-W"),
				{Name: "n-0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"parentUUID": {StringValue: ptr.To("GPU-N")}}},
			},
		},
	}}
	for _, tt := range []struct {
		name     string
		slices   []resourcev1.ResourceSlice
		claims   []resourcev1.ResourceClaim
		reserved map[string]bool
		want     map[string]figures // by card attribute
	}{
		{
			name:   "counters, idle",
			slices: partitionedCards(driverA, "node-a", "M", 2),
			want: map[string]figures{
				"GPU-0": {"80Gi", "80Gi", "0", 0, false},
				"GPU-1": {"80Gi", "80Gi", "0", 0, false},
			},
		},
		{
			name:     "counters, partitions held, one card reserved for whole-card use",
			slices:   partitionedCards(driverA, "node-a", "M", 2),
			claims:   []resourcev1.ResourceClaim{claim("node-a", "card-0-part-0"), claim("node-a", "card-1-part-0"), claim("node-a", "card-1-part-1")},
			reserved: map[string]bool{"GPU-1": true},
			want: map[string]figures{
				"GPU-0": {"80Gi", "60Gi", "20Gi", 25, true},
				"GPU-1": {"80Gi", "40Gi", "40Gi", 50, true},
			},
		},
		{
			name:   "counters overcommitted: free clamped at zero",
			slices: partitionedCards(driverA, "node-a", "M", 1),
			claims: []resourcev1.ResourceClaim{claim("node-a", "card-0-part-0"), claim("node-a", "card-0-full")},
			want:   map[string]figures{"GPU-0": {"80Gi", "0", "80Gi", 100, false}},
		},
		{
			name:   "no counters: the full size, busy or free; no sized device",
			slices: plain,
			claims: []resourcev1.ResourceClaim{claim("node-p", "p-0")},
			want: map[string]figures{
				"GPU-P": {"40Gi", "0", "40Gi", 100, false},
				"GPU-W": {"80Gi", "80Gi", "0", 0, false},
				"GPU-N": {},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := inventory.Options{ProductAttribute: "productName", CardAttribute: "parentUUID", FullCardOnly: tt.reserved}
			p, err := inventory.Build(context.Background(), class("pool-a", driverA), driverA, tt.slices, tt.claims, opts)
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Cards) != len(tt.want) {
				t.Fatalf("%d cards, want %d", len(p.Cards), len(tt.want))
			}
			for i := range p.Cards {
				c := &p.Cards[i]
				want, ok := tt.want[c.Attribute]
				if !ok {
					t.Fatalf("unexpected card %s (%s)", c.ID, c.Attribute)
				}
				v := cardView(c)
				got := figures{v.TotalMemory, v.FreeMemory, v.UsedMemory, v.UsedPercent, v.Fragmented}
				if got != want {
					t.Errorf("card %s: cardView figures %+v, want %+v", c.Attribute, got, want)
				}
				m, ok := c.Memory()
				if ok != (want.total != "") || ok && (m.Total.String() != want.total || m.Free.String() != want.free || m.Fragmented != want.fragmented) {
					t.Errorf("card %s: Memory() = %s total, %s free, fragmented %v, ok %v; want %+v",
						c.Attribute, m.Total.String(), m.Free.String(), m.Fragmented, ok, want)
				}
			}
		})
	}
}
