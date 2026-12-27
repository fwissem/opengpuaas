package controller

import (
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/history"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// Tests of what the poller and the sizes publisher hand to the history
// writer (decision 38); the rings themselves are internal/history's.

// TestHistorySchedule: the writer wakes after the slot's end once the poll
// covering its last seconds is in (one activity interval), and writes until
// the next slot's end; at every step the deadline is after the wake (at the
// development step of 30 s, a deadline before the wake dropped everything).
func TestHistorySchedule(t *testing.T) {
	boundary := time.Date(2026, 12, 4, 10, 5, 0, 0, time.UTC)
	for _, tc := range []struct {
		name           string
		step, interval time.Duration
		wake           time.Duration // after the boundary
	}{
		{"development: 30 s step, 10 s polls", 30 * time.Second, 10 * time.Second, 15 * time.Second},
		{"default: 5 min step, 1 min polls", 5 * time.Minute, time.Minute, time.Minute + historySlack},
		{"polls longer than half a step", 5 * time.Minute, 10 * time.Minute, 150 * time.Second},
		{"no activity source", 5 * time.Minute, 0, historySlack},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wake, deadline := historySchedule(boundary.Add(-time.Second), tc.step, tc.interval)
			if !wake.Equal(boundary.Add(tc.wake)) || !deadline.Equal(boundary.Add(tc.step)) || !deadline.After(wake) {
				t.Errorf("wake %v, deadline %v; want %v and %v", wake, deadline, boundary.Add(tc.wake), boundary.Add(tc.step))
			}
		})
	}
}

// uuidDevice is a device carrying the simulated driver's monitoring
// attributes: its card's uuid and, for a slice, its partition.
func uuidDevice(name, uuid, partition string) resourcev1.Device {
	attrs := map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"uuid": {StringValue: ptr.To(uuid)}}
	if partition != "" {
		attrs["partition"] = resourcev1.DeviceAttribute{StringValue: ptr.To(partition)}
	}
	return resourcev1.Device{Name: name, Attributes: attrs}
}

func reading(util float64, memGiB int64, watts, celsius float64) usage.Reading {
	return usage.Reading{PeakPercent: util, AvgPercent: util, PeakMemory: memGiB << 30, PowerWatts: watts, TemperatureC: celsius}
}

// TestReservationSample: the simulated source's 35 % and 9 GiB give 35 and
// 9216 MiB; power and temperature only on whole cards, every card with a
// value; never on a slice.
func TestReservationSample(t *testing.T) {
	nan := math.NaN()
	for _, tc := range []struct {
		name        string
		rs          []usage.Reading
		devs        []usage.Device
		mem, util   float64
		power, temp float64 // NaN: none
	}{
		{"a slice", []usage.Reading{reading(35, 9, 300, 60)}, []usage.Device{{UUID: "A", Instance: "1"}}, 9216, 35, nan, nan},
		{"a whole card", []usage.Reading{reading(35, 9, 300, 60)}, []usage.Device{{UUID: "A"}}, 9216, 35, 300, 60},
		{"two whole cards", []usage.Reading{reading(10, 1, 100, 50), reading(40, 2, 200, 70)}, []usage.Device{{UUID: "A"}, {UUID: "B"}},
			3072, 40, 300, 70},
		{"a card without power", []usage.Reading{reading(10, 1, nan, 50), reading(40, 2, 200, nan)}, []usage.Device{{UUID: "A"}, {UUID: "B"}},
			3072, 40, nan, 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := reservationSample(tc.rs, tc.devs)
			same := func(a, b float64) bool { return a == b || (math.IsNaN(a) && math.IsNaN(b)) }
			if s.MemoryMiB != tc.mem || s.Utilization != tc.util || !same(s.Power, tc.power) || !same(s.Temperature, tc.temp) ||
				s.State != v1alpha1.NoReading {
				t.Errorf("sample %+v, want memory %v, utilisation %v, power %v, temperature %v, no state", s, tc.mem, tc.util, tc.power, tc.temp)
			}
			// The errors are the card's: never in a reservation's history.
			if !math.IsNaN(s.XidCode) || !math.IsNaN(s.ECCUncorrected) {
				t.Errorf("sample %+v, want no Xid and no ECC errors on a reservation", s)
			}
		})
	}
}

