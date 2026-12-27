package pools

import (
	"errors"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

func TestUnmanagedNodes(t *testing.T) {
	t1 := time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC)
	t2 := t1.Add(90 * time.Minute)
	held := func(name, node string, end time.Time) v1alpha1.GPUReservation {
		ga := v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-a"},
			Spec: v1alpha1.GPUReservationSpec{Pool: "pool-a"}}
		ga.Status.Phase, ga.Status.Device, ga.Status.Node = v1alpha1.PhaseReserved, "gpu-0", node
		ga.Status.ClaimName = "gpur-" + name
		ga.Status.ExpiresAt = &metav1.Time{Time: end}
		return ga
	}
	// A reservation still Pending: its claim may be allocated already.
	pending := held("pending", "", t2)
	pending.Status.Phase, pending.Status.Device = v1alpha1.PhasePending, ""
	// One being released keeps its end, past by now (C5).
	releasing := held("releasing", "n1", t1)
	releasing.Status.Phase = v1alpha1.PhaseReleasing
	// A reservation that predates status.node, found by the card it holds.
	byCard := held("by-card", "", t1)
	byCard.Status.ResourcePool, byCard.Status.Device = "pool-of-n1", "gpu-1-p0"
	cards := []inventory.Card{{ID: "c1", Node: "n1", Unmanaged: true,
		Members: []inventory.Device{{Name: "gpu-1-p0", Pool: "pool-of-n1"}}}}
	poolCards := map[string][]inventory.Card{"pool-a": cards}
	stored := func(node string, phase v1alpha1.UnmanagedNodePhase) []v1alpha1.UnmanagedNodeStatus {
		return []v1alpha1.UnmanagedNodeStatus{{Node: node, Phase: phase}}
	}
	noPods := func(string) ([]string, error) { return nil, nil }
	errPods := errors.New("pods unreadable")

	tests := []struct {
		name     string
		facts    NodeFacts
		expected []v1alpha1.UnmanagedNodeStatus
		wantErr  bool
	}{
		{
			name: "draining with two reservations, the last end published",
			facts: NodeFacts{Pool: "pool-a", Cards: cards, PoolCards: poolCards, Unmanaged: map[string]bool{"n1": true},
				Reservations:      []v1alpha1.GPUReservation{held("a", "n1", t2), byCard, held("elsewhere", "n2", t2.Add(time.Hour))},
				ReservationsKnown: true, GPUPods: noPods},
			expected: []v1alpha1.UnmanagedNodeStatus{{Node: "n1", Phase: v1alpha1.NodePhaseDraining,
				Reservations: 2, LastEnd: &metav1.Time{Time: t2}}},
		},
		{
			// E17: labelled just before the allocation, the claim is allocated
			// while its reservation is still Pending, with no device.
			name: "label just before allocation: the claim allocated on the node drains it",
			facts: NodeFacts{Pool: "pool-a", Cards: cards, Unmanaged: map[string]bool{"n1": true},
				Reservations: []v1alpha1.GPUReservation{pending}, ReservationsKnown: true,
				Claims: map[string]string{"team-a/gpur-pending": "n1"}, GPUPods: noPods},
			expected: []v1alpha1.UnmanagedNodeStatus{{Node: "n1", Phase: v1alpha1.NodePhaseDraining,
				Reservations: 1, LastEnd: &metav1.Time{Time: t2}}},
		},
		{
			name: "label just after allocation: the reservation and its claim count once",
			facts: NodeFacts{Pool: "pool-a", Cards: cards, Unmanaged: map[string]bool{"n1": true},
				Reservations: []v1alpha1.GPUReservation{held("a", "n1", t2)}, ReservationsKnown: true,
				Claims: map[string]string{"team-a/gpur-a": "n1", "team-a/gpur-other": "n2"}, GPUPods: noPods},
			expected: []v1alpha1.UnmanagedNodeStatus{{Node: "n1", Phase: v1alpha1.NodePhaseDraining,
				Reservations: 1, LastEnd: &metav1.Time{Time: t2}}},
		},
		{
			// E10: a claim still allocated after its reservation is gone.
			name: "a claim with no reservation drains the node, its end unknown",
			facts: NodeFacts{Pool: "pool-a", Cards: cards, Unmanaged: map[string]bool{"n1": true},
				ReservationsKnown: true, Claims: map[string]string{"team-b/orphan": "n1"}, GPUPods: noPods},
			expected: []v1alpha1.UnmanagedNodeStatus{{Node: "n1", Phase: v1alpha1.NodePhaseDraining, Reservations: 1}},
		},
		{
			name: "a reservation being released keeps its end, even past",
			facts: NodeFacts{Pool: "pool-a", Cards: cards, Unmanaged: map[string]bool{"n1": true},
				Reservations: []v1alpha1.GPUReservation{releasing}, ReservationsKnown: true, GPUPods: noPods},
			expected: []v1alpha1.UnmanagedNodeStatus{{Node: "n1", Phase: v1alpha1.NodePhaseDraining,
				Reservations: 1, LastEnd: &metav1.Time{Time: t1}}},
		},
		{
			name: "draining with a reservation that never ends has no last end",
			facts: NodeFacts{Pool: "pool-a", Cards: cards, Unmanaged: map[string]bool{"n1": true},
				Reservations:      []v1alpha1.GPUReservation{held("a", "n1", t2), endless(held("life", "n1", t1))},
				ReservationsKnown: true, GPUPods: noPods},
			expected: []v1alpha1.UnmanagedNodeStatus{{Node: "n1", Phase: v1alpha1.NodePhaseDraining, Reservations: 2}},
		},
		{
			name: "none left: unmanaged",
			facts: NodeFacts{Pool: "pool-a", Cards: cards, Stored: stored("n1", v1alpha1.NodePhaseDraining),
				Unmanaged: map[string]bool{"n1": true}, ReservationsKnown: true, GPUPods: noPods},
			expected: stored("n1", v1alpha1.NodePhaseUnmanaged),
		},
		{
			name: "a stored node keeps its phase when its slices are gone",
			facts: NodeFacts{Pool: "pool-a", Stored: stored("n1", v1alpha1.NodePhaseUnmanaged),
				Unmanaged: map[string]bool{"n1": true}, ReservationsKnown: true, GPUPods: noPods},
			expected: stored("n1", v1alpha1.NodePhaseUnmanaged),
		},
		{
			name: "back to managed while a pod uses nvidia.com/gpu: returning",
			facts: NodeFacts{Pool: "pool-a", Stored: stored("n1", v1alpha1.NodePhaseUnmanaged),
				Unmanaged: map[string]bool{}, ReservationsKnown: true,
				GPUPods: func(node string) ([]string, error) {
					if node != "n1" {
						t.Errorf("pods read on %s, want n1", node)
					}
					return []string{"apps/train-0", "apps/train-1"}, nil
				}},
			expected: []v1alpha1.UnmanagedNodeStatus{{Node: "n1", Phase: v1alpha1.NodePhaseReturning, GPUPods: 2}},
		},
		{
			name: "returning clear: the node leaves the list",
			facts: NodeFacts{Pool: "pool-a", Stored: stored("n1", v1alpha1.NodePhaseReturning),
				Unmanaged: map[string]bool{}, ReservationsKnown: true, GPUPods: noPods},
			expected: nil,
		},
		{
			name: "unreadable pods: no phase change",
			facts: NodeFacts{Pool: "pool-a", Stored: stored("n1", v1alpha1.NodePhaseUnmanaged),
				Unmanaged: map[string]bool{}, ReservationsKnown: true,
				GPUPods: func(string) ([]string, error) { return nil, errPods }},
			expected: stored("n1", v1alpha1.NodePhaseUnmanaged),
			wantErr:  true,
		},
		{
			name: "unreadable reservations: no phase change",
			facts: NodeFacts{Pool: "pool-a", Cards: cards, Stored: stored("n1", v1alpha1.NodePhaseDraining),
				Unmanaged: map[string]bool{"n1": true}, ReservationsKnown: false, GPUPods: noPods},
			expected: stored("n1", v1alpha1.NodePhaseDraining),
		},
		{
			name: "unreadable reservations: a new node gets no phase yet",
			facts: NodeFacts{Pool: "pool-a", Cards: cards, Unmanaged: map[string]bool{"n1": true},
				ReservationsKnown: false, GPUPods: noPods},
			expected: nil,
		},
		{
			name: "unreadable labels: no phase change",
			facts: NodeFacts{Pool: "pool-a", Stored: stored("n1", v1alpha1.NodePhaseUnmanaged),
				Unmanaged: nil, ReservationsKnown: true, GPUPods: noPods},
			expected: stored("n1", v1alpha1.NodePhaseUnmanaged),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := UnmanagedNodes(tt.facts)
			if (err != nil) != tt.wantErr {
				t.Errorf("UnmanagedNodes error = %v, want an error: %v", err, tt.wantErr)
			}
			if !equality.Semantic.DeepEqual(got, tt.expected) {
				t.Errorf("UnmanagedNodes = %+v, want %+v", got, tt.expected)
			}
		})
	}
}

