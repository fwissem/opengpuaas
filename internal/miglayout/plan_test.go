package miglayout

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func whole(index int, uuid string) CardLayout {
	return CardLayout{Index: index, UUID: uuid, Mode: Whole}
}

func sliced(index int, uuid string, profiles map[string]int) CardLayout {
	return CardLayout{Index: index, UUID: uuid, Mode: Mig, Profiles: profiles}
}

func TestPlanPreservesUnchangedCards(t *testing.T) {
	original := []ObservedCard{
		{Layout: sliced(0, "gpu-0", map[string]int{"1g.10gb": 7})},
		{Layout: sliced(1, "gpu-1", map[string]int{"1g.10gb": 2}), Holders: []string{"ns/running"}},
		{Layout: whole(2, "gpu-2")},
	}
	desired := []CardLayout{
		sliced(0, "gpu-0", map[string]int{"2g.20gb": 3}),
		sliced(1, "gpu-1", map[string]int{"1g.10gb": 2}),
	}
	plan, err := planWithFixtureNumbers(savedLayouts(original), original, desired)
	if err != nil {
		t.Fatal(err)
	}
	want := Plan{NodeUID: "node-uid", Cards: []CardLayout{desired[0], original[1].Layout, original[2].Layout}, Changed: []int{0}, Holders: []HeldCard{{Index: 1, Reservations: []string{"ns/running"}}}}
	if !reflect.DeepEqual(plan, want) {
		t.Fatalf("plan %#v, want %#v", plan, want)
	}
	plan.Cards[0].Profiles["2g.20gb"] = 1
	plan.Cards[1].Profiles["1g.10gb"] = 1
	if desired[0].Profiles["2g.20gb"] != 3 || original[1].Layout.Profiles["1g.10gb"] != 2 {
		t.Fatal("plan aliases caller input maps")
	}
}

func TestPlanRefusesEveryChangedHeldCard(t *testing.T) {
	current := []ObservedCard{
		{Layout: whole(0, "gpu-0"), Holders: []string{"ns/a", "ns/b"}},
		{Layout: whole(1, "gpu-1"), Holders: []string{"ns/c"}},
		{Layout: whole(2, "gpu-2")},
	}
	desired := []CardLayout{
		sliced(1, "gpu-1", map[string]int{"1g.10gb": 1}),
		sliced(0, "gpu-0", map[string]int{"1g.10gb": 1}),
		sliced(2, "gpu-2", map[string]int{"1g.10gb": 1}),
	}
	plan, err := planWithFixtureNumbers(savedLayouts(current), current, desired)
	var held *HeldCardsError
	if !errors.As(err, &held) {
		t.Fatalf("error %v, want HeldCardsError", err)
	}
	if !reflect.DeepEqual(held.Cards, []HeldCard{{Index: 0, Reservations: []string{"ns/a", "ns/b"}}, {Index: 1, Reservations: []string{"ns/c"}}}) {
		t.Fatalf("blocked cards %#v", held.Cards)
	}
	if len(plan.Cards) != 0 || len(plan.Changed) != 0 {
		t.Fatal("refusal returned an applicable plan")
	}
	held.Cards[0].Reservations[0] = "changed"
	if current[0].Holders[0] != "ns/a" {
		t.Fatal("refusal aliases caller input")
	}
}

func TestPlanRefusesStaleOrAmbiguousIdentity(t *testing.T) {
	good := []ObservedCard{{Layout: whole(0, "gpu-0")}, {Layout: whole(1, "gpu-1")}}
	for _, tt := range []struct {
		name    string
		current []ObservedCard
		desired []CardLayout
		problem string
	}{
		{"swapped UUID", good, []CardLayout{whole(0, "gpu-1")}, "UUID"},
		{"unknown index", good, []CardLayout{whole(2, "gpu-2")}, "index"},
		{"duplicate observed index", []ObservedCard{{Layout: whole(0, "gpu-0")}, {Layout: whole(0, "gpu-1")}}, nil, "index"},
		{"duplicate observed UUID", []ObservedCard{{Layout: whole(0, "gpu-0")}, {Layout: whole(1, "gpu-0")}}, nil, "UUID"},
		{"duplicate request", good, []CardLayout{whole(0, "gpu-0"), whole(0, "gpu-0")}, "index"},
		{"no inventory", nil, []CardLayout{whole(0, "gpu-0")}, "observed"},
		{"missing UUID", good, []CardLayout{whole(0, "")}, "UUID"},
		{"negative index", good, []CardLayout{whole(-1, "gpu-0")}, "index"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := planWithFixtureNumbers(savedLayouts(good), tt.current, tt.desired)
			if err == nil || !strings.Contains(err.Error(), tt.problem) || len(plan.Cards) != 0 || len(plan.Changed) != 0 {
				t.Fatalf("plan %#v, error %v, want refusal mentioning %q", plan, err, tt.problem)
			}
		})
	}
}

