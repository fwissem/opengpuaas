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
		ga.Status.ExpiresAt = &metav1.Time{Time: end}
		return ga
	}
	// A reservation that predates status.node, found by the card it holds.
	byCard := held("by-card", "", t1)
	byCard.Status.ResourcePool, byCard.Status.Device = "pool-of-n1", "gpu-1-p0"
	cards := []inventory.Card{{ID: "c1", Node: "n1", Unmanaged: true,
		Members: []inventory.Device{{Name: "gpu-1-p0", Pool: "pool-of-n1"}}}}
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
			facts: NodeFacts{Pool: "pool-a", Cards: cards, Unmanaged: map[string]bool{"n1": true},
				Reservations:      []v1alpha1.GPUReservation{held("a", "n1", t2), byCard, held("elsewhere", "n2", t2.Add(time.Hour))},
				ReservationsKnown: true, GPUPods: noPods},
			expected: []v1alpha1.UnmanagedNodeStatus{{Node: "n1", Phase: v1alpha1.NodePhaseDraining,
				Reservations: 2, LastEnd: &metav1.Time{Time: t2}}},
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
			expected: []v1alpha1.UnmanagedNodeStatus{{Node: "n1", Phase: v1alpha1.NodePhaseReturning,
				GPUPods: 2, Pods: []string{"apps/train-0", "apps/train-1"}}},
		},
		{
			name: "returning lists at most the first pods",
			facts: NodeFacts{Pool: "pool-a", Stored: stored("n1", v1alpha1.NodePhaseReturning),
				Unmanaged: map[string]bool{}, ReservationsKnown: true,
				GPUPods: func(string) ([]string, error) {
					return []string{"a/0", "a/1", "a/2", "a/3", "a/4", "a/5", "a/6", "a/7", "a/8", "a/9"}, nil
				}},
			expected: []v1alpha1.UnmanagedNodeStatus{{Node: "n1", Phase: v1alpha1.NodePhaseReturning,
				GPUPods: 10, Pods: []string{"a/0", "a/1", "a/2", "a/3", "a/4", "a/5", "a/6", "a/7"}}},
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

// endless makes ga an approved, active Lifetime, which never ends.
func endless(ga v1alpha1.GPUReservation) v1alpha1.GPUReservation {
	ga.Spec.Kind = v1alpha1.KindLifetime
	ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved}
	ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionLifetime, Status: metav1.ConditionTrue}}
	return ga
}
