package portal

import (
	"cmp"
	"math"
	"strconv"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// barSegment is one segment of a card's slice bar (decision 9, design
// section 5): its size, the words of its state, the state (used, free, held
// or gone: the class seg-<state>) and its width in eighths of the card (the
// class seg-<units>, 1 to 8). The state is always written, never shown by
// colour alone.
type barSegment struct {
	Size, Text, State string
	Units             int
}

// The states of a segment, each the class seg-<state> in portal.css.
const (
	segUsed = "used"
	segFree = "free"
	segHeld = "held"
	segGone = "gone"
	// segUnhealthy: every segment of a card the driver reports unhealthy.
	segUnhealthy = "unhealthy"
)

// cardBar is a card's slice bar as the slicebar partial draws it.
type cardBar struct {
	// Label sums the bar up for screen readers, with the same facts as the
	// segments: "Card #1, 80Gi: 20Gi in use, 60Gi free".
	Label    string
	Segments []barSegment
	// FreeUnknown tells that a Dynamic MIG card has no memory figure, so
	// the bar has no free segment.
	FreeUnknown bool
}

// sliceBar returns the segments of card c in a pool whose driver publishes
// in mode, drawn only from what the driver publishes and what is allocated:
// it decides no fit (Rule 2). held returns the words of a device allocated
// to a reservation the page read, "" for any other: the user Inventory says
// "in use" and never who, the admin pages name the holder. A nil held names
// no device.
//
// Static MIG and whole GPUs: one segment per device of the card, in use
// when allocated; on a card reserved for whole-card use a free device short
// of the full size is held. Dynamic MIG: devices overlap, so a busy device
// is not necessarily allocated; the segments are the allocated devices and
// one free segment of the card's free memory, none without a memory figure.
// Mixed or unknown: no bar (nil).
func sliceBar(c *inventory.Card, mode inventory.Mode, held func(pool, device string) string) []barSegment {
	if c == nil {
		return nil
	}
	if held == nil {
		held = func(string, string) string { return "" }
	}
	total := cardTotal(c)
	if c.Health != inventory.HealthOK {
		return unhealthyBar(c, mode, held, total)
	}
	switch mode {
	case inventory.ModeStatic, inventory.ModeNone:
		segs := make([]barSegment, 0, len(c.Members))
		for _, d := range c.Members {
			s := barSegment{Size: d.Memory.String(), Text: "free", State: segFree, Units: units(d.Memory, total)}
			switch words := held(d.Pool, d.Name); {
			case words != "" || !d.Free:
				s.Text, s.State = cmp.Or(words, "in use"), segUsed
			case c.FullCardOnly && !c.IsFullSize(d.Memory):
				s.Text, s.State = "held for whole card", segHeld
			}
			segs = append(segs, s)
		}
		return segs
	case inventory.ModeDynamic:
		segs := []barSegment{}
		for _, d := range c.Members {
			if words := held(d.Pool, d.Name); words != "" {
				segs = append(segs, barSegment{Size: d.Memory.String(), Text: words, State: segUsed, Units: units(d.Memory, total)})
			}
		}
		if m, ok := c.Memory(); ok && m.Free.Sign() > 0 {
			text := "free"
			if largest := largestFree(c); !largest.IsZero() {
				text += ", largest slice " + largest.String()
			}
			if m.Fragmented {
				text += ", split"
			}
			segs = append(segs, barSegment{Size: m.Free.String(), Text: text, State: segFree, Units: units(m.Free, total)})
		}
		return segs
	}
	return nil
}

// unhealthyBar is sliceBar for a card the driver reports unhealthy: every
// segment is unhealthy, with the reason in its words; a device a reservation
// holds says so first. Static MIG and whole GPUs: one segment per device.
// Dynamic MIG: the held devices and one segment of what remains of the card.
func unhealthyBar(c *inventory.Card, mode inventory.Mode, held func(pool, device string) string, total resource.Quantity) []barSegment {
	why := pools.HealthText(c.Health)
	seg := func(size resource.Quantity, words string) barSegment {
		text := "unhealthy: " + why
		if words != "" {
			text = words + "; card unhealthy: " + why
		}
		return barSegment{Size: size.String(), Text: text, State: segUnhealthy, Units: units(size, total)}
	}
	segs := []barSegment{}
	switch mode {
	case inventory.ModeStatic, inventory.ModeNone:
		for _, d := range c.Members {
			segs = append(segs, seg(d.Memory, held(d.Pool, d.Name)))
		}
	case inventory.ModeDynamic:
		for _, d := range c.Members {
			if words := held(d.Pool, d.Name); words != "" {
				segs = append(segs, seg(d.Memory, words))
			}
		}
		if rem := c.Remaining[inventory.MemoryCapacity]; rem.Sign() > 0 {
			segs = append(segs, seg(rem, ""))
		}
	default:
		return nil
	}
	return segs
}

// newCardBar is the bar of card number n made of segs (sliceBar's, plus any
// the page adds); nil when there is nothing to draw.
func newCardBar(n int, c *inventory.Card, mode inventory.Mode, segs []barSegment) *cardBar {
	if c == nil {
		return nil
	}
	_, hasMemory := c.Memory()
	b := &cardBar{Segments: segs, FreeUnknown: mode == inventory.ModeDynamic && !hasMemory}
	if len(segs) == 0 && !b.FreeUnknown {
		return nil
	}
	words := make([]string, 0, len(segs))
	for _, s := range segs {
		words = append(words, s.Size+" "+s.Text)
	}
	b.Label = "Card #" + strconv.Itoa(n)
	if total := cardTotal(c); total.Sign() > 0 {
		b.Label += ", " + total.String()
	}
	b.Label += ": " + strings.Join(words, ", ")
	return b
}

// cardTotal is the card's memory: its memory figure, else its full size;
// zero when neither is known. A copy: the card is shared.
func cardTotal(c *inventory.Card) resource.Quantity {
	if m, ok := c.Memory(); ok && m.Total.Sign() > 0 {
		return m.Total
	}
	return c.FullSize.DeepCopy()
}

// units is the width of memory in eighths of total, clamped to 1..8 (a MIG
// card has eight memory slices); 1 when total is not known, so the segments
// are equal.
func units(memory, total resource.Quantity) int {
	if total.Sign() <= 0 {
		return 1
	}
	n := int(math.Round(8 * memory.AsApproximateFloat64() / total.AsApproximateFloat64()))
	return min(max(n, 1), 8)
}

// largestFree is the largest size of card c with a free device, held-back
// ones included (this is about the card's fragmentation, not about what may
// be placed on it); zero when none is free.
func largestFree(c *inventory.Card) resource.Quantity {
	var largest resource.Quantity
	for _, s := range c.Sizes {
		if s.Free+s.Held > 0 && s.Memory.Cmp(largest) > 0 {
			largest = s.Memory
		}
	}
	return largest
}

// inUseWords is the held func of the user Inventory: "in use" for a device
// that one of claims (claimsOf's, from the reservations) names, never who
// holds it.
func inUseWords(claims []resourcev1.ResourceClaim) func(pool, device string) string {
	allocated := map[[2]string]bool{}
	for _, c := range claims {
		if c.Status.Allocation == nil {
			continue
		}
		for _, r := range c.Status.Allocation.Devices.Results {
			allocated[[2]string{r.Pool, r.Device}] = true
		}
	}
	return func(pool, device string) string {
		if allocated[[2]string{pool, device}] {
			return "in use"
		}
		return ""
	}
}

// holderWords is the held func of the admin pages for a card of pool whose
// attribute is card: "held by namespace/name" of the reservation that holds
// the device (sliceHolder).
func holderWords(pool, card string, reservations []v1alpha1.GPUReservation) func(rp, device string) string {
	return func(rp, device string) string {
		if h := sliceHolder(pool, card, device, rp, reservations); h != "" {
			return "held by " + h
		}
		return ""
	}
}
