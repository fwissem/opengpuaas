package controller

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// labelledGauge is the value of the series of a family with exactly labels
// ("k=v,k=v"), and whether there is one.
func labelledGauge(t *testing.T, name, labels string) (float64, bool) {
	t.Helper()
	for _, m := range gather(t)[name].GetMetric() {
		if labelString(m) == labels {
			return m.GetGauge().GetValue(), true
		}
	}
	return 0, false
}

// TestDemandFigures: against the API server, a request that waits for
// capacity counts as waited, raises the waiting gauge and the pool's status
// block; one refused counts by pool and reason and shows in the block; the
// waiting one's time to Reserved is observed when a device frees up.
func TestDemandFigures(t *testing.T) {
	requirePoolBFree(t)
	tracker := demandFigures.Load()
	tracker.SetStatusEvery(0)
	t.Cleanup(func() { tracker.SetStatusEvery(time.Minute) })
	ns := newNamespace(t, true)
	first := blockerClaim(t, ns, "blocker-0", "gpu-0-partition-0")
	blockerClaim(t, ns, "blocker-1", "gpu-0-partition-1")
	blockerClaim(t, ns, "blocker-card-1", "gpu-1-full")

	waited := counterValue(t, requestsWaited, testPoolB)
	refused := byPoolValue(t, testPoolB, v1alpha1.ReasonUnknownSize)
	observed := reservedCount(t, testPoolB)

	ga := createAssignment(t, ns, "waits", time.Hour, onPool(testPoolB, "40Gi"))
	waitNoCapacity(t, ga, "Pool "+testPoolB+" is full, contact the administrator. No free 40Gi device in pool "+testPoolB+
		" (4 of 4 in use); the assignment waits for a release")
	eventually(t, 10*time.Second, "one wait counted", func(context.Context) (bool, string) {
		got := counterValue(t, requestsWaited, testPoolB) - waited
		return got == 1, fmt.Sprintf("%s{pool=%s} grew by %v, want 1", metricRequestsWaited, testPoolB, got)
	})
	eventually(t, 10*time.Second, "the waiting gauge", func(context.Context) (bool, string) {
		v, ok := labelledGauge(t, metricRequestsWaiting, "pool="+testPoolB)
		return ok && v == 1, fmt.Sprintf("%s{pool=%s} = %v (served %v), want 1", metricRequestsWaiting, testPoolB, v, ok)
	})

	bad := createAssignment(t, ns, "unknown-size", time.Hour, onPool(testPoolB, "30Gi"))
	waitForAssignment(t, bad, "phase Failed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed
	})
	eventually(t, 10*time.Second, "one refusal by pool", func(context.Context) (bool, string) {
		got := byPoolValue(t, testPoolB, v1alpha1.ReasonUnknownSize) - refused
		return got == 1, fmt.Sprintf("%s{pool=%s,reason=UnknownSize} grew by %v, want 1", metricRequestsRejectedByPool, testPoolB, got)
	})

	waitGPUPool(t, testPoolB, "status.demand: one waiting, the pool full, UnknownSize refused", func(gp *v1alpha1.GPUPool) bool {
		d := gp.Status.Demand
		return d != nil && d.Waiting == 1 && d.FullSeconds24h > 0 &&
			slices.ContainsFunc(d.Refused24h, func(c v1alpha1.DemandReasonCount) bool {
				return c.Reason == v1alpha1.ReasonUnknownSize && c.Count >= 1
			})
	})

	if err := k8sClient.Delete(testCtx(t), first); err != nil {
		t.Fatalf("delete claim: %v", err)
	}
	reserveOn(t, ga, "gpu-0-partition-0")
	eventually(t, 10*time.Second, "the wait observed", func(context.Context) (bool, string) {
		n := reservedCount(t, testPoolB)
		return n == observed+1, fmt.Sprintf("%s{pool=%s} count %d, want %d", metricTimeToReserved, testPoolB, n, observed+1)
	})
	eventually(t, 10*time.Second, "nothing waiting", func(context.Context) (bool, string) {
		v, _ := labelledGauge(t, metricRequestsWaiting, "pool="+testPoolB)
		return v == 0, fmt.Sprintf("%s{pool=%s} = %v, want 0", metricRequestsWaiting, testPoolB, v)
	})
	releaseAssignment(t, ga)
}