// TestCardErrorsObserved: what the polls of a card put in its slots. The Xid
// is the code as read. The ECC errors are what the card's counter gained
// since the last poll that read it: the first reading is the baseline alone,
// an outage or a counter not read loses none, a counter that went back was
// restarted and counts from 0, another card in the place (another UUID) has
// its own baseline.
func TestCardErrorsObserved(t *testing.T) {
	nan := math.NaN()
	attrs := usage.Attributes{UUID: []string{"uuid"}, Instance: "partition"}
	key := cardKey{Name: "c", Pool: testDeviceClass, ID: "c"}
	type poll struct {
		uuid     string
		down     bool // the source could not be read
		xid, ecc float64
	}
	for _, tc := range []struct {
		name             string
		mig              bool
		polls            []poll // one per slot
		wantXid, wantECC []int32
	}{
		{"nothing collected", false, []poll{{"A", false, nan, nan}, {"A", false, nan, nan}}, []int32{-1, -1}, []int32{-1, -1}},
		{"a counter that moves", false, []poll{{"A", false, nan, 5}, {"A", false, nan, 5}, {"A", false, 48, 7}}, []int32{-1, -1, 48}, []int32{-1, 0, 2}},
		{"a MIG card counts once", true, []poll{{"A", false, 31, 5}, {"A", false, 31, 7}}, []int32{31, 31}, []int32{-1, 2}},
		{"an outage loses none", false, []poll{{"A", false, nan, 5}, {"A", true, nan, nan}, {"A", false, nan, nan}, {"A", false, nan, 8}},
			[]int32{-1, -1, -1, -1}, []int32{-1, -1, -1, 3}},
		{"a counter restarted", false, []poll{{"A", false, 79, 5}, {"A", false, nan, 2}, {"A", false, nan, 2}, {"A", false, nan, 4}},
			[]int32{79, -1, -1, -1}, []int32{-1, 2, 0, 2}},
		{"another card in the place", false, []poll{{"A", false, nan, 5}, {"B", false, nan, 90}, {"B", false, nan, 91}},
			[]int32{-1, -1, -1}, []int32{-1, -1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := v1alpha1.HistoryFineStep
			w := newHistoryWriter(nil, nil, Config{Pools: testPools, HistoryStep: step})
			// Unhealthy, so that a slot without any reading exists too.
			w.known[key] = cardRef{driver: testDriver, resourcePool: testSlicePool, device: "gpu-0", state: v1alpha1.CardStateUnhealthy}
			w.seen[key] = recordT0.Time
			var xid, ecc []int32
			slot := recordT0.UTC().Truncate(step)
			for _, p := range tc.polls {
				partitions := []string{""}
				if tc.mig {
					partitions = []string{"1", "2"}
				}
				readings := map[usage.Device]usage.Reading{}
				for _, gi := range partitions {
					r := reading(10, 1, nan, nan)
					r.XidCode, r.ECCUncorrected = p.xid, p.ecc
					readings[usage.Device{UUID: p.uuid, Instance: gi}] = r
				}
				if p.down {
					readings = nil
				}
				idx := usage.IndexDevices([]resourcev1.ResourceSlice{*testSlice(testDriver, testSlicePool, uuidDevice("gpu-0", p.uuid, partitions[0]))})
				w.observe(slot.Add(time.Minute), time.Minute, nil, nil, readings, idx, attrs)
				slot = slot.Add(step)
				w.cards.Close(slot, nil)
				for _, c := range w.cards.Take()[key] {
					xid, ecc = append(xid, c.Point.XidCode), append(ecc, c.Point.ECCUncorrected)
				}
			}
			if !slices.Equal(xid, tc.wantXid) || !slices.Equal(ecc, tc.wantECC) {
				t.Errorf("xid %v ecc %v, want %v and %v", xid, ecc, tc.wantXid, tc.wantECC)
			}
		})
	}
}

