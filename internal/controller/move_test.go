package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/inventory"
)

// Moving unused reservations (move.go): the choice of a move as pure
// functions over pool b's slices (two cards, each with two 40Gi partitions
// and a full 80Gi device sharing the card's counters; see
// createDeviceClasses).

// moveNow is the clock of the unit tests.
var moveNow = time.Unix(1_800_000_000, 0)

// poolBClass is pool b's DeviceClass as the suite creates it.
func poolBClass() *resourcev1.DeviceClass {
	return &resourcev1.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolB},
		Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{
			CEL: &resourcev1.CELDeviceSelector{Expression: fmt.Sprintf("device.driver == %q && device.attributes[%q].%s == %q",
				testDriverB, testDriverB, testProductAttribute, testModelB)},
		}}},
	}
}

func poolBSliceItems() []resourcev1.ResourceSlice {
	var out []resourcev1.ResourceSlice
	for _, s := range poolBSlices() {
		out = append(out, *s)
	}
	return out
}

// reservedOn is a Reserved 40Gi assignment of pool b created at second sec,
// expiring in a day, and its claim, allocated device and reserved for the
// assignment, plus a pod when consumer is set.
func reservedOn(name string, sec int, device string, consumer bool) (v1alpha1.GPUAssignment, resourcev1.ResourceClaim) {
	ga := queueAssignment(name, testPoolB, sec, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	ga.Spec.Memory = resource.MustParse("40Gi")
	exp := metav1.NewTime(moveNow.Add(24 * time.Hour))
	ga.Status.ExpiresAt = &exp
	ga.Status.ClaimName = ClaimName(name)
	setCondition(&ga, v1alpha1.ConditionNamespaceEnabled, metav1.ConditionTrue, v1alpha1.ReasonNamespaceEnabled, "")
	claim := queueClaim(&ga, true)
	claim.UID = types.UID("claim-" + name)
	claim.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
		Results: []resourcev1.DeviceRequestAllocationResult{{Request: RequestName + "/" + SubRequestPreferred, Driver: testDriverB, Pool: testSlicePool, Device: device}},
	}}
	if consumer {
		claim.Status.ReservedFor = append(claim.Status.ReservedFor, podEntry("app-"+name, types.UID("pod-"+name)))
		ga.Status.Consumers = []string{"app-" + name}
	}
	return ga, *claim
}

// moveCase builds the evaluator's input from assignments and their claims.
func moveCase(pairs ...any) (moveInput, []v1alpha1.GPUAssignment, map[types.NamespacedName]*resourcev1.ResourceClaim) {
	var gas []v1alpha1.GPUAssignment
	var claims []resourcev1.ResourceClaim
	for _, p := range pairs {
		switch v := p.(type) {
		case v1alpha1.GPUAssignment:
			gas = append(gas, v)
		case resourcev1.ResourceClaim:
			claims = append(claims, v)
		}
	}
	in := moveInput{Class: poolBClass(), Driver: testDriverB, Slices: poolBSliceItems(), Claims: claims,
		Opts: inventory.Options{ProductAttribute: testProductAttribute, CardAttribute: testCardAttribute, PositionAttribute: testPositionAttribute}}
	return in, gas, claimIndex(claims)
}

func pair(ga v1alpha1.GPUAssignment, c resourcev1.ResourceClaim) []any { return []any{ga, c} }

func flat(ps ...[]any) []any {
	var out []any
	for _, p := range ps {
		out = append(out, p...)
	}
	return out
}

