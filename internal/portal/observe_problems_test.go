package portal

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

var probNow = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

const (
	probClass = "gpu-a.example.com"
	probTitle = "A100 80 GB"
)

func ago(d time.Duration) metav1.Time { return metav1.NewTime(probNow.Add(-d)) }

func probCard(number int, node string, h inventory.Health) CardView {
	id := fmt.Sprintf("%s/%d", node, number)
	return CardView{Number: number, Attribute: "attr-" + id, Health: pools.HealthText(h), node: node,
		card: &inventory.Card{ID: id, Health: h}}
}

func probInventory(cards ...CardView) *InventoryView {
	return &InventoryView{Pools: []PoolView{{Name: probClass, ReadableName: probTitle, Model: "A100", Cards: cards}}}
}

func probPool(conds ...metav1.Condition) v1alpha1.GPUPool {
	p := v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: probClass}}
	p.Status.ReadableName, p.Status.Model, p.Status.Conditions = probTitle, "A100", conds
	return p
}

func probCond(typ string, status metav1.ConditionStatus, reason string) metav1.Condition {
	return metav1.Condition{Type: typ, Status: status, Reason: reason, Message: "raw " + probClass + " text", LastTransitionTime: ago(time.Hour)}
}

func probNode(name string, labels map[string]string, ready corev1.ConditionStatus) corev1.Node {
	l := map[string]string{"nvidia.com/gpu.present": "true"}
	for k, v := range labels {
		l[k] = v
	}
	n := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: l}}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready, LastTransitionTime: ago(2 * time.Hour)}}
	return n
}

func probReservation(name string, phase v1alpha1.GPUReservationPhase, conds ...metav1.Condition) v1alpha1.GPUReservation {
	ga := v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "red-1", Name: name, UID: types.UID("uid-" + name)}}
	ga.Spec.Pool, ga.Status.Team, ga.Status.Phase, ga.Status.Conditions = probClass, "red", phase, conds
	return ga
}

func probEvent(kind, ns, name, reason string) corev1.Event {
	e := corev1.Event{Type: corev1.EventTypeWarning, Reason: reason, Message: "=raw <b>" + probClass + "</b>",
		FirstTimestamp: ago(20 * time.Minute), LastTimestamp: ago(time.Minute)}
	e.InvolvedObject = corev1.ObjectReference{Kind: kind, Namespace: ns, Name: name, APIVersion: v1alpha1.GroupVersion.String()}
	if kind == kindNode {
		e.InvolvedObject.APIVersion = "v1"
	}
	e.Source.Component = controller.ControllerName
	return e
}

func probReasons(l problemList) []string {
	out := []string{}
	for _, p := range l.Rows {
		out = append(out, p.Reason)
	}
	return out
}

