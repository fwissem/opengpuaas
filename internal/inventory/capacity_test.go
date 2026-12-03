package inventory

import (
	"context"
	"slices"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/utils/ptr"
)

// TestPoolPacksDynamic: a pool the driver publishes with counters packs (the
// choice of a card changes what stays free), and so does a Pool not built by
// Build, which keeps today's behaviour (decision 26).
func TestPoolPacksDynamic(t *testing.T) {
	t.Parallel()
	p, err := Build(context.Background(), simClass(), driver, simCards(2, 4), allocated("gpu-0-partition-0"), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Packs() {
		t.Error("built pool with counters: Packs() = false, want true")
	}
	if !(&Pool{}).Packs() {
		t.Error("a Pool not built by Build: Packs() = false, want true")
	}
}

// Static MIG fixtures (decision 26). The NVIDIA driver publishes a pre-cut MIG
// device with type "mig", its card's UUID in parentUUID and its own UUID in
// uuid; a card not in MIG mode is one device of type "gpu" (step 9). The
// simulated driver's static mode gives a MIG device its card's UUID in uuid.

// mig is a pre-cut MIG device of the card parent whose uuid attribute is
// uuid: the device's own (NVIDIA) or the card's (simulated driver).
func mig(name, memory, parent, uuid string) resourcev1.Device {
	d := device(name, memory, uuid)
	d.Attributes["type"] = resourcev1.DeviceAttribute{StringValue: ptr.To("mig")}
	d.Attributes["parentUUID"] = resourcev1.DeviceAttribute{StringValue: ptr.To(parent)}
	return d
}

// nvidiaMIG is a MIG device as the NVIDIA driver publishes it: its own uuid.
func nvidiaMIG(name, memory, parent string) resourcev1.Device {
	return mig(name, memory, parent, "MIG-"+name)
}

// wholeGPU is a card not in MIG mode: one device of type "gpu".
func wholeGPU(name, memory, uuid string) resourcev1.Device {
	d := device(name, memory, uuid)
	d.Attributes["type"] = resourcev1.DeviceAttribute{StringValue: ptr.To("gpu")}
	return d
}

// staticSlice is one slice of the node's resource pool with the devices.
func staticSlice(devs ...resourcev1.Device) []resourcev1.ResourceSlice {
	s := devicesSlice("static", devs...)
	s.Spec.AllNodes, s.Spec.NodeName = nil, ptr.To(node)
	return []resourcev1.ResourceSlice{s}
}

// staticCards are two MIG cards: GPU-0 cut 20Gi, 20Gi, 40Gi and GPU-1 cut
// 4 x 20Gi, as NVIDIA publishes them.
func staticCards() []resourcev1.ResourceSlice {
	return staticSlice(
		nvidiaMIG("gpu-0-mig-0", "20Gi", "GPU-0"), nvidiaMIG("gpu-0-mig-1", "20Gi", "GPU-0"), nvidiaMIG("gpu-0-mig-2", "40Gi", "GPU-0"),
		nvidiaMIG("gpu-1-mig-0", "20Gi", "GPU-1"), nvidiaMIG("gpu-1-mig-1", "20Gi", "GPU-1"),
		nvidiaMIG("gpu-1-mig-2", "20Gi", "GPU-1"), nvidiaMIG("gpu-1-mig-3", "20Gi", "GPU-1"))
}

func buildStatic(t *testing.T, sl []resourcev1.ResourceSlice, claims []resourcev1.ResourceClaim, o Options) *Pool {
	t.Helper()
	p, err := Build(context.Background(), simClass(), driver, sl, claims, o)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return p
}

// card returns the pool's card of that ID.
func card(t *testing.T, p *Pool, id string) *Card {
	t.Helper()
	for i := range p.Cards {
		if p.Cards[i].ID == id {
			return &p.Cards[i]
		}
	}
	t.Fatalf("no card %s among %v", id, cardIDs(p))
	return nil
}

func cardIDs(p *Pool) []string {
	var ids []string
	for _, c := range p.Cards {
		ids = append(ids, c.ID)
	}
	return ids
}

// TestDetect: the mode comes from what the driver publishes (Rule 2), over all
// its newest slices, not only the devices a class selects.
func TestDetect(t *testing.T) {
	t.Parallel()
	counterOnly := simCards(1, 2)[:1] // the slice of SharedCounters alone
	withCounters := append(staticCards(), counterOnly...)
	for i := range withCounters {
		withCounters[i].Spec.Pool.ResourceSliceCount = 2
	}
	incomplete := staticCards()
	incomplete[0].Spec.Pool.ResourceSliceCount = 2
	// A whole GPU in another resource pool of the driver whose card
	// attribute, an integer, is a MIG card's parent: the static layout would
	// put it on that MIG card.
	intCard := wholeGPU("gpu-7", "80Gi", "")
	intCard.Attributes["uuid"] = resourcev1.DeviceAttribute{IntValue: ptr.To(int64(7))}
	elsewhere := staticSlice(intCard)
	elsewhere[0].Name, elsewhere[0].Spec.Pool.Name = "elsewhere", "node-b"
	for _, tt := range []struct {
		name    string
		slices  []resourcev1.ResourceSlice
		opts    Options
		want    Mode
		wantErr bool
	}{
		{name: "devices consuming counters", slices: simCards(2, 4), want: ModeDynamic},
		{name: "plain mig devices", slices: staticCards(), want: ModeStatic},
		{name: "whole gpus only", slices: staticSlice(wholeGPU("gpu-0", "80Gi", "GPU-0"), wholeGPU("gpu-1", "80Gi", "GPU-1")), want: ModeNone},
		{name: "devices without a type attribute", slices: staticSlice(device("d-0", "40Gi", "GPU-0")), want: ModeNone},
		{name: "no slices", want: ModeNone},
		{name: "a whole gpu beside another card's mig devices",
			slices: staticSlice(wholeGPU("gpu-9", "80Gi", "GPU-9"), nvidiaMIG("gpu-0-mig-0", "40Gi", "GPU-0")), want: ModeStatic},
		{name: "mig devices and a counter set", slices: withCounters, want: ModeMixed},
		{name: "a whole gpu beside its own mig devices",
			slices: staticSlice(wholeGPU("gpu-0", "80Gi", "GPU-0"), nvidiaMIG("gpu-0-mig-0", "40Gi", "GPU-0")), want: ModeMixed},
		{name: "a resource pool still being published", slices: incomplete, want: ModeUnknown, wantErr: true},
		{name: "a whole gpu elsewhere whose card attribute is a mig card's parent",
			slices: append(staticSlice(nvidiaMIG("gpu-0-mig-0", "40Gi", "7")), elsewhere...), opts: opts, want: ModeMixed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := Detect(tt.slices, driver, tt.opts)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("Detect() = %q, %v; want %q, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
	// Another driver's counters do not make this one dynamic.
	other := simCards(1, 2)
	for i := range other {
		other[i].Spec.Driver = "gpu-b.example.com"
	}
	if got, err := Detect(append(staticCards(), other...), driver, Options{}); got != ModeStatic || err != nil {
		t.Errorf("another driver's counters: Detect() = %q, %v; want Static", got, err)
	}
	// The attribute names are settings: a driver naming them otherwise.
	renamed := staticCards()
	for i := range renamed[0].Spec.Devices {
		a := renamed[0].Spec.Devices[i].Attributes
		a["kind"], a["parent"] = a["type"], a["parentUUID"]
		delete(a, "type")
		delete(a, "parentUUID")
	}
	if got, _ := Detect(renamed, driver, Options{}); got != ModeNone {
		t.Errorf("type attribute renamed, default options: Detect() = %q, want None", got)
	}
	if got, _ := Detect(renamed, driver, Options{TypeAttribute: "kind", ParentAttribute: "parent"}); got != ModeStatic {
		t.Errorf("type attribute renamed, options naming it: Detect() = %q, want Static", got)
	}
}

// TestBuildStaticSizesAreCutSlices: on static MIG the offered sizes are the
// sizes of the cut slices, nothing else (no full-card size), and the pool's
// mode is Static.
func TestBuildStaticSizesAreCutSlices(t *testing.T) {
	t.Parallel()
	p := buildStatic(t, staticCards(), nil, opts)
	if got, want := sizes(p), "20Gi:6/6 40Gi:1/1"; got != want {
		t.Errorf("sizes = %q, want %q", got, want)
	}
	if p.Mode != ModeStatic {
		t.Errorf("Mode = %q, want Static", p.Mode)
	}
	if p.Offers(q("80Gi")) {
		t.Error("the pool offers 80Gi: no slice of 80Gi is cut")
	}
	if d := buildStatic(t, simCards(1, 2), nil, opts); d.Mode != ModeDynamic {
		t.Errorf("counters: Mode = %q, want Dynamic", d.Mode)
	}
}

// TestStaticFreeIsNotAllocated: a static slice is free when no claim holds
// it; a slice held takes nothing else from its card.
func TestStaticFreeIsNotAllocated(t *testing.T) {
	t.Parallel()
	p := buildStatic(t, staticCards(), allocated("gpu-0-mig-2", "gpu-1-mig-0"), opts)
	if got, want := sizes(p), "20Gi:5/6 40Gi:0/1"; got != want {
		t.Errorf("sizes = %q, want %q", got, want)
	}
	if got := card(t, p, "GPU-0").FreeFor(q("20Gi")); got != 2 {
		t.Errorf("card GPU-0 free 20Gi = %d, want 2: its 40Gi slice in use takes nothing from them", got)
	}
	p = buildStatic(t, staticCards(), allocated("gpu-0-mig-0", "gpu-0-mig-1", "gpu-1-mig-0", "gpu-1-mig-1", "gpu-1-mig-2", "gpu-1-mig-3"), opts)
	if got := p.FreeFor(q("20Gi")); got != 0 {
		t.Errorf("every 20Gi slice held: FreeFor(20Gi) = %d, want 0", got)
	}
	if got := p.FreeFor(q("40Gi")); got != 1 {
		t.Errorf("every 20Gi slice held: FreeFor(40Gi) = %d, want 1", got)
	}
}

// TestStaticWholeByTypeOnly (the #89 findings): on static MIG a card is
// whole by its type "gpu" device only, never by its number of devices, and
// MIG devices are grouped by their parent, never by the card attribute.
func TestStaticWholeByTypeOnly(t *testing.T) {
	t.Parallel()
	sl := staticSlice(
		nvidiaMIG("gpu-0-mig-0", "40Gi", "GPU-0"), nvidiaMIG("gpu-0-mig-1", "40Gi", "GPU-0"),
		nvidiaMIG("gpu-1-mig-0", "80Gi", "GPU-1"),
		wholeGPU("gpu-2", "80Gi", "GPU-2"))
	t.Run("a card not in mig mode is whole", func(t *testing.T) {
		t.Parallel()
		p := buildStatic(t, sl, nil, opts)
		if c := card(t, p, "GPU-2"); !c.Whole() || c.FullSize.Cmp(q("80Gi")) != 0 {
			t.Errorf("card GPU-2: Whole() = %v, FullSize %s; want true, 80Gi", c.Whole(), c.FullSize.String())
		}
		if best, most := p.WholeCards(); best != 1 || most != 1 {
			t.Errorf("WholeCards() = %d, %d; want 1, 1: only the card not in MIG mode", best, most)
		}
	})
	t.Run("a mig card is not whole", func(t *testing.T) {
		t.Parallel()
		if c := card(t, buildStatic(t, sl, nil, opts), "GPU-0"); c.Whole() {
			t.Error("card GPU-0 of two slices: Whole() = true, want false")
		}
	})
	t.Run("a mig card cut as one slice is not whole", func(t *testing.T) {
		t.Parallel()
		p := buildStatic(t, sl, nil, opts)
		if c := card(t, p, "GPU-1"); c.Whole() || len(c.Members) != 1 {
			t.Errorf("card GPU-1 of one slice: Whole() = %v with %d members, want false with 1", c.Whole(), len(c.Members))
		}
		if _, ok := p.WholeCardMemory(); ok {
			t.Error("WholeCardMemory known while a MIG card cannot be taken whole")
		}
		one := buildStatic(t, staticSlice(nvidiaMIG("gpu-1-mig-0", "80Gi", "GPU-1")), nil, opts)
		if best, most := one.WholeCards(); best != 0 || most != 0 || one.Cards[0].Whole() {
			t.Errorf("a pool of one one-slice MIG card: WholeCards() = %d, %d, Whole %v; want 0, 0, false", best, most, one.Cards[0].Whole())
		}
	})
	t.Run("uuid as card attribute still groups mig devices by parent", func(t *testing.T) {
		t.Parallel()
		p := buildStatic(t, sl, nil, Options{ProductAttribute: "model", CardAttribute: "uuid"})
		if got, want := cardIDs(p), []string{"GPU-0", "GPU-1", "GPU-2"}; !slices.Equal(got, want) {
			t.Errorf("cards = %v, want %v", got, want)
		}
		if c := card(t, p, "GPU-0"); len(c.Members) != 2 {
			t.Errorf("card GPU-0 has %d members, want 2", len(c.Members))
		}
	})
	t.Run("a mig device without a parent is its own card, not whole", func(t *testing.T) {
		t.Parallel()
		orphan := nvidiaMIG("orphan", "40Gi", "")
		delete(orphan.Attributes, "parentUUID")
		p := buildStatic(t, staticSlice(orphan, nvidiaMIG("gpu-0-mig-0", "40Gi", "GPU-0")), nil, opts)
		if c := card(t, p, node+"/device/orphan"); c.Whole() {
			t.Error("a MIG device without a parent: Whole() = true, want false")
		}
	})
}

// TestStaticCardMemoryIsSumOfSlices (O1): a MIG card counts the memory of its
// slices, for the title and status.cardMemory only; fit never reads it.
func TestStaticCardMemoryIsSumOfSlices(t *testing.T) {
	t.Parallel()
	p := buildStatic(t, staticCards(), allocated("gpu-0-mig-0"), opts)
	for _, id := range []string{"GPU-0", "GPU-1"} {
		c := card(t, p, id)
		m, ok := c.Memory()
		if c.FullSize.Cmp(q("80Gi")) != 0 || !ok || m.Total.Cmp(q("80Gi")) != 0 {
			t.Errorf("card %s: FullSize %s, Memory() total %s (ok %v); want 80Gi, the sum of its slices", id, c.FullSize.String(), m.Total.String(), ok)
		}
	}
	if m, ok := p.CardMemory(); !ok || m.Cmp(q("80Gi")) != 0 {
		t.Errorf("CardMemory() = %s, %v; want 80Gi", m.String(), ok)
	}
	if m, _ := card(t, p, "GPU-0").Memory(); m.Free.Cmp(q("60Gi")) != 0 {
		t.Errorf("card GPU-0 free memory = %s, want 60Gi: the free slices", m.Free.String())
	}
}

// TestStaticNoFragmentation: a fixed layout is not fragmented, even when its
// free memory is more than its largest free slice.
func TestStaticNoFragmentation(t *testing.T) {
	t.Parallel()
	p := buildStatic(t, staticCards(), allocated("gpu-0-mig-0", "gpu-1-mig-0"), opts)
	for _, c := range p.Cards {
		if m, ok := c.Memory(); !ok || m.Fragmented {
			t.Errorf("card %s: Memory() fragmented %v (ok %v), want not fragmented", c.ID, m.Fragmented, ok)
		}
	}
}

// TestStaticPoolDoesNotPack: the card a static slice takes leaves the others
// as they are, so packing and the position preference do not apply.
func TestStaticPoolDoesNotPack(t *testing.T) {
	t.Parallel()
	if p := buildStatic(t, staticCards(), nil, opts); p.Packs() {
		t.Error("static pool: Packs() = true, want false")
	}
	if p := buildStatic(t, staticSlice(wholeGPU("gpu-0", "80Gi", "GPU-0")), nil, opts); !p.Packs() {
		t.Error("whole GPUs only (None, today's layout): Packs() = false, want true")
	}
}

// TestStaticMarkingIgnoredOnMIGCard (O6): the whole-card-only marking does
// nothing on a MIG card, which cannot be taken whole: nothing is held back
// and the card is not reserved. On a card not in MIG mode it applies.
func TestStaticMarkingIgnoredOnMIGCard(t *testing.T) {
	t.Parallel()
	sl := staticSlice(
		mig("gpu-0-partition-0", "40Gi", "GPU-0", "GPU-0"), mig("gpu-0-partition-1", "40Gi", "GPU-0", "GPU-0"),
		wholeGPU("gpu-1", "80Gi", "GPU-1"))
	marked := opts
	marked.FullCardOnly = map[string]bool{"GPU-0": true, "GPU-1": true}
	p := buildStatic(t, sl, nil, marked)
	c0, c1 := card(t, p, "GPU-0"), card(t, p, "GPU-1")
	if c0.Attribute != "GPU-0" {
		t.Fatalf("card GPU-0 attribute = %q, want GPU-0 (the simulated driver's uuid is the card's)", c0.Attribute)
	}
	if c0.FullCardOnly || c0.FreeFor(q("40Gi")) != 2 {
		t.Errorf("marked MIG card: reserved %v, free 40Gi %d; want not reserved, 2 free", c0.FullCardOnly, c0.FreeFor(q("40Gi")))
	}
	if got, want := sizes(p), "40Gi:2/2 80Gi:1/1"; got != want {
		t.Errorf("sizes = %q, want %q: nothing held back", got, want)
	}
	if s, _ := p.Size(q("40Gi")); s.Held != 0 || s.HeldCards != 0 {
		t.Errorf("40Gi held = %d on %d cards, want none", s.Held, s.HeldCards)
	}
	if !c1.FullCardOnly {
		t.Error("marked card not in MIG mode: not reserved, want reserved")
	}
}

// TestParseSetting: the MIG setting read from the policy parameters is
// Static unless it is Dynamic with the acknowledgment "true"; any other
// value is Static with an error to log (fail safe: a Static setting on a
// dynamic driver only closes its pools to new reservations).
func TestParseSetting(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		mode, ack string
		want      Mode
		wantErr   bool
	}{
		{"absent", "", "", ModeStatic, false},
		{"static", "Static", "", ModeStatic, false},
		{"static acknowledged", "Static", "true", ModeStatic, false},
		{"dynamic acknowledged", "Dynamic", "true", ModeDynamic, false},
		{"dynamic without the acknowledgment", "Dynamic", "", ModeStatic, true},
		{"dynamic acknowledged false", "Dynamic", "false", ModeStatic, true},
		{"dynamic acknowledged True", "Dynamic", "True", ModeStatic, true},
		{"lower-case dynamic", "dynamic", "true", ModeStatic, true},
		{"mixed is no setting", "Mixed", "true", ModeStatic, true},
		{"none is no setting", "None", "", ModeStatic, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseSetting(tt.mode, tt.ack)
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("ParseSetting(%q, %q) = %q, %v; want %q, error %v", tt.mode, tt.ack, got, err, tt.want, tt.wantErr)
			}
		})
	}
}