// TestChooseMove: only worthwhile moves are chosen, never a reservation with
// a consumer, about to expire, or already on the fullest card that can take
// its size.
func TestChooseMove(t *testing.T) {
	ctx := context.Background()
	const day = 24 * time.Hour
	tests := []struct {
		name     string
		pairs    []any
		interval time.Duration
		want     string // the assignment moved, "" for none
		to       string
		skip     map[string]string // assignment: part of why it stays
	}{
		{
			name:  "alone on card 0 next to a used card 1: moves to card 1, freeing card 0",
			pairs: flat(pair(reservedOn("a", 0, "gpu-0-partition-0", false)), pair(reservedOn("b", 1, "gpu-1-partition-0", true))),
			want:  "a", to: testCardB1,
			skip: map[string]string{"b": "pods use the claim"},
		},
		{
			name:  "both movable: the oldest goes",
			pairs: flat(pair(reservedOn("b", 1, "gpu-1-partition-0", false)), pair(reservedOn("a", 0, "gpu-0-partition-0", false))),
			want:  "a", to: testCardB1,
			skip: map[string]string{"b": "a better move"},
		},
		{
			name:  "with a consumer: never",
			pairs: flat(pair(reservedOn("a", 0, "gpu-0-partition-0", true)), pair(reservedOn("b", 1, "gpu-1-partition-0", true))),
			skip:  map[string]string{"a": "pods use the claim", "b": "pods use the claim"},
		},
		{
			name:  "alone on card 0 of an otherwise empty pool: card 0 is the fullest",
			pairs: pair(reservedOn("a", 0, "gpu-0-partition-0", false)),
			skip:  map[string]string{"a": "no other partly used card has a free 40Gi device"},
		},
		{
			name:  "alone on card 1 of an otherwise empty pool: moving to empty card 0 is not worthwhile",
			pairs: pair(reservedOn("a", 0, "gpu-1-partition-0", false)),
			skip:  map[string]string{"a": "no other partly used card has a free 40Gi device"},
		},
		{
			name: "on the full card 0 next to a half card 1: card 0 minus it ties with card 1 and wins by ID",
			pairs: flat(pair(reservedOn("a", 0, "gpu-0-partition-0", false)), pair(reservedOn("c", 1, "gpu-0-partition-1", true)),
				pair(reservedOn("d", 2, "gpu-1-partition-0", true))),
			skip: map[string]string{"a": "card GPU-B-0 is full"},
		},
		{
			name:  "next to a used card that is fuller: card 0 minus it is emptier but still the fullest",
			pairs: flat(pair(reservedOn("a", 0, "gpu-0-partition-0", false)), pair(reservedOn("c", 1, "gpu-1-full", true))),
			skip:  map[string]string{"a": "no other partly used card"},
		},
		{
			name: "namespace opted out: never",
			pairs: flat(pair(func() (v1alpha1.GPUAssignment, resourcev1.ResourceClaim) {
				ga, c := reservedOn("a", 0, "gpu-0-partition-0", false)
				setCondition(&ga, v1alpha1.ConditionNamespaceEnabled, metav1.ConditionFalse, v1alpha1.ReasonNamespaceDisabled, "")
				return ga, c
			}()), pair(reservedOn("b", 1, "gpu-1-partition-0", true))),
			skip: map[string]string{"a": "not enabled"},
		},
		{
			name:     "expiring within the interval: never",
			pairs:    flat(pair(reservedOn("a", 0, "gpu-0-partition-0", false)), pair(reservedOn("b", 1, "gpu-1-partition-0", true))),
			interval: 2 * day,
			skip:     map[string]string{"a": "expires within the interval"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in, gas, claims := moveCase(tc.pairs...)
			interval := tc.interval
			if interval == 0 {
				interval = time.Minute
			}
			best, skipped, err := chooseMove(ctx, in, testPoolB, gas, claims, moveNow, interval)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case tc.want == "" && best != nil:
				t.Errorf("chose %s (%s), want no move", best.Assignment.Name, best.Reason)
			case tc.want != "" && best == nil:
				t.Errorf("no move, want %s; skipped %+v", tc.want, skipped)
			case tc.want != "" && (best.Assignment.Name != tc.want || best.ToCard != tc.to):
				t.Errorf("chose %s to %s, want %s to %s", best.Assignment.Name, best.ToCard, tc.want, tc.to)
			}
			for name, why := range tc.skip {
				found := false
				for _, s := range skipped {
					if s.Assignment.Name == name {
						found = true
						if !strings.Contains(s.Reason, why) {
							t.Errorf("%s skipped because %q, want it to say %q", name, s.Reason, why)
						}
					}
				}
				if !found {
					t.Errorf("%s not skipped, want %q", name, why)
				}
			}
		})
	}
}

