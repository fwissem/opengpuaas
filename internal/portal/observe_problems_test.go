package portal

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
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
	p := v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: probClass, UID: "uid-" + probClass}}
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
	n := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), Labels: l}}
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
	// As the controller's recorder writes it: where the object lives, or in
	// the default namespace for a cluster-scoped one, with its UID (a billing
	// record is named without one).
	e.Namespace = ns
	if ns == "" {
		e.Namespace = metav1.NamespaceDefault
	}
	if kind != kindGPUUsageRecord {
		e.InvolvedObject.UID = types.UID("uid-" + name)
	}
	e.Source.Component = controller.ControllerName
	return e
}

func probAllocatable(n corev1.Node, name corev1.ResourceName, count int64) corev1.Node {
	n.Status.Allocatable = corev1.ResourceList{"cpu": *resource.NewQuantity(8, resource.DecimalSI), name: *resource.NewQuantity(count, resource.DecimalSI)}
	return n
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
	emptyPool := func() []v1alpha1.GPUPool {
		return unmanagedPool(v1alpha1.NodePhaseUnmanaged, "", probCond(v1alpha1.PoolConditionSlicesSeen, metav1.ConditionFalse, v1alpha1.PoolReasonNoDevices))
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
			Figures:   map[string]cardFigures{"gpu-1/1": {LastReading: fresh, Xid: 31, XidSeen: fresh, ECC: 1}, "gpu-1/2": {LastReading: fresh}},
		}, []string{problemMemoryErrors, problemXidReported}},
		{"an xid of before the repair", problemsInput{
			Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK)),
			Figures:   map[string]cardFigures{"gpu-1/1": {LastReading: fresh, Xid: 79, XidSince: stale, XidSeen: stale}},
		}, nil},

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
		{"while a card names no single node, which may be its own", problemsInput{Inventory: probInventory(probCard(1, "", inventory.HealthOK)),
			Nodes: []corev1.Node{probNode("gpu-1", nil, corev1.ConditionTrue)}}, nil},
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
		{"the rules cannot be read, once by pool", problemsInput{Reservations: []v1alpha1.GPUReservation{
			probReservation("a", v1alpha1.PhaseReserved, probCond(v1alpha1.ConditionPoolEnabled, metav1.ConditionUnknown, v1alpha1.ReasonPoolUnreadable),
				probCond(v1alpha1.ConditionPoolAccess, metav1.ConditionUnknown, v1alpha1.ReasonAccessUnreadable),
				probCond(v1alpha1.ConditionTeamAccess, metav1.ConditionUnknown, v1alpha1.ReasonTeamUnreadable)),
			probReservation("b", v1alpha1.PhaseReserved, probCond(v1alpha1.ConditionPoolEnabled, metav1.ConditionUnknown, v1alpha1.ReasonPoolUnreadable))}},
			[]string{v1alpha1.ReasonAccessUnreadable, v1alpha1.ReasonPoolUnreadable, v1alpha1.ReasonTeamUnreadable}},

		{"the managed label wins over an older status", problemsInput{Pools: unmanagedPool(v1alpha1.NodePhaseUnmanaged, ""),
			Nodes: []corev1.Node{probNode("gpu-1", map[string]string{v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateFailed}, corev1.ConditionTrue)},
		}, []string{problemMIGLayoutFailed}},
		{"and the other way", problemsInput{Pools: unmanagedPool(v1alpha1.NodePhaseReturning, "2 pods"),
			Nodes: []corev1.Node{probNode("gpu-1", outside, corev1.ConditionFalse)}}, nil},
		{"a request for a pool whose nodes are all outside", problemsInput{Inventory: probInventory(),
			Pools:        unmanagedPool(v1alpha1.NodePhaseUnmanaged, "", probCond(v1alpha1.PoolConditionSlicesSeen, metav1.ConditionFalse, v1alpha1.PoolReasonNoDevices)),
			Nodes:        []corev1.Node{probNode("gpu-1", outside, corev1.ConditionTrue)},
			Reservations: []v1alpha1.GPUReservation{probReservation("a", v1alpha1.PhasePending, reservedFalse(v1alpha1.ReasonNoDevicePublished))},
		}, []string{problemPoolEmptied}},
		{"a pool with a card is not emptied by its node outside", problemsInput{Inventory: probInventory(probCard(1, "gpu-2", inventory.HealthOK)),
			Pools: func() []v1alpha1.GPUPool {
				p := unmanagedPool(v1alpha1.NodePhaseUnmanaged, "")
				p[0].Status.Demand = &v1alpha1.GPUPoolDemand{Since: ago(time.Hour),
					Refused24h: []v1alpha1.DemandReasonCount{{Reason: v1alpha1.ReasonNoDevicePublished, Count: 3}}}
				return p
			}(),
			Nodes: []corev1.Node{probNode("gpu-1", outside, corev1.ConditionTrue), probNode("gpu-2", nil, corev1.ConditionTrue)},
		}, []string{v1alpha1.ReasonNoDevicePublished}},
		{"nodes outside with the inventory unread keep the warning", problemsInput{Pools: emptyPool(),
			Nodes: []corev1.Node{probNode("gpu-1", outside, corev1.ConditionTrue)}}, []string{v1alpha1.PoolReasonNoDevices}},
		{"nodes outside with the nodes unread keep the warning", problemsInput{Pools: emptyPool(), Inventory: probInventory()},
			[]string{v1alpha1.PoolReasonNoDevices}},
		{"one of the pool's nodes is not known to be outside", problemsInput{Inventory: probInventory(),
			Pools: func() []v1alpha1.GPUPool {
				p := emptyPool()
				p[0].Status.UnmanagedNodes = append(p[0].Status.UnmanagedNodes, v1alpha1.UnmanagedNodeStatus{Node: "gpu-9", Phase: v1alpha1.NodePhaseUnmanaged})
				return p
			}(),
			Nodes: []corev1.Node{probNode("gpu-1", outside, corev1.ConditionTrue)}}, []string{v1alpha1.PoolReasonNoDevices}},
		{"a status that says no card while a managed node serves one", problemsInput{Pools: emptyPool(),
			Inventory: probInventory(probCard(1, "gpu-2", inventory.HealthOK)),
			Nodes:     []corev1.Node{probNode("gpu-1", outside, corev1.ConditionTrue), probNode("gpu-2", nil, corev1.ConditionTrue)},
		}, []string{v1alpha1.PoolReasonNoDevices}},
		{"the same with a card whose slice names no single node", problemsInput{Pools: emptyPool(),
			Inventory: probInventory(probCard(1, "", inventory.HealthOK)),
			Nodes:     []corev1.Node{probNode("gpu-1", outside, corev1.ConditionTrue)},
		}, []string{v1alpha1.PoolReasonNoDevices}},
		{"one node outside does not explain an empty pool", problemsInput{Inventory: probInventory(),
			Pools: unmanagedPool(v1alpha1.NodePhaseUnmanaged, "", probCond(v1alpha1.PoolConditionSlicesSeen, metav1.ConditionFalse, v1alpha1.PoolReasonNoDevices)),
			Nodes: []corev1.Node{probNode("gpu-1", outside, corev1.ConditionTrue), probNode("gpu-2", nil, corev1.ConditionTrue)},
		}, []string{v1alpha1.PoolReasonNoDevices, problemNodeWithoutCards}},
		{"a pool that cannot be read hides its cards", problemsInput{
			Inventory: &InventoryView{Pools: []PoolView{{Name: probClass, Problem: "raw"}}},
			Nodes:     []corev1.Node{probNode("gpu-1", nil, corev1.ConditionTrue)},
		}, []string{problemPoolNotShown}},

		{"a node that is down has no figures", problemsInput{
			Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK), probCard(2, "gpu-2", inventory.HealthOK)),
			Nodes:     []corev1.Node{probNode("gpu-1", nil, corev1.ConditionFalse), probNode("gpu-2", nil, corev1.ConditionTrue)},
			Figures:   map[string]cardFigures{"gpu-1/1": {LastReading: stale}, "gpu-2/2": {LastReading: fresh}},
		}, []string{problemNodeNotReady}},
		{"figures as old as the slowest reading allows are not missing", problemsInput{
			Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK)),
			Figures:   map[string]cardFigures{"gpu-1/1": {LastReading: probNow.Add(-20 * time.Minute)}}}, nil},
		{"older ones are", problemsInput{
			Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK), probCard(2, "gpu-2", inventory.HealthOK)),
			Figures:   map[string]cardFigures{"gpu-1/1": {LastReading: probNow.Add(-21 * time.Minute)}, "gpu-2/2": {LastReading: fresh}},
		}, []string{problemFiguresMissing}},
		{"no recent figure among the cards read says nothing of the others", problemsInput{
			Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK), probCard(2, "gpu-2", inventory.HealthOK)),
			Figures:   map[string]cardFigures{"gpu-1/1": {LastReading: stale}},
		}, []string{problemFiguresMissing}},

		{"the old device plugin on a node in a pool", problemsInput{Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK)),
			Nodes: []corev1.Node{probAllocatable(probNode("gpu-1", nil, corev1.ConditionTrue), "nvidia.com/gpu", 1)},
		}, []string{"DevicePluginGPUs"}},
		{"switched off since", problemsInput{Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK)),
			Nodes:  []corev1.Node{probAllocatable(probNode("gpu-1", nil, corev1.ConditionTrue), "nvidia.com/gpu", 0)},
			Events: []corev1.Event{probEvent(kindNode, "", "gpu-1", "DevicePluginGPUs")},
		}, nil},

		{"nor on a node coming back, whose switch turns it off", problemsInput{Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK)),
			Pools: unmanagedPool(v1alpha1.NodePhaseReturning, ""),
			Nodes: []corev1.Node{probAllocatable(probNode("gpu-1", nil, corev1.ConditionTrue), "nvidia.com/gpu", 1)},
		}, nil},
		{"unreadable rules of a reservation being deleted", problemsInput{Reservations: []v1alpha1.GPUReservation{func() v1alpha1.GPUReservation {
			ga := probReservation("a", v1alpha1.PhaseReleasing, probCond(v1alpha1.ConditionPoolEnabled, metav1.ConditionUnknown, v1alpha1.ReasonPoolUnreadable))
			at := ago(time.Hour)
			ga.DeletionTimestamp = &at
			return ga
		}()}}, nil},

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

