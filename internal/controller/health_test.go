package controller

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// healthSlices is one resource pool "n1" of driver "a" with one card of two
// 40Gi partitions on counter set gpu-0, the first tainted with value when it
// is not empty; without the partition gpu-0-p1 when gone.
func healthSlices(value string, gone bool) []resourcev1.ResourceSlice {
	dev := func(name string) resourcev1.Device {
		return resourcev1.Device{
			Name:             name,
			Capacity:         map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse("40Gi")}},
			ConsumesCounters: []resourcev1.DeviceCounterConsumption{{CounterSet: "gpu-0"}},
		}
	}
	devs := []resourcev1.Device{dev("gpu-0-p0")}
	if value != "" {
		devs[0].Taints = []resourcev1.DeviceTaint{{Key: "a/unhealthy", Value: value, Effect: resourcev1.DeviceTaintEffectNoSchedule}}
	}
	if !gone {
		devs = append(devs, dev("gpu-0-p1"))
	}
	return []resourcev1.ResourceSlice{{Spec: resourcev1.ResourceSliceSpec{
		Driver: "a", Pool: resourcev1.ResourcePool{Name: "n1", Generation: 1, ResourceSliceCount: 1}, NodeName: ptr.To("n1"), Devices: devs,
	}}}
}

// TestApplyCardHealth: the transitions of CardHealthy on a reservation that
// holds gpu-0-p1. It is absent while the card was always healthy; False with
// the card's reason and one Warning event when it turns unhealthy; True
// (Recovered) with one Normal event when it is healthy again; left as it is
// while nothing is known.
func TestApplyCardHealth(t *testing.T) {
	t.Parallel()
	unhealthy := func(reason string) *metav1.Condition {
		return &metav1.Condition{Type: v1alpha1.ConditionCardHealthy, Status: metav1.ConditionFalse, Reason: reason}
	}
	recovered := &metav1.Condition{Type: v1alpha1.ConditionCardHealthy, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonCardRecovered}
	tests := []struct {
		name   string
		before *metav1.Condition
		slices []resourcev1.ResourceSlice
		want   *metav1.Condition
		event  string
	}{
		{"always healthy", nil, healthSlices("", false), nil, ""},
		{"a sibling reports memory errors", nil, healthSlices("memoryErrors", false), unhealthy(v1alpha1.ReasonCardMemoryErrors), "Warning CardUnhealthy"},
		{"off the bus", nil, healthSlices("offBus", false), unhealthy(v1alpha1.ReasonCardOffBus), "Warning CardUnhealthy"},
		{"another taint", nil, healthSlices("xid79", false), unhealthy(v1alpha1.ReasonCardUnknown), "Warning CardUnhealthy"},
		{"the device is gone", nil, healthSlices("", true), unhealthy(v1alpha1.ReasonCardGone), "Warning CardUnhealthy"},
		{"still unhealthy: no second event", unhealthy(v1alpha1.ReasonCardMemoryErrors), healthSlices("memoryErrors", false),
			unhealthy(v1alpha1.ReasonCardMemoryErrors), ""},
		{"healthy again", unhealthy(v1alpha1.ReasonCardMemoryErrors), healthSlices("", false), recovered, "Normal CardRecovered"},
		{"still recovered", recovered, healthSlices("", false), recovered, ""},
		{"unhealthy after a recovery", recovered, healthSlices("offBus", false), unhealthy(v1alpha1.ReasonCardOffBus), "Warning CardUnhealthy"},
		{"nothing known keeps the condition", unhealthy(v1alpha1.ReasonCardMemoryErrors), nil, unhealthy(v1alpha1.ReasonCardMemoryErrors), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := record.NewFakeRecorder(4)
			r := &GPUReservationReconciler{recorder: rec}
			ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns"}}
			ga.Status.ReadableDevice = "SIM 40 GB slice"
			if tt.before != nil {
				ga.Status.Conditions = []metav1.Condition{*tt.before}
			}
			claim := &resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
				Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Driver: "a", Pool: "n1", Device: "gpu-0-p1"}}},
			}}}
			r.applyCardHealth(ga, claim, tt.slices)
			got := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionCardHealthy)
			switch {
			case tt.want == nil && got != nil:
				t.Errorf("condition %+v, want none", got)
			case tt.want != nil && (got == nil || got.Status != tt.want.Status || got.Reason != tt.want.Reason):
				t.Errorf("condition %+v, want %s/%s", got, tt.want.Status, tt.want.Reason)
			}
			var events []string
			for len(rec.Events) > 0 {
				events = append(events, <-rec.Events)
			}
			switch {
			case tt.event == "" && len(events) != 0:
				t.Errorf("events %v, want none", events)
			case tt.event != "" && (len(events) != 1 || !strings.HasPrefix(events[0], tt.event)):
				t.Errorf("events %v, want one %q", events, tt.event)
			}
			if tt.slices != nil && got != nil && got.Status == metav1.ConditionFalse && got.Message != cardUnhealthyMessage("SIM 40 GB slice", got.Reason) {
				t.Errorf("message %q", got.Message)
			}
		})
	}
}

