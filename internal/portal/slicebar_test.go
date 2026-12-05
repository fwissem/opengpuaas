package portal

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

// nb is the no-break space between a size and its unit ("20 GB").
const nb = nbsp

// TestSliceBarStylesheet: every class the builder gives a segment is drawn
// by portal.css, the widths as flex weights in eighths (no inline style:
// the CSP forbids it).
func TestSliceBarStylesheet(t *testing.T) {
	t.Parallel()
	css, err := fs.ReadFile(ui.Static(), "portal.css")
	if err != nil {
		t.Fatal(err)
	}
	// The trays round the bar of a card in maintenance or unhealthy; the
	// team colours, another team's slice and the idle state are classes too.
	for _, sel := range []string{".slicebar", ".seg", ".seg-" + segUsed, ".seg-" + segFree, ".seg-" + segHeld, ".seg-" + segGone, ".seg-" + segUnhealthy,
		".card-maintenance .slicebar", ".card-unhealthy .slicebar", "." + segOtherClass,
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

// teamHeld names device s-0 on node-a as a page does for an idle holder of
// team-c.
func teamHeld(pool, device string) (string, string) {
	if pool == "node-a" && device == "s-0" {
		return "team-c, idle 2 d", "team-1 seg-idle"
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

// TestSliceBar (design section 2 and 5, decision 37): the segments of a card
// by the mode of its pool, their words (the size in GB, then the state) and
// their width in eighths of the card.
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
			held: heldWords(map[string]string{"s-0": "team-a"}),
			want: []barSegment{
				{Size: "20" + nb + "GB", Text: ", team-a", State: segUsed, Units: 2},
				{Size: "20" + nb + "GB", Text: ", in use", State: segUsed, Units: 2},
				{Size: "40" + nb + "GB", Text: " free", State: segFree, Units: 4},
			},
		},
		{
			name: "static: a free device its holder still names is in use",
			card: &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{member("s-0", "40Gi", true), member("s-1", "40Gi", true)}},
			mode: inventory.ModeStatic,
			held: heldWords(map[string]string{"s-1": "in use"}),
			want: []barSegment{
				{Size: "40" + nb + "GB", Text: " free", State: segFree, Units: 4},
				{Size: "40" + nb + "GB", Text: ", in use", State: segUsed, Units: 4},
			},
		},
		{
			name: "whole cards: one segment of the whole card",
			card: &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{member("gpu-0", "80Gi", false)}},
			mode: inventory.ModeNone,
			held: heldWords(map[string]string{"gpu-0": "in use"}),
			want: []barSegment{{Size: "80" + nb + "GB", Text: ", in use", State: segUsed, Units: 8}},
		},
		{
			name: "whole-card only: a free device short of the full size is held",
			card: &inventory.Card{FullSize: qty("80Gi"), FullCardOnly: true, Members: []inventory.Device{
				member("s-0", "20Gi", false), member("s-1", "20Gi", true), member("s-2", "40Gi", true)}},
			mode: inventory.ModeStatic,
			held: none,
			want: []barSegment{
				{Size: "20" + nb + "GB", Text: ", in use", State: segUsed, Units: 2},
				{Size: "20" + nb + "GB", Text: ", held for a whole card", State: segHeld, Units: 2},
				{Size: "40" + nb + "GB", Text: ", held for a whole card", State: segHeld, Units: 4},
			},
		},
		{
			name: "whole-card only: the free whole card stays free",
			card: &inventory.Card{FullSize: qty("80Gi"), FullCardOnly: true, Members: []inventory.Device{member("gpu-0", "80Gi", true)}},
			mode: inventory.ModeNone,
			held: none,
			want: []barSegment{{Size: "80" + nb + "GB", Text: " free", State: segFree, Units: 8}},
		},
		{
			name: "no card total: equal segments",
			card: &inventory.Card{Members: []inventory.Device{member("s-0", "20Gi", false), member("s-1", "40Gi", true)}},
			mode: inventory.ModeStatic,
			held: none,
			want: []barSegment{
				{Size: "20" + nb + "GB", Text: ", in use", State: segUsed, Units: 1},
				{Size: "40" + nb + "GB", Text: " free", State: segFree, Units: 1},
			},
		},
		{
			name: "units clamp to 1 and 8",
			card: &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{member("tiny", "1Gi", true), member("huge", "160Gi", true)}},
			mode: inventory.ModeStatic,
			held: none,
			want: []barSegment{
				{Size: "1" + nb + "GB", Text: " free", State: segFree, Units: 1},
				{Size: "160" + nb + "GB", Text: " free", State: segFree, Units: 8},
			},
		},
		{
			name: "dynamic: the allocated devices and one free segment, split",
			card: dynamicCard("40Gi", dynamicMembers, inventory.Size{Memory: qty("20Gi"), Total: 4, Free: 2}, inventory.Size{Memory: qty("80Gi"), Total: 1}),
			mode: inventory.ModeDynamic,
			held: heldWords(map[string]string{"part-0": "in use", "part-1": "team-b"}),
			want: []barSegment{
				{Size: "20" + nb + "GB", Text: ", in use", State: segUsed, Units: 2},
				{Size: "20" + nb + "GB", Text: ", team-b", State: segUsed, Units: 2},
				{Size: "40" + nb + "GB", Text: " free, largest slice 20" + nb + "GB, split", State: segFree, Units: 4},
			},
		},
		{
			name: "dynamic: free memory a device takes whole is not split",
			card: dynamicCard("40Gi", []inventory.Device{member("part-0", "40Gi", false), member("part-1", "40Gi", true)},
				inventory.Size{Memory: qty("40Gi"), Total: 2, Free: 1}),
			mode: inventory.ModeDynamic,
			held: heldWords(map[string]string{"part-0": "in use"}),
			want: []barSegment{
				{Size: "40" + nb + "GB", Text: ", in use", State: segUsed, Units: 4},
				{Size: "40" + nb + "GB", Text: " free, largest slice 40" + nb + "GB", State: segFree, Units: 4},
			},
		},
		{
			name: "dynamic: no free memory, no free segment",
			card: dynamicCard("0", []inventory.Device{member("full", "80Gi", false)}, inventory.Size{Memory: qty("80Gi"), Total: 1}),
			mode: inventory.ModeDynamic,
			held: heldWords(map[string]string{"full": "in use"}),
			want: []barSegment{{Size: "80" + nb + "GB", Text: ", in use", State: segUsed, Units: 8}},
		},
		{
			name: "dynamic: no memory figure, no free segment",
			card: &inventory.Card{Members: []inventory.Device{member("part-0", "20Gi", false), member("part-1", "20Gi", true)}},
			mode: inventory.ModeDynamic,
			held: heldWords(map[string]string{"part-0": "in use"}),
			want: []barSegment{{Size: "20" + nb + "GB", Text: ", in use", State: segUsed, Units: 1}},
		},
		{
			name: "no held func: no words, states from the devices",
			card: &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{member("s-0", "40Gi", false), member("s-1", "40Gi", true)}},
			mode: inventory.ModeStatic,
			want: []barSegment{
				{Size: "40" + nb + "GB", Text: ", in use", State: segUsed, Units: 4},
				{Size: "40" + nb + "GB", Text: " free", State: segFree, Units: 4},
			},
		},
		{
			name: "static, unhealthy card: every segment unhealthy, the reason in the words",
			card: &inventory.Card{FullSize: qty("80Gi"), Health: inventory.HealthMemoryErrors, Members: []inventory.Device{
				member("s-0", "40Gi", false), member("s-1", "40Gi", false)}},
			mode: inventory.ModeStatic,
			held: heldWords(map[string]string{"s-0": "in use"}),
			want: []barSegment{
				{Size: "40" + nb + "GB", Text: ", in use; card unhealthy: memory errors", State: segUnhealthy, Units: 4},
				{Size: "40" + nb + "GB", Text: ", unhealthy: memory errors", State: segUnhealthy, Units: 4},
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
			held: heldWords(map[string]string{"part-0": "team-b"}),
			want: []barSegment{
				{Size: "20" + nb + "GB", Text: ", team-b; card unhealthy: off the bus", State: segUnhealthy, Units: 2},
				{Size: "60" + nb + "GB", Text: ", unhealthy: off the bus", State: segUnhealthy, Units: 6},
			},
		},
		{
			name: "static: the holder's classes on its segment (its team colour, idle)",
			card: &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{member("s-0", "40Gi", false), member("s-1", "40Gi", true)}},
			mode: inventory.ModeStatic,
			held: teamHeld,
			want: []barSegment{
				{Size: "40" + nb + "GB", Text: ", team-c, idle 2 d", State: segUsed, Units: 4, Class: "team-1 seg-idle"},
				{Size: "40" + nb + "GB", Text: " free", State: segFree, Units: 4},
			},
		},
		{
			name: "dynamic: the holder's classes on its segment",
			card: dynamicCard("60Gi", []inventory.Device{member("s-0", "20Gi", false)}, inventory.Size{Memory: qty("20Gi"), Total: 4, Free: 3}),
			mode: inventory.ModeDynamic,
			held: teamHeld,
			want: []barSegment{
				{Size: "20" + nb + "GB", Text: ", team-c, idle 2 d", State: segUsed, Units: 2, Class: "team-1 seg-idle"},
				{Size: "60" + nb + "GB", Text: " free, largest slice 20" + nb + "GB, split", State: segFree, Units: 6},
			},
		},
		{
			name: "unhealthy card: the unhealthy look wins over the holder's classes",
			card: &inventory.Card{FullSize: qty("80Gi"), Health: inventory.HealthMemoryErrors, Members: []inventory.Device{member("s-0", "80Gi", false)}},
			mode: inventory.ModeNone,
			held: teamHeld,
			want: []barSegment{{Size: "80" + nb + "GB", Text: ", team-c, idle 2 d; card unhealthy: memory errors", State: segUnhealthy, Units: 8}},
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

// TestNewCardBar: the bar's summary for screen readers (the segments' words
// in GB), the note of a Dynamic MIG card without a memory figure, and no bar
// for a mixed pool.
func TestNewCardBar(t *testing.T) {
	t.Parallel()
	static := &inventory.Card{FullSize: qty("80Gi"), Members: []inventory.Device{
		member("s-0", "20Gi", false), member("s-1", "20Gi", false), member("s-2", "40Gi", true)}}
	held := heldWords(map[string]string{"s-0": "team-a"})
	b := newCardBar(1, static, inventory.ModeStatic, sliceBar(static, inventory.ModeStatic, held))
	if want := "Card 1, 80" + nb + "GB: 20" + nb + "GB, team-a; 20" + nb + "GB, in use; 40" + nb + "GB free"; b == nil || b.Label != want {
		t.Errorf("label = %+v, want %q", b, want)
	}
	if b != nil && b.FreeUnknown {
		t.Error("a static card says its free memory is unknown")
	}

	noTotal := &inventory.Card{Members: []inventory.Device{member("s-9", "20Gi", true)}}
	if b := newCardBar(2, noTotal, inventory.ModeStatic, sliceBar(noTotal, inventory.ModeStatic, held)); b == nil || b.Label != "Card 2: 20"+nb+"GB free" {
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

// TestTeamClass: a team's colour is FNV-1a of its name, mod 8, plus 1: the
// same on every page and after a restart, whatever other teams exist.
func TestTeamClass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ team, class string }{
		{"team-a", "team-7"},
		{"team-b", "team-4"},
		{"team-c", "team-1"},
		{"", ""},
	} {
		if got := teamClass(tc.team); got != tc.class {
			t.Errorf("teamClass(%q) = %q, want %q", tc.team, got, tc.class)
		}
	}
}

// TestHolderWords (decision 37, F6): a held slice is named by its team and
// coloured by it, with the idle state and its age; for a reader who sees
// only his own teams (mine), any other team's slice is "in use", grey, with
// no name and no idleness.
func TestHolderWords(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC)
	res := func(name, device, team string, idleFor time.Duration) v1alpha1.GPUReservation {
		a := assignment(name, "pool-a", "node-a", device, v1alpha1.PhaseReserved)
		a.Status.Team = team
		if idleFor > 0 {
			a.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionTrue, Reason: "NoActivity",
				LastTransitionTime: metav1.NewTime(now.Add(-idleFor))}}
		}
		return a
	}
	list := []v1alpha1.GPUReservation{
		res("one", "s-0", "team-a", 0),
		res("two", "s-1", "team-a", 2*time.Hour),
		res("three", "s-2", "team-c", 50*time.Hour),
		res("four", "s-3", "", 0),
	}
	mine := func(team string) bool { return team == "team-a" }
	for _, tc := range []struct {
		name, device string
		mine         func(string) bool
		words, class string
	}{
		{"admin, a team", "s-0", nil, "team-a", "team-7"},
		{"admin, idle for 2 h", "s-1", nil, "team-a, idle 2 h", "team-7 seg-idle"},
		{"admin, idle for 2 d", "s-2", nil, "team-c, idle 2 d", "team-1 seg-idle"},
		{"admin, no team: the namespace", "s-3", nil, "team-a", ""},
		{"user, his team", "s-1", mine, "team-a, idle 2 h", "team-7 seg-idle"},
		{"user, another team: in use, no name, no idle", "s-2", mine, "in use", segOtherClass},
		{"user, no team: in use", "s-3", mine, "in use", segOtherClass},
		{"nobody holds it", "s-9", nil, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			words, class := holderWords("pool-a", "GPU-0", list, now, tc.mine)("node-a", tc.device)
			if words != tc.words || class != tc.class {
				t.Errorf("%q, class %q; want %q, class %q", words, class, tc.words, tc.class)
			}
		})
	}
	// Another node's device of the same name is not this holder's.
	if words, _ := holderWords("pool-a", "GPU-0", list, now, nil)("node-b", "s-0"); words != "" {
		t.Errorf("another node's device = %q, want none", words)
	}
}