// TestCardErrorBaselineOutlivesAReboot: the counter of a card is remembered
// while the card is away (its node reboots) and forgotten with its history.
func TestCardErrorBaselineOutlivesAReboot(t *testing.T) {
	w := newHistoryWriter(nil, nil, Config{Pools: testPools, HistoryStep: v1alpha1.HistoryFineStep})
	key := cardKey{Name: "c", Pool: testDeviceClass, ID: "c"}
	w.seen[key] = recordT0.Time
	w.newECCErrors(key, "A", 5)
	w.observe(recordT0.Time, time.Minute, nil, nil, nil, nil, usage.Attributes{}) // not in known: away
	if got := w.newECCErrors(key, "A", 6); got != 1 {
		t.Errorf("errors after the reboot = %v, want 1", got)
	}
	delete(w.seen, key)
	w.observe(recordT0.Time, time.Minute, nil, nil, nil, nil, usage.Attributes{})
	if len(w.ecc) != 0 {
		t.Errorf("%d counters remembered of forgotten cards, want none", len(w.ecc))
	}
}

// TestCardSamples: a card's whole-GPU reading, else its slices' memory
// summed and the busiest slice; its power and temperature; a card without a
// reading only when it is out of service, for its state.
func TestCardSamples(t *testing.T) {
	slices := testSlice(testDriver, testSlicePool,
		uuidDevice("gpu-0", "GPU-W", ""), uuidDevice("gpu-1-mig-1", "GPU-M", "1"), uuidDevice("gpu-1-mig-2", "GPU-M", "2"),
		uuidDevice("gpu-2", "GPU-Q", ""), uuidDevice("gpu-3", "GPU-X", ""))
	idx := usage.IndexDevices([]resourcev1.ResourceSlice{*slices})
	attrs := usage.Attributes{UUID: []string{"uuid"}, Instance: "partition"}
	card := func(name, device string, state int32) (cardKey, cardRef) {
		return cardKey{Name: name, Pool: testDeviceClass, ID: name}, cardRef{driver: testDriver, resourcePool: testSlicePool, device: device, state: state}
	}
	cards := map[cardKey]cardRef{}
	for _, c := range []struct {
		name, device string
		state        int32
	}{{"whole", "gpu-0", 0}, {"mig", "gpu-1-mig-1", 0}, {"quiet", "gpu-2", 0}, {"broken", "gpu-3", v1alpha1.CardStateUnhealthy}} {
		k, r := card(c.name, c.device, c.state)
		cards[k] = r
	}
	readings := map[usage.Device]usage.Reading{
		{UUID: "GPU-W"}:                reading(50, 4, 250, 55),
		{UUID: "GPU-M", Instance: "1"}: reading(20, 1, 120, math.NaN()),
		{UUID: "GPU-M", Instance: "2"}: reading(60, 2, 120, math.NaN()),
	}
	got := cardSamples(cards, readings, idx, attrs)
	byName := map[string]history.Sample{}
	for k, s := range got {
		byName[k.Name] = s
	}
	if s := byName["whole"]; s.MemoryMiB != 4096 || s.Utilization != 50 || s.Power != 250 || s.Temperature != 55 {
		t.Errorf("whole card %+v", s)
	}
	if s := byName["mig"]; s.MemoryMiB != 3072 || s.Utilization != 60 || s.Power != 120 {
		t.Errorf("MIG card %+v, want its slices summed, the busiest, the card's power", s)
	}
	if _, ok := byName["quiet"]; ok {
		t.Error("a card in service without a reading has a sample")
	}
	if s, ok := byName["broken"]; !ok || s.State != v1alpha1.CardStateUnhealthy || !math.IsNaN(s.MemoryMiB) {
		t.Errorf("an unhealthy card without a reading: %+v, %v; want its state alone", s, ok)
	}

	// A reading of errors without activity: the errors alone, also of a card
	// in service; no memory or use of 0. With "unlisted: idle" beside it, the
	// figures come from there.
	nan := math.NaN()
	readings[usage.Device{UUID: "GPU-Q"}] = usage.Reading{PeakPercent: nan, AvgPercent: nan, PowerWatts: nan, TemperatureC: nan, XidCode: 79, ECCUncorrected: 3}
	quiet, _ := card("quiet", "gpu-2", 0)
	s, ok := cardSamples(cards, readings, idx, attrs)[quiet]
	if !ok || s.XidCode != 79 || s.ECCUncorrected != 3 || !math.IsNaN(s.MemoryMiB) || !math.IsNaN(s.Utilization) {
		t.Errorf("a card with errors and no activity: %+v, %v; want Xid 79, counter 3 and no other figure", s, ok)
	}
	idle := reading(0, 0, nan, nan)
	idle.XidCode, idle.ECCUncorrected = nan, nan
	readings[usage.Device{}] = idle
	if s := cardSamples(cards, readings, idx, attrs)[quiet]; s.XidCode != 79 || s.MemoryMiB != 0 || s.Utilization != 0 {
		t.Errorf("a card with errors, unlisted idle: %+v; want Xid 79, no memory and 0 %%", s)
	}
}