// TestCardUnhealthyMessage: the message names the device, the reason in
// words, that the reservation keeps running and is counted, that it cannot be
// renewed, and what to do.
func TestCardUnhealthyMessage(t *testing.T) {
	t.Parallel()
	got := cardUnhealthyMessage("SIM-B-80GB #1, 40 GB slice", v1alpha1.ReasonCardMemoryErrors)
	want := "the card of SIM-B-80GB #1, 40 GB slice is unhealthy (memory errors); the reservation keeps running and is counted " +
		"until you delete it; it cannot be renewed while the card is unhealthy; reserve again for a healthy card"
	if got != want {
		t.Errorf("message\n got %q\nwant %q", got, want)
	}
}

// sickDevice is testDevice with a NoSchedule taint of the value.
func sickDevice(name, model, card, memory, value string) resourcev1.Device {
	d := testDevice(name, model, card, memory)
	d.Taints = []resourcev1.DeviceTaint{{Key: "x.example.com/unhealthy", Value: value, Effect: resourcev1.DeviceTaintEffectNoSchedule}}
	return d
}

// TestPoolStatusCardsHealthy: status.unhealthyCards counts the unhealthy
// cards and CardsHealthy names them with their reasons, at most five.
func TestPoolStatusCardsHealthy(t *testing.T) {
	healthy := fakePool(t, testDevice("a-0", testModelA, "GPU-0", "40Gi"), testDevice("b-0", testModelA, "GPU-1", "40Gi"))
	st := listedStatus(gpuPool("pool-x", "", 2), healthy)
	if st.UnhealthyCards != 0 {
		t.Errorf("unhealthyCards %d, want 0", st.UnhealthyCards)
	}
	condition(t, st, v1alpha1.PoolConditionCardsHealthy, metav1.ConditionTrue, v1alpha1.PoolReasonCardsHealthy)

	sick := fakePool(t, sickDevice("a-0", testModelA, "GPU-0", "40Gi", "memoryErrors"), testDevice("a-1", testModelA, "GPU-0", "40Gi"),
		testDevice("b-0", testModelA, "GPU-1", "40Gi"))
	st = listedStatus(gpuPool("pool-x", "", 2), sick)
	if st.UnhealthyCards != 1 {
		t.Errorf("unhealthyCards %d, want 1", st.UnhealthyCards)
	}
	condition(t, st, v1alpha1.PoolConditionCardsHealthy, metav1.ConditionFalse, v1alpha1.PoolReasonCardsUnhealthy)
	c := meta.FindStatusCondition(st.Conditions, v1alpha1.PoolConditionCardsHealthy)
	if want := "1 card unhealthy, it takes no new reservation: GPU-0 (memory errors)"; c.Message != want {
		t.Errorf("message %q, want %q", c.Message, want)
	}

	var many []resourcev1.Device
	for i := range 7 {
		many = append(many, sickDevice(fmt.Sprintf("d-%d", i), testModelA, fmt.Sprintf("GPU-%d", i), "40Gi", "offBus"))
	}
	st = listedStatus(gpuPool("pool-x", "", 2), fakePool(t, many...))
	c = meta.FindStatusCondition(st.Conditions, v1alpha1.PoolConditionCardsHealthy)
	if st.UnhealthyCards != 7 || !strings.HasPrefix(c.Message, "7 cards unhealthy, they take no new reservation: GPU-0 (off the bus), ") ||
		!strings.HasSuffix(c.Message, "GPU-4 (off the bus) and 2 more") {
		t.Errorf("seven cards: %d, %q", st.UnhealthyCards, c.Message)
	}
}

