package controller

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/miglayout"
)

type layoutNumbersFixture struct {
	calls int
	cards []miglayout.CardNumber
	err   error
}

func (f *layoutNumbersFixture) CardNumbers(_ context.Context, _ string, _ time.Time, _ map[string]string) ([]miglayout.CardNumber, error) {
	f.calls++
	return f.cards, f.err
}

func layoutFixture(name string) (*corev1.Node, *resourcev1.ResourceSlice, *v1alpha1.GPUNodeLayout) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("fixture-node"), Labels: map[string]string{"nvidia.com/gpu.count": "2"}}}
	dev := func(name, uuid, pci string) resourcev1.Device {
		return resourcev1.Device{Name: name, Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			"uuid": {StringValue: ptr.To(uuid)}, "type": {StringValue: ptr.To("gpu")},
			"productName":                     {StringValue: ptr.To("NVIDIA A100-SXM4-80GB")},
			"resource.kubernetes.io/pciBusID": {StringValue: ptr.To(pci)},
		}}
	}
	sl := &resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: name + "-slicing-fixture"}, Spec: resourcev1.ResourceSliceSpec{
		Driver: layoutDriver, Pool: resourcev1.ResourcePool{Name: name, ResourceSliceCount: 1, Generation: 1}, NodeName: ptr.To(name),
		// The driver publication order is intentionally not the index order.
		Devices: []resourcev1.Device{dev("card-z", "GPU-B", "0000:B7:00.0"), dev("card-a", "GPU-A", "0000:0F:00.0")},
	}}
	layout := &v1alpha1.GPUNodeLayout{ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1}}
	return node, sl, layout
}

func layoutFixtureNumbers() *layoutNumbersFixture {
	return &layoutNumbersFixture{cards: []miglayout.CardNumber{{Index: 0, UUID: "GPU-A"}, {Index: 1, UUID: "GPU-B"}}}
}