// TestCardSamplesMIGFromTheLab: the A100 of the final real-GPU campaign (S14,
// S14c) cut 3g.40gb + 2g.20gb + two 1g.10gb. The driver gives no GPU instance
// id (only parentUUID and the profile), so the two 1g slices cannot be told
// apart and the card's own member, whichever it is, cannot be matched to an
// instance; the exporter publishes memory and activity per slice and only
// power and temperature per card. The card's figure is built from the slices
// the exporter reads for its UUID: memory summed, the busiest slice's use.
func TestCardSamplesMIGFromTheLab(t *testing.T) {
	slice := func(name, profile string) resourcev1.Device {
		return resourcev1.Device{Name: name, Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			"parentUUID": {StringValue: ptr.To("GPU-A100")}, "profile": {StringValue: ptr.To(profile)}}}
	}
	slices := testSlice(testDriver, testSlicePool, slice("gpu-0-mig-a", "1g.10gb"), slice("gpu-0-mig-b", "1g.10gb"),
		slice("gpu-0-mig-c", "2g.20gb"), slice("gpu-0-mig-d", "3g.40gb"))
	idx := usage.IndexDevices([]resourcev1.ResourceSlice{*slices})
	attrs := usage.Attributes{UUID: []string{"parentUUID", "uuid"}, Profile: "profile"}
	key := cardKey{Name: "a100", Pool: testDeviceClass, ID: "a100"}
	// The card's first member is a 1g slice: it cannot be named by instance.
	cards := map[cardKey]cardRef{key: {driver: testDriver, resourcePool: testSlicePool, device: "gpu-0-mig-a"}}
	// S14c-a3-card-series.txt (FB_USED_BYTES, GR_ENGINE_UTIL_RATIO by gi) and
	// S14-pools-card-history.txt (BOARD_POWER_WATTS, GPU_TEMP_CELSIUS).
	sliceReading := func(bytes int64, ratio float64) usage.Reading {
		return usage.Reading{PeakPercent: ratio * 100, AvgPercent: ratio * 100, PeakMemory: bytes, PowerWatts: 116.268, TemperatureC: 41}
	}
	readings := map[usage.Device]usage.Reading{
		{UUID: "GPU-A100", Instance: "2"}:  sliceReading(111542272, 0.035216),
		{UUID: "GPU-A100", Instance: "3"}:  sliceReading(74383360, 0),
		{UUID: "GPU-A100", Instance: "9"}:  sliceReading(37224448, 0),
		{UUID: "GPU-A100", Instance: "10"}: sliceReading(37224448, 0),
	}
	s, ok := cardSamples(cards, readings, idx, attrs)[key]
	if !ok {
		t.Fatal("a MIG card whose first member cannot be named by instance has no sample: its chart stays empty (S14)")
	}
	if want := float64(111542272+74383360+2*37224448) / mib; s.MemoryMiB != want {
		t.Errorf("memory = %v MiB, want the four slices summed, %v", s.MemoryMiB, want)
	}
	if math.Abs(s.Utilization-3.5216) > 1e-9 || s.Power != 116.268 || s.Temperature != 41 {
		t.Errorf("sample %+v, want the busiest slice's 3.5216 %%, the card's 116.268 W and 41 °C", s)
	}
}