// TestRecordPoolCardHealth: the gauges of an unhealthy card: the cards per
// bounded reason (every reason has a series), and the devices that would be
// free under state unhealthy.
func TestRecordPoolCardHealth(t *testing.T) {
	const pool = "health-metrics.example.com"
	recordPool(&inventory.Pool{
		Name:  pool,
		Sizes: []inventory.Size{{Memory: resource.MustParse("40Gi"), Total: 4, Free: 2, Unhealthy: 2}},
		Cards: []inventory.Card{
			{ID: "n/gpu-0", Health: inventory.HealthMemoryErrors},
			{ID: "n/gpu-1"},
			{ID: "n/gpu-2", Health: inventory.HealthUnknown},
		},
	})
	t.Cleanup(func() { forgetPool(pool) })
	got := gather(t)
	values := map[string]float64{}
	for _, m := range got[metricCardsUnhealthy].GetMetric() {
		if labelValue(m, "pool") == pool {
			values[labelValue(m, "reason")] = m.GetGauge().GetValue()
		}
	}
	if want := map[string]float64{"memory_errors": 1, "off_bus": 0, "other": 1}; !maps.Equal(values, want) {
		t.Errorf("%s = %v, want %v", metricCardsUnhealthy, values, want)
	}
	found := false
	for _, m := range got[metricPoolDevices].GetMetric() {
		if labelValue(m, "pool") == pool && labelValue(m, "state") == stateUnhealthy {
			found = m.GetGauge().GetValue() == 2
		}
	}
	if !found {
		t.Errorf("%s{state=%s} of %s is not 2", metricPoolDevices, stateUnhealthy, pool)
	}
	forgetPool(pool)
	for _, m := range gather(t)[metricCardsUnhealthy].GetMetric() {
		if labelValue(m, "pool") == pool {
			t.Errorf("after forgetPool: %v", m)
		}
	}
}

// TestCountHealthTransitions: the first publish of a pool seeds what it
// knows and counts nothing; then each card that turns unhealthy or healthy
// counts once, also across a publish in which the card is missing (a driver
// restarting).
func TestCountHealthTransitions(t *testing.T) {
	const pool = "health-transitions.example.com"
	p := &SizesPublisher{}
	read := func(to string) float64 {
		for _, m := range gather(t)[metricCardHealthTransitions].GetMetric() {
			if labelValue(m, "pool") == pool && labelValue(m, "to") == to {
				return m.GetCounter().GetValue()
			}
		}
		return -1
	}
	cards := func(h0, h1 inventory.Health) *inventory.Pool {
		return &inventory.Pool{Name: pool, Cards: []inventory.Card{{ID: "gpu-0", Health: h0}, {ID: "gpu-1", Health: h1}}}
	}
	p.countHealthTransitions(cards(inventory.HealthMemoryErrors, inventory.HealthOK))
	if read("unhealthy") != 0 || read("healthy") != 0 {
		t.Fatalf("after the seed: %v unhealthy, %v healthy; want 0, 0", read("unhealthy"), read("healthy"))
	}
	p.countHealthTransitions(cards(inventory.HealthMemoryErrors, inventory.HealthOffBus))
	p.countHealthTransitions(cards(inventory.HealthMemoryErrors, inventory.HealthOffBus))
	p.countHealthTransitions(&inventory.Pool{Name: pool}) // restarting: no card
	p.countHealthTransitions(cards(inventory.HealthOK, inventory.HealthOffBus))
	if read("unhealthy") != 1 || read("healthy") != 1 {
		t.Errorf("%v unhealthy, %v healthy; want 1, 1", read("unhealthy"), read("healthy"))
	}
}

// TestCardHealthBlocksRenewal: a renewal is held while CardHealthy is False.
func TestCardHealthBlocksRenewal(t *testing.T) {
	t.Parallel()
	ga := &v1alpha1.GPUReservation{}
	if cardUnhealthy(ga) {
		t.Error("no condition: unhealthy")
	}
	setCondition(ga, v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardOffBus, "x")
	if !cardUnhealthy(ga) {
		t.Error("False: not unhealthy")
	}
	setCondition(ga, v1alpha1.ConditionCardHealthy, metav1.ConditionTrue, v1alpha1.ReasonCardRecovered, "x")
	if cardUnhealthy(ga) {
		t.Error("Recovered: unhealthy")
	}
}