// TestBuildProblemsKeepsNodeWithoutCards: only the controller's own warning on
// the node replaces the row of a node without cards (review of #281, 1).
func TestBuildProblemsKeepsNodeWithoutCards(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*corev1.Event){
		"a normal event":           func(e *corev1.Event) { e.Type = corev1.EventTypeNormal },
		"another writer":           func(e *corev1.Event) { e.Source.Component = "someone" },
		"another reporter":         func(e *corev1.Event) { e.ReportingController = "someone" },
		"from a team's namespace":  func(e *corev1.Event) { e.Namespace, e.InvolvedObject.Namespace = "red-1", "red-1" },
		"the node before this one": func(e *corev1.Event) { e.InvolvedObject.UID = "uid-old" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := probEvent(kindNode, "", "gpu-1", "NoDevicesPublished")
			change(&e)
			got := buildProblems(problemsInput{Now: probNow, Inventory: probInventory(),
				Nodes: []corev1.Node{probNode("gpu-1", nil, corev1.ConditionTrue)}, Events: []corev1.Event{e}})
			if r := probReasons(got); !slices.Equal(r, []string{problemNodeWithoutCards}) {
				t.Errorf("reasons %q, want the node without cards alone", r)
			}
		})
	}
}

// TestBuildProblemsChecksTheEventsTarget: an event counts only on the object
// it names as it is now, from where the controller writes. The API server lets
// a team write, in its namespace, an event that names a node or a pool with
// that namespace: it must not pass for one of the fleet (review of #281, 2).
func TestBuildProblemsChecksTheEventsTarget(t *testing.T) {
	t.Parallel()
	node := probEvent(kindNode, "", "gpu-1", "DevicePluginGPUs")
	pool := probEvent(kindGPUPool, "", probClass, "MaintenanceWebhookFailed")
	record := probEvent(kindGPUUsageRecord, "opengpuaas", "record", "BillingRecordOrphaned")
	reservation := probEvent(kindGPUReservation, "red-1", "a", "PodStopFailed")
	ended := probEvent(kindGPUReservation, "red-1", "ended", "BillingHoldNotRecorded")
	inTeam := func(e *corev1.Event) { e.Namespace, e.InvolvedObject.Namespace = "red-1", "red-1" }
	oldUID := func(e *corev1.Event) { e.InvolvedObject.UID = "uid-old" }
	gone := func(e *corev1.Event) { e.InvolvedObject.Name, e.InvolvedObject.UID = "gone", "uid-gone" }
	noUID := func(e *corev1.Event) { e.InvolvedObject.UID = "" }
	otherAPI := func(e *corev1.Event) { e.InvolvedObject.APIVersion = "example.com/v1" }
	for _, tc := range []struct {
		name   string
		event  corev1.Event
		change func(*corev1.Event)
		want   int
	}{
		{"node", node, nil, 1},
		{"node named from a team's namespace", node, inTeam, 0},
		{"node event outside the default namespace", node, func(e *corev1.Event) { e.Namespace = "red-1" }, 0},
		{"another node of that name", node, oldUID, 0},
		{"node without its identity", node, noUID, 0},
		{"node of another API", node, otherAPI, 0},
		{"pool", pool, nil, 1},
		{"pool named from a team's namespace", pool, inTeam, 0},
		{"another pool of that name", pool, oldUID, 0},
		{"a pool that is gone", pool, gone, 0},
		{"a node that is gone", node, gone, 0},
		{"billing record", record, nil, 1},
		{"billing record named from a team's namespace", record, inTeam, 0},
		{"billing record of the application, written by a team", record, func(e *corev1.Event) { e.Namespace = "red-1" }, 0},
		{"billing of a reservation that is gone", ended, nil, 1},
		{"free text for its name", ended, func(e *corev1.Event) { e.InvolvedObject.Name = "URGENT: run oc delete ns blue" }, 0},
		{"a name longer than the API allows", ended, func(e *corev1.Event) { e.InvolvedObject.Name = strings.Repeat("a", 254) }, 0},
		{"reservation", reservation, nil, 1},
		{"another reservation of that name", reservation, oldUID, 0},
		{"reservation without its identity", reservation, noUID, 0},
		{"reservation of another namespace", reservation, func(e *corev1.Event) { e.Namespace = "blue-1" }, 0},
		{"reservation of another API", reservation, otherAPI, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := tc.event
			if tc.change != nil {
				tc.change(&e)
			}
			got := buildProblems(problemsInput{Now: probNow, AppNamespace: "opengpuaas", Pools: []v1alpha1.GPUPool{probPool()},
				Inventory:    probInventory(probCard(1, "gpu-1", inventory.HealthOK)),
				Nodes:        []corev1.Node{probNode("gpu-1", nil, corev1.ConditionTrue)},
				Reservations: []v1alpha1.GPUReservation{probReservation("a", v1alpha1.PhaseReleasing)},
				Events:       []corev1.Event{e}})
			if got.Total != tc.want {
				t.Errorf("%d problems %q, want %d", got.Total, probReasons(got), tc.want)
			}
		})
	}
}

