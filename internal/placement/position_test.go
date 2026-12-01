package placement

import (
	"context"
	"fmt"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/dra-gpu-portal/internal/inventory"
)

const posDriver = "gpu.example.com"

// posDevice is a device of card GPU-0 consuming the given slots of the
// counter set "card", with an optional position.
func posDevice(name, memory string, pos *resourcev1.DeviceAttribute, slots ...int) resourcev1.Device {
	c := map[string]resourcev1.Counter{}
	for _, s := range slots {
		c[fmt.Sprintf("slot%d", s)] = resourcev1.Counter{Value: *resource.NewQuantity(1, resource.DecimalSI)}
	}
	d := resourcev1.Device{
		Name:             name,
		Attributes:       map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"uuid": {StringValue: ptr.To("GPU-0")}},
		Capacity:         map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: q(memory)}},
		ConsumesCounters: []resourcev1.DeviceCounterConsumption{{CounterSet: "card", Counters: c}},
	}
	if pos != nil {
		d.Attributes["partition"] = *pos
	}
	return d
}

func intPos(i int64) *resourcev1.DeviceAttribute {
	return &resourcev1.DeviceAttribute{IntValue: ptr.To(i)}
}
func strPos(s string) *resourcev1.DeviceAttribute {
	return &resourcev1.DeviceAttribute{StringValue: ptr.To(s)}
}

// positionCard builds the one card of the devices, with slots slot0..slotN-1
// and the named devices allocated.
func positionCard(t *testing.T, slots int, devs []resourcev1.Device, taken ...string) inventory.Card {
	t.Helper()
	set := resourcev1.CounterSet{Name: "card", Counters: map[string]resourcev1.Counter{}}
	for i := range slots {
		set.Counters[fmt.Sprintf("slot%d", i)] = resourcev1.Counter{Value: *resource.NewQuantity(1, resource.DecimalSI)}
	}
	rp := resourcev1.ResourcePool{Name: "node", Generation: 1, ResourceSliceCount: 1}
	slices := []resourcev1.ResourceSlice{{
		ObjectMeta: metav1.ObjectMeta{Name: "s"},
		Spec: resourcev1.ResourceSliceSpec{Driver: posDriver, Pool: rp, AllNodes: ptr.To(true),
			SharedCounters: []resourcev1.CounterSet{set}, Devices: devs},
	}}
	var claims []resourcev1.ResourceClaim
	for _, d := range taken {
		claims = append(claims, resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
			Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Request: "gpu", Driver: posDriver, Pool: "node", Device: d}}},
		}}})
	}
	pool, err := inventory.Build(context.Background(), &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "pool"}}, posDriver, slices, claims,
		inventory.Options{CardAttribute: "uuid", PositionAttribute: "partition"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Cards) != 1 {
		t.Fatalf("%d cards, want 1", len(pool.Cards))
	}
	return pool.Cards[0]
}

// overlappingDevices: four 10Gi devices at positions 0..3, one slot each; two
// 20Gi devices on slots {0,1} and {2,3}; the 40Gi full device on all slots.
func overlappingDevices() []resourcev1.Device {
	var devs []resourcev1.Device
	for i := range 4 {
		devs = append(devs, posDevice(fmt.Sprintf("small-%d", i), "10Gi", intPos(int64(i)), i))
	}
	return append(devs, posDevice("medium-0", "20Gi", intPos(0), 0, 1), posDevice("medium-2", "20Gi", intPos(2), 2, 3),
		posDevice("full", "40Gi", nil, 0, 1, 2, 3))
}

