package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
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
	return testWriterStep(t, pools, now, v1alpha1.HistoryFineStep, 0)
}

// testWriterStep is testWriter at a fine step and an activity interval.
func testWriterStep(t *testing.T, pools []string, now *time.Time, step, interval time.Duration) *historyWriter {
	t.Helper()
	c := clientAs(t, controllerIdentity)
	cfg := Config{Pools: pools, PolicyParams: policyParamsKey, HistoryStep: step, Activity: ActivityConfig{Interval: interval}}
	w := newHistoryWriter(c, c, cfg)
	w.now = func() time.Time { return *now }
	return w
}

// TestHistoryFlushAtDevelopmentStep: at the 30 s step of the development
// component, the slot closed at a boundary is written at the wake the
// schedule gives, before its deadline.
func TestHistoryFlushAtDevelopmentStep(t *testing.T) {
	ctx := testCtx(t)
	ns := newNamespace(t, true)
	step := 30 * time.Second
	slot := time.Now().UTC().Truncate(step).Add(-time.Hour)
	key := reservationKey{Namespace: ns, Name: "dev-step", Pool: testDeviceClass, UID: types.UID("uid-dev-step")}
	now := slot.Add(10 * time.Second)
	w := testWriterStep(t, testPools, &now, step, 10*time.Second)
	w.observe(now, 10*time.Second, map[reservationKey]bool{key: true}, map[reservationKey]history.Sample{key: memSample(9216)}, nil, nil, usage.Attributes{})
	wake, deadline := historySchedule(slot.Add(29*time.Second), step, 10*time.Second)
	now = wake
	w.flush(ctx, deadline)
	h := getHistory(t, client.ObjectKey{Namespace: ns, Name: key.Name})
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), h) })
	if !slices.Equal(h.Spec.Fine.MemoryMiB, []int32{9216}) || h.Spec.Fine.StepSeconds != 30 {
		t.Errorf("history %v at %d s, want [9216] at 30 s", h.Spec.Fine.MemoryMiB, h.Spec.Fine.StepSeconds)
	}
}

// TestHistoryDropsReservationsNoLongerMeasured: the closed slots of a
// reservation that is no longer measured (released, deleted, its namespace
// gone) are dropped, never written nor kept pending; a measured
// reservation's failed write keeps them for the next wake.
func TestHistoryDropsReservationsNoLongerMeasured(t *testing.T) {
	ctx := testCtx(t)
	ns := newNamespace(t, true)
	slot := time.Now().UTC().Truncate(v1alpha1.HistoryFineStep).Add(-time.Hour)
	gone := reservationKey{Namespace: ns, Name: "gone", Pool: testDeviceClass, UID: "uid-gone"}
	noNamespace := reservationKey{Namespace: "no-such-namespace-" + randomSuffix(t), Name: "kept", Pool: testDeviceClass, UID: "uid-kept"}
	now := slot.Add(time.Minute)
	w := testWriter(t, testPools, &now)
	both := map[reservationKey]history.Sample{gone: memSample(1), noNamespace: memSample(2)}
	w.observe(now, time.Minute, map[reservationKey]bool{gone: true, noNamespace: true}, both, nil, nil, usage.Attributes{})
	// Both slots close; then gone is released, its closed slot pending.
	now = slot.Add(v1alpha1.HistoryFineStep + time.Second)
	w.observe(now, time.Second, map[reservationKey]bool{gone: true, noNamespace: true}, nil, nil, nil, usage.Attributes{})
	now = now.Add(time.Second)
	w.observe(now, time.Second, map[reservationKey]bool{noNamespace: true}, nil, nil, nil, usage.Attributes{})
	w.flush(ctx, now.Add(time.Minute))
	if err := adminClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: gone.Name}, &v1alpha1.GPUUsageHistory{}); !apierrors.IsNotFound(err) {
		t.Errorf("the history of a reservation no longer measured: %v, want not written", err)
	}
	pending := w.reservations.Take()
	if _, ok := pending[gone]; ok {
		t.Error("the slots of a reservation no longer measured are kept pending")
	}
	if len(pending[noNamespace]) != 1 {
		t.Errorf("pending of a measured reservation whose write failed: %+v, want its slot kept", pending[noNamespace])
	}
	// Once no longer measured, a failed key is dropped too.
	w.reservations.Requeue(noNamespace, pending[noNamespace])
	w.observe(now, time.Second, map[reservationKey]bool{}, nil, nil, nil, usage.Attributes{})
	w.flush(ctx, now.Add(time.Minute))
	if left := w.reservations.Take(); len(left) != 0 {
		t.Errorf("pending after the reservation left: %+v, want none", left)
	}
}