// TestPoolValues: the hourly sample of a pool: its cards' memory, what its
// reservations hold and the idle part, the free memory of its cards out of
// service (Rule 2: the inventory's figures).
func TestPoolValues(t *testing.T) {
	gi := func(n int64) resource.Quantity { return *resource.NewQuantity(n<<30, resource.BinarySI) }
	card := func(total, free int64, health inventory.Health, withdrawn bool) inventory.Card {
		return inventory.Card{Capacity: map[string]resource.Quantity{inventory.MemoryCapacity: gi(total)},
			Remaining: map[string]resource.Quantity{inventory.MemoryCapacity: gi(free)}, Health: health, Withdrawn: withdrawn}
	}
	p := &inventory.Pool{Name: testDeviceClass, Cards: []inventory.Card{
		card(80, 40, inventory.HealthOK, false), card(80, 80, "Unhealthy", false), card(80, 60, inventory.HealthOK, true)}}
	held := func(name, size string, idle bool) v1alpha1.GPUReservation {
		ga := v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:   v1alpha1.GPUReservationSpec{Pool: testDeviceClass, Memory: ptr.To(resource.MustParse(size))},
			Status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved, Device: "d"}}
		if idle {
			ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionTrue}}
		}
		return ga
	}
	other := held("other-pool", "40Gi", false)
	other.Spec.Pool = testPoolB
	pending := held("pending", "40Gi", false)
	pending.Status.Phase, pending.Status.Device = v1alpha1.PhasePending, ""
	active := held("a", "20Gi", false)
	active.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionFalse}}
	v := poolValues(p, []v1alpha1.GPUReservation{active, held("b", "20Gi", true), other, pending}, time.Now(), true)
	if want := (history.PoolValues{240 * 1024, 40 * 1024, 20 * 1024, 140 * 1024, 0}); v != want {
		t.Errorf("pool values %v, want %v (capacity, held, idle, unavailable, unmeasured in MiB)", v, want)
	}
}