// TestChoosePositionKeepsLargeShapes: with slot 1 taken, a 10Gi request goes
// to position 0, which keeps the 20Gi device on slots 2 and 3 available;
// positions 2 and 3 would block it.
func TestChoosePositionKeepsLargeShapes(t *testing.T) {
	t.Parallel()
	card := positionCard(t, 4, overlappingDevices(), "small-1")
	got, ok := ChoosePosition(card, q("10Gi"))
	if !ok {
		t.Fatal("no position")
	}
	if got.Device != "small-0" || got.Value != "0" || !got.Int {
		t.Errorf("ChoosePosition = %+v, want small-0 at position 0", got)
	}
	if got.Device == "small-2" || got.Device == "small-3" {
		t.Errorf("ChoosePosition took %s, which blocks medium-2", got.Device)
	}
	if got.Candidates != 3 {
		t.Errorf("candidates = %d, want 3 (small-0, small-2, small-3)", got.Candidates)
	}
	if want := "position 0 (device small-0): leaves 0 of 1 40Gi, 1 of 2 20Gi free; 2 other candidates"; got.Reason != want {
		t.Errorf("reason = %q, want %q", got.Reason, want)
	}

	// With slot 0 taken too, small-2 and small-3 tie (each blocks
	// medium-2) and the lower position wins.
	card = positionCard(t, 4, overlappingDevices(), "small-1", "small-0")
	if got, ok := ChoosePosition(card, q("10Gi")); !ok || got.Device != "small-2" {
		t.Errorf("slots 0 and 1 taken: ChoosePosition = %+v, %v; want small-2", got, ok)
	}

	// With slots 1 and 2 taken, no 20Gi device can be allocated whatever
	// is taken next: small-0 and small-3 tie and the lower position wins.
	card = positionCard(t, 4, overlappingDevices(), "small-1", "small-2")
	if got, ok := ChoosePosition(card, q("10Gi")); !ok || got.Device != "small-0" {
		t.Errorf("slots 1 and 2 taken: ChoosePosition = %+v, %v; want small-0 (both block every 20Gi, lowest position)", got, ok)
	}
}

// TestChoosePositionTieBreak: on disjoint partitions (the simulated driver)
// every candidate leaves the same, so the lowest position wins: integers by
// value (2 before 10), strings by text, integers before strings. A device
// without the position attribute, or not free, is no candidate.
func TestChoosePositionTieBreak(t *testing.T) {
	t.Parallel()
	disjoint := func(positions ...*resourcev1.DeviceAttribute) []resourcev1.Device {
		var devs []resourcev1.Device
		for i, p := range positions {
			devs = append(devs, posDevice(fmt.Sprintf("part-%c", 'a'+i), "20Gi", p, i))
		}
		all := make([]int, len(positions))
		for i := range all {
			all[i] = i
		}
		return append(devs, posDevice("full", "80Gi", nil, all...))
	}
	for _, tt := range []struct {
		name      string
		devs      []resourcev1.Device
		slots     int
		taken     []string
		size      string
		want      string // device, "" for none
		wantValue string
	}{
		{"lowest integer", disjoint(intPos(3), intPos(1), intPos(2), intPos(0)), 4, nil, "20Gi", "part-d", "0"},
		{"integers by value", disjoint(intPos(10), intPos(2)), 2, nil, "20Gi", "part-b", "2"},
		{"strings by text", disjoint(strPos("b"), strPos("a10"), strPos("a9")), 3, nil, "20Gi", "part-b", "a10"},
		{"integers before strings", disjoint(strPos("0"), intPos(5)), 2, nil, "20Gi", "part-b", "5"},
		{"taken is no candidate", disjoint(intPos(0), intPos(1)), 2, []string{"part-a"}, "20Gi", "part-b", "1"},
		{"no attribute is no candidate", disjoint(nil, intPos(1)), 2, nil, "20Gi", "part-b", "1"},
		{"none carries the attribute", disjoint(nil, nil), 2, nil, "20Gi", "", ""},
		{"full device without a position", disjoint(intPos(0), intPos(1)), 2, nil, "80Gi", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			card := positionCard(t, tt.slots, tt.devs, tt.taken...)
			got, ok := ChoosePosition(card, q(tt.size))
			if tt.want == "" {
				if ok {
					t.Errorf("ChoosePosition = %+v, want none", got)
				}
				return
			}
			if !ok || got.Device != tt.want || got.Value != tt.wantValue {
				t.Errorf("ChoosePosition = %+v, %v; want %s at %s", got, ok, tt.want, tt.wantValue)
			}
			if !strings.HasPrefix(got.Reason, "position "+tt.wantValue+" (device "+tt.want+"): ") {
				t.Errorf("reason = %q", got.Reason)
			}
		})
	}
}
