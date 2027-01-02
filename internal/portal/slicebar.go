package portal

import (
	"cmp"
	"hash/fnv"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// barSegment is one segment of a card's slice bar (decision 9, design
// section 5, decision 37): its size in GB, the words of its state after it
// (" free", ", team-a", ", in use"), the state (used, free, held, gone or
// unhealthy: the class seg-<state>) and its width in eighths of the card
// (the class seg-<units>, 1 to 8). The state is always written, never shown
// by colour alone. Class is what the holder adds after them: its team's
// colour, seg-idle for an idle holder, or seg-other for another team's slice.
type barSegment struct {
	Size, Text, State string
	Units             int
	Class             string
}

// Words are the segment's words whole: the block's title, so that a block
// cut to its width can still be read.
func (s barSegment) Words() string { return s.Size + s.Text }

// heldFunc names the holder of a device of a resource pool for a slice bar:
// the words of its segment ("team-a, idle 2 d", "in use") and the classes the
// segment adds; "" for a device it does not name.
type heldFunc func(pool, device string) (words, class string)

// The states of a segment, each the class seg-<state> in portal.css.
const (
	segUsed = "used"
	segFree = "free"
	segHeld = "held"
	segGone = "gone"
	// segUnhealthy: every segment of a card the driver reports unhealthy.
	segUnhealthy = "unhealthy"
	// segOtherClass marks another team's slice on a user's page: grey, "in
	// use", never who (finding F6).
	segOtherClass = "seg-other"
)

// cardBar is a card's slice bar as the slicebar partial draws it.
type cardBar struct {
	// Label sums the bar up for screen readers, with the same words as the
	// segments: "Card 1, 80 GB: 20 GB, in use; 60 GB free".
	Label    string
	Segments []barSegment
	// FreeUnknown tells that a Dynamic MIG card has no memory figure, so
	// the bar has no free segment.
	FreeUnknown bool
}

// gb is a size as people read it (decision 37): "20 GB", a GB being 2^30
// bytes as Billing says, with a no-break space so that the number and its
// unit never part. The API, the forms' values and the exports keep the
// quantity.
func gb(q resource.Quantity) string { return strings.Replace(pools.MemoryLabel(q), " ", nbsp, 1) }

// nbsp is the no-break space, U+00A0, written as its UTF-8 bytes so that it
// shows in the source.
const nbsp = "\xc2\xa0"

// gbOf is gb of a quantity kept as text; the text itself when it is not one.
func gbOf(s string) string {
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return s
	}
	return gb(q)
}

// quantityText is a binary quantity inside a sentence: "20Gi", "1.5Ti".
var quantityText = regexp.MustCompile(`\b\d+(?:\.\d+)?(?:Ki|Mi|Gi|Ti)\b`)

// inGB is s with every quantity in it written in GB, the page's "gb"
// function: a quantity alone ("20Gi"), a sentence built in Go or by another
// package ("remaining 20Gi of 40Gi"), or words with none ("no limit").
func inGB(s string) string { return quantityText.ReplaceAllStringFunc(s, gbOf) }

// sliceBar returns the segments of card c in a pool whose driver publishes
// in mode, drawn only from what the driver publishes and what is allocated:
// it decides no fit (Rule 2). held returns the words of a device allocated
// to a reservation the page read, "" for any other, which is then "in use"
// without a name. A nil held names no device.
//
// Static MIG and whole GPUs: one segment per device of the card, in use
// when allocated; on a card reserved for whole-card use a free device short
// of the full size is held. Dynamic MIG: devices overlap, so a busy device
// is not necessarily allocated; the segments are the allocated devices and
// one free segment of the card's free memory, none without a memory figure.
// Mixed or unknown: no bar (nil).
func sliceBar(c *inventory.Card, mode inventory.Mode, held heldFunc) []barSegment {
	if c == nil {
		return nil
	}
	if held == nil {
		held = func(string, string) (string, string) { return "", "" }
	}
	total := cardTotal(c)
	if c.Health != inventory.HealthOK {
		return unhealthyBar(c, mode, held, total)
	}
	switch mode {
	case inventory.ModeStatic, inventory.ModeNone:
		segs := make([]barSegment, 0, len(c.Members))
		for _, d := range c.Members {
			s := barSegment{Size: gb(d.Memory), Text: " free", State: segFree, Units: units(d.Memory, total)}
			switch words, class := held(d.Pool, d.Name); {
			case words != "" || !d.Free:
				s.Text, s.State, s.Class = ", "+cmp.Or(words, "in use"), segUsed, class
			case c.FullCardOnly && !c.IsFullSize(d.Memory):
				s.Text, s.State = ", held for a whole card", segHeld
			}
			segs = append(segs, s)
		}
		return segs
	case inventory.ModeDynamic:
		segs := []barSegment{}
		for _, d := range c.Members {
			if words, class := held(d.Pool, d.Name); words != "" {
				segs = append(segs, barSegment{Size: gb(d.Memory), Text: ", " + words, State: segUsed, Units: units(d.Memory, total), Class: class})
			}
		}
		if m, ok := c.Memory(); ok && m.Free.Sign() > 0 {
			text := " free"
			if largest := largestFree(c); !largest.IsZero() {
				text += ", largest slice " + gb(largest)
			}
			if m.Fragmented {
				text += ", split"
			}
			segs = append(segs, barSegment{Size: gb(m.Free), Text: text, State: segFree, Units: units(m.Free, total)})
		}
		return segs
	}
	return nil
}