func TestPlanRefusesInvalidLayoutShape(t *testing.T) {
	current := []ObservedCard{{Layout: whole(0, "gpu-0")}}
	for _, card := range []CardLayout{
		{Index: 0, UUID: "gpu-0", Mode: "unknown"},
		{Index: 0, UUID: "gpu-0", Mode: Whole, Profiles: map[string]int{"1g.10gb": 1}},
		sliced(0, "gpu-0", nil),
		sliced(0, "gpu-0", map[string]int{"1g.10gb": 0}),
		sliced(0, "gpu-0", map[string]int{"1g.10gb": -1}),
		sliced(0, "gpu-0", map[string]int{"": 1}),
	} {
		if plan, err := planWithFixtureNumbers(savedLayouts(current), current, []CardLayout{card}); err == nil || len(plan.Cards) != 0 {
			t.Fatalf("invalid layout %#v accepted: plan %#v, error %v", card, plan, err)
		}
	}
}

func TestPlanWholeCardAndNoOp(t *testing.T) {
	current := []ObservedCard{{Layout: sliced(0, "gpu-0", map[string]int{"1g.10gb": 1})}, {Layout: whole(1, "gpu-1"), Holders: []string{"ns/held"}}}
	current[1].Holders = nil
	plan, err := planWithFixtureNumbers(savedLayouts(current), current, []CardLayout{whole(0, "gpu-0")})
	if err != nil || !reflect.DeepEqual(plan.Changed, []int{0}) || plan.Cards[0].Mode != Whole || len(plan.Cards[0].Profiles) != 0 {
		t.Fatalf("whole card plan %#v, error %v", plan, err)
	}
	current[1].Holders = []string{"ns/held"}
	plan, err = planWithFixtureNumbers(savedLayouts(current), current, nil)
	if err != nil || len(plan.Changed) != 0 || !reflect.DeepEqual(plan.Cards, []CardLayout{current[0].Layout, current[1].Layout}) {
		t.Fatalf("no-op plan %#v, error %v", plan, err)
	}
}

func savedLayouts(cards []ObservedCard) []CardLayout {
	layouts := make([]CardLayout, 0, len(cards))
	for _, card := range cards {
		layouts = append(layouts, card.Layout)
	}
	return layouts
}

func TestPlanRefusesUnrequestedDrift(t *testing.T) {
	saved := []CardLayout{whole(7, "gpu-a"), sliced(3, "gpu-b", map[string]int{"1g.10gb": 7})}
	current := []ObservedCard{{Layout: saved[0]}, {Layout: sliced(3, "gpu-b", map[string]int{"1g.10gb": 6}), Holders: []string{"ns/running"}}}
	for _, holders := range [][]string{{"ns/running"}, nil} {
		current[1].Holders = holders
		plan, err := planWithFixtureNumbers(saved, current, []CardLayout{sliced(7, "gpu-a", map[string]int{"2g.20gb": 3})})
		if err == nil || !strings.Contains(err.Error(), "3") || len(plan.Cards) != 0 || len(plan.Changed) != 0 {
			t.Fatalf("drift accepted: plan %#v, error %v", plan, err)
		}
	}
}

func TestPlanRepairEmptyMIGAndPreserveSavedOrder(t *testing.T) {
	saved := []CardLayout{sliced(7, "gpu-a", map[string]int{"1g.10gb": 7}), whole(3, "gpu-b")}
	current := []ObservedCard{{Layout: saved[1], Holders: []string{"ns/running"}}, {Layout: sliced(7, "gpu-a", nil)}}
	for _, desired := range []CardLayout{whole(7, "gpu-a"), saved[0]} {
		current[0].Holders = []string{"ns/running"}
		if desired.Mode == Whole {
			current[0].Holders = nil
		}
		plan, err := planWithFixtureNumbers(saved, current, []CardLayout{desired})
		want := Plan{NodeUID: "node-uid", Cards: []CardLayout{desired, saved[1]}, Changed: []int{7}, Holders: []HeldCard{{Index: 3, Reservations: []string{"ns/running"}}}}
		if desired.Mode == Whole {
			want.ModeChanges = []int{7}
			want.Holders = nil
		}
		if err != nil || !reflect.DeepEqual(plan, want) {
			t.Fatalf("repair plan %#v, error %v, want %#v", plan, err, want)
		}
		current[1].Holders = []string{"ns/held"}
		plan, err = planWithFixtureNumbers(saved, current, []CardLayout{desired})
		var held *HeldCardsError
		if !errors.As(err, &held) || len(plan.Cards) != 0 || !reflect.DeepEqual(held.Cards, []HeldCard{{Index: 7, Reservations: []string{"ns/held"}}}) {
			t.Fatalf("held repair accepted: plan %#v, error %v", plan, err)
		}
		current[1].Holders = nil
	}
}

