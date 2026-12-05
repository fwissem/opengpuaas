package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// TestNodeOf: the node of an allocated device is the slice's nodeName, else
// the device's own nodeName (per-device node selection), else the
// allocation's node selector when it names exactly one node by
// metadata.name, else none.
func TestNodeOf(t *testing.T) {
	const driver, pool, device = "gpu.example.com", "rp-1", "gpu-0"
	res := resourcev1.DeviceRequestAllocationResult{Driver: driver, Pool: pool, Device: device}
	slice := func(node *string, perDevice bool, devNode *string) resourcev1.ResourceSlice {
		s := resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{Driver: driver, Pool: resourcev1.ResourcePool{Name: pool},
			NodeName: node, Devices: []resourcev1.Device{{Name: device, NodeName: devNode}}}}
		if perDevice {
			s.Spec.PerDeviceNodeSelection = ptr.To(true)
		}
		if node == nil && !perDevice {
			s.Spec.AllNodes = ptr.To(true)
		}
		return s
	}
	oneNode := func(values ...string) *corev1.NodeSelector {
		return &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
			{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: values}}}}}
	}
	for _, tc := range []struct {
		name     string
		slices   []resourcev1.ResourceSlice
		selector *corev1.NodeSelector
		want     string
	}{
		{"the slice's node", []resourcev1.ResourceSlice{slice(ptr.To("worker-1"), false, nil)}, nil, "worker-1"},
		{"the device's node", []resourcev1.ResourceSlice{slice(nil, true, ptr.To("worker-2"))}, nil, "worker-2"},
		{"the allocation's one node", []resourcev1.ResourceSlice{slice(nil, false, nil)}, oneNode("worker-3"), "worker-3"},
		{"a selector of two nodes", []resourcev1.ResourceSlice{slice(nil, false, nil)}, oneNode("worker-3", "worker-4"), ""},
		{"a device of all nodes", []resourcev1.ResourceSlice{slice(nil, false, nil)}, nil, ""},
		{"a device left the slices", nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alloc := &resourcev1.AllocationResult{NodeSelector: tc.selector}
			if got := nodeOf(tc.slices, res, alloc); got != tc.want {
				t.Errorf("nodeOf = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestClearDeviceAtEverySite: every path that takes a reservation off its
// device clears the node with the other device fields (clearDevice), so no
// site can leave a stale node.
func TestClearDeviceAtEverySite(t *testing.T) {
	r := &GPUReservationReconciler{recorder: record.NewFakeRecorder(16)}
	for _, tc := range []struct {
		name  string
		clear func(*v1alpha1.GPUReservation)
	}{
		{"unknown size", func(ga *v1alpha1.GPUReservation) { r.unknownSize(ga, &inventory.Pool{Name: testDeviceClass}) }},
		{"name conflict", func(ga *v1alpha1.GPUReservation) { r.conflict(ga, "conflict") }},
		{"pending", func(ga *v1alpha1.GPUReservation) { r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, "waiting") }},
		{"over quota", func(ga *v1alpha1.GPUReservation) { r.overQuota(ga, v1alpha1.ReasonOverQuota, "over") }},
		{"refused shape", func(ga *v1alpha1.GPUReservation) { r.refuseShape(ga, v1alpha1.ReasonTooManyCards, "too many") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ga := plainAssignment("ns", "r", 0)
			ga.Status = v1alpha1.GPUReservationStatus{Device: "gpu-0", Devices: []string{"gpu-0"}, ResourcePool: "rp", Node: "worker-1",
				Model: "M", Card: "C", ReadableDevice: "M #1", Consumers: []string{"pod"}}
			tc.clear(ga)
			st := ga.Status
			if st.Node != "" || st.Device != "" || st.Devices != nil || st.ResourcePool != "" || st.Model != "" || st.Card != "" ||
				st.ReadableDevice != "" || st.Consumers != nil {
				t.Errorf("status after %s keeps device fields: %+v", tc.name, st)
			}
		})
	}
}