// TestEvaluateMoveDetails: the move frees the source card and leaves one
// partly used card instead of two.
func TestEvaluateMoveDetails(t *testing.T) {
	ga, claim := reservedOn("a", 0, "gpu-0-partition-0", false)
	in, _, _ := moveCase(flat(pair(ga, claim), pair(reservedOn("b", 1, "gpu-1-partition-0", true)))...)
	before, err := buildBefore(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	c, why, err := evaluateMove(context.Background(), in, before, &ga, &claim)
	if err != nil || c == nil {
		t.Fatalf("evaluateMove: %v %q", err, why)
	}
	if c.FromCard != testCardB || c.ToCard != testCardB1 || c.FromDevice != "gpu-0-partition-0" || c.ToDevice != "gpu-1-partition-1" {
		t.Errorf("move %s/%s to %s/%s, want %s/gpu-0-partition-0 to %s/gpu-1-partition-1", c.FromCard, c.FromDevice, c.ToCard, c.ToDevice, testCardB, testCardB1)
	}
	if c.PartlyBefore != 2 || c.PartlyAfter != 0 || !c.SourceEmpty || c.SourceLeft != 1 {
		t.Errorf("partly used %d -> %d, source empty %v (%v left), want 2 -> 0, empty, 1 left", c.PartlyBefore, c.PartlyAfter, c.SourceEmpty, c.SourceLeft)
	}
	if !strings.HasPrefix(c.Reason, "frees card "+testCardB) {
		t.Errorf("reason %q, want it to start with the freed card", c.Reason)
	}
}

// TestMoveIneligible: the checks made on the evaluator's view and again on
// the API server's copy right before the release (abandonment rules).
func TestMoveIneligible(t *testing.T) {
	base, baseClaim := reservedOn("a", 0, "gpu-0-partition-0", false)
	tests := []struct {
		name   string
		mutate func(*v1alpha1.GPUAssignment, *resourcev1.ResourceClaim) *resourcev1.ResourceClaim
		want   string
	}{
		{"eligible", func(*v1alpha1.GPUAssignment, *resourcev1.ResourceClaim) *resourcev1.ResourceClaim { return nil }, ""},
		{"a pod entry appeared", func(_ *v1alpha1.GPUAssignment, c *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry("late", "pod-late"))
			return c
		}, "pod late uses the claim"},
		{"consumers in the status", func(g *v1alpha1.GPUAssignment, _ *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			g.Status.Consumers = []string{"x"}
			return nil
		}, "pods use the claim"},
		{"not Reserved", func(g *v1alpha1.GPUAssignment, _ *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			g.Status.Phase = v1alpha1.PhasePending
			return nil
		}, "not Reserved"},
		{"deleting", func(g *v1alpha1.GPUAssignment, _ *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			now := metav1.NewTime(moveNow)
			g.DeletionTimestamp = &now
			return nil
		}, "being deleted"},
		{"expired", func(g *v1alpha1.GPUAssignment, _ *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			g.Status.Phase = v1alpha1.PhaseExpired
			return nil
		}, "has expired"},
		{"Expired condition with a Reserved phase", func(g *v1alpha1.GPUAssignment, _ *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			setCondition(g, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed, "")
			return nil
		}, "has expired"},
		{"a deletion date", func(g *v1alpha1.GPUAssignment, _ *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			at := metav1.NewTime(moveNow.Add(time.Hour))
			g.Status.DeleteAfter = &at
			return nil
		}, "has expired"},
		{"already moving", func(g *v1alpha1.GPUAssignment, _ *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			setCondition(g, v1alpha1.ConditionMoving, metav1.ConditionTrue, v1alpha1.ReasonReservationMoving, "")
			return nil
		}, "already moving"},
		{"expires soon", func(g *v1alpha1.GPUAssignment, _ *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			soon := metav1.NewTime(moveNow.Add(30 * time.Second))
			g.Status.ExpiresAt = &soon
			return nil
		}, "expires within the interval"},
		{"claim not allocated", func(_ *v1alpha1.GPUAssignment, c *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			c.Status.Allocation = nil
			return c
		}, "not allocated"},
		{"claim deleting", func(_ *v1alpha1.GPUAssignment, c *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			now := metav1.NewTime(moveNow)
			c.DeletionTimestamp = &now
			return c
		}, "claim is being deleted"},
		{"claim of another assignment", func(_ *v1alpha1.GPUAssignment, c *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			c.OwnerReferences[0].UID = "someone-else"
			return c
		}, "not controlled"},
		{"namespace opted out", func(g *v1alpha1.GPUAssignment, _ *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			setCondition(g, v1alpha1.ConditionNamespaceEnabled, metav1.ConditionFalse, v1alpha1.ReasonNamespaceDisabled, "")
			return nil
		}, "namespace is not enabled"},
		{"claim not reserved for it", func(_ *v1alpha1.GPUAssignment, c *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
			c.Status.ReservedFor = nil
			return c
		}, "not reserved for the assignment"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ga := base.DeepCopy()
			claim := baseClaim.DeepCopy()
			if c := tc.mutate(ga, claim); c != nil {
				claim = c
			}
			got := moveIneligible(ga, claim, moveNow, time.Minute)
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("moveIneligible = %q, want %q", got, tc.want)
			}
		})
	}
	if got := moveIneligible(&base, nil, moveNow, time.Minute); !strings.Contains(got, "claim is not found") {
		t.Errorf("without a claim: %q", got)
	}
}

