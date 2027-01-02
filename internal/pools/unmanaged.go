package pools

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// NodeFacts are what one pool's status.unmanagedNodes is computed from.
type NodeFacts struct {
	// Pool is the pool's name.
	Pool string
	// Stored is the pool's status.unmanagedNodes as last published.
	Stored []v1alpha1.UnmanagedNodeStatus
	// Cards are the pool's cards on nodes outside OpenGPUaaS
	// (inventory.Pool.Unmanaged); nil without an inventory. They decide
	// which nodes the pool lists.
	Cards []inventory.Card
	// PoolCards are every pool's cards outside OpenGPUaaS, by pool: a
	// reservation is found by the card it holds in any pool, so that every
	// pool counts the same holders on a node (review C2).
	PoolCards map[string][]inventory.Card
	// Claims are the allocated claims of the GPU drivers, as namespace/name,
	// and the node of their devices (E10, E17: a claim may be allocated
	// before its reservation records a device, or outlive it).
	Claims map[string]string
	// Unmanaged are the nodes labelled outside OpenGPUaaS; nil: unknown.
	Unmanaged map[string]bool
	// Reservations are every GPUReservation; ReservationsKnown is false when
	// they could not be listed.
	Reservations      []v1alpha1.GPUReservation
	ReservationsKnown bool
	// GPUPods returns the pods on a node that request a device-plugin GPU, as
	// sorted namespace/name.
	GPUPods func(node string) ([]string, error)
}

// UnmanagedNodes computes a pool's status.unmanagedNodes: each node of its
// cards labelled outside OpenGPUaaS is Draining while a reservation or a
// claim holds a device there (draining), else Unmanaged; a published node
// back to managed is
// Returning while pods on it request a device-plugin GPU, and leaves the list
// once none is left. Unknown or unreadable figures are no evidence (E13):
// the node keeps its published entry, or gets none yet. A published node
// stays while labelled, even when its slices are gone (the whole-card stack
// withdraws them). The error joins the pod reads that failed.
func UnmanagedNodes(f NodeFacts) ([]v1alpha1.UnmanagedNodeStatus, error) {
	if f.Unmanaged == nil {
		return f.Stored, nil
	}
	stored := make(map[string]v1alpha1.UnmanagedNodeStatus, len(f.Stored))
	for _, st := range f.Stored {
		stored[st.Node] = st
	}
	nodes := map[string]bool{}
	for node := range stored {
		nodes[node] = true
	}
	for _, c := range f.Cards {
		if c.Node != "" && f.Unmanaged[c.Node] {
			nodes[c.Node] = true
		}
	}
	var out []v1alpha1.UnmanagedNodeStatus
	var errs []error
	for _, node := range slices.Sorted(maps.Keys(nodes)) {
		prev, published := stored[node]
		if f.Unmanaged[node] {
			switch {
			case f.ReservationsKnown:
				out = append(out, draining(node, f))
			case published:
				out = append(out, prev)
			}
			continue
		}
		pods, err := f.GPUPods(node)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("read the pods on node %s: %w", node, err))
			out = append(out, prev)
		case len(pods) > 0:
			out = append(out, v1alpha1.UnmanagedNodeStatus{Node: node, Phase: v1alpha1.NodePhaseReturning,
				GPUPods: int32(len(pods))}) //nolint:gosec // G115: the pods of one node, far below MaxInt32
		}
	}
	return out, errors.Join(errs...)
}

// holderKey identifies a holder once whether it is seen as a reservation or
// as its claim: namespace/claim, or the reservation's own name before it has
// a claim.
func holderKey(ga *v1alpha1.GPUReservation) string {
	if ga.Status.ClaimName != "" {
		return ga.Namespace + "/" + ga.Status.ClaimName
	}
	return "reservation " + ga.Namespace + "/" + ga.Name
}

// draining is the entry of a node labelled outside: Draining with the
// holders of a device there and when the last ends, Unmanaged when none
// does. A holder is a reservation holding a device there (Reserved,
// Releasing or Expired; matched by status.node, the resource pool, or the
// card it holds in any pool), or an allocated claim there, whatever its
// reservation's phase, or with none left. The rule reads every pool's data,
// so every pool lists the same holders for the node (review C2).
func draining(node string, f NodeFacts) v1alpha1.UnmanagedNodeStatus {
	held := map[string]*v1alpha1.GPUReservation{}
	byClaim := map[string]*v1alpha1.GPUReservation{}
	for i := range f.Reservations {
		ga := &f.Reservations[i]
		byClaim[holderKey(ga)] = ga
		if holdsDevice(ga) && (ga.Status.Node == node || ga.Status.ResourcePool == node) {
			held[holderKey(ga)] = ga
		}
	}
	// A reservation that predates status.node is found by the card it holds.
	for pool, cards := range f.PoolCards {
		for i := range cards {
			if cards[i].Node != node {
				continue
			}
			for _, ga := range CardHolders(&cards[i], pool, f.Reservations) {
				held[holderKey(&ga)] = &ga
			}
		}
	}
	// nil: a claim whose reservation is gone, its end unknown.
	for claim, on := range f.Claims {
		if on == node {
			held[claim] = byClaim[claim]
		}
	}
	if len(held) == 0 {
		return v1alpha1.UnmanagedNodeStatus{Node: node, Phase: v1alpha1.NodePhaseUnmanaged}
	}
	var last time.Time
	endless := false
	for _, ga := range held {
		if ga == nil {
			endless = true
			continue
		}
		end, never := reservation.End(ga)
		endless = endless || never
		if end.After(last) {
			last = end
		}
	}
	st := v1alpha1.UnmanagedNodeStatus{Node: node, Phase: v1alpha1.NodePhaseDraining,
		Reservations: int32(len(held))} //nolint:gosec // G115: the reservations of one node, far below MaxInt32
	if !endless {
		st.LastEnd = &metav1.Time{Time: last}
	}
	return st
}