// TestBuildProblems: what is a problem and what is not, source by source.
func TestBuildProblems(t *testing.T) {
	t.Parallel()
	reservedFalse := func(reason string) metav1.Condition {
		return probCond(v1alpha1.ConditionReserved, metav1.ConditionFalse, reason)
	}
	outside := map[string]string{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse}
	unmanagedPool := func(phase v1alpha1.UnmanagedNodePhase, msg string, conds ...metav1.Condition) []v1alpha1.GPUPool {
		p := probPool(conds...)
		p.Status.UnmanagedNodes = []v1alpha1.UnmanagedNodeStatus{{Node: "gpu-1", Phase: phase, GPUStackMessage: msg}}
		return []v1alpha1.GPUPool{p}
	}
	refused := func(n int32, reason string) v1alpha1.GPUPool {
		p := probPool()
		p.Status.Demand = &v1alpha1.GPUPoolDemand{Since: ago(3 * time.Hour), Refused24h: []v1alpha1.DemandReasonCount{{Reason: reason, Count: n}}}
		return p
	}
	sourceUnknown := probReservation("a", v1alpha1.PhaseReserved,
		probCond(v1alpha1.ConditionIdle, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable))
	fresh, stale := probNow.Add(-5*time.Minute), probNow.Add(-2*time.Hour)

	for _, tc := range []struct {
		name string
		in   problemsInput
		want []string
	}{
		{"nothing read", problemsInput{}, nil},
		{"healthy", problemsInput{
			Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK)),
			Pools:     []v1alpha1.GPUPool{probPool(probCond(v1alpha1.PoolConditionCardsHealthy, metav1.ConditionTrue, v1alpha1.PoolReasonCardsHealthy))},
			Nodes:     []corev1.Node{probNode("gpu-1", nil, corev1.ConditionTrue)},
		}, nil},

		{"unhealthy card, once with its pool and its reservation", problemsInput{
			Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthMemoryErrors)),
			Pools:     []v1alpha1.GPUPool{probPool(probCond(v1alpha1.PoolConditionCardsHealthy, metav1.ConditionFalse, v1alpha1.PoolReasonCardsUnhealthy))},
			Reservations: func() []v1alpha1.GPUReservation {
				ga := probReservation("a", v1alpha1.PhaseReserved, probCond(v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardMemoryErrors))
				ga.Status.Card = "attr-gpu-1/1"
				return []v1alpha1.GPUReservation{ga}
			}(),
		}, []string{v1alpha1.ReasonCardMemoryErrors}},
		{"unhealthy card with no inventory", problemsInput{
			Pools: []v1alpha1.GPUPool{probPool(probCond(v1alpha1.PoolConditionCardsHealthy, metav1.ConditionFalse, v1alpha1.PoolReasonCardsUnhealthy))},
		}, []string{v1alpha1.PoolReasonCardsUnhealthy}},
		{"card gone, once", problemsInput{
			Inventory: probInventory(),
			Reservations: []v1alpha1.GPUReservation{probReservation("a", v1alpha1.PhaseReserved,
				probCond(v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardGone),
				probCond(v1alpha1.ConditionDevicePublished, metav1.ConditionFalse, v1alpha1.ReasonDeviceNotPublished))},
		}, []string{v1alpha1.ReasonCardGone}},

		{"xid code and ecc count, none on the other card", problemsInput{
			Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK), probCard(2, "gpu-1", inventory.HealthOK)),
			Figures:   map[string]cardFigures{"gpu-1/1": {LastReading: fresh, Xid: 31, ECC: 1}, "gpu-1/2": {LastReading: fresh}},
		}, []string{problemMemoryErrors, problemXidReported}},

		{"pool conditions", problemsInput{Pools: []v1alpha1.GPUPool{probPool(
			probCond(v1alpha1.PoolConditionSlicesSeen, metav1.ConditionFalse, v1alpha1.PoolReasonNoDevices),
			probCond(v1alpha1.PoolConditionSharingSafe, metav1.ConditionFalse, v1alpha1.PoolReasonSharedDevices),
			probCond(v1alpha1.ConditionMIGModeMismatch, metav1.ConditionTrue, v1alpha1.MIGReasonMixed))},
		}, []string{v1alpha1.MIGReasonMixed, v1alpha1.PoolReasonNoDevices, v1alpha1.PoolReasonSharedDevices}},
		{"mig aligned", problemsInput{Pools: []v1alpha1.GPUPool{probPool(
			probCond(v1alpha1.ConditionMIGModeMismatch, metav1.ConditionFalse, v1alpha1.MIGReasonAligned))}}, nil},
		{"a missing class says it alone", problemsInput{Pools: []v1alpha1.GPUPool{probPool(
			probCond(v1alpha1.PoolConditionDeviceClassFound, metav1.ConditionFalse, v1alpha1.PoolReasonDeviceClassNotFound),
			probCond(v1alpha1.PoolConditionSlicesSeen, metav1.ConditionFalse, v1alpha1.PoolReasonNoDevices))},
			Inventory: &InventoryView{Pools: []PoolView{{Name: probClass, Problem: "its class does not exist"}}},
		}, []string{v1alpha1.PoolReasonDeviceClassNotFound}},
		{"a pool that cannot be shown", problemsInput{
			Inventory: &InventoryView{Pools: []PoolView{{Name: probClass, Problem: "raw " + probClass}}},
		}, []string{problemPoolNotShown}},
		{"unknown pool reason", problemsInput{Pools: []v1alpha1.GPUPool{probPool(probCond("NewCheck", metav1.ConditionFalse, "SomethingNew"))}},
			[]string{"SomethingNew"}},

		{"mig manager failed", problemsInput{
			Nodes: []corev1.Node{probNode("gpu-1", map[string]string{v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateFailed}, corev1.ConditionTrue)},
		}, []string{problemMIGLayoutFailed}},
		{"node not ready says it alone", problemsInput{Inventory: probInventory(),
			Nodes:  []corev1.Node{probNode("gpu-1", map[string]string{v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateFailed}, corev1.ConditionUnknown)},
			Events: []corev1.Event{probEvent(kindNode, "", "gpu-1", "NoDevicesPublished")},
		}, []string{problemNodeNotReady}},
		{"a node without a gpu", problemsInput{
			Nodes: []corev1.Node{probNode("cpu-1", map[string]string{"nvidia.com/gpu.present": ""}, corev1.ConditionFalse)},
		}, nil},
		{"gpu node with no card in a pool", problemsInput{Inventory: probInventory(),
			Nodes: []corev1.Node{probNode("gpu-1", nil, corev1.ConditionTrue)}}, []string{problemNodeWithoutCards}},
		{"the same with the inventory unread", problemsInput{Nodes: []corev1.Node{probNode("gpu-1", nil, corev1.ConditionTrue)}}, nil},
		{"while its layout is being cut", problemsInput{Inventory: probInventory(),
			Nodes: []corev1.Node{probNode("gpu-1", map[string]string{v1alpha1.LabelMIGConfigState: "pending"}, corev1.ConditionTrue)}}, nil},
		{"no device published", problemsInput{Inventory: probInventory(),
			Nodes:  []corev1.Node{probNode("gpu-1", nil, corev1.ConditionTrue)},
			Events: []corev1.Event{probEvent(kindNode, "", "gpu-1", "NoDevicesPublished")}}, []string{"NoDevicesPublished"}},
		{"published since", problemsInput{Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK)),
			Nodes:  []corev1.Node{probNode("gpu-1", nil, corev1.ConditionTrue)},
			Events: []corev1.Event{probEvent(kindNode, "", "gpu-1", "NoDevicesPublished")}}, nil},

		{"a node outside is not broken", problemsInput{Inventory: probInventory(),
			Pools: unmanagedPool(v1alpha1.NodePhaseUnmanaged, "", probCond(v1alpha1.PoolConditionSlicesSeen, metav1.ConditionFalse, v1alpha1.PoolReasonNoDevices)),
			Nodes: []corev1.Node{func() corev1.Node {
				n := probNode("gpu-1", outside, corev1.ConditionFalse)
				n.Labels[v1alpha1.LabelMIGConfigState] = v1alpha1.MIGConfigStateFailed
				return n
			}()},
			Events: []corev1.Event{probEvent(kindNode, "", "gpu-1", "DevicePluginGPUs"), probEvent(kindNode, "", "gpu-1", "NoDevicesPublished")},
		}, nil},
		{"nor by its pool's status alone", problemsInput{
			Pools:  unmanagedPool(v1alpha1.NodePhaseDraining, "the switch is off"),
			Events: []corev1.Event{probEvent(kindNode, "", "gpu-1", "DevicePluginGPUs")}}, nil},
		{"its switch is stuck", problemsInput{Pools: unmanagedPool(v1alpha1.NodePhaseUnmanaged, "step MIGOff has waited"),
			Nodes:  []corev1.Node{probNode("gpu-1", outside, corev1.ConditionTrue)},
			Events: []corev1.Event{probEvent(kindNode, "", "gpu-1", "GPUStackStuck")}}, []string{"GPUStackStuck"}},
		{"its switch goes on again", problemsInput{Pools: unmanagedPool(v1alpha1.NodePhaseUnmanaged, ""),
			Events: []corev1.Event{probEvent(kindNode, "", "gpu-1", "GPUStackStuck")}}, nil},
		{"a node coming back waits", problemsInput{Inventory: probInventory(),
			Pools: unmanagedPool(v1alpha1.NodePhaseReturning, "2 pods"),
			Nodes: []corev1.Node{probNode("gpu-1", nil, corev1.ConditionTrue)}}, []string{problemNodeReturning}},

		{"refused reservation", problemsInput{Reservations: []v1alpha1.GPUReservation{
			probReservation("a", v1alpha1.PhaseFailed, reservedFalse(v1alpha1.ReasonOverQuota))}}, []string{v1alpha1.ReasonOverQuota}},
		{"waiting its turn", problemsInput{Reservations: []v1alpha1.GPUReservation{
			probReservation("a", v1alpha1.PhasePending, reservedFalse(v1alpha1.ReasonNoCapacity)),
			probReservation("b", v1alpha1.PhasePending, reservedFalse(v1alpha1.ReasonQueued))}}, nil},
		{"running with a closed pool", problemsInput{Reservations: []v1alpha1.GPUReservation{
			probReservation("a", v1alpha1.PhaseReserved, probCond(v1alpha1.ConditionPoolEnabled, metav1.ConditionFalse, v1alpha1.ReasonPoolDisabled))}}, nil},
		{"unknown reservation reason", problemsInput{Reservations: []v1alpha1.GPUReservation{
			probReservation("a", v1alpha1.PhasePending, reservedFalse("SomethingNew"))}}, []string{"SomethingNew"}},
		{"orphaned claim of a deleted one", problemsInput{Reservations: []v1alpha1.GPUReservation{func() v1alpha1.GPUReservation {
			ga := probReservation("a", v1alpha1.PhaseReleasing, reservedFalse(v1alpha1.ReasonOverQuota),
				probCond(v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimOrphaned))
			at := ago(time.Hour)
			ga.DeletionTimestamp = &at
			return ga
		}()}}, []string{v1alpha1.ReasonClaimOrphaned}},

		{"counted refusals", problemsInput{Pools: []v1alpha1.GPUPool{refused(3, v1alpha1.ReasonOverQuota)}}, []string{v1alpha1.ReasonOverQuota}},
		{"counted refusals already listed", problemsInput{Pools: []v1alpha1.GPUPool{refused(1, v1alpha1.ReasonOverQuota)},
			Reservations: []v1alpha1.GPUReservation{probReservation("a", v1alpha1.PhaseFailed, reservedFalse(v1alpha1.ReasonOverQuota))},
		}, []string{v1alpha1.ReasonOverQuota}},

		{"source down", problemsInput{Reservations: []v1alpha1.GPUReservation{sourceUnknown}}, []string{v1alpha1.ReasonSourceUnavailable}},
		{"source down by the figures, once", problemsInput{
			Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK), probCard(2, "gpu-2", inventory.HealthOK)),
			Figures:   map[string]cardFigures{"gpu-1/1": {LastReading: stale}, "gpu-2/2": {}},
		}, []string{v1alpha1.ReasonSourceUnavailable}},
		{"source never configured", problemsInput{
			Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK)), Figures: map[string]cardFigures{"gpu-1/1": {}},
		}, nil},
		{"figures missing for one node", problemsInput{
			Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK), probCard(2, "gpu-2", inventory.HealthOK), probCard(3, "gpu-2", inventory.HealthOK)),
			Figures:   map[string]cardFigures{"gpu-1/1": {LastReading: fresh}, "gpu-2/2": {}, "gpu-2/3": {LastReading: stale}},
		}, []string{problemFiguresMissing}},
		{"a card whose history was not read says nothing", problemsInput{
			Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK), probCard(2, "gpu-2", inventory.HealthOK)),
			Figures:   map[string]cardFigures{"gpu-1/1": {LastReading: fresh}},
		}, nil},

		{"pod stop failed", problemsInput{Reservations: []v1alpha1.GPUReservation{probReservation("a", v1alpha1.PhaseReleasing)},
			Events: []corev1.Event{probEvent(kindGPUReservation, "red-1", "a", "PodStopFailed")}}, []string{"PodStopFailed"}},
		{"of a reservation that is gone", problemsInput{
			Events: []corev1.Event{probEvent(kindGPUReservation, "red-1", "a", "PodStopFailed")}}, nil},
		{"billing outlives its reservation", problemsInput{
			Events: []corev1.Event{probEvent(kindGPUReservation, "red-1", "a", "BillingHoldNotRecorded")}}, []string{"BillingHoldNotRecorded"}},
		{"an event the status tells", problemsInput{Reservations: []v1alpha1.GPUReservation{probReservation("a", v1alpha1.PhaseReserved)},
			Events: []corev1.Event{probEvent(kindGPUReservation, "red-1", "a", "OverQuota")}}, nil},
		{"unknown warning", problemsInput{Reservations: []v1alpha1.GPUReservation{probReservation("a", v1alpha1.PhaseReserved)},
			Events: []corev1.Event{probEvent(kindGPUReservation, "red-1", "a", "SomethingNew")}}, []string{"SomethingNew"}},
		{"an event of another writer, a normal one, another kind", problemsInput{
			Reservations: []v1alpha1.GPUReservation{probReservation("a", v1alpha1.PhaseReserved)},
			Events: func() []corev1.Event {
				other, normal := probEvent(kindGPUReservation, "red-1", "a", "PodStopFailed"), probEvent(kindGPUReservation, "red-1", "a", "SomethingNew")
				other.Source.Component, normal.Type = "someone", corev1.EventTypeNormal
				foreign := probEvent("Pod", "red-1", "a", "SomethingNew")
				return []corev1.Event{other, normal, foreign}
			}()}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.in.Now = probNow
			got := buildProblems(tc.in)
			reasons := probReasons(got)
			slices.Sort(reasons)
			if !slices.Equal(reasons, append([]string{}, tc.want...)) || got.Total != len(tc.want) {
				t.Errorf("reasons %q (total %d), want %q", reasons, got.Total, tc.want)
			}
			for _, p := range got.Rows {
				if p.What == "" || p.Fix == "" || p.Level == 0 {
					t.Errorf("no words or level: %+v", p)
				}
				// No class name and no raw API text in anything a page or a file shows.
				shown := strings.Join([]string{p.What, p.Fix, p.Node, p.Card, p.Pool, p.Model, p.Team, p.Namespace, p.Reservation}, "|")
				if strings.Contains(shown, probClass) || strings.Contains(shown, "raw") {
					t.Errorf("a class name or raw text is shown: %s", shown)
				}
			}
		})
	}
}