func TestGPUNodeLayoutStatusReadOnlyAndMissingNumbers(t *testing.T) {
	if os.Getenv("USE_EXISTING_CLUSTER") != "" || testCfg == nil {
		t.Fatal("requires local envtest")
	}
	node, sl, layout := layoutFixture("preview-" + randomSuffix(t))
	node.UID = ""
	layout.Generation = 0
	c := adminClient
	for _, obj := range []client.Object{node, sl, layout} {
		if err := c.Create(testCtx(t), obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })
	}
	numbers := layoutFixtureNumbers()
	r := &gpuNodeLayoutReconciler{reader: clientAs(t, controllerIdentity), writer: clientAs(t, controllerIdentity), numbers: numbers}
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(layout)}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "absent"}}); err != nil || numbers.calls != 0 {
		t.Fatalf("absent layout caused reads: calls %d, error %v", numbers.calls, err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	var got v1alpha1.GPUNodeLayout
	if err := c.Get(ctx, req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != "Ready" || len(got.Status.Cards) != 2 || got.Status.Cards[0].UUID != "GPU-A" || got.Status.Cards[1].UUID != "GPU-B" || got.Status.NodeUID != string(node.UID) || len(got.Status.Plan) != 0 {
		t.Fatal("read-only status did not use authoritative card numbering")
	}
	got.Spec.Cards = []v1alpha1.GPUNodeLayoutCard{{Index: 0, UUID: "GPU-A", Mode: "Mig", Profiles: map[string]int32{"1g.10gb": 7}}}
	if err := c.Update(ctx, &got); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != "Ready" || !reflect.DeepEqual(got.Status.Changed, []int32{0}) || !reflect.DeepEqual(got.Status.ModeChanges, []int32{0}) || len(got.Status.Plan) != 2 {
		t.Fatal("idle mode-change estimate omitted its plan or restart signal")
	}
	numbers.cards = numbers.cards[:1]
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != "Refused" || len(got.Status.Cards) != 0 || len(got.Status.Plan) != 0 {
		t.Fatal("incomplete number evidence left a usable status")
	}
	r.numbers = layoutFixtureNumbers()
	r.reader = &layoutChangedNodeReader{Reader: r.reader, node: node.Name}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != "Refused" || len(got.Status.Plan) != 0 || !strings.Contains(got.Status.Reason, "changed during observation") {
		t.Fatalf("changed node identity permitted a ready plan: %+v", got.Status)
	}
}

// Simulate a node replacement between the two real API metadata reads.
type layoutChangedNodeReader struct {
	client.Reader
	node  string
	reads int
}

func (r *layoutChangedNodeReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := r.Reader.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if key.Name == r.node {
		if _, ok := obj.(*metav1.PartialObjectMetadata); ok {
			r.reads++
			if r.reads == 2 {
				obj.SetUID("replacement-node")
			}
		}
	}
	return nil
}

func TestGPUNodeLayoutForeignClaimAndModeChange(t *testing.T) {
	node, sl, layout := layoutFixture("preview-node")
	// The requested change would be on a different card from the foreign allocation.
	layout.Spec.Cards = []v1alpha1.GPUNodeLayoutCard{{Index: 0, UUID: "GPU-A", Mode: "Mig", Profiles: map[string]int32{"1g.10gb": 7}}}
	claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "workload", Name: "foreign"}, Status: resourcev1.ResourceClaimStatus{
		Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Driver: layoutDriver, Pool: node.Name, Device: "card-z"}}}},
	}}
	c := layoutReader{node: node, slice: sl, claim: claim}
	r := &gpuNodeLayoutReconciler{reader: c, numbers: layoutFixtureNumbers()}
	got := layout.DeepCopy()
	got.Status = r.observe(t.Context(), layout)
	if got.Status.Phase != "Refused" || len(got.Status.Cards) != 2 || !reflect.DeepEqual(got.Status.Cards[1].Claims, []string{"workload/foreign"}) ||
		!reflect.DeepEqual(got.Status.Changed, []int32{0}) || !reflect.DeepEqual(got.Status.ModeChanges, []int32{0}) || len(got.Status.Plan) != 0 || !strings.Contains(strings.Join(got.Status.Blocked, " "), "workload/foreign") {
		t.Fatal("foreign claim on another card did not block a node-wide mode change")
	}
	node.Annotations = map[string]string{v1alpha1.AnnotationSavedMIGConfig: "held-entry"}
	node.Labels[v1alpha1.LabelMIGConfigState] = "pending"
	if during := r.observe(t.Context(), layout); !reflect.DeepEqual(during, got.Status) {
		t.Fatal("switch hid the node-wide holder refusal")
	}
	delete(node.Annotations, v1alpha1.AnnotationSavedMIGConfig)
	delete(node.Labels, v1alpha1.LabelMIGConfigState)
	// A disappeared/unknown allocation must not be assumed to belong elsewhere.
	claim.Status.Allocation.Devices.Results[0].Device = "not-published"
	got.Status = r.observe(t.Context(), layout)
	if got.Status.Phase != "Refused" || len(got.Status.Plan) != 0 || !strings.Contains(got.Status.Reason, "workload/foreign") {
		t.Fatal("unknown foreign allocation was accepted")
	}
}

func TestGPUNodeLayoutOrdinaryPodsDoNotBlockModeChange(t *testing.T) {
	node, sl, layout := layoutFixture("preview-node")
	layout.Spec.Cards = []v1alpha1.GPUNodeLayoutCard{{Index: 0, UUID: "GPU-A", Mode: "Mig", Profiles: map[string]int32{"1g.10gb": 7}}}
	c := layoutReader{node: node, slice: sl, pods: []corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "exporter", Namespace: "monitoring"}, Spec: corev1.PodSpec{NodeName: node.Name}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		{ObjectMeta: metav1.ObjectMeta{Name: "ordinary", Namespace: "workload"}, Spec: corev1.PodSpec{NodeName: node.Name}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
	}}
	r := &gpuNodeLayoutReconciler{reader: c, numbers: layoutFixtureNumbers()}
	got := r.observe(t.Context(), layout)
	if got.Phase != "Ready" || len(got.ModeChanges) != 1 || len(got.Plan) != 2 || !strings.Contains(got.Reason, "sizes not checked") {
		t.Fatalf("pods with no GPU holder prevented a structural preview: %+v", got)
	}
}

func TestGPUNodeLayoutCountMismatch(t *testing.T) {
	node, sl, layout := layoutFixture("preview-node")
	node.Labels["nvidia.com/gpu.count"] = "3"
	numbers := layoutFixtureNumbers()
	r := &gpuNodeLayoutReconciler{reader: layoutReader{node: node, slice: sl}, numbers: numbers}
	got := r.observe(t.Context(), layout)
	if got.Phase != "Refused" || len(got.Plan) != 0 || !strings.Contains(got.Reason, "3") || !strings.Contains(got.Reason, "2") {
		t.Fatalf("incomplete physical inventory accepted: %+v", got)
	}
}

