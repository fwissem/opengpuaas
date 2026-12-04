package portal

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

// TestSliceBarStylesheet: every class the builder gives a segment is drawn
// by portal.css, the widths as flex weights in eighths (no inline style:
// the CSP forbids it).
func TestSliceBarStylesheet(t *testing.T) {
	t.Parallel()
	css, err := fs.ReadFile(ui.Static(), "portal.css")
	if err != nil {
		t.Fatal(err)
	}
	// The tbody classes of the Inventory (decision 34) draw a tray round the
	// bar; the admin pages' team colours and idle state are classes too.
	for _, sel := range []string{".slicebar", ".seg", ".seg-" + segUsed, ".seg-" + segFree, ".seg-" + segHeld, ".seg-" + segGone, ".seg-" + segUnhealthy,
		".card-maintenance .slicebar", ".card-unhealthy .slicebar",
		".seg-idle", ".seg.team-1", ".seg.team-2", ".seg.team-3", ".seg.team-4", ".seg.team-5", ".seg.team-6", ".seg.team-7", ".seg.team-8"} {
		if !regexp.MustCompile(regexp.QuoteMeta(sel) + `[ ,{]`).Match(css) {
			t.Errorf("portal.css does not style %s", sel)
		}
	}
	for n := 1; n <= 8; n++ {
		if !regexp.MustCompile(fmt.Sprintf(`\.seg-%d \{ flex: %d 1 0; \}`, n, n)).Match(css) {
			t.Errorf("portal.css lacks .seg-%d { flex: %d 1 0; }", n, n)
		}
	}
}

// member is a device of a hand-built card on resource pool node-a.
func member(name, memory string, free bool) inventory.Device {
	return inventory.Device{Name: name, Pool: "node-a", Memory: qty(memory), Free: free}
}

// heldWords returns words for the devices named in words (by device name, on
// node-a), "" for the others: a held func as the pages pass one.
func heldWords(words map[string]string) heldFunc {
	return func(pool, device string) (string, string) {
		if pool != "node-a" {
			return "", ""
		}
		return words[device], ""
	}
}

// teamHeld names device s-0 on node-a as an admin page does for an idle
// holder of the third team.
func teamHeld(pool, device string) (string, string) {
	if pool == "node-a" && device == "s-0" {
		return "held by team-a/one, idle", "team-3 seg-idle"
	}
	return "", ""
}

// dynamicCard is an 80Gi card under Dynamic MIG with free memory left of
// its counter set, and each size with its free devices.
func dynamicCard(free string, members []inventory.Device, sizes ...inventory.Size) *inventory.Card {
	return &inventory.Card{
		Members:   members,
		Sizes:     sizes,
		Capacity:  map[string]resource.Quantity{inventory.MemoryCapacity: qty("80Gi")},
		Remaining: map[string]resource.Quantity{inventory.MemoryCapacity: qty(free)},
		FullSize:  qty("80Gi"),
	}
}