// TestBuildProblemsSaysWhereAndSince: the place and the start of each kind.
func TestBuildProblemsSaysWhereAndSince(t *testing.T) {
	t.Parallel()
	stale := probNow.Add(-2 * time.Hour)
	pool := probPool(probCond(v1alpha1.PoolConditionCardsHealthy, metav1.ConditionFalse, v1alpha1.PoolReasonCardsUnhealthy))
	pool.Status.Demand = &v1alpha1.GPUPoolDemand{Since: ago(90 * time.Hour),
		Refused24h: []v1alpha1.DemandReasonCount{{Reason: v1alpha1.ReasonNotGranted, Count: 7}}}
	got := buildProblems(problemsInput{
		Now:       probNow,
		Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOffBus), probCard(2, "gpu-2", inventory.HealthOK), probCard(3, "gpu-3", inventory.HealthOK)),
		Pools:     []v1alpha1.GPUPool{pool},
		Nodes:     []corev1.Node{probNode("gpu-3", nil, corev1.ConditionFalse)},
		Reservations: []v1alpha1.GPUReservation{
			probReservation("train", v1alpha1.PhaseFailed, probCond(v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverQuota))},
		Events: []corev1.Event{probEvent(kindGPUReservation, "red-1", "train", "PodStopFailed")},
		Figures: map[string]cardFigures{
			"gpu-1/1": {LastReading: probNow},
			"gpu-2/2": {LastReading: stale, Xid: 79, XidSince: stale.Add(-time.Hour), ECC: 4, ECCSince: stale}},
	})
	byReason := map[string]problem{}
	for _, p := range got.Rows {
		byReason[p.Reason] = p
	}
	for _, want := range []problem{
		{Reason: "OffBus", Node: "gpu-1", Card: "card 1", Pool: probTitle, Model: "A100", Since: probNow.Add(-time.Hour)},
		{Reason: problemXidReported, Node: "gpu-2", Card: "card 2", Pool: probTitle, Model: "A100", Since: stale.Add(-time.Hour)},
		{Reason: problemMemoryErrors, Node: "gpu-2", Card: "card 2", Pool: probTitle, Model: "A100", Since: stale, Count: 4},
		{Reason: problemFiguresMissing, Node: "gpu-2", Pool: probTitle, Model: "A100", Since: stale},
		{Reason: problemNodeNotReady, Node: "gpu-3", Pool: probTitle, Model: "A100", Since: probNow.Add(-2 * time.Hour)},
		{Reason: "OverQuota", Pool: probTitle, Model: "A100", Team: "red", Namespace: "red-1", Reservation: "train", Since: probNow.Add(-time.Hour)},
		{Reason: "NotGranted", Pool: probTitle, Model: "A100", Since: probNow.Add(-24 * time.Hour), Count: 7},
		{Reason: "PodStopFailed", Pool: probTitle, Model: "A100", Team: "red", Namespace: "red-1", Reservation: "train",
			Since: probNow.Add(-20 * time.Minute), FromEvent: true},
	} {
		p, ok := byReason[want.Reason]
		if !ok {
			t.Errorf("%s is missing from %q", want.Reason, probReasons(got))
			continue
		}
		p.What, p.Fix, p.Level, p.poolName = "", "", 0, ""
		if p != want {
			t.Errorf("%s\n got %+v\nwant %+v", want.Reason, p, want)
		}
	}
	if len(got.Rows) != 8 {
		t.Errorf("%d rows, want 8: %q", len(got.Rows), probReasons(got))
	}
	// The code, never a number of errors (owner, 21 Dec 2026).
	if what := byReason[problemXidReported].What; what != "Last GPU error reported: Xid 79" {
		t.Errorf("the last Xid reads %q", what)
	}
	if what := byReason["NotGranted"].What; !strings.Contains(what, "last 24 hours") {
		t.Errorf("the counted refusals do not say their window: %q", what)
	}
	if what := byReason["OffBus"].What; !strings.Contains(what, "off the bus") {
		t.Errorf("the card's fault is not said: %q", what)
	}
}