func TestGPUNodeLayoutOtherPoolStillPublishing(t *testing.T) {
	node, sl, _ := layoutFixture("preview-node")
	_, other, _ := layoutFixture("other-node")
	other.Spec.Pool.ResourceSliceCount = 2
	cards, devices, err := layoutInventory(node.Name, []resourcev1.ResourceSlice{*sl, *other})
	if err != nil || len(cards) != 2 || devices[layoutDeviceKey{layoutDriver, other.Spec.Pool.Name, "card-a"}].node != "other-node" {
		t.Fatalf("incomplete unrelated pool prevented observation: %v", err)
	}
	claim := resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "workload", Name: "foreign"}, Status: resourcev1.ResourceClaimStatus{
		Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Driver: layoutDriver, Pool: other.Spec.Pool.Name, Device: "card-a"}}}},
	}}
	if err := layoutHolders(node.Name, cards, devices, []resourcev1.ResourceClaim{claim}, nil); err != nil {
		t.Fatalf("located foreign claim on unrelated node prevented observation: %v", err)
	}
	// If that pool can also publish devices here, its incomplete generation must refuse.
	older := other.DeepCopy()
	older.Spec.NodeName = ptr.To(node.Name)
	older.Spec.Pool.Generation--
	if _, _, err := layoutInventory(node.Name, []resourcev1.ResourceSlice{*sl, *other, *older}); err == nil {
		t.Fatal("incomplete pool with prior publication on this node was accepted")
	}
}

func TestGPUNodeLayoutInventoryRefusesMissingOrAmbiguousIdentity(t *testing.T) {
	node, sl, _ := layoutFixture("preview-node")
	for name, change := range map[string]func(*resourcev1.ResourceSlice){
		"missing PCI": func(s *resourcev1.ResourceSlice) {
			delete(s.Spec.Devices[0].Attributes, "resource.kubernetes.io/pciBusID")
		},
		"duplicate UUID": func(s *resourcev1.ResourceSlice) {
			s.Spec.Devices[1].Attributes["uuid"] = s.Spec.Devices[0].Attributes["uuid"]
		},
		"incomplete generation": func(s *resourcev1.ResourceSlice) { s.Spec.Pool.ResourceSliceCount = 2 },
		"ambiguous node":        func(s *resourcev1.ResourceSlice) { s.Spec.NodeName = nil; s.Spec.AllNodes = ptr.To(true) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := sl.DeepCopy()
			change(bad)
			if _, _, err := layoutInventory(node.Name, []resourcev1.ResourceSlice{*bad}); err == nil {
				t.Fatal("ambiguous inventory accepted")
			}
		})
	}
}