func TestPlanRequiresCompleteSavedIdentity(t *testing.T) {
	saved := []CardLayout{whole(7, "gpu-a"), whole(3, "gpu-b")}
	for _, current := range [][]ObservedCard{
		{{Layout: saved[0]}},
		{{Layout: saved[0]}, {Layout: saved[1]}, {Layout: whole(9, "gpu-c")}},
		{{Layout: saved[0]}, {Layout: whole(3, "gpu-c")}},
		{{Layout: whole(3, "gpu-a")}, {Layout: whole(7, "gpu-b")}},
	} {
		if plan, err := planWithFixtureNumbers(saved, current, nil); err == nil || len(plan.Cards) != 0 {
			t.Fatalf("ambiguous identity accepted: plan %#v, error %v", plan, err)
		}
	}
	current := []ObservedCard{{Layout: saved[0]}, {Layout: saved[1]}}
	for _, baseline := range [][]CardLayout{nil, {saved[0], saved[0]}, {saved[0], whole(3, "gpu-a")}, {saved[0], sliced(3, "gpu-b", nil)}} {
		if plan, err := planWithFixtureNumbers(baseline, current, nil); err == nil || len(plan.Cards) != 0 {
			t.Fatalf("invalid saved layout accepted: plan %#v, error %v", plan, err)
		}
	}
}

func TestPlanRefusesBusySavedChangeEvenIfAlreadyObserved(t *testing.T) {
	saved := []CardLayout{whole(7, "gpu-a")}
	desired := []CardLayout{sliced(7, "gpu-a", map[string]int{"1g.10gb": 7})}
	current := []ObservedCard{{Layout: desired[0], Holders: []string{"ns/running"}}}
	plan, err := planWithFixtureNumbers(saved, current, desired)
	var held *HeldCardsError
	if !errors.As(err, &held) || len(plan.Cards) != 0 {
		t.Fatalf("busy baseline change accepted: plan %#v, error %v", plan, err)
	}
}

func fixtureNumbers(cards []ObservedCard) NodeEvidence {
	evidence := NodeEvidence{NodeUID: "node-uid", NumbersNodeUID: "node-uid", NumberSource: NodeLocalNVIDIAInventory, NumbersVerified: true, NumbersFresh: true, HoldsComplete: true, RestartEvidenceComplete: true}
	for _, card := range cards {
		evidence.Numbers = append(evidence.Numbers, CardNumber{Index: card.Layout.Index, UUID: card.Layout.UUID})
	}
	return evidence
}

func planWithFixtureNumbers(saved []CardLayout, current []ObservedCard, desired []CardLayout) (Plan, error) {
	return PlanChanges(saved, current, desired, fixtureNumbers(current))
}

func TestPlanRequiresIndependentNumberAndHoldEvidence(t *testing.T) {
	current := []ObservedCard{{Layout: whole(9, "gpu-a")}, {Layout: sliced(2, "gpu-b", nil)}}
	saved := []CardLayout{current[0].Layout, sliced(2, "gpu-b", map[string]int{"1g.10gb": 7})}
	desired := []CardLayout{whole(2, "gpu-b")}
	for _, change := range []func(*NodeEvidence){
		func(e *NodeEvidence) { e.NumbersVerified = false },
		func(e *NodeEvidence) { e.NumbersFresh = false },
		func(e *NodeEvidence) { e.NumbersNodeUID = "other-node" },
		func(e *NodeEvidence) { e.NumberSource = "" },
		func(e *NodeEvidence) { e.HoldsComplete = false },
		func(e *NodeEvidence) { e.NodeUID = "" },
		func(e *NodeEvidence) { e.Numbers = nil },
		func(e *NodeEvidence) { e.Numbers = e.Numbers[:1] },
		func(e *NodeEvidence) { e.Numbers = append(e.Numbers, CardNumber{Index: 3, UUID: "gpu-c"}) },
		func(e *NodeEvidence) { e.Numbers[0].Index = 0 },
		func(e *NodeEvidence) { e.Numbers[0].UUID = "gpu-b" },
		func(e *NodeEvidence) { e.Numbers[0].Index = 2 },
	} {
		evidence := fixtureNumbers(current)
		change(&evidence)
		if plan, err := PlanChanges(saved, current, desired, evidence); err == nil || !reflect.DeepEqual(plan, Plan{}) {
			t.Fatalf("unproven mapping or holds accepted: %#v, %v", plan, err)
		}
	}
	evidence := fixtureNumbers(current)
	evidence.Numbers[0], evidence.Numbers[1] = evidence.Numbers[1], evidence.Numbers[0]
	plan, err := PlanChanges(saved, current, desired, evidence)
	if err != nil || plan.NodeUID != "node-uid" || !reflect.DeepEqual(plan.Changed, []int{2}) {
		t.Fatalf("authoritative noncontiguous reordered mapping refused: %#v, %v", plan, err)
	}
}