// TestLastXid: the code of the newest reading and the start of its run: the
// same code in consecutive slots is one report still shown.
func TestLastXid(t *testing.T) {
	t.Parallel()
	const no = v1alpha1.NoReading
	at := func(slotsBeforeEnd int) time.Time { return probNow.Add(-time.Duration(slotsBeforeEnd) * time.Hour) }
	for _, tc := range []struct {
		name  string
		codes []int32
		code  int32
		since time.Time
	}{
		{"no array", nil, 0, time.Time{}},
		{"no reading", []int32{no, no}, 0, time.Time{}},
		{"none reported", []int32{no, 0}, 0, time.Time{}},
		{"one report still shown", []int32{no, 79, 79, 79}, 79, at(2)},
		{"another code before", []int32{31, 31, 79}, 79, at(0)},
		{"the same after a gap is a new report", []int32{79, no, 79, 79}, 79, at(1)},
		{"still the last after the series went away", []int32{0, 79, 79, no, no}, 79, at(3)},
		{"cleared", []int32{79, 79, 0}, 0, time.Time{}},
		{"since the oldest slot", []int32{79, 79}, 79, at(1)},
	} {
		if code, since := lastXid(tc.codes, probNow, time.Hour); code != tc.code || !since.Equal(tc.since) {
			t.Errorf("%s: %d since %v, want %d since %v", tc.name, code, since, tc.code, tc.since)
		}
	}
}

