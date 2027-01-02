// Package miglayout plans changes to the classic MIG Manager card layouts.
package miglayout

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Mode is the requested physical card layout.
type Mode string

const (
	Whole Mode = "Whole"
	Mig   Mode = "Mig"
)

// CardLayout identifies a physical card by both index and UUID. Profiles
// count instances of each MIG profile, using the MIG Manager's profile names.
type CardLayout struct {
	Index    int
	UUID     string
	Mode     Mode
	Profiles map[string]int
}

// ObservedCard is a card of a freshly read node layout and the reservations
// and other claims holding devices on it, identified by namespace/name.
// Callers must establish a complete observation before applying a plan.
type ObservedCard struct {
	Layout  CardLayout
	Holders []string
	Claims  []string
}

// CardNumber is the physical MIG Manager index and UUID from a trusted source.
type CardNumber struct {
	Index int
	UUID  string
}

// NodeLocalNVIDIAInventory denotes a DCGM observation cross-checked against the driver.
const NodeLocalNVIDIAInventory = "node-local-nvidia-inventory"

// NodeEvidence is supplied by the caller from the same fresh node observation.
// NumbersVerified means the complete fresh exporter UUID and PCI list matches
// the driver and each exporter id agrees with its numeric PCI rank. This is
// sufficient for preview only. Applying a layout requires separate two-card
// proof against the installed MIG Manager, including cards with no slices.
// HoldsComplete requires all
// reservation and foreign ResourceClaim allocations to have been resolved.
// RestartEvidenceComplete requires a complete node-wide workload assessment
// for mode changes; RestartBlockers identifies other affected workloads.
// This pure planner checks consistency; it cannot authenticate that evidence.
type NodeEvidence struct {
	NumberSource            string
	NumbersNodeUID          string
	NumbersFresh            bool
	RestartEvidenceComplete bool
	RestartBlockers         []string
	NodeUID                 string
	NumbersVerified         bool
	HoldsComplete           bool
	Numbers                 []CardNumber
}

// Plan contains the complete next node layout in saved order and the actual
// node UID. Nonempty ModeChanges signals possible node-wide restart; Holders
// lists every card in use, including unchanged cards. The plan owns its slices.
type Plan struct {
	NodeUID     string
	ModeChanges []int
	Holders     []HeldCard
	Cards       []CardLayout
	Changed     []int
}

// HeldCard identifies a card in use by reservations or other claims.
type HeldCard struct {
	Index        int
	Reservations []string
	Claims       []string
}

// HeldCardsError identifies changed busy cards, or every affected holder
// and workload when a mode change could restart the node.
type HeldCardsError struct {
	ModeChanges []int
	Workloads   []string
	Cards       []HeldCard
}

// UnrequestedDriftError lists every unrequested differing card.
type UnrequestedDriftError struct{ Indices []int }

func (e *UnrequestedDriftError) Error() string {
	return fmt.Sprintf("unrequested card indices %v differ from saved layout", e.Indices)
}

func (e *HeldCardsError) Error() string {
	if len(e.ModeChanges) > 0 {
		return fmt.Sprintf("MIG mode change may restart the node: %d card(s) in use, %d other workload(s)", len(e.Cards), len(e.Workloads))
	}
	return fmt.Sprintf("%d changed card(s) hold reservations or claims", len(e.Cards))
}

