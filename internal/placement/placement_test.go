package placement

import (
	"context"
	"fmt"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

func q(s string) resource.Quantity { return resource.MustParse(s) }

// counterCard is a card with a memory and a compute counter set of 80Gi and
// 4, of which memory and compute remain, and the given free and total 20Gi
// partitions.
func counterCard(id, memory string, compute int64, free, total int) inventory.Card {
	return inventory.Card{
		ID:        id,
		Capacity:  map[string]resource.Quantity{"memory": q("80Gi"), "compute": *resource.NewQuantity(4, resource.DecimalSI)},
		Remaining: map[string]resource.Quantity{"memory": q(memory), "compute": *resource.NewQuantity(compute, resource.DecimalSI)},
		Sizes:     []inventory.Size{{Memory: q("20Gi"), Total: total, Free: free}},
	}
}

// plainCard is a card without counters with free 20Gi and free 80Gi devices.
func plainCard(id string, free20, free80 int) inventory.Card {
	return inventory.Card{ID: id, Sizes: []inventory.Size{
		{Memory: q("20Gi"), Total: 4, Free: free20},
		{Memory: q("80Gi"), Total: 1, Free: free80},
	}}
}

func TestChoose(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		cards      []inventory.Card
		size       string
		want       string // "" for no fit
		candidates int
		reason     string
	}{
		{
			name:  "least remaining wins",
			cards: []inventory.Card{counterCard("p/gpu-0", "80Gi", 4, 4, 4), counterCard("p/gpu-1", "20Gi", 1, 1, 4), counterCard("p/gpu-2", "40Gi", 2, 2, 4)},
			size:  "20Gi", want: "p/gpu-1", candidates: 3,
			reason: "card p/gpu-1: least remaining 20Gi of 80Gi; 2 other cards fit",
		},
		{
			name:  "a full card is no candidate",
			cards: []inventory.Card{counterCard("p/gpu-0", "0", 0, 0, 4), counterCard("p/gpu-1", "60Gi", 3, 3, 4)},
			size:  "20Gi", want: "p/gpu-1", candidates: 1,
			reason: "card p/gpu-1: least remaining 60Gi of 80Gi; no other card fits",
		},
		{
			name:  "ties broken by card ID",
			cards: []inventory.Card{counterCard("p/gpu-1", "40Gi", 2, 2, 4), counterCard("p/gpu-0", "40Gi", 2, 2, 4)},
			size:  "20Gi", want: "p/gpu-0", candidates: 2,
			reason: "card p/gpu-0: least remaining 40Gi of 80Gi; 1 other card fits",
		},
		{
			name:  "every counter counts",
			cards: []inventory.Card{counterCard("p/gpu-0", "40Gi", 1, 1, 4), counterCard("p/gpu-1", "40Gi", 2, 2, 4)},
			size:  "20Gi", want: "p/gpu-0", candidates: 2,
		},
		{
			name:  "cards without counters: fewest free devices",
			cards: []inventory.Card{plainCard("GPU-A", 4, 1), plainCard("GPU-B", 2, 1), plainCard("GPU-C", 3, 0)},
			size:  "20Gi", want: "GPU-B", candidates: 3,
			reason: "card GPU-B: fewest free devices, 3 of 5; 2 other cards fit",
		},
		{
			name:  "cards without counters: ties broken by card ID",
			cards: []inventory.Card{plainCard("GPU-B", 2, 1), plainCard("GPU-A", 3, 0)},
			size:  "20Gi", want: "GPU-A", candidates: 2,
		},
		{
			name:  "only cards with a free device of the size",
			cards: []inventory.Card{plainCard("GPU-A", 1, 0), plainCard("GPU-B", 4, 1)},
			size:  "80Gi", want: "GPU-B", candidates: 1,
		},
		{
			name:  "no fit",
			cards: []inventory.Card{counterCard("p/gpu-0", "0", 0, 0, 4), plainCard("GPU-A", 0, 0)},
			size:  "20Gi",
		},
		{
			name:  "a size no card has",
			cards: []inventory.Card{counterCard("p/gpu-0", "80Gi", 4, 4, 4)},
			size:  "40Gi",
		},
		{name: "no card", size: "20Gi"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := Choose(&inventory.Pool{Name: "p", Cards: tt.cards}, q(tt.size))
			if tt.want == "" {
				if ok {
					t.Fatalf("Choose = %s, want no fit", got.Card.ID)
				}
				return
			}
			if !ok {
				t.Fatalf("Choose: no fit, want %s", tt.want)
			}
			if got.Card.ID != tt.want || got.Candidates != tt.candidates {
				t.Errorf("Choose = %s with %d candidates, want %s with %d", got.Card.ID, got.Candidates, tt.want, tt.candidates)
			}
			if tt.reason != "" && got.Reason != tt.reason {
				t.Errorf("reason = %q, want %q", got.Reason, tt.reason)
			}
		})
	}
}