// TestMoveSettingsFrom: the policy parameter keys override the flags when
// valid; invalid values are reported and ignored; the interval is bounded,
// and applied only while moves are on; without the gate moves stay off.
func TestMoveSettingsFrom(t *testing.T) {
	flags := moveSettings{On: false, Interval: 5 * time.Minute}
	on := moveSettings{On: true, Interval: 5 * time.Minute}
	tests := []struct {
		name     string
		flags    moveSettings
		gateOff  bool
		data     map[string]string
		want     moveSettings
		problems []string
	}{
		{"no keys", flags, false, nil, flags, nil},
		{"on", flags, false, map[string]string{MoveUnusedReservationsKey: "true"}, on, nil},
		{"on, longer interval, blanks and case", flags, false, map[string]string{MoveUnusedReservationsKey: " True ", MoveIntervalKey: " 20m"},
			moveSettings{On: true, Interval: 20 * time.Minute}, nil},
		{"off overrides an on flag", on, false, map[string]string{MoveUnusedReservationsKey: "false"}, flags, nil},
		{"empty values keep the flags", flags, false, map[string]string{MoveUnusedReservationsKey: "", MoveIntervalKey: ""}, flags, nil},
		{"invalid bool", on, false, map[string]string{MoveUnusedReservationsKey: "yes", MoveIntervalKey: "1m"},
			moveSettings{On: true, Interval: time.Minute}, []string{MoveUnusedReservationsKey}},
		{"invalid durations", flags, false, map[string]string{MoveUnusedReservationsKey: "true", MoveIntervalKey: "5"}, on, []string{MoveIntervalKey}},
		{"zero interval", on, false, map[string]string{MoveIntervalKey: "0s"}, on, []string{MoveIntervalKey}},
		{"negative interval", on, false, map[string]string{MoveIntervalKey: "-1m"}, on, []string{MoveIntervalKey}},
		{"1ns is raised to the floor", on, false, map[string]string{MoveIntervalKey: "1ns"},
			moveSettings{On: true, Interval: minMoveInterval}, []string{MoveIntervalKey}},
		{"a week is lowered to the cap", on, false, map[string]string{MoveIntervalKey: "168h"},
			moveSettings{On: true, Interval: maxMoveInterval}, []string{MoveIntervalKey}},
		{"the flag is bounded too", moveSettings{On: true, Interval: time.Nanosecond}, false, nil,
			moveSettings{On: true, Interval: minMoveInterval}, []string{flagIntervalProblem}},
		{"off: the key's interval is not applied", flags, false, map[string]string{MoveIntervalKey: "1ns"}, flags, nil},
		{"without the gate the key is ignored", flags, true, map[string]string{MoveUnusedReservationsKey: "true", MoveIntervalKey: "1ns"},
			flags, []string{gateProblem}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, problems := moveSettingsFrom(tc.data, tc.flags, !tc.gateOff)
			if got != tc.want {
				t.Errorf("settings = %+v, want %+v", got, tc.want)
			}
			if len(problems) != len(tc.problems) {
				t.Errorf("problems = %v, want keys %v", problems, tc.problems)
			}
			for _, k := range tc.problems {
				if problems[k] == "" {
					t.Errorf("no problem for %s: %v", k, problems)
				}
			}
		})
	}
}

// TestMoveNeedsGate: --move-unused-reservations=true without
// --serialize-per-pool is refused at start.
func TestMoveNeedsGate(t *testing.T) {
	cfg := Config{Pools: []string{"p.example.com"}, AllocationPodImage: "x", OptInLabel: "x", MaxDuration: time.Hour, MoveUnusedReservations: true}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "--serialize-per-pool=true") {
		t.Errorf("Validate without the gate: %v", err)
	}
	cfg.SerializePerPool = true
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate with the gate: %v", err)
	}
}

// TestMoveReleasePatch: the move's release is guarded by the claim's
// resourceVersion and removes the entry and the allocation together; it is
// refused for a claim with another entry.
func TestMoveReleasePatch(t *testing.T) {
	ga, claim := reservedOn("a", 0, "gpu-0-partition-0", false)
	claim.ResourceVersion = "4242"
	data, err := moveReleasePatch(&claim, &ga)
	if err != nil {
		t.Fatal(err)
	}
	var ops []jsonPatchOp
	if err := json.Unmarshal(data, &ops); err != nil {
		t.Fatal(err)
	}
	want := []jsonPatchOp{
		{Op: "test", Path: "/metadata/resourceVersion", Value: "4242"},
		{Op: "test", Path: "/status/reservedFor/0/uid", Value: string(ga.UID)},
		{Op: "remove", Path: "/status/reservedFor/0"},
		{Op: "remove", Path: "/status/allocation"},
	}
	if fmt.Sprint(ops) != fmt.Sprint(want) {
		t.Errorf("release patch %v, want %v", ops, want)
	}
	claim.Status.ReservedFor = append(claim.Status.ReservedFor, podEntry("p", "pod-p"))
	if _, err := moveReleasePatch(&claim, &ga); err == nil {
		t.Error("release patch for a claim a pod uses")
	}
}

// TestMovePendingPruned: a chosen move of an assignment that is gone is
// forgotten.
func TestMovePendingPruned(t *testing.T) {
	m := newMoveState(true, time.Minute, DefaultMoveQuotaGrace)
	m.pick("gone", moveRequest{Pool: "p", At: moveNow}, time.Minute)
	m.pick("live", moveRequest{Pool: "q", At: moveNow}, time.Minute)
	m.prune(map[types.UID]bool{"live": true})
	if _, ok := m.pending["gone"]; ok {
		t.Error("the move of a deleted assignment is kept")
	}
	if _, ok := m.pending["live"]; !ok {
		t.Error("the move of a live assignment is dropped")
	}
}

