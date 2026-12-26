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

// The layouts of healthSlices.
const (
	cardWhole  = iota // gpu-0-p0 and gpu-0-p1 on card GPU-0
	cardRecut         // gpu-0-p1 re-cut away, gpu-0-p0 stays on GPU-0
	cardOffBus        // no device of GPU-0; another card's device only
	cardMemory        // gpu-0-p1 republished with 20Gi instead of 40Gi
)

// healthSlices is one resource pool "n1" of driver "a" with card GPU-0 (its
// parent attribute) of two 40Gi partitions on counter set gpu-0, in the
// layout, the first partition tainted with value (and effect, NoSchedule
// when empty) when value is not empty.
func healthSlices(value string, layout int, effect ...resourcev1.DeviceTaintEffect) []resourcev1.ResourceSlice {
	dev := func(name, card, memory string) resourcev1.Device {
		return resourcev1.Device{
			Name:             name,
			Attributes:       map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"parentUUID": {StringValue: ptr.To(card)}},
			Capacity:         map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse(memory)}},
			ConsumesCounters: []resourcev1.DeviceCounterConsumption{{CounterSet: card}},
		}
	}
	devs := []resourcev1.Device{dev("gpu-0-p0", "GPU-0", "40Gi")}
	if value != "" {
		devs[0].Taints = []resourcev1.DeviceTaint{{Key: "a/unhealthy", Value: value, Effect: append(effect, resourcev1.DeviceTaintEffectNoSchedule)[0]}}
	}
	switch layout {
	case cardWhole:
		devs = append(devs, dev("gpu-0-p1", "GPU-0", "40Gi"))
	case cardOffBus:
		devs = []resourcev1.Device{dev("gpu-9-p0", "GPU-9", "40Gi")}
	case cardMemory:
		devs = append(devs, dev("gpu-0-p1", "GPU-0", "20Gi"))
	}
	return []resourcev1.ResourceSlice{{Spec: resourcev1.ResourceSliceSpec{
		Driver: "a", Pool: resourcev1.ResourcePool{Name: "n1", Generation: 1, ResourceSliceCount: 1}, NodeName: ptr.To("n1"), Devices: devs,
	}}}
}

// TestApplyCardHealth: the transitions of CardHealthy on a reservation that
// holds gpu-0-p1 of card GPU-0. It is absent while the card was always
// healthy; False with the card's reason and one Warning event when it turns
// unhealthy; True (Recovered) with one Normal event when it is healthy again
// and its device published; left as it is while nothing is known. Gone only
// when no device of the card is published (no event: DevicePublished told);
// a re-cut that removed the slice alone is DevicePublished's, not this one's.
func TestApplyCardHealth(t *testing.T) {
	t.Parallel()
	unhealthy := func(reason string) *metav1.Condition {
		return &metav1.Condition{Type: v1alpha1.ConditionCardHealthy, Status: metav1.ConditionFalse, Reason: reason}
	}
	recovered := &metav1.Condition{Type: v1alpha1.ConditionCardHealthy, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonCardRecovered}
	notPublished := &metav1.Condition{Type: v1alpha1.ConditionDevicePublished, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonDeviceNotPublished}
	tests := []struct {
		name      string
		before    []*metav1.Condition
		slices    []resourcev1.ResourceSlice
		want      *metav1.Condition
		event     string
		noExecute bool
		nodeGone  bool
	}{
		{name: "always healthy", slices: healthSlices("", cardWhole)},
		{name: "a sibling reports memory errors", slices: healthSlices("memoryErrors", cardWhole),
			want: unhealthy(v1alpha1.ReasonCardMemoryErrors), event: "Warning CardUnhealthy"},
		{name: "off the bus, NoExecute", slices: healthSlices("offBus", cardWhole, resourcev1.DeviceTaintEffectNoExecute),
			want: unhealthy(v1alpha1.ReasonCardOffBus), event: "Warning CardUnhealthy", noExecute: true},
		{name: "another taint", slices: healthSlices("xid79", cardWhole), want: unhealthy(v1alpha1.ReasonCardOther), event: "Warning CardUnhealthy"},
		{name: "no device of the card is published", slices: healthSlices("", cardOffBus), want: unhealthy(v1alpha1.ReasonCardGone)},
		{name: "a re-cut removed the slice alone", slices: healthSlices("", cardRecut)},
		{name: "a re-cut on a card with memory errors", slices: healthSlices("memoryErrors", cardRecut),
			want: unhealthy(v1alpha1.ReasonCardMemoryErrors), event: "Warning CardUnhealthy"},
		{name: "still unhealthy: no second event", before: []*metav1.Condition{unhealthy(v1alpha1.ReasonCardMemoryErrors)},
			slices: healthSlices("memoryErrors", cardWhole), want: unhealthy(v1alpha1.ReasonCardMemoryErrors)},
		{name: "healthy again", before: []*metav1.Condition{unhealthy(v1alpha1.ReasonCardMemoryErrors)},
			slices: healthSlices("", cardWhole), want: recovered, event: "Normal CardRecovered"},
		{name: "back with another memory: not recovered while DevicePublished is False",
			before: []*metav1.Condition{unhealthy(v1alpha1.ReasonCardGone), notPublished},
			slices: healthSlices("", cardMemory), want: unhealthy(v1alpha1.ReasonCardGone)},
		{name: "still recovered", before: []*metav1.Condition{recovered}, slices: healthSlices("", cardWhole), want: recovered},
		{name: "unhealthy after a recovery", before: []*metav1.Condition{recovered}, slices: healthSlices("offBus", cardWhole),
			want: unhealthy(v1alpha1.ReasonCardOffBus), event: "Warning CardUnhealthy"},
		{name: "nothing known keeps the condition", before: []*metav1.Condition{unhealthy(v1alpha1.ReasonCardMemoryErrors)},
			want: unhealthy(v1alpha1.ReasonCardMemoryErrors)},
		// Decision 49: a node gone with its slices is the card gone, never
		// Recovered (no event: DevicePublished told).
		{name: "recovered, then the node gone", before: []*metav1.Condition{recovered, notPublished}, nodeGone: true,
			want: unhealthy(v1alpha1.ReasonCardGone)},
		{name: "node gone, never unhealthy", nodeGone: true, want: unhealthy(v1alpha1.ReasonCardGone)},
		{name: "node gone but its slices still published", slices: healthSlices("", cardWhole), nodeGone: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := record.NewFakeRecorder(4)
			r := &GPUReservationReconciler{recorder: rec}
			ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns"}}
			ga.Status.ReadableDevice, ga.Status.Card = "SIM 40 GB slice", "GPU-0"
			for _, c := range tt.before {
				ga.Status.Conditions = append(ga.Status.Conditions, *c)
			}
			claim := &resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
				Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Driver: "a", Pool: "n1", Device: "gpu-0-p1"}}},
			}}}
			r.applyCardHealth(ga, claim, tt.slices, tt.nodeGone)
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
			if tt.slices != nil && tt.before == nil && got != nil && got.Status == metav1.ConditionFalse &&
				got.Message != cardUnhealthyMessage("SIM 40 GB slice", inventory.Health(got.Reason), tt.noExecute, false) {
				t.Errorf("message %q", got.Message)
			}
		})
	}
}