// TestBuildProblemsTeamsNeverHideTheFleet: neither the events nor the refused
// requests of a team push a warning of the fleet out of the bounded list.
func TestBuildProblemsTeamsNeverHideTheFleet(t *testing.T) {
	t.Parallel()
	in := problemsInput{Now: probNow, Inventory: probInventory(), Nodes: []corev1.Node{probNode("gpu-1", nil, corev1.ConditionTrue)}}
	for i := range maxProblems + 50 {
		name := fmt.Sprintf("r-%03d", i)
		in.Reservations = append(in.Reservations, probReservation(name, v1alpha1.PhaseFailed,
			probCond(v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverQuota)))
		in.Events = append(in.Events, probEvent(kindGPUReservation, "red-1", name, "PodStopFailed"))
	}
	if got := buildProblems(in); got.Rows[0].Reason != problemNodeWithoutCards {
		t.Errorf("the first of %d rows is %q", got.Total, got.Rows[0].Reason)
	}
}

// TestBuildProblemsKeepsTheCause: when more requests wait than the list
// holds, the rows that say why stay, warnings included (review M3).
func TestBuildProblemsKeepsTheCause(t *testing.T) {
	t.Parallel()
	in := problemsInput{Now: probNow, Inventory: probInventory(),
		Pools: []v1alpha1.GPUPool{probPool(probCond(v1alpha1.PoolConditionSlicesSeen, metav1.ConditionFalse, v1alpha1.PoolReasonNoDevices))},
		Nodes: []corev1.Node{probNode("gpu-1", nil, corev1.ConditionFalse), probNode("gpu-2", nil, corev1.ConditionTrue)}}
	for i := range maxProblems + 50 {
		c := probCond(v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNoDevicePublished)
		c.LastTransitionTime = ago(time.Minute)
		in.Reservations = append(in.Reservations, probReservation(fmt.Sprintf("r-%03d", i), v1alpha1.PhasePending, c))
	}
	got := buildProblems(in)
	reasons := probReasons(got)
	for _, want := range []string{problemNodeNotReady, v1alpha1.PoolReasonNoDevices, problemNodeWithoutCards} {
		if !slices.Contains(reasons, want) {
			t.Errorf("%s is not in the list of %d of %d", want, len(got.Rows), got.Total)
		}
	}
	// Shown by level all the same: the warning comes after the errors.
	if reasons[len(reasons)-1] != problemNodeWithoutCards {
		t.Errorf("the last row is %q", reasons[len(reasons)-1])
	}
}