// TestHistoryKeepsReCreatedReservation: a reservation deleted and
// re-created under its name within one flush window: the closed slots of
// the deleted one (a dead key) never replace the history of the new one,
// whether the flush drops them or a write of them meets the new history.
func TestHistoryKeepsReCreatedReservation(t *testing.T) {
	ctx := testCtx(t)
	ns := newNamespace(t, true)
	slot := time.Now().UTC().Truncate(v1alpha1.HistoryFineStep).Add(-time.Hour)
	old := reservationKey{Namespace: ns, Name: "again", Pool: testDeviceClass, UID: "uid-again-old"}
	renewed := old
	renewed.UID = "uid-again-new"
	now := slot.Add(time.Minute)
	w := testWriter(t, testPools, &now)
	w.observe(now, time.Minute, map[reservationKey]bool{old: true}, map[reservationKey]history.Sample{old: memSample(1)}, nil, nil, usage.Attributes{})
	// Deleted and re-created before the slot ends: both close in this flush.
	now = slot.Add(2 * time.Minute)
	w.observe(now, time.Minute, map[reservationKey]bool{renewed: true}, map[reservationKey]history.Sample{renewed: memSample(2)}, nil, nil, usage.Attributes{})
	now = slot.Add(v1alpha1.HistoryFineStep + historySlack)
	w.flush(ctx, now.Add(time.Minute))
	key := client.ObjectKey{Namespace: ns, Name: old.Name}
	h := getHistory(t, key)
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), h) })
	if h.Spec.Reservation.UID != renewed.UID || !slices.Equal(h.Spec.Fine.MemoryMiB, []int32{2}) {
		t.Fatalf("history of %s %v, want the new reservation's [2]", h.Spec.Reservation.UID, h.Spec.Fine.MemoryMiB)
	}
	// A write of the dead key's slots meets the live history: it is kept.
	pts := []history.Closed{{Slot: slot.Add(v1alpha1.HistoryFineStep), Point: history.Point{MemoryMiB: 1, Utilization: 1, Power: -1, Temperature: -1, State: -1}}}
	w.writeReservation(ctx, old, pts)
	if h = getHistory(t, key); h.Spec.Reservation.UID != renewed.UID {
		t.Errorf("a dead key's write replaced the live history: uid %s, want %s", h.Spec.Reservation.UID, renewed.UID)
	}
}

// TestHistorySizesKeptUntilAPoll: the sizes written before the first poll
// after an election are kept; a poll that no longer measures a reservation
// forgets its size.
func TestHistorySizesKeptUntilAPoll(t *testing.T) {
	now := time.Now()
	w := newHistoryWriter(nil, nil, Config{Pools: testPools, HistoryStep: v1alpha1.HistoryFineStep})
	k := reservationKey{Namespace: "ns", Name: "r", UID: "u"}
	w.record(historyReservation, k, historyWritten, 1234)
	w.publishSizes()
	if w.sizes[historyReservation][k] != 1234 {
		t.Fatalf("sizes %v before any poll, want the written size kept", w.sizes[historyReservation])
	}
	w.observe(now, time.Minute, map[reservationKey]bool{}, nil, nil, nil, usage.Attributes{})
	w.publishSizes()
	if _, ok := w.sizes[historyReservation][k]; ok {
		t.Error("the size of a reservation no longer measured is kept")
	}
}