// TestSliceBar (design section 2 and 5): the segments of a card by the mode
// of its pool, their words and their width in eighths of the card.
func TestSliceBar(t *testing.T) {
	t.Parallel()
	none := func(string, string) (string, string) { return "", "" }
	dynamicMembers := []inventory.Device{
		member("part-0", "20Gi", false), member("part-1", "20Gi", false),
		member("part-2", "20Gi", true), member("part-3", "20Gi", true),
		// Busy only because it overlaps the allocated ones: never a segment.
		member("full", "80Gi", false),
	}
	for _, tc := range []struct {
		name string
		card *inventory.Card
		mode inventory.Mode
		held heldFunc
		want []barSegment
	}{
		{
			name: "static: one segment per device, 40+20+20 of 80Gi is 4+2+2",
			card: &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{
				member("s-0", "20Gi", false), member("s-1", "20Gi", false), member("s-2", "40Gi", true)}},
			mode: inventory.ModeStatic,
			held: heldWords(map[string]string{"s-0": "held by team-a/one"}),
			want: []barSegment{
				{Size: "20Gi", Text: "held by team-a/one", State: segUsed, Units: 2},
				{Size: "20Gi", Text: "in use", State: segUsed, Units: 2},
				{Size: "40Gi", Text: "free", State: segFree, Units: 4},
			},
		},
		{
			name: "static: a free device its holder still names is in use",
			card: &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{member("s-0", "40Gi", true), member("s-1", "40Gi", true)}},
			mode: inventory.ModeStatic,
			held: heldWords(map[string]string{"s-1": "in use"}),
			want: []barSegment{
				{Size: "40Gi", Text: "free", State: segFree, Units: 4},
				{Size: "40Gi", Text: "in use", State: segUsed, Units: 4},
			},
		},
		{
			name: "whole cards: one segment of the whole card",
			card: &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{member("gpu-0", "80Gi", false)}},
			mode: inventory.ModeNone,
			held: heldWords(map[string]string{"gpu-0": "in use"}),
			want: []barSegment{{Size: "80Gi", Text: "in use", State: segUsed, Units: 8}},
		},
		{
			name: "whole-card only: a free device short of the full size is held",
			card: &inventory.Card{FullSize: qty("80Gi"), FullCardOnly: true, Members: []inventory.Device{
				member("s-0", "20Gi", false), member("s-1", "20Gi", true), member("s-2", "40Gi", true)}},
			mode: inventory.ModeStatic,
			held: none,
			want: []barSegment{
				{Size: "20Gi", Text: "in use", State: segUsed, Units: 2},
				{Size: "20Gi", Text: "held for whole card", State: segHeld, Units: 2},
				{Size: "40Gi", Text: "held for whole card", State: segHeld, Units: 4},
			},
		},
		{
			name: "whole-card only: the free whole card stays free",
			card: &inventory.Card{FullSize: qty("80Gi"), FullCardOnly: true, Members: []inventory.Device{member("gpu-0", "80Gi", true)}},
			mode: inventory.ModeNone,
			held: none,
			want: []barSegment{{Size: "80Gi", Text: "free", State: segFree, Units: 8}},
		},
		{
			name: "no card total: equal segments",
			card: &inventory.Card{Members: []inventory.Device{member("s-0", "20Gi", false), member("s-1", "40Gi", true)}},
			mode: inventory.ModeStatic,
			held: none,
			want: []barSegment{
				{Size: "20Gi", Text: "in use", State: segUsed, Units: 1},
				{Size: "40Gi", Text: "free", State: segFree, Units: 1},
			},
		},
		{
			name: "units clamp to 1 and 8",
			card: &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{member("tiny", "1Gi", true), member("huge", "160Gi", true)}},
			mode: inventory.ModeStatic,
			held: none,
			want: []barSegment{
				{Size: "1Gi", Text: "free", State: segFree, Units: 1},
				{Size: "160Gi", Text: "free", State: segFree, Units: 8},
			},
		},
		{
			name: "dynamic: the allocated devices and one free segment, split",
			card: dynamicCard("40Gi", dynamicMembers, inventory.Size{Memory: qty("20Gi"), Total: 4, Free: 2}, inventory.Size{Memory: qty("80Gi"), Total: 1}),
			mode: inventory.ModeDynamic,
			held: heldWords(map[string]string{"part-0": "in use", "part-1": "held by team-a/two"}),
			want: []barSegment{
				{Size: "20Gi", Text: "in use", State: segUsed, Units: 2},
				{Size: "20Gi", Text: "held by team-a/two", State: segUsed, Units: 2},
				{Size: "40Gi", Text: "free, largest slice 20Gi, split", State: segFree, Units: 4},
			},
		},
		{
			name: "dynamic: free memory a device takes whole is not split",
			card: dynamicCard("40Gi", []inventory.Device{member("part-0", "40Gi", false), member("part-1", "40Gi", true)},
				inventory.Size{Memory: qty("40Gi"), Total: 2, Free: 1}),
			mode: inventory.ModeDynamic,
			held: heldWords(map[string]string{"part-0": "in use"}),
			want: []barSegment{
				{Size: "40Gi", Text: "in use", State: segUsed, Units: 4},
				{Size: "40Gi", Text: "free, largest slice 40Gi", State: segFree, Units: 4},
			},
		},
		{
			name: "dynamic: no free memory, no free segment",
			card: dynamicCard("0", []inventory.Device{member("full", "80Gi", false)}, inventory.Size{Memory: qty("80Gi"), Total: 1}),
			mode: inventory.ModeDynamic,
			held: heldWords(map[string]string{"full": "in use"}),
			want: []barSegment{{Size: "80Gi", Text: "in use", State: segUsed, Units: 8}},
		},
		{
			name: "dynamic: no memory figure, no free segment",
			card: &inventory.Card{Members: []inventory.Device{member("part-0", "20Gi", false), member("part-1", "20Gi", true)}},
			mode: inventory.ModeDynamic,
			held: heldWords(map[string]string{"part-0": "in use"}),
			want: []barSegment{{Size: "20Gi", Text: "in use", State: segUsed, Units: 1}},
		},
		{
			name: "no held func: no words, states from the devices",
			card: &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{member("s-0", "40Gi", false), member("s-1", "40Gi", true)}},
			mode: inventory.ModeStatic,
			want: []barSegment{
				{Size: "40Gi", Text: "in use", State: segUsed, Units: 4},
				{Size: "40Gi", Text: "free", State: segFree, Units: 4},
			},
		},
		{
			name: "static, unhealthy card: every segment unhealthy, the reason in the words",
			card: &inventory.Card{FullSize: qty("80Gi"), Health: inventory.HealthMemoryErrors, Members: []inventory.Device{
				member("s-0", "40Gi", false), member("s-1", "40Gi", false)}},
			mode: inventory.ModeStatic,
			held: heldWords(map[string]string{"s-0": "in use"}),
			want: []barSegment{
				{Size: "40Gi", Text: "in use; card unhealthy: memory errors", State: segUnhealthy, Units: 4},
				{Size: "40Gi", Text: "unhealthy: memory errors", State: segUnhealthy, Units: 4},
			},
		},
		{
			name: "dynamic, unhealthy card: the allocated devices and what remains, unhealthy",
			card: func() *inventory.Card {
				c := dynamicCard("60Gi", []inventory.Device{member("part-0", "20Gi", false), member("part-1", "20Gi", false)},
					inventory.Size{Memory: qty("20Gi"), Total: 4})
				c.Health = inventory.HealthOffBus
				return c
			}(),
			mode: inventory.ModeDynamic,
			held: heldWords(map[string]string{"part-0": "held by team-a/two"}),
			want: []barSegment{
				{Size: "20Gi", Text: "held by team-a/two; card unhealthy: off the bus", State: segUnhealthy, Units: 2},
				{Size: "60Gi", Text: "unhealthy: off the bus", State: segUnhealthy, Units: 6},
			},
		},
		{
			name: "static: the holder's classes on its segment (an admin page's team colour)",
			card: &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{member("s-0", "40Gi", false), member("s-1", "40Gi", true)}},
			mode: inventory.ModeStatic,
			held: teamHeld,
			want: []barSegment{
				{Size: "40Gi", Text: "held by team-a/one, idle", State: segUsed, Units: 4, Class: "team-3 seg-idle"},
				{Size: "40Gi", Text: "free", State: segFree, Units: 4},
			},
		},
		{
			name: "dynamic: the holder's classes on its segment",
			card: dynamicCard("60Gi", []inventory.Device{member("s-0", "20Gi", false)}, inventory.Size{Memory: qty("20Gi"), Total: 4, Free: 3}),
			mode: inventory.ModeDynamic,
			held: teamHeld,
			want: []barSegment{
				{Size: "20Gi", Text: "held by team-a/one, idle", State: segUsed, Units: 2, Class: "team-3 seg-idle"},
				{Size: "60Gi", Text: "free, largest slice 20Gi, split", State: segFree, Units: 6},
			},
		},
		{
			name: "unhealthy card: the unhealthy look wins over the holder's classes",
			card: &inventory.Card{FullSize: qty("80Gi"), Health: inventory.HealthMemoryErrors, Members: []inventory.Device{member("s-0", "80Gi", false)}},
			mode: inventory.ModeNone,
			held: teamHeld,
			want: []barSegment{{Size: "80Gi", Text: "held by team-a/one, idle; card unhealthy: memory errors", State: segUnhealthy, Units: 8}},
		},
		{
			name: "mixed: no bar",
			card: &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{member("s-0", "20Gi", false)}},
			mode: inventory.ModeMixed,
			held: none,
		},
		{
			name: "unknown mode: no bar",
			card: &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{member("s-0", "20Gi", false)}},
			mode: inventory.ModeUnknown,
			held: none,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := sliceBar(tc.card, tc.mode, tc.held)
			if !slices.Equal(got, tc.want) {
				t.Errorf("sliceBar =\n%+v\nwant\n%+v", got, tc.want)
			}
		})
	}
}

