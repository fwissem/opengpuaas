package controller

import (
	"context"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/history"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// Envtest tests of the history writer against the API server, as the
// controller's ServiceAccount (the policy and the RBAC apply): a restart
// loses and doubles nothing, a history is owned by its reservation and
// replaced when the name is reused, a pool's is owned by its GPUPool.

// testWriter is a writer as a new controller process has it: nothing in
// memory, the clock at now.
func testWriter(t *testing.T, pools []string, now *time.Time) *historyWriter {
	t.Helper()
	c := clientAs(t, controllerIdentity)
	cfg := Config{Pools: pools, PolicyParams: policyParamsKey, HistoryStep: v1alpha1.HistoryFineStep}
	w := newHistoryWriter(c, c, cfg)
	w.now = func() time.Time { return *now }
	return w
}

func memSample(mib float64) history.Sample {
	return history.Sample{MemoryMiB: mib, Utilization: 35, Power: math.NaN(), Temperature: math.NaN(), State: v1alpha1.NoReading}
}

func getHistory(t *testing.T, key client.ObjectKey) *v1alpha1.GPUUsageHistory {
	t.Helper()
	var h v1alpha1.GPUUsageHistory
	if err := adminClient.Get(testCtx(t), key, &h); err != nil {
		t.Fatalf("get history %s: %v", key, err)
	}
	return &h
}

// TestHistoryRestartLosesAndDoublesNothing: a slot written before a restart
// and emitted again after it is kept as written; the next slot is appended
// once; end advances once.
func TestHistoryRestartLosesAndDoublesNothing(t *testing.T) {
	ctx := testCtx(t)
	ns := newNamespace(t, true)
	slot := time.Now().UTC().Truncate(v1alpha1.HistoryFineStep).Add(-time.Hour)
	key := reservationKey{Namespace: ns, Name: "restart", Pool: testDeviceClass, UID: types.UID("uid-restart-1")}
	measuredOnly := map[reservationKey]bool{key: true}

	now := slot.Add(time.Minute)
	a := testWriter(t, testPools, &now)
	a.observe(now, time.Minute, measuredOnly, map[reservationKey]history.Sample{key: memSample(9216)}, nil, nil, usage.Attributes{})
	now = slot.Add(v1alpha1.HistoryFineStep + historyWake)
	a.flush(ctx, now.Add(time.Minute))
	objKey := client.ObjectKey{Namespace: ns, Name: key.Name}
	h := getHistory(t, objKey)
	if !slices.Equal(h.Spec.Fine.MemoryMiB, []int32{9216}) || !h.Spec.Fine.End.Time.Equal(slot) {
		t.Fatalf("first write: %v ending %v, want [9216] ending %v", h.Spec.Fine.MemoryMiB, h.Spec.Fine.End, slot)
	}
	ref := metav1.GetControllerOf(h)
	if ref == nil || ref.Kind != "GPUReservation" || ref.Name != key.Name || ref.UID != key.UID || len(h.OwnerReferences) != 1 {
		t.Errorf("owner references %+v, want the reservation as controller", h.OwnerReferences)
	}

	// A new process: the backfill emits the same slot again, then the next.
	now = slot.Add(2 * time.Minute)
	b := testWriter(t, testPools, &now)
	b.observe(now, 6*time.Hour, measuredOnly, map[reservationKey]history.Sample{key: memSample(1)}, nil, nil, usage.Attributes{})
	now = slot.Add(v1alpha1.HistoryFineStep + time.Minute)
	b.observe(now, time.Minute, measuredOnly, map[reservationKey]history.Sample{key: memSample(2048)}, nil, nil, usage.Attributes{})
	now = slot.Add(2*v1alpha1.HistoryFineStep + historyWake)
	b.flush(ctx, now.Add(time.Minute))
	h = getHistory(t, objKey)
	if !slices.Equal(h.Spec.Fine.MemoryMiB, []int32{9216, 2048}) || !h.Spec.Fine.End.Time.Equal(slot.Add(v1alpha1.HistoryFineStep)) {
		t.Errorf("after the restart: %v ending %v, want [9216 2048] ending %v", h.Spec.Fine.MemoryMiB, h.Spec.Fine.End, slot.Add(v1alpha1.HistoryFineStep))
	}
	version := h.ResourceVersion

	// Nothing new: no write.
	now = slot.Add(3*v1alpha1.HistoryFineStep + historyWake)
	b.flush(ctx, now.Add(time.Minute))
	if h = getHistory(t, objKey); h.ResourceVersion != version {
		t.Errorf("a flush without a closed slot wrote the history (version %s, was %s)", h.ResourceVersion, version)
	}

	// The name reused by another reservation: the old history is replaced.
	reused := key
	reused.UID = "uid-restart-2"
	now = slot.Add(4*v1alpha1.HistoryFineStep + time.Minute)
	b.observe(now, time.Minute, map[reservationKey]bool{reused: true}, map[reservationKey]history.Sample{reused: memSample(7)}, nil, nil, usage.Attributes{})
	now = slot.Add(5*v1alpha1.HistoryFineStep + historyWake)
	b.flush(ctx, now.Add(time.Minute))
	h = getHistory(t, objKey)
	if ref := metav1.GetControllerOf(h); h.Spec.Reservation.UID != reused.UID || !slices.Equal(h.Spec.Fine.MemoryMiB, []int32{7}) ||
		ref == nil || ref.UID != reused.UID {
		t.Errorf("after the name was reused: uid %s, memory %v, owner %+v; want a new history of %s", h.Spec.Reservation.UID,
			h.Spec.Fine.MemoryMiB, h.OwnerReferences, reused.UID)
	}
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), h) })
}