// TestPoolValuesUnmeasured: held memory counts as unmeasured only when a
// reading is missing that the controller should have had: not for a
// reservation it may not have polled yet, nor for one being released, which it
// stops measuring. All stay held, and none is idle as well.
func TestPoolValuesUnmeasured(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	const size = 20 * 1024
	idle := func(s metav1.ConditionStatus) *metav1.Condition {
		return &metav1.Condition{Type: v1alpha1.ConditionIdle, Status: s}
	}
	deleted := metav1.NewTime(now)
	for _, tc := range []struct {
		name            string
		phase           v1alpha1.GPUReservationPhase
		since           time.Duration // reserved for
		idle            *metav1.Condition
		deleted         *metav1.Time
		noDevice        bool
		noSource        bool // the controller has no activity source
		held, idleMiB   float64
		unmeasuredValue float64
	}{
		{name: "active", phase: v1alpha1.PhaseReserved, since: time.Hour, idle: idle(metav1.ConditionFalse), held: size},
		{name: "idle", phase: v1alpha1.PhaseReserved, since: time.Hour, idle: idle(metav1.ConditionTrue), held: size, idleMiB: size},
		{name: "readings lost", phase: v1alpha1.PhaseReserved, since: time.Hour, idle: idle(metav1.ConditionUnknown), held: size, unmeasuredValue: size},
		{name: "never measured", phase: v1alpha1.PhaseReserved, since: time.Hour, held: size, unmeasuredValue: size},
		{name: "expired, readings lost", phase: v1alpha1.PhaseExpired, since: time.Hour, idle: idle(metav1.ConditionUnknown), held: size, unmeasuredValue: size},
		{name: "just started, not polled yet", phase: v1alpha1.PhaseReserved, since: time.Minute, held: size},
		{name: "just started, no reading yet", phase: v1alpha1.PhaseReserved, since: MaxActivityInterval, idle: idle(metav1.ConditionUnknown), held: size},
		{name: "just past the longest interval", phase: v1alpha1.PhaseReserved, since: MaxActivityInterval + time.Second, held: size, unmeasuredValue: size},
		{name: "just started, without a source", phase: v1alpha1.PhaseReserved, since: time.Second, noSource: true, held: size, unmeasuredValue: size},
		{name: "found idle, the source just removed", phase: v1alpha1.PhaseReserved, since: time.Hour, idle: idle(metav1.ConditionTrue), noSource: true, held: size, idleMiB: size},
		{name: "being released", phase: v1alpha1.PhaseReleasing, since: time.Hour, held: size},
		{name: "being deleted", phase: v1alpha1.PhaseReserved, since: time.Hour, deleted: &deleted, held: size},
		{name: "waiting without a device", phase: v1alpha1.PhasePending, since: time.Hour, noDevice: true},
		{name: "reserved without a device yet", phase: v1alpha1.PhaseReserved, since: time.Hour, noDevice: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ga := v1alpha1.GPUReservation{
				// Created long before: the time since it was reserved counts.
				ObjectMeta: metav1.ObjectMeta{Name: "r", CreationTimestamp: metav1.NewTime(now.Add(-24 * time.Hour)), DeletionTimestamp: tc.deleted},
				Spec:       v1alpha1.GPUReservationSpec{Pool: testDeviceClass, Memory: ptr.To(resource.MustParse("20Gi"))},
				Status: v1alpha1.GPUReservationStatus{Phase: tc.phase, Device: "d", Conditions: []metav1.Condition{
					{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue, LastTransitionTime: metav1.NewTime(now.Add(-tc.since))}}},
			}
			if tc.noDevice {
				ga.Status.Device = ""
			}
			if tc.idle != nil {
				ga.Status.Conditions = append(ga.Status.Conditions, *tc.idle)
			}
			v := poolValues(&inventory.Pool{Name: testDeviceClass}, []v1alpha1.GPUReservation{ga}, now, !tc.noSource)
			if want := (history.PoolValues{0, tc.held, tc.idleMiB, 0, tc.unmeasuredValue}); v != want {
				t.Errorf("pool values %v, want %v (capacity, held, idle, unavailable, unmeasured in MiB)", v, want)
			}
		})
	}
}

// TestPoolSampleUnmeasured: the hour a pool closes with has the unmeasured
// memory of all its reservations, by the clock and the source of the writer: a
// reservation just made counts only without a source, where no reading can come.
func TestPoolSampleUnmeasured(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	reserved := func(name string, since time.Duration) v1alpha1.GPUReservation {
		return v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.GPUReservationSpec{Pool: testDeviceClass, Memory: ptr.To(resource.MustParse("20Gi"))},
			Status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved, Device: "d", Conditions: []metav1.Condition{
				{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue, LastTransitionTime: metav1.NewTime(now.Add(-since))}}}}
	}
	items := []v1alpha1.GPUReservation{reserved("a", time.Hour), reserved("b", 2*time.Hour), reserved("new", time.Minute)}
	for _, tc := range []struct {
		source string
		want   int32
	}{{ActivityPrometheus, 40 * 1024}, {ActivityNone, 60 * 1024}} {
		t.Run(tc.source, func(t *testing.T) {
			w := newHistoryWriter(nil, nil, Config{Pools: []string{testDeviceClass}, HistoryStep: v1alpha1.HistoryFineStep, Activity: ActivityConfig{Source: tc.source}})
			w.sample(now, map[string]*inventory.Pool{testDeviceClass: {Name: testDeviceClass}}, items, true)
			w.poolSamples.Close(now.Add(time.Hour))
			got := w.poolSamples.Take()[testDeviceClass]
			if want := [5]int32{0, 60 * 1024, 0, 0, tc.want}; len(got) != 1 || got[0].Values != want {
				t.Errorf("hours %+v, want one of %v (capacity, held, idle, unavailable, unmeasured in MiB)", got, want)
			}
		})
	}
}