func TestRemainingRatio(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		card inventory.Card
		want float64
	}{
		{counterCard("a", "80Gi", 4, 4, 4), 1},
		{counterCard("a", "20Gi", 1, 1, 4), 0.25},
		{counterCard("a", "40Gi", 1, 1, 4), 0.375},
		{counterCard("a", "0", 0, 0, 4), 0},
		{plainCard("b", 2, 1), 0.6},
		{inventory.Card{ID: "empty"}, 0},
	} {
		if got := RemainingRatio(tt.card); got != tt.want {
			t.Errorf("RemainingRatio(%s %v) = %v, want %v", tt.card.ID, tt.card.Remaining, got, tt.want)
		}
	}
}

// TestChooseFromInventory runs the choice on an inventory built from slices
// as the simulated driver publishes them: two cards of four 20Gi partitions,
// with one partition of card 1 allocated. Card 1 is preferred, and once it is
// full, card 0.
func TestChooseFromInventory(t *testing.T) {
	t.Parallel()
	const driver = "gpu.example.com"
	var sets []resourcev1.CounterSet
	var devs []resourcev1.Device
	counters := func(memory string, compute int64) map[string]resourcev1.Counter {
		return map[string]resourcev1.Counter{"memory": {Value: q(memory)}, "compute": {Value: *resource.NewQuantity(compute, resource.DecimalSI)}}
	}
	for i := range 2 {
		set := fmt.Sprintf("gpu-%d-counters", i)
		sets = append(sets, resourcev1.CounterSet{Name: set, Counters: counters("80Gi", 4)})
		for j := range 4 {
			devs = append(devs, resourcev1.Device{
				Name:             fmt.Sprintf("gpu-%d-partition-%d", i, j),
				Attributes:       map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"uuid": {StringValue: ptr.To(fmt.Sprintf("GPU-%d", i))}},
				Capacity:         map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: q("20Gi")}},
				ConsumesCounters: []resourcev1.DeviceCounterConsumption{{CounterSet: set, Counters: counters("20Gi", 1)}},
			})
		}
	}
	rp := resourcev1.ResourcePool{Name: "node", Generation: 1, ResourceSliceCount: 1}
	slices := []resourcev1.ResourceSlice{{
		ObjectMeta: metav1.ObjectMeta{Name: "s"},
		Spec:       resourcev1.ResourceSliceSpec{Driver: driver, Pool: rp, AllNodes: ptr.To(true), SharedCounters: sets, Devices: devs},
	}}
	claim := func(dev string) resourcev1.ResourceClaim {
		return resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: dev}, Status: resourcev1.ResourceClaimStatus{
			Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{
				{Request: "gpu", Driver: driver, Pool: "node", Device: dev},
			}}},
		}}
	}
	class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "pool"}}
	opts := inventory.Options{CardAttribute: "uuid"}
	build := func(claims ...resourcev1.ResourceClaim) *inventory.Pool {
		t.Helper()
		p, err := inventory.Build(context.Background(), class, driver, slices, claims, opts)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	got, ok := Choose(build(claim("gpu-1-partition-2")), q("20Gi"))
	if !ok || got.Card.ID != "node/gpu-1-counters" || got.Card.Attribute != "GPU-1" || got.Card.AttributeInt {
		t.Fatalf("Choose = %+v, %v; want card node/gpu-1-counters with attribute GPU-1", got, ok)
	}
	if want := "card node/gpu-1-counters: least remaining 60Gi of 80Gi; 1 other card fits"; got.Reason != want {
		t.Errorf("reason = %q, want %q", got.Reason, want)
	}
	if n := got.Card.FreeFor(q("20Gi")); n != 3 {
		t.Errorf("free 20Gi on the card = %d, want 3", n)
	}

	full := build(claim("gpu-1-partition-0"), claim("gpu-1-partition-1"), claim("gpu-1-partition-2"), claim("gpu-1-partition-3"))
	got, ok = Choose(full, q("20Gi"))
	if !ok || got.Card.ID != "node/gpu-0-counters" || got.Candidates != 1 {
		t.Errorf("with card 1 full: Choose = %s (%d candidates), %v; want node/gpu-0-counters alone", got.Card.ID, got.Candidates, ok)
	}
}

