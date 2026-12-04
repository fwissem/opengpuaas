package inventory

import (
	"context"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
)

// buildMaintenance builds the simulated pool with card GPU-0 in maintenance
// from from, judged for a reservation (or a view) ending at end.
func buildMaintenance(t *testing.T, sl []resourcev1.ResourceSlice, claims []resourcev1.ResourceClaim, from, end time.Time) *Pool {
	t.Helper()
	o := opts
	o.Maintenance = map[string]time.Time{"GPU-0": from, "GPU-404": from}
	o.MaintenanceEnd = end
	p, err := Build(context.Background(), simClass(), driver, sl, claims, o)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return p
}

// A card in maintenance from a date before the end of the reservation being
// placed leaves the pool for it: its free devices are counted in
// Size.Maintenance, the sizes stay offered and the other card is untouched.
// A value that names no card is ignored.
func TestBuildMaintenanceWithdrawsTheCard(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, time.December, 12, 10, 0, 0, 0, time.UTC)
	p := buildMaintenance(t, simCards(2, 4), allocated("gpu-0-partition-0"), from, from.Add(time.Hour))
	if got, want := sizes(p), "20Gi:4/8 80Gi:1/2"; got != want {
		t.Errorf("sizes = %q, want %q", got, want)
	}
	for _, s := range p.Sizes {
		// 20Gi: partitions 1-3 of card 0 would be free; 80Gi: its full
		// device does not fit beside the allocated partition.
		if want := map[string]int{"20Gi": 3, "80Gi": 0}[s.Memory.String()]; s.Maintenance != want || s.Unhealthy != 0 {
			t.Errorf("size %s Maintenance = %d, Unhealthy = %d; want %d, 0", s.Memory.String(), s.Maintenance, s.Unhealthy, want)
		}
	}
	c0, c1 := card(t, p, node+"/gpu-0-counters"), card(t, p, node+"/gpu-1-counters")
	if !c0.Withdrawn || c0.Maintenance == nil || !c0.Maintenance.Equal(from) {
		t.Errorf("card 0 Withdrawn = %v, Maintenance = %v; want true, %v", c0.Withdrawn, c0.Maintenance, from)
	}
	if c1.Withdrawn || c1.Maintenance != nil {
		t.Errorf("card 1 Withdrawn = %v, Maintenance = %v; want untouched", c1.Withdrawn, c1.Maintenance)
	}
	if c0.FreeFor(q("20Gi")) != 0 || c1.FreeFor(q("20Gi")) != 4 {
		t.Errorf("FreeFor 20Gi = %d, %d; want 0, 4", c0.FreeFor(q("20Gi")), c1.FreeFor(q("20Gi")))
	}
	if c0.Health != HealthOK || c0.Members[1].Health != HealthOK {
		t.Error("maintenance is not health: the card stays healthy")
	}
	if best, most := p.WholeCards(); best != 1 || most != 2 {
		t.Errorf("WholeCards = %d, %d; want 1, 2", best, most)
	}
}

// The boundary: a reservation that ends exactly at the date may take the
// card, and so may one ending before it; the card still carries its date.
func TestBuildMaintenanceEndAtTheDateKeepsTheCard(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, time.December, 12, 10, 0, 0, 0, time.UTC)
	for _, end := range []time.Time{from, from.Add(-time.Hour), {}} {
		p := buildMaintenance(t, simCards(1, 2), nil, from, end)
		c := p.Cards[0]
		if c.Withdrawn || c.Maintenance == nil || c.FreeFor(q("40Gi")) != 2 {
			t.Errorf("end %v: Withdrawn = %v, Maintenance = %v, FreeFor 40Gi = %d; want false, the date, 2",
				end, c.Withdrawn, c.Maintenance, c.FreeFor(q("40Gi")))
		}
		if s, _ := p.Size(q("40Gi")); s.Maintenance != 0 {
			t.Errorf("end %v: Size.Maintenance = %d, want 0", end, s.Maintenance)
		}
	}
}

// CardAttribute names the card of a reserved device by the card attribute,
// as Build names it (Card.Attribute): the controller matches it against
// spec.maintenance.
func TestCardAttribute(t *testing.T) {
	t.Parallel()
	incomplete := simCards(1, 2)[1:]
	tests := []struct {
		name      string
		slices    []resourcev1.ResourceSlice
		device    string
		want      string
		wantKnown bool
	}{
		{"a partition", simCards(2, 2), "gpu-1-partition-0", "GPU-1", true},
		{"the full device", simCards(2, 2), "gpu-0-full", "GPU-0", true},
		{"the device is no longer published", simCards(1, 2), "gpu-1-partition-0", "", true},
		{"the resource pool is being published", incomplete, "gpu-0-partition-0", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, known := CardAttribute(tt.slices, driver, node, tt.device, opts)
			if got != tt.want || known != tt.wantKnown {
				t.Errorf("CardAttribute = %q, %v; want %q, %v", got, known, tt.want, tt.wantKnown)
			}
		})
	}
}

// A card both unhealthy and in maintenance is counted unhealthy once, not in
// maintenance: health is the driver's word and wins.
func TestBuildMaintenanceAndUnhealthy(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, time.December, 12, 10, 0, 0, 0, time.UTC)
	sl := simCards(1, 2)
	taintDevice(t, sl, "gpu-0-partition-1", driver+"/unhealthy", "memoryErrors", resourcev1.DeviceTaintEffectNoSchedule)
	p := buildMaintenance(t, sl, nil, from, from.Add(time.Hour))
	for _, s := range p.Sizes {
		want := map[string]int{"40Gi": 2, "80Gi": 1}[s.Memory.String()]
		if s.Free != 0 || s.Maintenance != 0 || s.Unhealthy != want {
			t.Errorf("size %s Free/Maintenance/Unhealthy = %d/%d/%d, want 0/0/%d", s.Memory.String(), s.Free, s.Maintenance, s.Unhealthy, want)
		}
	}
	if c := p.Cards[0]; !c.Withdrawn || c.Health != HealthMemoryErrors {
		t.Errorf("Withdrawn = %v, Health = %q; want true, MemoryErrors", c.Withdrawn, c.Health)
	}
}