// TestCardUnhealthyMessage: the message names the device, the reason in
// words, whether the reservation keeps running (NoSchedule) or Kubernetes
// evicts its pods (NoExecute), that it is counted, that it cannot be
// renewed, and what to do.
func TestCardUnhealthyMessage(t *testing.T) {
	t.Parallel()
	got := cardUnhealthyMessage("SIM-B-80GB #1, 40 GB slice", inventory.HealthMemoryErrors, false, false)
	want := "the card of SIM-B-80GB #1, 40 GB slice is unhealthy (memory errors); the reservation keeps running and is counted " +
		"until you delete it; it cannot be renewed while the card is unhealthy; reserve again for a healthy card"
	if got != want {
		t.Errorf("message\n got %q\nwant %q", got, want)
	}
	// Decision 85: with the billing paused the message says so.
	got = cardUnhealthyMessage("SIM-B-80GB #1, 40 GB slice", inventory.HealthMemoryErrors, false, true)
	want = "the card of SIM-B-80GB #1, 40 GB slice is unhealthy (memory errors); the reservation keeps running and is counted " +
		"until you delete it; it is not billed until the card is healthy again; it cannot be renewed while the card is unhealthy; " +
		"reserve again for a healthy card"
	if got != want {
		t.Errorf("paused message\n got %q\nwant %q", got, want)
	}
	got = cardUnhealthyMessage("SIM-B-80GB #1, 40 GB slice", inventory.HealthOffBus, true, false)
	want = "the card of SIM-B-80GB #1, 40 GB slice is unhealthy (off the bus); Kubernetes evicts the pods that use it " +
		"(the driver's NoExecute taint); the reservation is kept and counted until you delete it; " +
		"it cannot be renewed while the card is unhealthy; reserve again for a healthy card"
	if got != want {
		t.Errorf("NoExecute message\n got %q\nwant %q", got, want)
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
			{ID: "n/gpu-2", Health: inventory.HealthOther},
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
	(&SizesPublisher{}).countHealthTransitions(&inventory.Pool{Name: pool})
	forgetPool(pool)
	got = gather(t)
	for _, name := range []string{metricCardsUnhealthy, metricCardHealthTransitions} {
		for _, m := range got[name].GetMetric() {
			if labelValue(m, "pool") == pool {
				t.Errorf("after forgetPool: %s %v", name, m)
			}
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

// TestPlaceWholeCardsExcludesUnhealthy: a whole-card claim rules out the
// unhealthy cards that carry the card attribute (a driver may taint a
// partition and leave the full device untainted), and is want itself when
// no card is unhealthy; verifyClaim's check finds a pending whole-card claim
// made before the fault unsafe.
func TestPlaceWholeCardsExcludesUnhealthy(t *testing.T) {
	two := int32(2)
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUReservationSpec{Pool: testPoolB, Cards: &two},
	}
	class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: testPoolB}}
	full := resource.MustParse("80Gi")
	card := func(attr string, h inventory.Health) inventory.Card {
		return inventory.Card{ID: "n/" + attr, Attribute: attr, Health: h, FullSize: full, WholeDevice: true,
			Sizes: []inventory.Size{{Memory: full, Total: 1, Free: 1}}}
	}
	r := &GPUReservationReconciler{cfg: Config{CardAttribute: testCardAttribute}}
	want := buildWholeCardClaim(ga, testPoolB, testDriverB, "type", full)
	size := claimText(testDriverB, "type", full, true)

	healthy := &inventory.Pool{Name: testPoolB, Cards: []inventory.Card{card("GPU-0", inventory.HealthOK), card("GPU-1", inventory.HealthOK)}}
	if got, _ := r.place(t.Context(), ga, class, healthy, want); got.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression != size {
		t.Errorf("no unhealthy card: selector %q, want %q", got.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression, size)
	}

	sick := &inventory.Pool{Name: testPoolB, Cards: []inventory.Card{card("GPU-0", inventory.HealthOK), card("GPU-1", inventory.HealthMemoryErrors)}}
	excl := exclusionFor(sick, full, testCardAttribute)
	wantSel := size + ExclusionSelector(testDriverB, testCardAttribute, []cardValue{{Value: "GPU-1"}})
	got, _ := r.place(t.Context(), ga, class, sick, buildWholeCardClaim(ga, testPoolB, testDriverB, "type", full))
	if sel := got.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression; sel != wantSel || got.Spec.Devices.Requests[0].Exactly.Count != 2 {
		t.Errorf("unhealthy GPU-1: selector %q count %d, want %q and 2", sel, got.Spec.Devices.Requests[0].Exactly.Count, wantSel)
	}
	if diff := claimMismatch(got, want, testDriverB, testCardAttribute); diff != "" {
		t.Errorf("the excluding claim does not match the assignment: %s", diff)
	}
	if why := unsafeUnderMarking(want, excl, size, testDriverB, testCardAttribute); why == "" {
		t.Error("a pending whole-card claim made before the fault is safe, want it made again")
	}
	if why := unsafeUnderMarking(got, excl, size, testDriverB, testCardAttribute); why != "" {
		t.Errorf("the claim as built now is unsafe: %s", why)
	}
}

// TestMarkingTooLargeNamesUnhealthyCards: the message counts the cards
// reserved for whole-card use and the unhealthy ones apart, so that the
// administrator is not sent to empty the list.
func TestMarkingTooLargeNamesUnhealthyCards(t *testing.T) {
	r := &GPUReservationReconciler{recorder: record.NewFakeRecorder(4)}
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}
	r.markingTooLarge(ga, testPoolB, 3, 150, 0, 0)
	want := "pool " + testPoolB + " has too many cards to rule out in one claim selector: 3 reserved for whole-card use and 150 unhealthy; " +
		"shorten the whole-card list or have the unhealthy cards repaired"
	if c := reservedCondition(ga); c == nil || c.Message != want {
		t.Errorf("condition %+v, want %q", c, want)
	}
	pool := &inventory.Pool{Cards: []inventory.Card{
		{Attribute: "A", FullCardOnly: true, FullSize: resource.MustParse("80Gi"), Sizes: []inventory.Size{{Memory: resource.MustParse("20Gi"), Total: 1}}},
		{Attribute: "B", Health: inventory.HealthOffBus, Sizes: []inventory.Size{{Memory: resource.MustParse("20Gi"), Total: 1}}},
		{Attribute: "C", Health: inventory.HealthOther, Sizes: []inventory.Size{{Memory: resource.MustParse("20Gi"), Total: 1}}},
	}}
	if reserved, unhealthy := excludedCounts(pool, resource.MustParse("20Gi")); reserved != 1 || unhealthy != 2 {
		t.Errorf("excludedCounts = %d, %d; want 1, 2", reserved, unhealthy)
	}
}

// TestNoCapacityMessageUnhealthy: devices that would be free on an
// unhealthy card are not "in use"; the message counts them apart.
func TestNoCapacityMessageUnhealthy(t *testing.T) {
	pool := &inventory.Pool{Name: "p", Sizes: []inventory.Size{{Memory: resource.MustParse("40Gi"), Total: 4, Unhealthy: 2}}}
	want := "Pool p is full, contact the administrator. No free 40Gi device in pool p (2 of 4 in use, 2 on unhealthy cards); " +
		"the reservation waits for a release or a repair"
	if got := noCapacityMessage(pool, resource.MustParse("40Gi")); got != want {
		t.Errorf("noCapacityMessage = %q, want %q", got, want)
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
