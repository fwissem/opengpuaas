package inventory

import (
	"slices"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
)

// taint returns the device with a taint of the effect, as a driver publishes
// one in its ResourceSlice (Device.Taints).
func taint(d resourcev1.Device, key, value string, effect resourcev1.DeviceTaintEffect) resourcev1.Device {
	d.Taints = append(d.Taints, resourcev1.DeviceTaint{Key: key, Value: value, Effect: effect})
	return d
}

// taintDevice taints the named device of the slices in place.
func taintDevice(t *testing.T, sl []resourcev1.ResourceSlice, name, key, value string, effect resourcev1.DeviceTaintEffect) {
	t.Helper()
	for i := range sl {
		for j := range sl[i].Spec.Devices {
			if sl[i].Spec.Devices[j].Name == name {
				sl[i].Spec.Devices[j] = taint(sl[i].Spec.Devices[j], key, value, effect)
				return
			}
		}
	}
	t.Fatalf("no device %s", name)
}

func TestDeviceHealth(t *testing.T) {
	t.Parallel()
	const key = driver + "/unhealthy"
	tests := []struct {
		name   string
		taints []resourcev1.DeviceTaint
		want   Health
	}{
		{"no taint", nil, HealthOK},
		{"memory errors in the value", []resourcev1.DeviceTaint{{Key: key, Value: "memoryErrors", Effect: resourcev1.DeviceTaintEffectNoSchedule}}, HealthMemoryErrors},
		{"off the bus in the value", []resourcev1.DeviceTaint{{Key: key, Value: "offBus", Effect: resourcev1.DeviceTaintEffectNoSchedule}}, HealthOffBus},
		{"reason in the key", []resourcev1.DeviceTaint{{Key: driver + "/offBus", Effect: resourcev1.DeviceTaintEffectNoExecute}}, HealthOffBus},
		{"another key and value", []resourcev1.DeviceTaint{{Key: "example.com/xid", Value: "79", Effect: resourcev1.DeviceTaintEffectNoSchedule}}, HealthUnknown},
		{"effect None is informational", []resourcev1.DeviceTaint{{Key: key, Value: "memoryErrors", Effect: resourcev1.DeviceTaintEffectNone}}, HealthOK},
		{"an unknown effect is treated as None", []resourcev1.DeviceTaint{{Key: key, Value: "memoryErrors", Effect: "PreferNoSchedule"}}, HealthOK},
		{"a known reason wins over an unknown one", []resourcev1.DeviceTaint{
			{Key: "example.com/xid", Value: "79", Effect: resourcev1.DeviceTaintEffectNoSchedule},
			{Key: key, Value: "memoryErrors", Effect: resourcev1.DeviceTaintEffectNoSchedule},
		}, HealthMemoryErrors},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := device("d-0", "40Gi", "GPU-0")
			d.Taints = tt.taints
			if got := deviceHealth(&d); got != tt.want {
				t.Errorf("deviceHealth = %q, want %q", got, tt.want)
			}
		})
	}
}

// One tainted partition takes its whole card out of the pool: every device of
// the card stops counting as free and is counted unhealthy instead, the sizes
// stay offered (Total), and the other card is untouched.
func TestBuildUnhealthyCardLeavesThePool(t *testing.T) {
	t.Parallel()
	sl := simCards(2, 4)
	taintDevice(t, sl, "gpu-0-partition-1", driver+"/unhealthy", "memoryErrors", resourcev1.DeviceTaintEffectNoSchedule)
	p := build(t, simClass(), sl, nil)
	if got, want := sizes(p), "20Gi:4/8 80Gi:1/2"; got != want {
		t.Errorf("sizes = %q, want %q", got, want)
	}
	for _, s := range p.Sizes {
		want := map[string]int{"20Gi": 4, "80Gi": 1}[s.Memory.String()]
		if s.Unhealthy != want {
			t.Errorf("size %s Unhealthy = %d, want %d", s.Memory.String(), s.Unhealthy, want)
		}
	}
	c0, c1 := card(t, p, node+"/gpu-0-counters"), card(t, p, node+"/gpu-1-counters")
	if c0.Health != HealthMemoryErrors || c1.Health != HealthOK {
		t.Errorf("card health = %q, %q; want MemoryErrors, healthy", c0.Health, c1.Health)
	}
	for _, d := range c0.Members {
		if d.Free || d.Health != HealthMemoryErrors {
			t.Errorf("device %s Free=%v Health=%q, want not free, MemoryErrors", d.Name, d.Free, d.Health)
		}
	}
	if c0.FreeFor(q("20Gi")) != 0 || c1.FreeFor(q("20Gi")) != 4 {
		t.Errorf("FreeFor 20Gi = %d, %d; want 0, 4", c0.FreeFor(q("20Gi")), c1.FreeFor(q("20Gi")))
	}
	// The memory figures describe the card; none of it is said to be split.
	if m, _ := c0.Memory(); m.Free.Cmp(q("80Gi")) != 0 || m.Fragmented {
		t.Errorf("unhealthy card memory = %+v, want 80Gi free, not split", m)
	}
	if got := p.Unhealthy(); len(got) != 1 || got[0].ID != c0.ID {
		t.Errorf("Unhealthy() = %v, want card 0", cardIDsOf(got))
	}
	if !p.Offers(q("80Gi")) {
		t.Error("the pool no longer offers 80Gi")
	}
}