// PlanChanges checks card identities, overlays the requested card layouts
// on the saved desired layout. It refuses unrequested observed drift and
// any change or repair on a card that holds a reservation or other claim.
// A request may mention only the cards to change. Reordering or renaming an
// observed card cannot be a layout change. The caller must additionally check
// the specific profile combinations with MIG Manager's model-specific
// validator, and re-read identities and all holders immediately before apply.
func PlanChanges(saved []CardLayout, current []ObservedCard, desired []CardLayout, evidence NodeEvidence) (Plan, error) {
	if len(current) == 0 {
		return Plan{}, fmt.Errorf("no observed cards on the node")
	}
	if evidence.NodeUID == "" || evidence.NumbersNodeUID != evidence.NodeUID ||
		evidence.NumberSource != NodeLocalNVIDIAInventory || !evidence.NumbersFresh ||
		!evidence.NumbersVerified || !evidence.HoldsComplete {
		return Plan{}, fmt.Errorf("complete node identity, verified card numbering and holder evidence are required")
	}
	if len(saved) == 0 {
		return Plan{}, fmt.Errorf("no saved cards on the node")
	}
	savedByIndex := make(map[int]CardLayout, len(saved))
	savedUUIDs := make(map[string]bool, len(saved))
	for _, layout := range saved {
		if err := validateShape(layout); err != nil {
			return Plan{}, fmt.Errorf("saved card: %w", err)
		}
		if _, exists := savedByIndex[layout.Index]; exists {
			return Plan{}, fmt.Errorf("duplicate saved card index %d", layout.Index)
		}
		if savedUUIDs[layout.UUID] {
			return Plan{}, fmt.Errorf("duplicate saved card UUID at index %d", layout.Index)
		}
		savedByIndex[layout.Index] = layout
		savedUUIDs[layout.UUID] = true
	}

	byIndex := make(map[int]ObservedCard, len(current))
	uuids := make(map[string]bool, len(current))
	for _, card := range current {
		layout := card.Layout
		if err := validateLayout(layout, true); err != nil {
			return Plan{}, fmt.Errorf("observed card: %w", err)
		}
		if _, exists := byIndex[layout.Index]; exists {
			return Plan{}, fmt.Errorf("duplicate observed card index %d", layout.Index)
		}
		if uuids[layout.UUID] {
			return Plan{}, fmt.Errorf("duplicate observed card UUID at index %d", layout.Index)
		}
		baseline, exists := savedByIndex[layout.Index]
		if !exists {
			return Plan{}, fmt.Errorf("observed card index %d is not saved", layout.Index)
		}
		if baseline.UUID != layout.UUID {
			return Plan{}, fmt.Errorf("observed card UUID at index %d differs from saved layout", layout.Index)
		}
		byIndex[layout.Index] = card
		uuids[layout.UUID] = true
	}

	for _, layout := range saved {
		if _, exists := byIndex[layout.Index]; !exists {
			return Plan{}, fmt.Errorf("saved card index %d is not observed", layout.Index)
		}
	}

	if len(evidence.Numbers) != len(byIndex) {
		return Plan{}, fmt.Errorf("card numbering evidence is incomplete")
	}
	numbered := make(map[int]bool, len(evidence.Numbers))
	for _, number := range evidence.Numbers {
		card, exists := byIndex[number.Index]
		if !exists || numbered[number.Index] || card.Layout.UUID != number.UUID {
			return Plan{}, fmt.Errorf("card numbering evidence disagrees at index %d", number.Index)
		}
		numbered[number.Index] = true
	}

	requests := make(map[int]CardLayout, len(desired))
	for _, layout := range desired {
		if err := validateShape(layout); err != nil {
			return Plan{}, err
		}
		if _, exists := requests[layout.Index]; exists {
			return Plan{}, fmt.Errorf("duplicate requested card index %d", layout.Index)
		}
		observed, exists := byIndex[layout.Index]
		if !exists {
			return Plan{}, fmt.Errorf("card index %d is not observed", layout.Index)
		}
		if observed.Layout.UUID != layout.UUID {
			return Plan{}, fmt.Errorf("card UUID at index %d has changed", layout.Index)
		}
		requests[layout.Index] = layout
	}

	plan := Plan{NodeUID: evidence.NodeUID, Cards: make([]CardLayout, 0, len(saved))}
	var unrequested []int
	var blocked []HeldCard
	for _, baseline := range saved {
		card := byIndex[baseline.Index]
		layout := baseline
		requested, exists := requests[baseline.Index]
		drift := !sameLayout(baseline, card.Layout)
		holder := HeldCard{Index: baseline.Index, Reservations: slices.Clone(card.Holders), Claims: slices.Clone(card.Claims)}
		busy := len(holder.Reservations) > 0 || len(holder.Claims) > 0
		if busy {
			plan.Holders = append(plan.Holders, holder)
		}
		if !exists && drift {
			unrequested = append(unrequested, baseline.Index)
		}
		if exists {
			if !sameLayout(requested, baseline) || drift {
				if busy {
					blocked = append(blocked, holder)
				}
				plan.Changed = append(plan.Changed, baseline.Index)
				if requested.Mode != baseline.Mode || requested.Mode != card.Layout.Mode {
					plan.ModeChanges = append(plan.ModeChanges, baseline.Index)
				}
			}
			layout = requested
		}
		layout.Profiles = maps.Clone(layout.Profiles)
		plan.Cards = append(plan.Cards, layout)
	}
	if len(unrequested) > 0 {
		slices.Sort(unrequested)
		return Plan{}, &UnrequestedDriftError{Indices: unrequested}
	}
	if len(plan.ModeChanges) > 0 {
		if !evidence.RestartEvidenceComplete {
			return Plan{}, fmt.Errorf("node-wide restart workload evidence is incomplete")
		}
		if len(plan.Holders) > 0 || len(evidence.RestartBlockers) > 0 {
			return Plan{}, &HeldCardsError{Cards: plan.Holders, ModeChanges: plan.ModeChanges, Workloads: slices.Clone(evidence.RestartBlockers)}
		}
	}
	if len(blocked) > 0 {
		return Plan{}, &HeldCardsError{Cards: blocked}
	}
	return plan, nil
}

func sameLayout(a, b CardLayout) bool {
	return a.Mode == b.Mode && maps.Equal(a.Profiles, b.Profiles)
}

// validateShape checks structural constraints only. Which profile names and
// combinations fit a particular GPU belongs to MIG Manager's validator.
func validateShape(layout CardLayout) error {
	return validateLayout(layout, false)
}

// An observed MIG card can have no published slices. Saved and requested
// configurations must still specify at least one profile when MIG is enabled.
func validateLayout(layout CardLayout, allowEmptyMig bool) error {
	if layout.Index < 0 {
		return fmt.Errorf("negative card index %d", layout.Index)
	}
	if layout.UUID == "" || strings.TrimSpace(layout.UUID) != layout.UUID {
		return fmt.Errorf("missing or malformed card UUID at index %d", layout.Index)
	}
	switch layout.Mode {
	case Whole:
		if len(layout.Profiles) != 0 {
			return fmt.Errorf("whole card at index %d must not contain MIG profiles", layout.Index)
		}
	case Mig:
		if len(layout.Profiles) == 0 && !allowEmptyMig {
			return fmt.Errorf("MIG card at index %d needs at least one profile", layout.Index)
		}
		for profile, count := range layout.Profiles {
			if profile == "" || strings.TrimSpace(profile) != profile || count <= 0 {
				return fmt.Errorf("invalid MIG profile or count at card index %d", layout.Index)
			}
		}
	default:
		return fmt.Errorf("unknown layout mode at card index %d", layout.Index)
	}
	return nil
}