// TestRemainingRatioOrder: with three counters whose float sum depends on
// the order of its terms, the ratio is the same whatever the order of the
// counter maps, so cards that tie compare equal on every run and the card
// ID decides.
func TestRemainingRatioOrder(t *testing.T) {
	t.Parallel()
	card := func(id string, names []string) inventory.Card {
		c := inventory.Card{ID: id, Capacity: map[string]resource.Quantity{}, Remaining: map[string]resource.Quantity{},
			Sizes: []inventory.Size{{Memory: q("20Gi"), Total: 1, Free: 1}}}
		// remaining/offered: 1/10, 2/10, 3/10 under names given in some order.
		for i, n := range names {
			c.Capacity[n] = *resource.NewQuantity(10, resource.DecimalSI)
			c.Remaining[n] = *resource.NewQuantity(int64(i+1), resource.DecimalSI)
		}
		return c
	}
	// Same counters and values, built in two orders.
	a := card("p/gpu-a", []string{"c1", "c2", "c3"})
	b := inventory.Card{ID: "p/gpu-b", Capacity: map[string]resource.Quantity{}, Remaining: map[string]resource.Quantity{},
		Sizes: a.Sizes}
	for _, n := range []string{"c3", "c2", "c1"} {
		b.Capacity[n], b.Remaining[n] = a.Capacity[n], a.Remaining[n]
	}
	want := RemainingRatio(a)
	for range 100 {
		if got := RemainingRatio(b); got != want {
			t.Fatalf("RemainingRatio = %v and %v for the same counters", want, got)
		}
	}
	for _, cards := range [][]inventory.Card{{a, b}, {b, a}} {
		for range 20 {
			if got, _ := Choose(&inventory.Pool{Cards: cards}, q("20Gi")); got.Card.ID != "p/gpu-a" {
				t.Fatalf("Choose = %s, want p/gpu-a (tie broken by ID)", got.Card.ID)
			}
		}
	}
}

