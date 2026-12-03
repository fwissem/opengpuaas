//go:build e2e && dynamic

// Dynamic MIG only (decision 26): on static MIG no counter links a card's
// slices.

package e2e

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestCountersBlockPartitions reserves the second pool's full 80Gi device,
// then checks that a 40Gi assignment waits with NoCapacity although no 40Gi
// device is allocated (the counters of the card are used up), and is
// reserved once the 80Gi assignment is released.
func TestCountersBlockPartitions(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	ns := newTestNamespace(t, "size-counters")
	joinTeam(t, ns)

	full := poolBAssignment(ns, "e2e-80", "80Gi")
	createAssignment(t, full)
	reservedFull := waitReserved(t, full)

	part := poolBAssignment(ns, "e2e-40", "40Gi")
	createAssignment(t, part)
	msg := waitNoCapacity(t, part)
	t.Logf("40Gi while the full device is reserved: %s", msg)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	held, err := poolBAllocations(ctx)
	if err != nil {
		t.Fatalf("list claims: %v", err)
	}
	want := []string{ns + "/" + reservedFull.Status.ClaimName + "=" + reservedFull.Status.Device}
	if !slices.Equal(held, want) {
		t.Errorf("allocated devices of %s = %v, want only the full device %v", secondPool, held, want)
	}

	deleteAssignment(t, full)
	got := waitReserved(t, part)
	t.Logf("after the release: %s reserved on device %s", part.Name, got.Status.Device)
}
