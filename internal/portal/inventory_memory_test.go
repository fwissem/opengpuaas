package portal

import (
	"context"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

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