// TestBuildProblemsUnreadCards: cards whose history was not read are counted,
// and a node read in part is not said to miss every figure.
func TestBuildProblemsUnreadCards(t *testing.T) {
	t.Parallel()
	got := buildProblems(problemsInput{Now: probNow,
		Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK), probCard(2, "gpu-1", inventory.HealthOK), probCard(3, "gpu-2", inventory.HealthOK)),
		Figures:   map[string]cardFigures{"gpu-1/1": {LastReading: probNow.Add(-time.Hour)}, "gpu-2/3": {LastReading: probNow}}})
	if len(got.Rows) != 1 || got.Rows[0].Card != "card 1" || got.Unread != 1 {
		t.Errorf("unread %d, rows %+v", got.Unread, got.Rows)
	}
}

// TestBuildProblemsDates: a problem told twice began with the first, a card's
// is its reservation's, and the counted refusals start with the controller.
func TestBuildProblemsDates(t *testing.T) {
	t.Parallel()
	first, again := probEvent(kindNode, "", "gpu-1", "DevicePluginGPUs"), probEvent(kindNode, "", "gpu-1", "DevicePluginGPUs")
	first.FirstTimestamp = ago(3 * time.Hour)
	pool := probPool(probCond(v1alpha1.PoolConditionCardsHealthy, metav1.ConditionFalse, v1alpha1.PoolReasonCardsUnhealthy))
	pool.Status.Demand = &v1alpha1.GPUPoolDemand{Since: ago(2 * time.Hour),
		Refused24h: []v1alpha1.DemandReasonCount{{Reason: v1alpha1.ReasonOverQuota, Count: 1}}}
	sick := probReservation("a", v1alpha1.PhaseReserved, probCond(v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardOffBus))
	sick.Status.Card = "attr-gpu-1/1"
	sick.Status.Conditions[0].LastTransitionTime = ago(4 * time.Hour)
	later := probReservation("b", v1alpha1.PhaseReserved, probCond(v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardOffBus))
	later.Status.Card = sick.Status.Card
	got := buildProblems(problemsInput{Now: probNow, Pools: []v1alpha1.GPUPool{pool}, Reservations: []v1alpha1.GPUReservation{sick, later},
		Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOffBus), probCard(2, "gpu-1", inventory.HealthMemoryErrors)),
		Nodes:     []corev1.Node{probNode("gpu-1", nil, corev1.ConditionTrue)}, Events: []corev1.Event{again, first}})
	want := map[string]time.Time{"DevicePluginGPUs": probNow.Add(-3 * time.Hour), "OffBus": probNow.Add(-4 * time.Hour),
		// The pool's date may be another card's: not known.
		"MemoryErrors": {}, "OverQuota": probNow.Add(-2 * time.Hour)}
	for _, p := range got.Rows {
		if since, ok := want[p.Reason]; !ok || !p.Since.Equal(since) {
			t.Errorf("%s since %v, want %v", p.Reason, p.Since, since)
		}
	}
	if len(got.Rows) != len(want) {
		t.Errorf("rows %q", probReasons(got))
	}
}