func TestECCErrors(t *testing.T) {
	t.Parallel()
	const no = v1alpha1.NoReading
	for _, tc := range []struct {
		name   string
		counts []int32
		sum    int64
		since  time.Time
	}{
		{"not collected", nil, 0, time.Time{}},
		{"none", []int32{no, 0, 0}, 0, time.Time{}},
		{"two slots", []int32{0, 2, no, 9999, 0}, 10001, probNow.Add(-3 * time.Hour)},
	} {
		if sum, since := eccErrors(tc.counts, probNow, time.Hour); sum != tc.sum || !since.Equal(tc.since) {
			t.Errorf("%s: %d since %v, want %d since %v", tc.name, sum, since, tc.sum, tc.since)
		}
	}
}

// TestBuildProblemsHidesAClassUsedAsTitle: a pool nobody named has its class
// name as title; the list does not show it.
func TestBuildProblemsHidesAClassUsedAsTitle(t *testing.T) {
	t.Parallel()
	p := probPool(probCond(v1alpha1.PoolConditionSlicesSeen, metav1.ConditionFalse, v1alpha1.PoolReasonNoDevices))
	p.Status.ReadableName = probClass
	got := buildProblems(problemsInput{Now: probNow, Pools: []v1alpha1.GPUPool{p}})
	if len(got.Rows) != 1 || got.Rows[0].Pool != "pool without a display name" {
		t.Fatalf("rows %+v", got.Rows)
	}
	p.Spec.DisplayName = "Training"
	if got = buildProblems(problemsInput{Now: probNow, Pools: []v1alpha1.GPUPool{p}}); got.Rows[0].Pool != "Training" {
		t.Errorf("pool %q", got.Rows[0].Pool)
	}
}

