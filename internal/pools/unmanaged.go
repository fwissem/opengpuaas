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

// maxReturningPods bounds UnmanagedNodeStatus.Pods (the CRD's MaxItems).
const maxReturningPods = 8

// NodeFacts are what one pool's status.unmanagedNodes is computed from.
type NodeFacts struct {
	// Pool is the pool's name.
	Pool string
	// Stored is the pool's status.unmanagedNodes as last published.
	Stored []v1alpha1.UnmanagedNodeStatus
	// Cards are the pool's cards on nodes outside OpenGPUaaS
	// (inventory.Pool.Unmanaged); nil without an inventory.
	Cards []inventory.Card
	// Unmanaged are the nodes labelled outside OpenGPUaaS; nil: unknown.
	Unmanaged map[string]bool
	// Reservations are every GPUReservation; ReservationsKnown is false when
	// they could not be listed.
	Reservations      []v1alpha1.GPUReservation
	ReservationsKnown bool
	// GPUPods returns the pods on a node that request nvidia.com/gpu, as
	// sorted namespace/name.
	GPUPods func(node string) ([]string, error)
}

// UnmanagedNodes computes a pool's status.unmanagedNodes: each node of its
// cards labelled outside OpenGPUaaS is Draining while reservations hold a
// device there, else Unmanaged; a published node back to managed is
// Returning while pods on it request nvidia.com/gpu, and leaves the list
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
				GPUPods: int32(len(pods)), //nolint:gosec // G115: the pods of one node, far below MaxInt32
				Pods:    slices.Clone(pods[:min(len(pods), maxReturningPods)])})
		}
	}
	return out, errors.Join(errs...)
}

// draining is the entry of a node labelled outside: Draining with the
// reservations holding a device there and when the last ends, Unmanaged
// when none does.
func draining(node string, f NodeFacts) v1alpha1.UnmanagedNodeStatus {
	held := map[string]*v1alpha1.GPUReservation{}
	for i := range f.Reservations {
		ga := &f.Reservations[i]
		if holdsDevice(ga) && (ga.Status.Node == node || ga.Status.ResourcePool == node) {
			held[ga.Namespace+"/"+ga.Name] = ga
		}
	}
	// A reservation that predates status.node is found by the card it holds.
	for i := range f.Cards {
		if f.Cards[i].Node != node {
			continue
		}
		for _, ga := range CardHolders(&f.Cards[i], f.Pool, f.Reservations) {
			held[ga.Namespace+"/"+ga.Name] = &ga
		}
	}
	if len(held) == 0 {
		return v1alpha1.UnmanagedNodeStatus{Node: node, Phase: v1alpha1.NodePhaseUnmanaged}
	}
	var last time.Time
	endless := false
	for _, ga := range held {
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