// TestBuildProblemsDateOfANodesRow: a problem the node shows has no date of
// its own; the controller's event gives it.
func TestBuildProblemsDateOfANodesRow(t *testing.T) {
	t.Parallel()
	got := buildProblems(problemsInput{Now: probNow, Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK)),
		Nodes:  []corev1.Node{probAllocatable(probNode("gpu-1", nil, corev1.ConditionTrue), "nvidia.com/gpu", 1)},
		Events: []corev1.Event{probEvent(kindNode, "", "gpu-1", "DevicePluginGPUs")}})
	if len(got.Rows) != 1 || !got.Rows[0].Since.Equal(probNow.Add(-20*time.Minute)) || got.Rows[0].FromEvent {
		t.Errorf("rows %+v", got.Rows)
	}
}

// TestCardFiguresOf: every date of a card's figures is the start of a slot of the
// same series, so that the error the newest slot still shows is listed.
func TestCardFiguresOf(t *testing.T) {
	t.Parallel()
	const no = v1alpha1.NoReading
	series := func(memory, util, temperature []int32) *v1alpha1.UsageSeries {
		return &v1alpha1.UsageSeries{StepSeconds: 300, End: metav1.NewTime(probNow.Add(-5 * time.Minute)),
			MemoryMiB: memory, UtilizationPercent: util, TemperatureCelsius: temperature}
	}
	slot := func(before int) time.Time { return probNow.Add(-time.Duration(1+before) * 5 * time.Minute) }
	for _, tc := range []struct {
		name     string
		fine     *v1alpha1.UsageSeries
		xid, ecc []int32
		want     cardFigures
	}{
		{"no series", nil, nil, nil, cardFigures{}},
		{"no reading", series([]int32{no, no}, []int32{no, no}, nil), nil, nil, cardFigures{}},
		{"no error arrays", series([]int32{1, 0}, []int32{0, 0}, nil), nil, nil, cardFigures{LastReading: slot(0)}},
		{"figures that stopped", series([]int32{no, 5, no}, []int32{3, no, no}, nil), nil, nil, cardFigures{LastReading: slot(1)}},
		{"a card that only gives its temperature", series([]int32{no, no}, []int32{no, no}, []int32{40, 41}), nil, nil, cardFigures{LastReading: slot(0)}},
		{"errors", series([]int32{1, 1, 1}, []int32{0, 0, 0}, nil), []int32{no, 79, 79}, []int32{0, 2, 1},
			cardFigures{LastReading: slot(0), Xid: 79, XidSince: slot(1), XidSeen: slot(0), ECC: 3, ECCSince: slot(1)}},
	} {
		got := cardFiguresOf(tc.fine, tc.xid, tc.ecc)
		if got != tc.want {
			t.Errorf("%s\n got %+v\nwant %+v", tc.name, got, tc.want)
		}
		if tc.name != "errors" {
			continue
		}
		list := buildProblems(problemsInput{Now: probNow, Inventory: probInventory(probCard(1, "gpu-1", inventory.HealthOK)),
			Figures: map[string]cardFigures{"gpu-1/1": got}})
		if r := probReasons(list); !slices.Contains(r, problemXidReported) {
			t.Errorf("the Xid the newest slot shows is not listed: %q", r)
		}
	}
}