// TestChooseFullCardOnly builds a pool of three simulated cards, card 1
// reserved for whole-card use: a 20Gi request never has it as a candidate,
// and a full-card request prefers it over the emptier and the fuller
// unreserved cards. Excluded lists it for 20Gi only.
func TestChooseFullCardOnly(t *testing.T) {
	t.Parallel()
	const drv = "gpu.example.com"
	var sets []resourcev1.CounterSet
	var devs []resourcev1.Device
	for i := range 3 {
		set, uuid := fmt.Sprintf("gpu-%d-counters", i), fmt.Sprintf("GPU-%d", i)
		sets = append(sets, resourcev1.CounterSet{Name: set, Counters: map[string]resourcev1.Counter{"memory": {Value: q("80Gi")}}})
		dev := func(name, mem string) resourcev1.Device {
			return resourcev1.Device{
				Name:             name,
				Attributes:       map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"uuid": {StringValue: ptr.To(uuid)}},
				Capacity:         map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: q(mem)}},
				ConsumesCounters: []resourcev1.DeviceCounterConsumption{{CounterSet: set, Counters: map[string]resourcev1.Counter{"memory": {Value: q(mem)}}}},
			}
		}
		for j := range 4 {
			devs = append(devs, dev(fmt.Sprintf("gpu-%d-partition-%d", i, j), "20Gi"))
		}
		devs = append(devs, dev(fmt.Sprintf("gpu-%d-full", i), "80Gi"))
	}
	slices := []resourcev1.ResourceSlice{{
		ObjectMeta: metav1.ObjectMeta{Name: "s"},
		Spec: resourcev1.ResourceSliceSpec{Driver: drv, Pool: resourcev1.ResourcePool{Name: "n", Generation: 1, ResourceSliceCount: 1},
			AllNodes: ptr.To(true), SharedCounters: sets, Devices: devs},
	}}
	class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "pool"}}
	opts := inventory.Options{CardAttribute: "uuid", FullCardOnly: map[string]bool{"GPU-1": true}}
	build := func(allocated ...string) *inventory.Pool {
		t.Helper()
		var claims []resourcev1.ResourceClaim
		for i, d := range allocated {
			claims = append(claims, resourcev1.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprint(i)},
				Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
					Results: []resourcev1.DeviceRequestAllocationResult{{Request: "gpu", Driver: drv, Pool: "n", Device: d}},
				}}},
			})
		}
		p, err := inventory.Build(context.Background(), class, drv, slices, claims, opts)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Card 0 is the fullest, but no 80Gi fits there; cards 1 and 2 are
	// empty: card 1, reserved, is preferred for 80Gi.
	p := build("gpu-0-partition-0")
	got, ok := Choose(p, q("80Gi"))
	if !ok || got.Card.Attribute != "GPU-1" || got.Candidates != 2 {
		t.Errorf("80Gi: %+v %v, want GPU-1 of 2 candidates", got, ok)
	}
	if want := "reserved for whole-card use; card n/gpu-1-counters: least remaining 80Gi of 80Gi; 1 other card fits"; got.Reason != want {
		t.Errorf("80Gi reason = %q, want %q", got.Reason, want)
	}
	if ex := Excluded(p, q("80Gi")); len(ex) != 0 {
		t.Errorf("80Gi excluded = %v, want none", ex)
	}

	// 20Gi: card 0, the fullest unreserved card; card 1 is no candidate.
	got, ok = Choose(p, q("20Gi"))
	if !ok || got.Card.Attribute != "GPU-0" || got.Candidates != 2 {
		t.Errorf("20Gi: %+v %v, want GPU-0 of 2 candidates", got, ok)
	}
	ex := Excluded(p, q("20Gi"))
	if len(ex) != 1 || ex[0].Attribute != "GPU-1" {
		t.Errorf("20Gi excluded = %v, want GPU-1", ex)
	}

	// Cards 0 and 2 full: no 20Gi candidate although card 1 is empty.
	p = build("gpu-0-full", "gpu-2-full")
	if got, ok := Choose(p, q("20Gi")); ok {
		t.Errorf("20Gi with only the reserved card left: %+v, want no fit", got)
	}
	if got, ok := Choose(p, q("80Gi")); !ok || got.Card.Attribute != "GPU-1" {
		t.Errorf("80Gi with only the reserved card left: %+v %v, want GPU-1", got, ok)
	}

	// The preference beats the tie-break by card ID: with card 2 reserved
	// instead, the 80Gi request goes there, not to the empty card 1.
	opts.FullCardOnly = map[string]bool{"GPU-2": true}
	p = build("gpu-0-partition-0")
	if got, ok := Choose(p, q("80Gi")); !ok || got.Card.Attribute != "GPU-2" {
		t.Errorf("80Gi with card 2 reserved: %+v %v, want GPU-2", got, ok)
	}

	// Without the marking, the full-card request takes the first empty
	// card by ID, as before.
	opts.FullCardOnly = nil
	p = build("gpu-0-partition-0")
	if got, ok := Choose(p, q("80Gi")); !ok || got.Card.Attribute != "GPU-1" || got.Reason != "card n/gpu-1-counters: least remaining 80Gi of 80Gi; 1 other card fits" {
		t.Errorf("unmarked 80Gi: %+v %v", got, ok)
	}
	if ex := Excluded(p, q("20Gi")); len(ex) != 0 {
		t.Errorf("unmarked excluded = %v, want none", ex)
	}
}