// TestForgetAbsentCardKeepsMovedCard: the history of a card gone from one
// node is not deleted when the card's history now describes it on another
// node (the same name); a card absent everywhere loses its history.
func TestForgetAbsentCardKeepsMovedCard(t *testing.T) {
	ctx := testCtx(t)
	now := time.Now().UTC().Truncate(v1alpha1.HistoryFineStep).Add(-time.Hour)
	w := testWriter(t, testPools, &now)
	// A pool the suite's controller does not list: its writer never touches
	// this history.
	name := CardHistoryName(historyTestPool, "moved-"+randomSuffix(t))
	onOld := cardKey{Name: name, Pool: historyTestPool, ID: "moved", Node: "old-node"}
	onNew := cardKey{Name: name, Pool: historyTestPool, ID: "moved", Node: "new-node"}
	// The card's history as written on its new node.
	if !w.writeCard(ctx, onNew, []history.Closed{{Slot: now, Point: history.Point{MemoryMiB: 1, Utilization: 1, Power: -1, Temperature: -1, State: 0}}}) {
		t.Fatal("write the card's history")
	}
	key := client.ObjectKey{Namespace: policyParamsKey.Namespace, Name: name}
	t.Cleanup(func() {
		_ = adminClient.Delete(testCtx(t), &v1alpha1.GPUUsageHistory{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}})
	})
	w.seen[onOld] = now.Add(-2 * cardHistoryAbsence)
	w.forgetAbsentCards(ctx, now)
	if _, ok := w.seen[onOld]; ok {
		t.Error("the absent card is still remembered")
	}
	if h := getHistory(t, key); h.Spec.Card == nil || h.Spec.Card.Node != "new-node" {
		t.Errorf("the moved card's history %+v, want kept on new-node", h.Spec.Card)
	}
	w.seen[onNew] = now.Add(-2 * cardHistoryAbsence)
	w.forgetAbsentCards(ctx, now)
	if err := adminClient.Get(ctx, key, &v1alpha1.GPUUsageHistory{}); !apierrors.IsNotFound(err) {
		t.Errorf("the history of a card absent everywhere: %v, want deleted", err)
	}
}

func memSample(mib float64) history.Sample {
	return history.Sample{MemoryMiB: mib, Utilization: 35, Power: math.NaN(), Temperature: math.NaN(), State: v1alpha1.NoReading,
		XidCode: math.NaN(), ECCUncorrected: math.NaN()}
}