// TestPoolHistoryOwnedByGPUPool: a pool's hour is stored in a
// GPUPoolHistory owned by the pool's GPUPool, with the day's refusals.
func TestPoolHistoryOwnedByGPUPool(t *testing.T) {
	ctx := testCtx(t)
	name := "history-" + randomSuffix(t) + ".example.com"
	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name}}
	if err := adminClient.Create(ctx, gp); err != nil {
		t.Fatalf("create GPUPool: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), gp) })
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	now := hour
	w := testWriter(t, []string{name}, &now)
	w.poolSamples.Sample(name, hour, history.PoolValues{81920, 20480, 0, 0})
	days := history.NewDays([]string{name}, refusalReasons())
	days.Refuse(name, v1alpha1.ReasonOverQuota, hour)
	historyDays.Store(days)
	t.Cleanup(func() { historyDays.Store(history.NewDays(testPools, refusalReasons())) })
	eventually(t, waitTimeout, "the GPUPool in the controller's cache", func(ctx context.Context) (bool, string) {
		err := w.client.Get(ctx, client.ObjectKey{Name: name}, &v1alpha1.GPUPool{})
		return err == nil, fmt.Sprint(err)
	})
	now = hour.Add(time.Hour + historyWake)
	w.flush(ctx, now.Add(time.Minute))
	var ph v1alpha1.GPUPoolHistory
	if err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &ph); err != nil {
		t.Fatalf("get the pool history: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), &ph) })
	if ref := metav1.GetControllerOf(&ph); ref == nil || ref.Kind != "GPUPool" || ref.UID != gp.UID {
		t.Errorf("owner references %+v, want the GPUPool %s", ph.OwnerReferences, gp.UID)
	}
	if h := ph.Spec.Hourly; h == nil || !slices.Equal(h.CapacityMiB, []int32{81920}) || !slices.Equal(h.HeldMiB, []int32{20480}) || !h.End.Time.Equal(hour) {
		t.Errorf("hourly %+v, want capacity 81920 and held 20480 at %v", ph.Spec.Hourly, hour)
	}
	if d := ph.Spec.Daily; d == nil || len(d.Refused) != 1 || d.Refused[0].Reason != v1alpha1.ReasonOverQuota || !slices.Equal(d.Refused[0].Counts, []int32{1}) {
		t.Errorf("daily %+v, want one OverQuota", ph.Spec.Daily)
	}
}