// TestExcludedUnhealthy: an unhealthy card is ruled out for every size it
// offers, so the claim's "any" alternative cannot reach its untainted
// devices; a card without the card attribute cannot be named and is left to
// the scheduler; a card that does not offer the size is not listed.
func TestExcludedUnhealthy(t *testing.T) {
	t.Parallel()
	sick := plainCard("p/gpu-0", 0, 0)
	sick.Attribute, sick.Health = "GPU-0", inventory.HealthMemoryErrors
	unnamed := plainCard("p/gpu-1", 0, 0)
	unnamed.Health = inventory.HealthOffBus
	healthy := plainCard("p/gpu-2", 4, 1)
	healthy.Attribute = "GPU-2"
	small := inventory.Card{ID: "p/gpu-3", Attribute: "GPU-3", Health: inventory.HealthOther,
		Sizes: []inventory.Size{{Memory: q("10Gi"), Total: 1}}}
	p := &inventory.Pool{Cards: []inventory.Card{healthy, small, unnamed, sick}}
	for _, size := range []string{"20Gi", "80Gi"} {
		ex := Excluded(p, q(size))
		if len(ex) != 1 || ex[0].Attribute != "GPU-0" {
			t.Errorf("%s excluded = %v, want GPU-0 only", size, ex)
		}
	}
}

// TestExcludedMaintenance: a card withdrawn for maintenance is ruled out for
// every size it offers, whole-card size included (whole-card claims carry the
// exclusion too); a card in maintenance only after the request ends stays.
func TestExcludedMaintenance(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, time.December, 12, 10, 0, 0, 0, time.UTC)
	away := plainCard("p/gpu-0", 0, 0)
	away.Attribute, away.Maintenance, away.Withdrawn = "GPU-0", &from, true
	later := plainCard("p/gpu-1", 4, 1)
	later.Attribute, later.Maintenance = "GPU-1", &from
	p := &inventory.Pool{Cards: []inventory.Card{later, away}}
	for _, size := range []string{"20Gi", "80Gi"} {
		ex := Excluded(p, q(size))
		if len(ex) != 1 || ex[0].Attribute != "GPU-0" {
			t.Errorf("%s excluded = %v, want GPU-0 only", size, ex)
		}
	}
}

// TestExcludedUnmanaged: the cards of a node outside OpenGPUaaS
// (Pool.Unmanaged) are ruled out for every size they offer, so a claim's
// "any" alternative never lands there; a card without the card attribute
// cannot be named and is left to the admission policy.
func TestExcludedUnmanaged(t *testing.T) {
	t.Parallel()
	in := plainCard("p/gpu-0", 4, 1)
	in.Attribute = "GPU-0"
	out := plainCard("q/gpu-0", 4, 1)
	out.Attribute, out.Unmanaged = "GPU-9", true
	unnamed := plainCard("q/gpu-1", 4, 1)
	unnamed.Unmanaged = true
	p := &inventory.Pool{Cards: []inventory.Card{in}, Unmanaged: []inventory.Card{out, unnamed}}
	for _, size := range []string{"20Gi", "80Gi"} {
		ex := Excluded(p, q(size))
		if len(ex) != 1 || ex[0].Attribute != "GPU-9" {
			t.Errorf("%s excluded = %v, want GPU-9 only", size, ex)
		}
	}
	if ex := Excluded(p, q("40Gi")); len(ex) != 0 {
		t.Errorf("40Gi excluded = %v, want none (no card offers it)", ex)
	}
	if got, ok := Choose(p, q("20Gi")); !ok || got.Card.ID != "p/gpu-0" || got.Candidates != 1 {
		t.Errorf("Choose = %s (%d candidates), %v; want p/gpu-0 alone", got.Card.ID, got.Candidates, ok)
	}
}