// TestUnmanagedNodesSameInEveryPool (review C2): a node with cards of two
// pools shows the same holders in both, whichever pool's card or claim
// holds the node, so that part 3 reads one answer per node.
func TestUnmanagedNodesSameInEveryPool(t *testing.T) {
	cardA := inventory.Card{ID: "a0", Node: "n1", Unmanaged: true, Members: []inventory.Device{{Name: "a0-p0", Pool: "rp-a"}}}
	cardB := inventory.Card{ID: "b0", Node: "n1", Unmanaged: true, Members: []inventory.Device{{Name: "b0-p0", Pool: "rp-b"}}}
	// Pool b's reservation predates status.node: found by its card only.
	ga := v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "team-b"},
		Spec: v1alpha1.GPUReservationSpec{Pool: "pool-b", Duration: &metav1.Duration{Duration: time.Hour}}}
	ga.Status.Phase, ga.Status.ResourcePool, ga.Status.Device, ga.Status.ClaimName = v1alpha1.PhaseReserved, "rp-b", "b0-p0", "gpur-b"
	ga.CreationTimestamp = metav1.NewTime(time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC))
	// The claim left by a deleted reservation has no known end.
	want := []v1alpha1.UnmanagedNodeStatus{{Node: "n1", Phase: v1alpha1.NodePhaseDraining, Reservations: 2}}
	for pool, card := range map[string]inventory.Card{"pool-a": cardA, "pool-b": cardB} {
		got, err := UnmanagedNodes(NodeFacts{Pool: pool, Cards: []inventory.Card{card},
			PoolCards: map[string][]inventory.Card{"pool-a": {cardA}, "pool-b": {cardB}},
			Unmanaged: map[string]bool{"n1": true}, Reservations: []v1alpha1.GPUReservation{ga}, ReservationsKnown: true,
			Claims:  map[string]string{"team-c/orphan": "n1"},
			GPUPods: func(string) ([]string, error) { return nil, nil }})
		if err != nil || !equality.Semantic.DeepEqual(got, want) {
			t.Errorf("pool %s: UnmanagedNodes = %+v, %v; want %+v", pool, got, err, want)
		}
	}
}

// endless makes ga an approved, active Lifetime, which never ends.
func endless(ga v1alpha1.GPUReservation) v1alpha1.GPUReservation {
	ga.Spec.Kind = v1alpha1.KindLifetime
	ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved}
	ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionLifetime, Status: metav1.ConditionTrue}}
	return ga
}