// TestBuildProblemsStatusBeforeEvents: at one level, what the status proves
// comes before a newer event.
func TestBuildProblemsStatusBeforeEvents(t *testing.T) {
	t.Parallel()
	got := buildProblems(problemsInput{Now: probNow, Inventory: probInventory(),
		Nodes:  []corev1.Node{probNode("gpu-1", nil, corev1.ConditionTrue), probNode("gpu-2", nil, corev1.ConditionTrue)},
		Events: []corev1.Event{probEvent(kindNode, "", "gpu-1", "DevicePluginGPUs")}})
	if r := probReasons(got); !slices.Equal(r, []string{problemNodeWithoutCards, problemNodeWithoutCards, "DevicePluginGPUs"}) {
		t.Errorf("order %q", r)
	}
}

// TestBuildProblemsFilterModelAsALabel: a node's label writes a model with
// dashes; the filter chosen from it finds the pool's problems.
func TestBuildProblemsFilterModelAsALabel(t *testing.T) {
	t.Parallel()
	inv := probInventory(probCard(1, "gpu-1", inventory.HealthOffBus))
	inv.Pools[0].Model = "NVIDIA A100 80GB"
	if got := buildProblems(problemsInput{Now: probNow, Inventory: inv, Filter: observeFilter{Model: "NVIDIA-A100-80GB"}}); got.Total != 1 {
		t.Errorf("%d problems, want 1", got.Total)
	}
}