// A device in use on an unhealthy card stays in use: it is not counted
// unhealthy (total - free - held - unhealthy are in use).
func TestBuildUnhealthyCardInUse(t *testing.T) {
	t.Parallel()
	sl := simCards(1, 2)
	taintDevice(t, sl, "gpu-0-partition-0", driver+"/unhealthy", "offBus", resourcev1.DeviceTaintEffectNoSchedule)
	p := build(t, simClass(), sl, allocated("gpu-0-partition-0"))
	var got []int
	for _, s := range p.Sizes {
		got = append(got, s.Free, s.Unhealthy)
	}
	// 40Gi: partition 1 would be free, so it is unhealthy; 80Gi: the full
	// device does not fit beside the allocated partition, so it is neither.
	if want := []int{0, 1, 0, 0}; !slices.Equal(got, want) {
		t.Errorf("free/unhealthy per size = %v, want %v", got, want)
	}
	if c := p.Cards[0]; c.Health != HealthOffBus {
		t.Errorf("card health = %q, want OffBus", c.Health)
	}
}

// Static MIG: the driver may taint one slice while its siblings stay
// untainted; the whole card is unhealthy.
func TestBuildStaticSiblingsOfATaintedSlice(t *testing.T) {
	t.Parallel()
	sl := staticCards()
	taintDevice(t, sl, "gpu-0-mig-2", driver+"/unhealthy", "memoryErrors", resourcev1.DeviceTaintEffectNoExecute)
	p := buildStatic(t, sl, nil, opts)
	c := card(t, p, "GPU-0")
	if c.Health != HealthMemoryErrors || c.FreeFor(q("20Gi")) != 0 {
		t.Errorf("card GPU-0 Health=%q FreeFor(20Gi)=%d, want MemoryErrors, 0", c.Health, c.FreeFor(q("20Gi")))
	}
	if other := card(t, p, "GPU-1"); other.Health != HealthOK || other.FreeFor(q("20Gi")) != 4 {
		t.Errorf("card GPU-1 Health=%q FreeFor(20Gi)=%d, want healthy, 4", other.Health, other.FreeFor(q("20Gi")))
	}
	if got, want := sizes(p), "20Gi:4/6 40Gi:0/1"; got != want {
		t.Errorf("sizes = %q, want %q", got, want)
	}
}

// Once the driver drops the taint the card is free again.
func TestBuildRecoveredCard(t *testing.T) {
	t.Parallel()
	p := build(t, simClass(), simCards(1, 2), nil)
	if c := p.Cards[0]; c.Health != HealthOK || sizes(p) != "40Gi:2/2 80Gi:1/1" {
		t.Errorf("card health %q sizes %q, want healthy and all free", c.Health, sizes(p))
	}
}

func TestCardHealth(t *testing.T) {
	t.Parallel()
	tainted := simCards(2, 2)
	taintDevice(t, tainted, "gpu-1-partition-0", driver+"/unhealthy", "memoryErrors", resourcev1.DeviceTaintEffectNoSchedule)
	incomplete := simCards(1, 2)[1:]
	static := staticCards()
	taintDevice(t, static, "gpu-1-mig-3", driver+"/unhealthy", "offBus", resourcev1.DeviceTaintEffectNoSchedule)

	tests := []struct {
		name      string
		slices    []resourcev1.ResourceSlice
		device    string
		want      Health
		wantKnown bool
	}{
		{"healthy card", simCards(2, 2), "gpu-0-partition-0", HealthOK, true},
		{"a sibling of the device is tainted", tainted, "gpu-1-full", HealthMemoryErrors, true},
		{"another card is tainted", tainted, "gpu-0-partition-1", HealthOK, true},
		{"the device is no longer published", simCards(1, 2), "gpu-1-partition-0", HealthGone, true},
		{"the resource pool is being published", incomplete, "gpu-0-partition-0", HealthOK, false},
		{"no slice of the resource pool", nil, "gpu-0-partition-0", HealthOK, false},
		{"static MIG: a slice of the same card is tainted", static, "gpu-1-mig-0", HealthOffBus, true},
		{"static MIG: another card", static, "gpu-0-mig-0", HealthOK, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, known := CardHealth(tt.slices, driver, node, tt.device, opts)
			if got != tt.want || known != tt.wantKnown {
				t.Errorf("CardHealth = %q, %v; want %q, %v", got, known, tt.want, tt.wantKnown)
			}
		})
	}
}

func cardIDsOf(cards []Card) []string {
	var ids []string
	for _, c := range cards {
		ids = append(ids, c.ID)
	}
	return ids
}