// unhealthyBar is sliceBar for a card the driver reports unhealthy: every
// segment is unhealthy, with the reason in its words; a device a reservation
// holds says so first. Static MIG and whole GPUs: one segment per device.
// Dynamic MIG: the held devices and one segment of what remains of the card.
// The unhealthy look wins over a holder's classes.
func unhealthyBar(c *inventory.Card, mode inventory.Mode, held heldFunc, total resource.Quantity) []barSegment {
	why := pools.HealthText(c.Health)
	seg := func(size resource.Quantity, words string) barSegment {
		text := ", unhealthy: " + why
		if words != "" {
			text = ", " + words + "; card unhealthy: " + why
		}
		return barSegment{Size: gb(size), Text: text, State: segUnhealthy, Units: units(size, total)}
	}
	segs := []barSegment{}
	switch mode {
	case inventory.ModeStatic, inventory.ModeNone:
		for _, d := range c.Members {
			words, _ := held(d.Pool, d.Name)
			segs = append(segs, seg(d.Memory, words))
		}
	case inventory.ModeDynamic:
		for _, d := range c.Members {
			if words, _ := held(d.Pool, d.Name); words != "" {
				segs = append(segs, seg(d.Memory, words))
			}
		}
		if m, ok := c.Memory(); ok && m.Free.Sign() > 0 {
			segs = append(segs, seg(m.Free, ""))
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
		words = append(words, s.Words())
	}
	b.Label = "Card " + strconv.Itoa(n)
	if total := cardTotal(c); total.Sign() > 0 {
		b.Label += ", " + gb(total)
	}
	b.Label += ": " + strings.Join(words, "; ")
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

// holderWords is the held func of the pages that draw a card of pool whose
// attribute is card: the reservation that holds the device (sliceHolder)
// named by holderOf. mine says which teams the reader may see by name; nil
// for an administrator, who sees every team.
func holderWords(pool, card string, reservations []v1alpha1.GPUReservation, now time.Time, mine func(team string) bool) heldFunc {
	return func(rp, device string) (string, string) {
		if a := sliceHolder(pool, card, device, rp, reservations); a != nil {
			return holderOf(a, now, mine)
		}
		return "", ""
	}
}

// holderOf is how a slice block names its holder (decision 37): its team
// (the namespace when it has none) in the team's colour, and ", idle 2 d"
// with seg-idle while its GPU shows no activity. For a reader who may not
// see the team (mine false; a reservation without a team counts as
// another's), only "in use" and seg-other: no name, no reservation, no
// idleness (finding F6).
func holderOf(a *v1alpha1.GPUReservation, now time.Time, mine func(team string) bool) (words, class string) {
	team := a.Status.Team
	if mine != nil && (team == "" || !mine(team)) {
		return "in use", segOtherClass
	}
	words, class = cmp.Or(team, a.Namespace), teamClass(team)
	if c := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionIdle); c != nil && c.Status == metav1.ConditionTrue {
		words += ", idle"
		since := c.LastTransitionTime.Time
		if u := a.Status.Usage; u != nil && u.IdleSince != nil {
			since = u.IdleSince.Time
		}
		if !since.IsZero() && now.After(since) {
			words += " " + spanText(now.Sub(since))
		}
		class = strings.TrimSpace(class + " seg-idle")
	}
	return words, class
}

// teamClass is a team's colour, team-1 to team-8: FNV-1a of its name, mod 8,
// plus 1. The same on every page and after a restart; two teams may share a
// colour, and their names are always written. "" without a team.
func teamClass(team string) string {
	if team == "" {
		return ""
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(team))
	return "team-" + strconv.Itoa(int(h.Sum32()%8)+1)
}
