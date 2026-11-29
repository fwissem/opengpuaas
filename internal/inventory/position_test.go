package inventory

import (
	"context"
	"fmt"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// overlapping is a synthetic card whose shapes overlap, as MIG profiles do
// and the simulated driver's partitions do not: four 10Gi devices small-0..3
// at positions 0..3, each consuming one slot counter; two 20Gi devices
// medium-0 (slots 0 and 1, position 0) and medium-2 (slots 2 and 3, position
// 2); and the 40Gi full device, consuming every slot, without a position.
func overlapping() []resourcev1.ResourceSlice {
	slot := func(slots ...int) []resourcev1.DeviceCounterConsumption {
		c := map[string]resourcev1.Counter{}
		for _, s := range slots {
			c[fmt.Sprintf("slot%d", s)] = resourcev1.Counter{Value: *resource.NewQuantity(1, resource.DecimalSI)}
		}
		return []resourcev1.DeviceCounterConsumption{{CounterSet: "card", Counters: c}}
	}
	dev := func(name, memory string, pos *int64, slots ...int) resourcev1.Device {
		d := device(name, memory, "GPU-0", slot(slots...)...)
		if pos != nil {
			d.Attributes["partition"] = resourcev1.DeviceAttribute{IntValue: pos}
		}
		return d
	}
	var devs []resourcev1.Device
	for i := range 4 {
		devs = append(devs, dev(fmt.Sprintf("small-%d", i), "10Gi", ptr.To(int64(i)), i))
	}
	devs = append(devs, dev("medium-0", "20Gi", ptr.To[int64](0), 0, 1), dev("medium-2", "20Gi", ptr.To[int64](2), 2, 3),
		dev("full", "40Gi", nil, 0, 1, 2, 3))
	set := resourcev1.CounterSet{Name: "card", Counters: map[string]resourcev1.Counter{}}
	for i := range 4 {
		set.Counters[fmt.Sprintf("slot%d", i)] = resourcev1.Counter{Value: *resource.NewQuantity(1, resource.DecimalSI)}
	}
	return []resourcev1.ResourceSlice{
		{
			ObjectMeta: metav1.ObjectMeta{Name: node + "-counters"},
			Spec:       resourcev1.ResourceSliceSpec{Driver: driver, Pool: pool(1), NodeName: ptr.To(node), SharedCounters: []resourcev1.CounterSet{set}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: node + "-devices"},
			Spec:       resourcev1.ResourceSliceSpec{Driver: driver, Pool: pool(1), NodeName: ptr.To(node), Devices: devs},
		},
	}
}

// larger renders LargerAfter as "memory:free/total", largest first.
func larger(t *testing.T, c *Card, name string) string {
	t.Helper()
	sizes, ok := c.LargerAfter(name)
	if !ok {
		return "none"
	}
	out := ""
	for i, s := range sizes {
		if i > 0 {
			out += " "
		}
		out += fmt.Sprintf("%s:%d/%d", s.Memory.String(), s.Free, s.Total)
	}
	return out
}

// TestLargerAfter: on the overlapping card with small-1 taken, taking small-0
// keeps medium-2 allocatable, taking small-2 or small-3 leaves no medium;
// the full device is blocked in every case. On an empty card each small
// device blocks the medium it overlaps and the full device.
func TestLargerAfter(t *testing.T) {
	t.Parallel()
	positioned := Options{ProductAttribute: "model", CardAttribute: "uuid", PositionAttribute: "partition"}
	for _, tt := range []struct {
		name  string
		taken []string
		want  map[string]string
	}{
		{"small-1 taken", []string{"small-1"}, map[string]string{
			"small-0": "40Gi:0/1 20Gi:1/2", "small-2": "40Gi:0/1 20Gi:0/2", "small-3": "40Gi:0/1 20Gi:0/2",
			"medium-2": "40Gi:0/1", "full": "", "unknown": "none",
		}},
		{"empty card", nil, map[string]string{
			"small-0": "40Gi:0/1 20Gi:1/2", "small-3": "40Gi:0/1 20Gi:1/2", "medium-0": "40Gi:0/1",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, err := Build(context.Background(), simClass(), driver, overlapping(), allocated(tt.taken...), positioned)
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Cards) != 1 {
				t.Fatalf("%d cards, want 1", len(p.Cards))
			}
			c := &p.Cards[0]
			for name, want := range tt.want {
				if got := larger(t, c, name); got != want {
					t.Errorf("LargerAfter(%s) = %q, want %q", name, got, want)
				}
			}
		})
	}
}

// TestDevicePositions: each device carries its position attribute, integer
// or string, and whether it is free; a device without the attribute has
// none, and without the setting no device has one.
func TestDevicePositions(t *testing.T) {
	t.Parallel()
	slices := overlapping()
	devs := slices[1].Spec.Devices
	devs[1].Attributes["partition"] = resourcev1.DeviceAttribute{StringValue: ptr.To("b")}
	p, err := Build(context.Background(), simClass(), driver, slices, allocated("small-0"),
		Options{CardAttribute: "uuid", PositionAttribute: "partition"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Device{}
	for _, d := range p.Cards[0].Members {
		got[d.Name] = d
	}
	for name, want := range map[string]struct {
		pos        string
		isInt, has bool
		free       bool
		memory     string
	}{
		"small-0": {"0", true, true, false, "10Gi"},
		"small-1": {"b", false, true, true, "10Gi"},
		"small-3": {"3", true, true, true, "10Gi"},
		"full":    {"", false, false, false, "40Gi"},
	} {
		d, ok := got[name]
		if !ok {
			t.Errorf("no member %s", name)
			continue
		}
		if d.Position != want.pos || d.PositionInt != want.isInt || d.HasPosition != want.has || d.Free != want.free || d.Memory.Cmp(q(want.memory)) != 0 {
			t.Errorf("%s = %+v, want position %q int %v present %v, free %v, %s", name, d, want.pos, want.isInt, want.has, want.free, want.memory)
		}
	}
	if len(p.Cards[0].Members) != 7 || p.Cards[0].Members[0].Name != "full" {
		t.Errorf("members %+v, want the 7 devices sorted by name", p.Cards[0].Members)
	}

	p, err = Build(context.Background(), simClass(), driver, overlapping(), nil, Options{CardAttribute: "uuid"})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range p.Cards[0].Members {
		if d.HasPosition {
			t.Errorf("without a position attribute, %s has position %q", d.Name, d.Position)
		}
	}
}