// TestBuildProblemsBoundedAndSorted: errors first, what the status proves
// before what an event says, then the newest; the total counts all.
func TestBuildProblemsBoundedAndSorted(t *testing.T) {
	t.Parallel()
	in := problemsInput{Now: probNow, Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOffBus))}
	for i := range 300 {
		c := probCond(v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverQuota)
		c.LastTransitionTime = ago(time.Duration(300-i) * time.Minute)
		name := fmt.Sprintf("r-%03d", i)
		in.Reservations = append(in.Reservations, probReservation(name, v1alpha1.PhaseFailed, c))
		// Forged or not, an event never pushes out what the status proves.
		in.Events = append(in.Events, probEvent(kindGPUReservation, "red-1", name, "PodStopFailed"))
	}
	got := buildProblems(in)
	if len(got.Rows) != maxProblems || got.Total != 601 {
		t.Fatalf("%d rows of %d, want %d of 601", len(got.Rows), got.Total, maxProblems)
	}
	if got.Rows[0].Reason != "OffBus" || got.Rows[1].Reservation != "r-299" || got.Rows[2].Reservation != "r-298" ||
		slices.ContainsFunc(got.Rows, func(p problem) bool { return p.FromEvent }) {
		t.Errorf("order: %+v", got.Rows[:3])
	}
	in.Limit = 1000
	if got = buildProblems(in); len(got.Rows) != 601 {
		t.Errorf("%d rows with a limit of 1000", len(got.Rows))
	}
	slices.Reverse(in.Reservations)
	slices.Reverse(in.Events)
	if again := buildProblems(in); !slices.Equal(again.Rows, got.Rows) {
		t.Error("the order depends on the order of the lists read")
	}
}