// TestCardHistoryErrorsStored: the controller adds the Xid code and the ECC
// errors to a full card history stored before the arrays existed: its past is
// kept, the new arrays start with the first reading, both rings stay bounded,
// and the CRD and the write policy accept the write.
func TestCardHistoryErrorsStored(t *testing.T) {
	ctx := testCtx(t)
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	now := hour
	w := testWriter(t, testPools, &now)
	// A pool the suite's controller does not list: its writer never touches
	// this history.
	k := cardKey{Name: CardHistoryName(historyTestPool, "errors-"+randomSuffix(t)), Pool: historyTestPool, ID: "errors", Node: "node-a"}
	old := cardHistory(policyParamsKey.Namespace, "")
	// The same subject, pool included: another one's history is started again.
	old.Name, old.Spec.Card.ID, old.Spec.Pool = k.Name, k.ID, k.Pool
	old.Spec.Fine = historySeries(v1alpha1.HistoryFinePoints, v1alpha1.HistoryFineStep)
	old.Spec.Coarse = historySeries(v1alpha1.HistoryCoarsePoints, v1alpha1.HistoryCoarseStep)
	old.Spec.Fine.End, old.Spec.Coarse.End = metav1.NewTime(hour.Add(-v1alpha1.HistoryFineStep)), metav1.NewTime(hour.Add(-time.Hour))
	if err := adminClient.Create(ctx, old); err != nil {
		t.Fatalf("a history without the arrays is refused: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), old) })
	var pts []history.Closed
	for i := range 12 {
		p := history.Point{MemoryMiB: 5, Utilization: 5, Power: -1, Temperature: -1, State: 0, XidCode: -1, ECCUncorrected: 0}
		if i == 11 {
			p.XidCode, p.ECCUncorrected = 79, 2
		}
		pts = append(pts, history.Closed{Slot: hour.Add(time.Duration(i) * v1alpha1.HistoryFineStep), Point: p})
	}
	if !w.writeCard(ctx, k, pts) {
		t.Fatal("the controller could not write the card's history")
	}
	h := getHistory(t, client.ObjectKeyFromObject(old))
	f, c := h.Spec.Fine, h.Spec.Coarse
	if len(f.XidCode) != v1alpha1.HistoryFinePoints || len(f.ECCUncorrected) != v1alpha1.HistoryFinePoints ||
		len(c.XidCode) != v1alpha1.HistoryCoarsePoints || len(c.ECCUncorrected) != v1alpha1.HistoryCoarsePoints {
		t.Fatalf("lengths %d %d %d %d, want full bounded rings", len(f.XidCode), len(f.ECCUncorrected), len(c.XidCode), len(c.ECCUncorrected))
	}
	if !slices.Equal(f.XidCode[285:], []int32{-1, -1, 79}) || !slices.Equal(f.ECCUncorrected[274:278], []int32{-1, -1, 0, 0}) || f.ECCUncorrected[287] != 2 {
		t.Errorf("fine xid %v ecc %v", f.XidCode[270:], f.ECCUncorrected[270:])
	}
	if !slices.Equal(c.XidCode[334:], []int32{-1, 79}) || !slices.Equal(c.ECCUncorrected[334:], []int32{-1, 2}) {
		t.Errorf("coarse xid %v ecc %v, want 79 and 2 in the last hour only", c.XidCode[330:], c.ECCUncorrected[330:])
	}
	if f.MemoryMiB[0] != 1 || f.MemoryMiB[275] != 1 || f.MemoryMiB[276] != 5 || c.MemoryMiB[334] != 1 {
		t.Error("the past of the old history changed")
	}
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
	now = slot.Add(v1alpha1.HistoryFineStep + historySlack)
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
	now = slot.Add(2*v1alpha1.HistoryFineStep + historySlack)
	b.flush(ctx, now.Add(time.Minute))
	h = getHistory(t, objKey)
	if !slices.Equal(h.Spec.Fine.MemoryMiB, []int32{9216, 2048}) || !h.Spec.Fine.End.Time.Equal(slot.Add(v1alpha1.HistoryFineStep)) {
		t.Errorf("after the restart: %v ending %v, want [9216 2048] ending %v", h.Spec.Fine.MemoryMiB, h.Spec.Fine.End, slot.Add(v1alpha1.HistoryFineStep))
	}
	version := h.ResourceVersion

	// Nothing new: no write.
	now = slot.Add(3*v1alpha1.HistoryFineStep + historySlack)
	b.flush(ctx, now.Add(time.Minute))
	if h = getHistory(t, objKey); h.ResourceVersion != version {
		t.Errorf("a flush without a closed slot wrote the history (version %s, was %s)", h.ResourceVersion, version)
	}

	// The name reused by another reservation: the old history is replaced.
	reused := key
	reused.UID = "uid-restart-2"
	now = slot.Add(4*v1alpha1.HistoryFineStep + time.Minute)
	b.observe(now, time.Minute, map[reservationKey]bool{reused: true}, map[reservationKey]history.Sample{reused: memSample(7)}, nil, nil, usage.Attributes{})
	now = slot.Add(5*v1alpha1.HistoryFineStep + historySlack)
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
	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(false), Default: new(false)}}
	if err := adminClient.Create(ctx, gp); err != nil {
		t.Fatalf("create GPUPool: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), gp) })
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	now := hour
	w := testWriter(t, []string{name}, &now)
	w.poolSamples.Sample(name, hour, history.PoolValues{81920, 20480, 0, 0, 10240})
	days := history.NewDays([]string{name}, refusalReasons())
	days.Refuse(name, v1alpha1.ReasonOverQuota, hour)
	historyDays.Store(days)
	t.Cleanup(func() { historyDays.Store(history.NewDays(testPools, refusalReasons())) })
	eventually(t, waitTimeout, "the GPUPool in the controller's cache", func(ctx context.Context) (bool, string) {
		err := w.client.Get(ctx, client.ObjectKey{Name: name}, &v1alpha1.GPUPool{})
		return err == nil, fmt.Sprint(err)
	})
	now = hour.Add(time.Hour + historySlack)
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
	if got := history.UnmeasuredHours(ph.Spec.Hourly); !slices.Equal(got, []int32{10240}) {
		t.Errorf("unmeasured %v, want 10240", got)
	}
	if d := ph.Spec.Daily; d == nil || len(d.Refused) != 1 || d.Refused[0].Reason != v1alpha1.ReasonOverQuota || !slices.Equal(d.Refused[0].Counts, []int32{1}) {
		t.Errorf("daily %+v, want one OverQuota", ph.Spec.Daily)
	}
}

// TestPoolHistoryUnmeasuredStored: the controller adds the unmeasured memory
// to a pool history stored before it was kept, whose past stays; a controller
// that does not know it can still write, while the ring grows and once it is
// full, and no value moves to another hour; the hours it wrote are not known.
func TestPoolHistoryUnmeasuredStored(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before int // hours stored before the unmeasured memory was kept
	}{{"growing", 3}, {"full", v1alpha1.PoolHistoryHours}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testCtx(t)
			name := "history-" + randomSuffix(t) + ".example.com"
			gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(false), Default: new(false)}}
			if err := adminClient.Create(ctx, gp); err != nil {
				t.Fatalf("create GPUPool: %v", err)
			}
			t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), gp) })
			hour := time.Now().UTC().Truncate(time.Hour).Add(-10 * time.Hour)
			at := func(i int) time.Time { return hour.Add(time.Duration(i) * time.Hour) }
			old := poolHistory(name, &metav1.OwnerReference{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUPool", Name: name, UID: gp.UID, Controller: ptr.To(true)})
			hours := func(v int32) []int32 { return slices.Repeat([]int32{v}, tc.before) }
			old.Spec.Hourly = &v1alpha1.PoolHourly{StepSeconds: 3600, End: metav1.NewTime(at(-1)), CapacityMiB: hours(80), HeldMiB: hours(40), IdleMiB: hours(20), UnavailableMiB: hours(0)}
			if err := adminClient.Create(ctx, old); err != nil {
				t.Fatalf("a history without the unmeasured memory is refused: %v", err)
			}
			t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), old) })
			now := at(5)
			w := testWriter(t, []string{name}, &now)
			write := func(i int, unmeasured int32) {
				t.Helper()
				if !w.writePool(ctx, name, []history.PoolPoint{{Slot: at(i), Values: [5]int32{80, 40, 0, 0, unmeasured}}}, nil) {
					t.Fatalf("the controller could not write hour %d", i)
				}
			}
			read := func() *v1alpha1.PoolHourly {
				t.Helper()
				var ph v1alpha1.GPUPoolHistory
				if err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &ph); err != nil {
					t.Fatalf("get the pool history: %v", err)
				}
				return ph.Spec.Hourly
			}
			check := func(when string, added int, last []int32) {
				t.Helper()
				h := read()
				n := min(tc.before+added, v1alpha1.PoolHistoryHours)
				got := history.UnmeasuredHours(h)
				if len(h.CapacityMiB) != n || len(got) != n || !slices.Equal(got[n-len(last):], last) || got[n-len(last)-1] != v1alpha1.NoReading {
					t.Fatalf("%s: %d hours, unmeasured %v; want %d hours ending %v after -1", when, len(h.CapacityMiB), got[max(len(got)-6, 0):], n, last)
				}
				if h.IdleMiB[n-added-1] != 20 || h.HeldMiB[0] != 40 {
					t.Errorf("%s: the past of the history changed", when)
				}
			}
			eventually(t, waitTimeout, "the GPUPool in the controller's cache", func(ctx context.Context) (bool, string) {
				err := w.client.Get(ctx, client.ObjectKey{Name: name}, &v1alpha1.GPUPool{})
				return err == nil, fmt.Sprint(err)
			})
			write(0, 40)
			write(1, 0)
			check("the hours measured or not", 2, []int32{40, 0})

			// The write of a controller that does not know the field: a merge
			// patch of what it knows, as the controller's identity.
			h := read()
			push := func(c []int32, v int32) []int32 {
				c = append(c, v)
				return c[max(len(c)-v1alpha1.PoolHistoryHours, 0):]
			}
			patch, err := json.Marshal(map[string]any{"spec": map[string]any{"hourly": map[string]any{"end": metav1.NewTime(at(2)),
				"capacityMiB": push(h.CapacityMiB, 80), "heldMiB": push(h.HeldMiB, 40), "idleMiB": push(h.IdleMiB, 0), "unavailableMiB": push(h.UnavailableMiB, 0)}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := w.client.Patch(ctx, old, client.RawPatch(types.MergePatchType, patch)); err != nil {
				t.Fatalf("a controller that does not know the unmeasured memory cannot write: %v", err)
			}
			check("after it wrote an hour", 3, []int32{40, 0, -1})
			write(3, 10)
			check("with this controller back", 4, []int32{40, 0, -1, 10})
		})
	}
}