// TestMoveRateLimit: one move per pool per interval; pools are independent;
// a chosen move is taken once, and not after its TTL.
func TestMoveRateLimit(t *testing.T) {
	m := newMoveState(true, time.Minute, DefaultMoveQuotaGrace)
	if !m.mayPick("p", moveNow, time.Minute) {
		t.Fatal("a pool without moves may not move")
	}
	m.pick("uid-a", moveRequest{Pool: "p", At: moveNow}, time.Minute)
	for _, tc := range []struct {
		pool  string
		after time.Duration
		want  bool
	}{{"p", 0, false}, {"p", 59 * time.Second, false}, {"p", time.Minute, true}, {"q", 0, true}} {
		if got := m.mayPick(tc.pool, moveNow.Add(tc.after), time.Minute); got != tc.want {
			t.Errorf("mayPick(%s, +%s) = %v, want %v", tc.pool, tc.after, got, tc.want)
		}
	}
	if _, ok := m.take("uid-a", moveNow.Add(time.Second)); !ok {
		t.Error("the chosen move is not taken")
	}
	if _, ok := m.take("uid-a", moveNow.Add(time.Second)); ok {
		t.Error("the chosen move is taken twice")
	}
	m.pick("uid-b", moveRequest{Pool: "q", At: moveNow}, time.Minute)
	if _, ok := m.take("uid-b", moveNow.Add(moveRequestTTL+time.Second)); ok {
		t.Error("a stale move is taken")
	}
}

// TestMoveSettingUpdate: the effective setting follows the ConfigMap, back
// to the flags when the keys go away.
func TestMoveSettingUpdate(t *testing.T) {
	m := newMoveState(false, 5*time.Minute, DefaultMoveQuotaGrace)
	ctx := context.Background()
	if s := m.update(ctx, map[string]string{MoveUnusedReservationsKey: "true", MoveIntervalKey: "20s"}, true); !s.On || s.Interval != 20*time.Second {
		t.Errorf("with the keys: %+v", s)
	}
	select {
	case <-m.wake:
	default:
		t.Error("a change of the interval does not wake the timer")
	}
	if s := m.update(ctx, map[string]string{MoveUnusedReservationsKey: "maybe"}, true); s.On || s.Interval != 5*time.Minute {
		t.Errorf("with an invalid key: %+v, want the flags", s)
	}
	if m.logged[MoveUnusedReservationsKey] != "maybe" {
		t.Errorf("invalid value not remembered as logged: %v", m.logged)
	}
	m.update(ctx, nil, true)
	if len(m.logged) != 0 || m.interval() != 5*time.Minute {
		t.Errorf("after the keys went away: logged %v, interval %s", m.logged, m.interval())
	}
}