func TestPlanNamesEveryUnrequestedDrift(t *testing.T) {
	saved := []CardLayout{whole(9, "gpu-a"), whole(2, "gpu-b"), whole(7, "gpu-c")}
	current := []ObservedCard{{Layout: saved[0]}, {Layout: sliced(2, "gpu-b", nil)}, {Layout: sliced(7, "gpu-c", map[string]int{"1g.10gb": 1})}}
	plan, err := planWithFixtureNumbers(saved, current, []CardLayout{sliced(9, "gpu-a", map[string]int{"1g.10gb": 1})})
	var drift *UnrequestedDriftError
	if !errors.As(err, &drift) || !reflect.DeepEqual(drift.Indices, []int{2, 7}) || !reflect.DeepEqual(plan, Plan{}) {
		t.Fatalf("not all drift named: %#v, %v", plan, err)
	}
}

func TestPlanForeignClaimBlocksAndModeChangesExposeAllHolders(t *testing.T) {
	saved := []CardLayout{whole(9, "gpu-a"), sliced(2, "gpu-b", map[string]int{"1g.10gb": 7}), whole(7, "gpu-c")}
	current := []ObservedCard{
		{Layout: saved[0], Claims: []string{"ns/foreign"}},
		{Layout: saved[1], Holders: []string{"ns/running"}, Claims: []string{"ns/tool"}},
		{Layout: saved[2]},
	}
	desired := []CardLayout{sliced(9, "gpu-a", map[string]int{"1g.10gb": 3})}
	plan, err := planWithFixtureNumbers(saved, current, desired)
	var held *HeldCardsError
	allHeld := []HeldCard{{Index: 9, Claims: []string{"ns/foreign"}}, {Index: 2, Reservations: []string{"ns/running"}, Claims: []string{"ns/tool"}}}
	if !errors.As(err, &held) || !reflect.DeepEqual(held.Cards, allHeld) || !reflect.DeepEqual(held.ModeChanges, []int{9}) || !reflect.DeepEqual(plan, Plan{}) {
		t.Fatalf("node-wide restart risk or foreign claim missed: %#v, %v", plan, err)
	}
	current[0].Claims = nil
	plan, err = planWithFixtureNumbers(saved, current, desired)
	if !errors.As(err, &held) || !reflect.DeepEqual(held.Cards, allHeld[1:]) || !reflect.DeepEqual(plan, Plan{}) {
		t.Fatalf("other card in use during mode change: %#v, %v", plan, err)
	}
	current[1].Claims = nil
	current[1].Holders = nil
	for _, change := range []func(*NodeEvidence){
		func(e *NodeEvidence) { e.RestartEvidenceComplete = false },
		func(e *NodeEvidence) { e.RestartBlockers = []string{"ns/other-workload"} },
	} {
		evidence := fixtureNumbers(current)
		change(&evidence)
		if plan, err := PlanChanges(saved, current, desired, evidence); err == nil || !reflect.DeepEqual(plan, Plan{}) {
			t.Fatalf("unverified or busy node restart accepted: %#v, %v", plan, err)
		}
	}
	plan, err = planWithFixtureNumbers(saved, current, desired)
	if err != nil || !reflect.DeepEqual(plan.ModeChanges, []int{9}) {
		t.Fatalf("idle mode change not identified: %#v, %v", plan, err)
	}
	current[0].Claims = []string{"ns/foreign"}
	plan, err = planWithFixtureNumbers(saved, current, []CardLayout{sliced(2, "gpu-b", map[string]int{"2g.20gb": 3})})
	if err != nil || len(plan.ModeChanges) != 0 || !reflect.DeepEqual(plan.Changed, []int{2}) ||
		!reflect.DeepEqual(plan.Holders, []HeldCard{{Index: 9, Claims: []string{"ns/foreign"}}}) {
		t.Fatalf("profile-only change incorrectly marked as mode change or lost other card's holder: %#v, %v", plan, err)
	}
	plan.Holders[0].Claims[0] = "changed"
	if current[0].Claims[0] != "ns/foreign" {
		t.Fatal("plan aliases holder input")
	}
	current[1].Claims = []string{"ns/tool"}
	plan, err = planWithFixtureNumbers(saved, current, []CardLayout{sliced(2, "gpu-b", map[string]int{"2g.20gb": 3})})
	if !errors.As(err, &held) || !reflect.DeepEqual(held.Cards, []HeldCard{{Index: 2, Claims: []string{"ns/tool"}}}) || !reflect.DeepEqual(plan, Plan{}) {
		t.Fatalf("foreign claim did not block changed profile: %#v, %v", plan, err)
	}
}