// TestNewCardBar: the bar's summary for screen readers, the note of a
// Dynamic MIG card without a memory figure, and no bar for a mixed pool.
func TestNewCardBar(t *testing.T) {
	t.Parallel()
	static := &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{
		member("s-0", "20Gi", false), member("s-1", "20Gi", false), member("s-2", "40Gi", true)}}
	held := heldWords(map[string]string{"s-0": "held by team-a/one"})
	b := newCardBar(1, static, inventory.ModeStatic, sliceBar(static, inventory.ModeStatic, held))
	if want := "Card #1, 80Gi: 20Gi held by team-a/one, 20Gi in use, 40Gi free"; b == nil || b.Label != want {
		t.Errorf("label = %+v, want %q", b, want)
	}
	if b != nil && b.FreeUnknown {
		t.Error("a static card says its free memory is unknown")
	}

	noTotal := &inventory.Card{Members: []inventory.Device{member("s-9", "20Gi", true)}}
	if b := newCardBar(2, noTotal, inventory.ModeStatic, sliceBar(noTotal, inventory.ModeStatic, held)); b == nil || b.Label != "Card #2: 20Gi free" {
		t.Errorf("label without a total = %+v", b)
	}

	unknown := &inventory.Card{Members: []inventory.Device{member("part-0", "20Gi", true)}}
	b = newCardBar(3, unknown, inventory.ModeDynamic, sliceBar(unknown, inventory.ModeDynamic, held))
	if b == nil || !b.FreeUnknown || len(b.Segments) != 0 {
		t.Errorf("a Dynamic card without a memory figure = %+v, want only the note", b)
	}

	if b := newCardBar(4, static, inventory.ModeMixed, sliceBar(static, inventory.ModeMixed, held)); b != nil {
		t.Errorf("a mixed pool has a bar: %+v", b)
	}
}