// Real local API proof: first controller part changes only layout status.
// Direct reconciliation is deliberate, to isolate the test-only exporter
// from the ordinary suite manager; no cluster or external listener.
func TestGPUNodeLayoutStatusEnvtest(t *testing.T) {
	if os.Getenv("USE_EXISTING_CLUSTER") != "" || testCfg == nil {
		t.Fatal("requires local envtest")
	}
	node, sl, layout := layoutFixture("slicing-status-" + randomSuffix(t))
	node.UID = ""
	layout.Generation = 0
	for _, obj := range []client.Object{node, sl, layout} {
		if err := adminClient.Create(testCtx(t), obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = adminClient.Delete(context.Background(), obj) })
	}
	originalLabel := node.Labels[v1alpha1.LabelMIGConfig]
	c := clientAs(t, controllerIdentity)
	numbers := layoutFixtureNumbers()
	r := &gpuNodeLayoutReconciler{reader: c, writer: c, numbers: numbers}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(layout)}
	if _, err := r.Reconcile(testCtx(t), ctrl.Request{NamespacedName: client.ObjectKey{Name: "slicing-absent-" + randomSuffix(t)}}); err != nil || numbers.calls != 0 {
		t.Fatal("absent request reached exporter")
	}
	if _, err := r.Reconcile(testCtx(t), req); err != nil {
		t.Fatal(err)
	}
	var got v1alpha1.GPUNodeLayout
	if err := adminClient.Get(testCtx(t), req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != "Ready" || len(got.Status.Cards) != 2 || got.Status.ObservedGeneration != layout.Generation || len(got.Spec.Cards) != 0 {
		t.Fatal("real local API did not persist observation only")
	}
	numbers.err = errors.New("fixture exporter missing row")
	if _, err := r.Reconcile(testCtx(t), req); err != nil {
		t.Fatal(err)
	}
	if err := adminClient.Get(testCtx(t), req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != "Refused" || !strings.Contains(got.Status.Reason, "number") || len(got.Status.Plan) != 0 {
		t.Fatal("missing row kept a usable local API status")
	}
	var fresh corev1.Node
	if err := adminClient.Get(testCtx(t), client.ObjectKeyFromObject(node), &fresh); err != nil {
		t.Fatal(err)
	}
	if fresh.Labels[v1alpha1.LabelMIGConfig] != originalLabel {
		t.Fatal("status-only controller changed node's MIG label")
	}
}

func TestGPUNodeLayoutReservationClaimOwnership(t *testing.T) {
	node, sl, _ := layoutFixture("preview-node")
	cards, devices, err := layoutInventory(node.Name, []resourcev1.ResourceSlice{*sl})
	if err != nil {
		t.Fatal(err)
	}
	ga := v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "workload", Name: "reservation", UID: "reservation-uid"}}
	ga.Status.Node = node.Name
	ga.Status.ClaimName = "claim"
	ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue}}
	claim := resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ga.Namespace, Name: "claim",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation", Name: ga.Name, UID: ga.UID}}}}
	claim.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Driver: layoutDriver, Pool: node.Name, Device: "card-a"}}}}
	if err := layoutHolders(node.Name, cards, devices, []resourcev1.ResourceClaim{claim}, []v1alpha1.GPUReservation{ga}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cards["GPU-A"].Holders, []string{"workload/reservation"}) || len(cards["GPU-A"].Claims) != 0 {
		t.Fatal("allocated reservation did not match its own claim")
	}
	cards, devices, err = layoutInventory(node.Name, []resourcev1.ResourceSlice{*sl})
	if err != nil {
		t.Fatal(err)
	}
	claim.OwnerReferences[0].UID = "earlier-reservation"
	if err := layoutHolders(node.Name, cards, devices, []resourcev1.ResourceClaim{claim}, []v1alpha1.GPUReservation{ga}); err == nil || !strings.Contains(err.Error(), "workload/reservation") {
		t.Fatal("stale claim ownership was treated as a current reservation")
	}
}
func TestGPUNodeLayoutUnmanaged(t *testing.T) {
	node, sl, layout := layoutFixture("excluded")
	node.Labels[v1alpha1.LabelManaged] = "false"
	c := layoutReader{node: node, slice: sl}
	numbers := layoutFixtureNumbers()
	r := &gpuNodeLayoutReconciler{reader: c, numbers: numbers}
	if got := r.observe(t.Context(), layout); got.Phase != "Refused" || numbers.calls != 0 || !strings.Contains(got.Reason, "unmanaged") {
		t.Fatalf("unmanaged node must be refused before observation, calls %d", numbers.calls)
	}
}

type layoutReader struct {
	node  *corev1.Node
	slice *resourcev1.ResourceSlice
	claim *resourcev1.ResourceClaim
	pods  []corev1.Pod
}

func (r layoutReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if key.Name != r.node.Name {
		return errors.New("wrong node")
	}
	obj.SetName(r.node.Name)
	obj.SetUID(r.node.UID)
	obj.SetLabels(r.node.Labels)
	obj.SetAnnotations(r.node.Annotations)
	return nil
}
func (r layoutReader) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	switch v := list.(type) {
	case *resourcev1.ResourceSliceList:
		v.Items = []resourcev1.ResourceSlice{*r.slice}
	case *resourcev1.ResourceClaimList:
		if r.claim != nil {
			v.Items = []resourcev1.ResourceClaim{*r.claim}
		}
	case *corev1.PodList:
		v.Items = r.pods
	case *v1alpha1.GPUReservationList:
	default:
		return errors.New("unexpected list")
	}
	return nil
}

func TestGPUNodeLayoutOversizedStatus(t *testing.T) {
	status := v1alpha1.GPUNodeLayoutStatus{Phase: "Ready", ObservedGeneration: 7, NodeUID: "observed-node"}
	for range 64 {
		card := v1alpha1.GPUNodeLayoutObservedCard{}
		for i := range 256 {
			card.Claims = append(card.Claims, strings.Repeat("x", 220)+strconv.Itoa(i))
		}
		status.Cards = append(status.Cards, card)
	}
	safe := boundedLayoutStatus(status)
	if safe.Phase != "Refused" || safe.ObservedGeneration != 7 || safe.NodeUID != "observed-node" || len(safe.Cards) != 0 || len(safe.Plan) != 0 {
		t.Fatal("oversized observation did not fail closed")
	}
}