// TestCardCapKeepsTheFirstCards: which cards have a history does not change
// from one publish to the next: the first by the order of the pools, then of
// the pool's cards. The portal says by the same rule which have none. A card
// that comes before them moves the choice by one.
func TestCardCapKeepsTheFirstCards(t *testing.T) {
	const first, second = "z-first.example.com", "a-second.example.com"
	w := newHistoryWriter(nil, nil, Config{Pools: []string{first, second}, PolicyParams: policyParamsKey, HistoryStep: v1alpha1.HistoryFineStep})
	pool := func(name string, from, n int) *inventory.Pool {
		p := &inventory.Pool{Name: name, Driver: testDriver}
		for i := from; i < n; i++ {
			p.Cards = append(p.Cards, inventory.Card{ID: fmt.Sprintf("card-%04d", i), Members: []inventory.Device{{Name: fmt.Sprintf("d-%d", i), Pool: "rp"}}})
		}
		return p
	}
	kept := func(name string, i int) bool {
		id := fmt.Sprintf("card-%04d", i)
		_, ok := w.known[cardKey{Name: CardHistoryName(name, id), Pool: name, ID: id}]
		return ok
	}
	for range 3 {
		w.sample(time.Now(), map[string]*inventory.Pool{first: pool(first, 1, 501), second: pool(second, 0, 100)}, nil, false)
		if !kept(first, 500) || !kept(second, 11) || kept(second, 12) {
			t.Fatal("want the 500 cards of the first pool and the first 12 of the second")
		}
	}
	w.sample(time.Now(), map[string]*inventory.Pool{first: pool(first, 0, 501), second: pool(second, 0, 100)}, nil, false)
	if !kept(first, 0) || !kept(second, 10) || kept(second, 11) {
		t.Error("a card that comes first does not take the place of the last one")
	}
}

// TestCardCapCountsPublishedCards: the card bound counts the cards of the
// last publish, not those absent but still remembered for their deletion.
func TestCardCapCountsPublishedCards(t *testing.T) {
	w := newHistoryWriter(nil, nil, Config{Pools: []string{testDeviceClass}, PolicyParams: policyParamsKey, HistoryStep: v1alpha1.HistoryFineStep})
	now := time.Now()
	for i := range MaxCardHistories {
		w.seen[cardKey{Name: fmt.Sprintf("gone-%d", i)}] = now.Add(-time.Hour)
	}
	pool := func(n int) map[string]*inventory.Pool {
		p := &inventory.Pool{Name: testDeviceClass, Driver: testDriver}
		for i := range n {
			p.Cards = append(p.Cards, inventory.Card{ID: fmt.Sprintf("card-%d", i), Members: []inventory.Device{{Name: fmt.Sprintf("d-%d", i), Pool: "rp"}}})
		}
		return map[string]*inventory.Pool{testDeviceClass: p}
	}
	w.sample(now, pool(10), nil, false)
	if len(w.known) != 10 {
		t.Errorf("%d cards known after a publish of 10 with %d absent ones remembered, want 10", len(w.known), MaxCardHistories)
	}
	w.sample(now, pool(MaxCardHistories+88), nil, false)
	if len(w.known) != MaxCardHistories {
		t.Errorf("%d cards known after a publish of %d, want the bound %d", len(w.known), MaxCardHistories+88, MaxCardHistories)
	}
}