// TestQueueViewMoving: a moving assignment holds its pool while its old
// claim is still reserved or deleted and before the new one exists; once
// the new claim exists it is in flight as any claim waiting for the
// scheduler. poolBusy reports it.
func TestQueueViewMoving(t *testing.T) {
	const pool = testPoolB
	moving := func() v1alpha1.GPUAssignment {
		ga := queueAssignment("moving", pool, 0, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
		setCondition(&ga, v1alpha1.ConditionMoving, metav1.ConditionTrue, v1alpha1.ReasonReservationMoving, "")
		return ga
	}
	self := queueAssignment("self", pool, 5, v1alpha1.PhasePending, "")
	lim := queueLimit{Now: moveNow}
	for _, tc := range []struct {
		name  string
		claim func(*v1alpha1.GPUAssignment) *resourcev1.ResourceClaim
	}{
		{"old claim still reserved", func(g *v1alpha1.GPUAssignment) *resourcev1.ResourceClaim { return queueClaim(g, true) }},
		{"no claim", func(*v1alpha1.GPUAssignment) *resourcev1.ResourceClaim { return nil }},
		{"new claim waiting", func(g *v1alpha1.GPUAssignment) *resourcev1.ResourceClaim { return queueClaim(g, false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ga := moving()
			claims := map[types.NamespacedName]*resourcev1.ResourceClaim{}
			if c := tc.claim(&ga); c != nil {
				claims[types.NamespacedName{Namespace: ga.Namespace, Name: c.Name}] = c
			}
			v := buildQueueView(&self, pool, []v1alpha1.GPUAssignment{ga, self}, claims, nil, lim)
			if got := names(v.InFlight); len(got) != 1 || got[0] != "moving" {
				t.Errorf("in flight %v, want [moving]", got)
			}
			if busy := poolBusy(v); !strings.Contains(busy, "moving of the pool is in flight") {
				t.Errorf("poolBusy = %q", busy)
			}
		})
	}
	// Not moving and reserved: nothing holds the pool.
	ga := queueAssignment("reserved", pool, 0, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	claims := map[types.NamespacedName]*resourcev1.ResourceClaim{{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}: queueClaim(&ga, true)}
	if v := buildQueueView(&v1alpha1.GPUAssignment{}, pool, []v1alpha1.GPUAssignment{ga}, claims, nil, lim); poolBusy(v) != "" {
		t.Errorf("a reserved pool is busy: %q", poolBusy(v))
	}

	// A move this process started that the cache does not show yet.
	q := &poolQueue{moving: map[types.NamespacedName]movingEntry{{Namespace: ga.Namespace, Name: ga.Name}: {uid: ga.UID, at: moveNow}}}
	v := buildQueueView(&self, pool, []v1alpha1.GPUAssignment{ga, self}, claims, nil, lim)
	addMoving(&v, q, []v1alpha1.GPUAssignment{ga, self}, self.UID, lim)
	if got := names(v.InFlight); len(got) != 1 || got[0] != "reserved" {
		t.Errorf("in flight with a started move %v, want [reserved]", got)
	}
	// Its own move does not hold an assignment back.
	v = buildQueueView(&ga, pool, []v1alpha1.GPUAssignment{ga, self}, claims, nil, lim)
	addMoving(&v, q, []v1alpha1.GPUAssignment{ga, self}, ga.UID, lim)
	if len(v.InFlight) != 0 {
		t.Errorf("an assignment waits for its own move: %v", names(v.InFlight))
	}
}

// TestPartlyUsedCards counts the used cards that still have a free device.
func TestPartlyUsedCards(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		devices []string
		want    int
	}{
		{nil, 0},
		{[]string{"gpu-0-partition-0"}, 1},
		{[]string{"gpu-0-partition-0", "gpu-1-partition-1"}, 2},
		{[]string{"gpu-0-partition-0", "gpu-0-partition-1"}, 0},
		{[]string{"gpu-0-full", "gpu-1-partition-0"}, 1},
	} {
		var claims []resourcev1.ResourceClaim
		for i, d := range tc.devices {
			_, c := reservedOn(fmt.Sprintf("c%d", i), i, d, false)
			claims = append(claims, c)
		}
		p, err := inventory.Build(ctx, poolBClass(), testDriverB, poolBSliceItems(), claims,
			inventory.Options{ProductAttribute: testProductAttribute, CardAttribute: testCardAttribute})
		if err != nil {
			t.Fatal(err)
		}
		if got := partlyUsedCards(p); got != tc.want {
			t.Errorf("devices %v: %d partly used cards, want %d", tc.devices, got, tc.want)
		}
	}
}

// TestMoveMetricRegistered: every result of every pool of the suite's
// controller starts at zero.
func TestMoveMetricRegistered(t *testing.T) {
	f := gather(t)[metricReservationMoves]
	if f == nil {
		t.Fatalf("metric %s is not registered", metricReservationMoves)
	}
	sets := labelSets(f)
	for _, p := range testPools {
		for _, r := range []string{moveMoved, moveAbandoned, moveFailed} {
			want := "pool=" + p + ",result=" + r
			found := false
			for _, s := range sets {
				found = found || s == want
			}
			if !found {
				t.Errorf("%s has no series %s: %v", metricReservationMoves, want, sets)
			}
		}
	}
}

// TestMoveVerdict: whether the normal path's verdict ends a move. A pod
// belongs to the new claim on the API server's clock only (its creation
// against the claim's), whatever the controller's clock says; past the cap
// every verdict is final, with or without a pod.
func TestMoveVerdict(t *testing.T) {
	server := moveNow
	claim := &claimObservation{uid: "new-claim", created: server}
	owned := &podObservation{uid: "new-pod", created: server}
	older := &podObservation{uid: "other", created: server.Add(-time.Minute)}
	terminating := &podObservation{uid: "new-pod", created: server, terminating: true}
	startPod := &podObservation{uid: "old-pod", created: server}
	const capd = 2 * time.Minute
	for _, tc := range []struct {
		name    string
		reason  string
		pod     *podObservation
		claim   *claimObservation
		elapsed time.Duration
		want    bool
	}{
		// The controller's clock 2s ahead of the server's: only the
		// creation times count, so the pod is still the new claim's.
		// Ownership reads only the API server's creation times: a pod
		// created in the claim's second is the claim's, however long the
		// move has run on the controller's clock.
		{"pod created with the claim, move 2s old", v1alpha1.ReasonUnschedulable, owned, claim, 2 * time.Second, true},
		{"pod created with the claim, move 90s old", v1alpha1.ReasonUnschedulable, owned, claim, 90 * time.Second, true},
		{"pod older than the new claim", v1alpha1.ReasonUnschedulable, older, claim, time.Second, false},
		{"terminating new pod before the cap", v1alpha1.ReasonUnschedulable, terminating, claim, time.Second, false},
		{"the pod that existed at the start", v1alpha1.ReasonUnschedulable, startPod, claim, time.Second, false},
		{"pod seen on the released claim", v1alpha1.ReasonUnschedulable, owned, &claimObservation{uid: "old-claim", created: server}, time.Second, false},
		{"unschedulable with no pod", v1alpha1.ReasonUnschedulable, nil, nil, time.Second, false},
		{"unschedulable at the cap, pod not owned", v1alpha1.ReasonUnschedulable, older, claim, capd, true},
		{"terminating new pod at the cap", v1alpha1.ReasonUnschedulable, terminating, claim, capd, true},
		{"no pod at all at the cap", v1alpha1.ReasonWaitingForAllocation, nil, nil, capd, true},
		{"waiting before the cap", v1alpha1.ReasonWaitingForAllocation, nil, nil, time.Minute, false},
		{"queued before the cap", v1alpha1.ReasonQueued, nil, nil, time.Minute, false},
		{"no capacity within the grace", v1alpha1.ReasonNoCapacity, nil, nil, time.Second, false},
		{"no capacity after the grace", v1alpha1.ReasonNoCapacity, nil, nil, DefaultMoveQuotaGrace, true},
		{"quota within the grace", v1alpha1.ReasonQuotaExceeded, nil, nil, time.Second, false},
		{"quota after the grace", v1alpha1.ReasonQuotaExceeded, nil, nil, DefaultMoveQuotaGrace, true},
		{"pod refused within the grace", v1alpha1.ReasonPodRejected, nil, nil, time.Second, false},
		{"no pool access", v1alpha1.ReasonNoPoolAccess, nil, nil, 0, true},
	} {
		v := moveVerdict{Reason: tc.reason, Pod: tc.pod, Claim: tc.claim, OldClaim: "old-claim", OldPod: "old-pod", Elapsed: tc.elapsed, Cap: capd, Grace: DefaultMoveQuotaGrace}
		if got := v.stable(); got != tc.want {
			t.Errorf("%s: stable = %v, want %v", tc.name, got, tc.want)
		}
	}

	// After a restart nothing is known of the old claim and pod:
	// Unschedulable waits for the cap.
	restart := moveVerdict{Reason: v1alpha1.ReasonUnschedulable, Pod: owned, Claim: claim, Elapsed: time.Minute, Cap: capd}
	if restart.stable() {
		t.Error("after a restart: Unschedulable is final before the cap")
	}
	restart.Elapsed = capd
	if !restart.stable() {
		t.Error("after a restart: Unschedulable is not final at the cap")
	}

	// podOwned: with no pod recorded at the start, a pod of the claim's
	// second is the claim's; without the claim nothing is owned.
	sameSecond := moveVerdict{Pod: &podObservation{uid: "p", created: server.Add(500 * time.Millisecond)}, Claim: claim, OldClaim: "old-claim"}
	if !sameSecond.podOwned() {
		t.Error("a same-second pod with no recorded start pod is not owned")
	}
	if (moveVerdict{Pod: owned, OldClaim: "old-claim"}).podOwned() {
		t.Error("a pod is owned without a claim")
	}
}

// TestMoveDecisionCap: the cap leaves a late pod its whole unschedulable
// window after the longer of that window and the grace.
func TestMoveDecisionCap(t *testing.T) {
	r := &GPUAssignmentReconciler{cfg: Config{UnschedulableAfter: time.Minute}, moves: newMoveState(false, time.Minute, DefaultMoveQuotaGrace)}
	if got, want := r.moveDecisionCap(), DefaultMoveQuotaGrace+time.Minute; got != want {
		t.Errorf("cap = %s, want %s", got, want)
	}
	r.cfg.UnschedulableAfter = 10 * time.Minute
	if got := r.moveDecisionCap(); got != 20*time.Minute {
		t.Errorf("cap with a long window = %s, want 20m", got)
	}
}

// TestQueueViewMoveHold: a moving assignment holds its pool past the
// serialize timeout, within the hold bound (cap + timeout) from the start
// of the move, and is timed out past it; the same for a move this process
// started that the view does not show.
func TestQueueViewMoveHold(t *testing.T) {
	const pool = testPoolB
	now := moveNow
	lim := queueLimit{Now: now, Timeout: time.Second, MoveHold: 10 * time.Second}
	self := queueAssignment("self", pool, 5, v1alpha1.PhasePending, "")
	for _, tc := range []struct {
		name    string
		started time.Duration
		held    bool
	}{
		{"within the timeout", 500 * time.Millisecond, true},
		{"past the timeout, within the bound", 5 * time.Second, true},
		{"at the bound", 10 * time.Second, false},
		{"past the bound", time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ga := queueAssignment("moving", pool, 0, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
			ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionMoving, Status: metav1.ConditionTrue,
				Reason: v1alpha1.ReasonReservationMoving, LastTransitionTime: metav1.NewTime(now.Add(-tc.started))})
			v := buildQueueView(&self, pool, []v1alpha1.GPUAssignment{ga, self}, map[types.NamespacedName]*resourcev1.ResourceClaim{}, nil, lim)
			if got := len(v.InFlight) == 1; got != tc.held {
				t.Errorf("status: in flight %v, timed out %v; want held %v", names(v.InFlight), names(v.TimedOut), tc.held)
			}
			if !tc.held && (len(v.TimedOut) != 1 || poolBusy(v) == "") {
				t.Errorf("status: timed out %v, want the move there (still reported busy for moves)", names(v.TimedOut))
			}

			plain := queueAssignment("moving", pool, 0, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
			q := &poolQueue{moving: map[types.NamespacedName]movingEntry{{Namespace: plain.Namespace, Name: plain.Name}: {uid: plain.UID, at: now.Add(-tc.started)}}}
			claims := map[types.NamespacedName]*resourcev1.ResourceClaim{{Namespace: plain.Namespace, Name: ClaimName(plain.Name)}: queueClaim(&plain, true)}
			v = buildQueueView(&self, pool, []v1alpha1.GPUAssignment{plain, self}, claims, nil, lim)
			addMoving(&v, q, []v1alpha1.GPUAssignment{plain, self}, self.UID, lim)
			if got := len(v.InFlight) == 1; got != tc.held {
				t.Errorf("moving list: in flight %v, timed out %v; want held %v", names(v.InFlight), names(v.TimedOut), tc.held)
			}
			if busy := poolBusy(v); busy == "" {
				t.Errorf("moving list: the pool is not busy (in flight %v, timed out %v): a second move could start", names(v.InFlight), names(v.TimedOut))
			}
		})
	}
}

// TestFailedMoveCorrected: a MoveFailed verdict is corrected only by a
// reservation on the target card, on another device, within the window.
func TestFailedMoveCorrected(t *testing.T) {
	f := failedMove{fromCard: testCardB, fromPool: testSlicePool, fromDevice: "gpu-0-partition-0", toCard: testCardB1, at: moveNow}
	on := func(card, pool, device string) *v1alpha1.GPUAssignment {
		return &v1alpha1.GPUAssignment{Status: v1alpha1.GPUAssignmentStatus{Card: card, ResourcePool: pool, Device: device}}
	}
	for _, tc := range []struct {
		name  string
		ga    *v1alpha1.GPUAssignment
		after time.Duration
		want  bool
	}{
		{"target card", on(testCardB1, testSlicePool, "gpu-1-partition-1"), time.Minute, true},
		{"source card, other device", on(testCardB, testSlicePool, "gpu-0-partition-1"), time.Minute, false},
		{"same device", on(testCardB, testSlicePool, "gpu-0-partition-0"), time.Minute, false},
		{"target card, too late", on(testCardB1, testSlicePool, "gpu-1-partition-1"), 10 * time.Minute, false},
	} {
		if got := failedMoveCorrected(f, tc.ga, moveNow.Add(tc.after), 5*time.Minute); got != tc.want {
			t.Errorf("%s: corrected = %v, want %v", tc.name, got, tc.want)
		}
	}
	if failedMoveCorrected(failedMove{fromDevice: "x", at: moveNow}, on(testCardB1, testSlicePool, "y"), moveNow, time.Minute) {
		t.Error("corrected without a known target card")
	}
}

// setFault installs the suite's fault (nil removes it).
func (m *moveState) setFault(f func(ga *v1alpha1.GPUAssignment) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fault = f
}

// setQuotaGrace changes Config.MoveQuotaGrace of the running controller.
func (m *moveState) setQuotaGrace(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.grace = d
}

// TestMoveCorrectionWindow: unset, the window is the serialize timeout or
// the decision cap, whichever is longer; set, it is the setting; a negative
// setting is refused.
func TestMoveCorrectionWindow(t *testing.T) {
	r := &GPUAssignmentReconciler{
		cfg:    Config{UnschedulableAfter: time.Minute},
		moves:  newMoveState(false, time.Minute, DefaultMoveQuotaGrace),
		queues: newPoolQueues(true, 10*time.Minute),
	}
	if got := r.moveCorrectionWindow(); got != 10*time.Minute {
		t.Errorf("default with a long serialize timeout = %s, want 10m", got)
	}
	r.queues = newPoolQueues(true, 2*time.Second)
	if got, want := r.moveCorrectionWindow(), r.moveDecisionCap(); got != want {
		t.Errorf("default with a short serialize timeout = %s, want the cap %s", got, want)
	}
	r.moves.correction = time.Hour
	if got := r.moveCorrectionWindow(); got != time.Hour {
		t.Errorf("set = %s, want 1h", got)
	}
	cfg := Config{Pools: []string{"p.example.com"}, AllocationPodImage: "x", OptInLabel: "x", MaxDuration: time.Hour, MoveCorrectionWindow: -time.Second}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "correction window") {
		t.Errorf("Validate with a negative window: %v", err)
	}
	if testReconciler.moveCorrectionWindow() != time.Minute {
		t.Errorf("the suite's window = %s, want 1m", testReconciler.moveCorrectionWindow())
	}
}

// TestFailedMoveRecord: a verdict given without the move's entry (a second,
// stale reconcile) does not replace a record that knows the target; a
// record is dropped only if it is still the one recorded at.
func TestFailedMoveRecord(t *testing.T) {
	m := newMoveState(false, time.Minute, DefaultMoveQuotaGrace)
	first := failedMove{fromCard: testCardB, fromDevice: "gpu-0-partition-0", toCard: testCardB1, at: moveNow}
	m.recordFailed("a", first)
	m.recordFailed("a", failedMove{fromCard: testCardB, fromDevice: "gpu-0-partition-0", at: moveNow.Add(time.Second)})
	if f, ok := m.peekFailed("a"); !ok || f.toCard != testCardB1 {
		t.Fatalf("record after a verdict without the target: %+v %v, want the first", f, ok)
	}
	m.dropFailed("a", moveNow.Add(time.Second))
	if _, ok := m.peekFailed("a"); !ok {
		t.Fatal("a drop for another verdict removed the record")
	}
	m.dropFailed("a", moveNow)
	if _, ok := m.peekFailed("a"); ok {
		t.Fatal("the record is kept after its drop")
	}
}