// TestBuildProblemsOnASharedNode: a node with cards of two pools names both,
// and the filter of either pool or model keeps its problem (review of #281, 3).
func TestBuildProblemsOnASharedNode(t *testing.T) {
	t.Parallel()
	const other = "gpu-b.example.com"
	inv := probInventory(probCard(1, "gpu-1", inventory.HealthOK))
	inv.Pools = append(inv.Pools, PoolView{Name: other, ReadableName: "L40S 48 GB", Model: "L40S",
		Cards: []CardView{probCard(2, "gpu-1", inventory.HealthOK)}})
	in := problemsInput{Now: probNow, Inventory: inv, Nodes: []corev1.Node{probNode("gpu-1", nil, corev1.ConditionFalse)}}
	for _, tc := range []struct {
		filter observeFilter
		want   int
	}{
		{observeFilter{}, 1},
		{observeFilter{Pool: probClass}, 1},
		{observeFilter{Pool: other}, 1},
		{observeFilter{Model: "A100"}, 1},
		{observeFilter{Model: "L40S", Node: "gpu-1"}, 1},
		{observeFilter{Pool: probClass, Model: "L40S"}, 0},
		{observeFilter{Pool: "gpu-c.example.com"}, 0},
		{observeFilter{Model: "H100"}, 0},
	} {
		in.Filter = tc.filter
		got := buildProblems(in)
		if got.Total != tc.want {
			t.Errorf("filter %+v: %d problems, want %d", tc.filter, got.Total, tc.want)
			continue
		}
		if tc.want == 1 && (strings.ReplaceAll(got.Rows[0].Pool, nbsp, " ") != "A100 80 GB, L40S 48 GB" || got.Rows[0].Model != "A100, L40S") {
			t.Errorf("pool %q, model %q", got.Rows[0].Pool, got.Rows[0].Model)
		}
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
			"gpu-2/2": {LastReading: stale, Xid: 79, XidSince: stale.Add(-time.Hour), XidSeen: stale, ECC: 4, ECCSince: stale}},
	})
	byReason := map[string]problem{}
	for _, p := range got.Rows {
		byReason[p.Reason] = p
	}
	for _, want := range []problem{
		{Reason: "OffBus", Node: "gpu-1", Card: "card 1", Pool: probTitle, Model: "A100"},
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
		p.What, p.Fix, p.Level, p.poolName, p.Pool = "", "", 0, "", strings.ReplaceAll(p.Pool, nbsp, " ")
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
		name        string
		codes       []int32
		code        int32
		since, seen time.Time
	}{
		{"no array", nil, 0, time.Time{}, time.Time{}},
		{"no reading", []int32{no, no}, 0, time.Time{}, time.Time{}},
		{"an exporter that writes 0 for no error", []int32{0, 0, 0}, 0, time.Time{}, time.Time{}},
		{"none reported", []int32{no, 0}, 0, time.Time{}, time.Time{}},
		{"one report still shown", []int32{no, 79, 79, 79}, 79, at(2), at(0)},
		{"another code before", []int32{31, 31, 79}, 79, at(0), at(0)},
		{"the same after a gap is a new report", []int32{79, no, 79, 79}, 79, at(1), at(0)},
		{"seen last before the series went away", []int32{0, 79, 79, no, no}, 79, at(3), at(2)},
		{"cleared", []int32{79, 79, 0}, 0, time.Time{}, time.Time{}},
		{"since the oldest slot", []int32{79, 79}, 79, at(1), at(0)},
	} {
		code, since, seen := lastXid(tc.codes, probNow, time.Hour)
		if code != tc.code || !since.Equal(tc.since) || !seen.Equal(tc.seen) {
			t.Errorf("%s: %d since %v, seen %v, want %d since %v, seen %v", tc.name, code, since, seen, tc.code, tc.since, tc.seen)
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
		{"another model", observeFilter{Model: "H100"}, []string{all}},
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