func TestGPUNodeLayoutProjectionBounds(t *testing.T) {
	for _, tc := range []struct {
		index, count int
		valid        bool
	}{{0, 1, true}, {255, 128, true}, {256, 1, false}, {-1, 1, false}, {0, 129, false}, {0, 0, false}} {
		_, ok := apiLayoutCard(miglayout.CardLayout{Index: tc.index, Profiles: map[string]int{"1g.10gb": tc.count}})
		if ok != tc.valid {
			t.Fatalf("projection bounds: %+v", tc)
		}
	}
}

func TestGPUNodeLayoutSwitchPreview(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		saved       *string
		want        string
	}{
		{"absent", "", nil, ""},
		{"cleared", "success", nil, ""},
		{"pending", "pending", nil, "wait"},
		{"unknown", "other-state", nil, "wait"},
		{"failed", "failed", nil, "failed"},
		{"saved-empty", "success", ptr.To(""), "restore"},
		{"saved-name", "", ptr.To("hidden-entry"), "restore"},
		{"saved-and-failed", "failed", ptr.To("hidden-entry"), "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node, sl, layout := layoutFixture("preview-node")
			if tc.state != "" {
				node.Labels[v1alpha1.LabelMIGConfigState] = tc.state
			}
			if tc.saved != nil {
				node.Annotations = map[string]string{v1alpha1.AnnotationSavedMIGConfig: *tc.saved}
			}
			r := &gpuNodeLayoutReconciler{reader: layoutReader{node: node, slice: sl}, numbers: layoutFixtureNumbers()}
			if obs := r.observe(t.Context(), layout); obs.Phase != "Ready" || len(obs.Cards) != 2 || len(obs.Plan) != 0 {
				t.Fatal("observation changed")
			}
			layout.Spec.Cards = []v1alpha1.GPUNodeLayoutCard{{Index: 0, UUID: "GPU-A", Mode: "Whole"}}
			if same := r.observe(t.Context(), layout); same.Phase != "Ready" || len(same.Changed) != 0 {
				t.Fatal("unchanged layout refused")
			}
			layout.Spec.Cards = []v1alpha1.GPUNodeLayoutCard{{Index: 0, UUID: "GPU-A", Mode: "Mig", Profiles: map[string]int32{"1g.10gb": 7}}}
			got := r.observe(t.Context(), layout)
			if len(got.Cards) != 2 || !reflect.DeepEqual(got.Changed, []int32{0}) || !reflect.DeepEqual(got.ModeChanges, []int32{0}) {
				t.Fatal("lost observation or restart warning")
			}
			if tc.want == "" {
				if got.Phase != "Ready" || len(got.Plan) != 2 {
					t.Fatal("unexpected refusal")
				}
				return
			}
			if got.Phase != "Refused" || len(got.Plan) != 0 || !strings.Contains(strings.ToLower(got.Reason), tc.want) || strings.Contains(got.Reason, "hidden-entry") {
				t.Fatal("unsafe switching status")
			}
			delete(node.Labels, v1alpha1.LabelMIGConfigState)
			delete(node.Annotations, v1alpha1.AnnotationSavedMIGConfig)
			if retry := r.observe(t.Context(), layout); retry.Phase != "Ready" || len(retry.Plan) != 2 {
				t.Fatal("stale refusal after clearance")
			}
		})
	}
}

func TestGPUNodeLayoutSwitchAtFinalRead(t *testing.T) {
	node, sl, layout := layoutFixture("preview-node")
	layout.Spec.Cards = []v1alpha1.GPUNodeLayoutCard{{Index: 0, UUID: "GPU-A", Mode: "Mig", Profiles: map[string]int32{"1g.10gb": 7}}}
	r := &gpuNodeLayoutReconciler{reader: layoutReader{node: node, slice: sl}, numbers: layoutFixtureNumbers()}
	status := r.observe(t.Context(), layout)
	if status.Phase != "Ready" {
		t.Fatal("fixture not ready")
	}
	node.Labels[v1alpha1.LabelMIGConfigState] = "rebooting"
	checkLayoutTransition(&status, node.Labels, node.Annotations)
	if status.Phase != "Refused" || len(status.Plan) != 0 || len(status.ModeChanges) != 1 {
		t.Fatal("late transition ignored")
	}
}