// TestHeldWords: the user Inventory says "in use" and never who; the admin
// pages name the reservation.
func TestHeldWords(t *testing.T) {
	t.Parallel()
	claims := []resourcev1.ResourceClaim{{Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
		Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{
			{Request: "gpu", Driver: driverA, Pool: "node-a", Device: "s-0-0"},
		}},
	}}}}
	inUse := inUseWords(claims)
	if got, class := inUse("node-a", "s-0-0"); got != "in use" || class != "" {
		t.Errorf("Inventory: allocated device = %q, class %q, want %q and no class", got, class, "in use")
	}
	for _, d := range [][2]string{{"node-b", "s-0-0"}, {"node-a", "s-0-1"}} {
		if got, _ := inUse(d[0], d[1]); got != "" {
			t.Errorf("Inventory: %s/%s = %q, want none", d[0], d[1], got)
		}
	}

	one := assignment("one", "pool-a", "node-a", "s-0-0", v1alpha1.PhaseReserved)
	list := []v1alpha1.GPUReservation{one}
	admin := holderWords("pool-a", "GPU-0", list, teamColoursOf(list))
	if got, _ := admin("node-a", "s-0-0"); got != "held by team-a/one" {
		t.Errorf("admin: allocated device = %q, want %q", got, "held by team-a/one")
	}
	if got, _ := admin("node-b", "s-0-0"); got != "" {
		t.Errorf("admin: another node's device of the same name = %q, want none", got)
	}
	// An idle holder says so: the amber block is written as well as coloured.
	one.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionTrue, Reason: "NoActivity"}}
	list = []v1alpha1.GPUReservation{one}
	admin = holderWords("pool-a", "GPU-0", list, teamColoursOf(list))
	if got, _ := admin("node-a", "s-0-0"); got != "held by team-a/one, idle" {
		t.Errorf("admin: idle holder = %q, want %q", got, "held by team-a/one, idle")
	}
}

// TestTeamColours: on the admin pages a held slice carries its team's
// colour, team-N with N the team's place among the sorted teams of the
// reservations read, modulo 8, so two slices of one team match; an idle
// holder adds seg-idle (decision 34). holderWords gives the classes with
// the words, from the reservation itself.
func TestTeamColours(t *testing.T) {
	t.Parallel()
	res := func(name, team string, idle bool) v1alpha1.GPUReservation {
		a := assignment(name, "pool-a", "node-a", "s-"+name, v1alpha1.PhaseReserved)
		a.Status.Team = team
		if idle {
			a.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionTrue, Reason: "NoActivity"}}
		}
		return a
	}
	list := []v1alpha1.GPUReservation{res("b1", "team-b", false), res("a1", "team-a", true), res("b2", "team-b", false),
		res("none", "", false), res("idle-none", "", true)}
	// Nine more teams, team-x0 to team-x8: the eleventh team in sorted
	// order, team-x8, wraps round to team-3.
	for i := range 9 {
		list = append(list, res(fmt.Sprintf("x%d", i), fmt.Sprintf("team-x%d", i), false))
	}
	held := holderWords("pool-a", "GPU-0", list, teamColoursOf(list))
	for _, tc := range []struct{ name, words, class string }{
		{"b1", "held by team-a/b1", "team-2"},
		{"a1", "held by team-a/a1, idle", "team-1 seg-idle"},
		{"b2", "held by team-a/b2", "team-2"},
		{"none", "held by team-a/none", ""},
		{"idle-none", "held by team-a/idle-none, idle", "seg-idle"},
		{"x0", "held by team-a/x0", "team-3"},
		{"x5", "held by team-a/x5", "team-8"},
		{"x6", "held by team-a/x6", "team-1"},
		{"x8", "held by team-a/x8", "team-3"},
	} {
		if words, class := held("node-a", "s-"+tc.name); words != tc.words || class != tc.class {
			t.Errorf("%s: %q, class %q; want %q, class %q", tc.name, words, class, tc.words, tc.class)
		}
	}
}