func TestBuildProblemsFilter(t *testing.T) {
	t.Parallel()
	in := problemsInput{Now: probNow,
		Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOffBus), probCard(2, "gpu-2", inventory.HealthMemoryErrors)),
		Reservations: []v1alpha1.GPUReservation{
			probReservation("a", v1alpha1.PhaseFailed, probCond(v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverQuota)),
			probReservation("b", v1alpha1.PhaseReserved, probCond(v1alpha1.ConditionIdle, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable))},
	}
	// The source of every figure is down for each of them.
	all := v1alpha1.ReasonSourceUnavailable
	for _, tc := range []struct {
		name   string
		filter observeFilter
		want   []string
	}{
		{"none", observeFilter{}, []string{"MemoryErrors", "OffBus", "OverQuota", all}},
		{"node", observeFilter{Node: "gpu-2"}, []string{"MemoryErrors", all}},
		{"pool", observeFilter{Pool: probClass}, []string{"MemoryErrors", "OffBus", "OverQuota", all}},
		{"another pool", observeFilter{Pool: "x"}, []string{all}},
		{"model", observeFilter{Model: "A100"}, []string{"MemoryErrors", "OffBus", "OverQuota", all}},
		{"team", observeFilter{Team: "red"}, []string{"OverQuota", all}},
		{"team and node", observeFilter{Team: "red", Node: "gpu-1"}, []string{all}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := in
			in.Filter = tc.filter
			got := buildProblems(in)
			reasons := probReasons(got)
			slices.Sort(reasons)
			if !slices.Equal(reasons, tc.want) || got.Total != len(tc.want) {
				t.Errorf("reasons %q, total %d, want %q", reasons, got.Total, tc.want)
			}
		})
	}
}
