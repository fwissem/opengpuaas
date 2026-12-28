package controller

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The first observation sees a stable node. Only the identity recheck sees
// the transition. Snapshot copies prevent mutation of the first observation.
type layoutTransitionReader struct {
	layoutReader
	layout *v1alpha1.GPUNodeLayout
	reads  int
	change func(*metav1.PartialObjectMetadata)
}

func (r *layoutTransitionReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if key != client.ObjectKeyFromObject(r.layout) {
		return errors.New("unexpected object key")
	}
	switch out := obj.(type) {
	case *v1alpha1.GPUNodeLayout:
		*out = *r.layout.DeepCopy()
	case *metav1.PartialObjectMetadata:
		out.ObjectMeta = *r.node.ObjectMeta.DeepCopy()
		r.reads++
		if r.reads == 2 {
			r.change(out)
		}
	default:
		return errors.New("unexpected read")
	}
	return nil
}

// Only the status subresource supports writes in this fixture.
type layoutTransitionClient struct {
	client.Client
	status layoutTransitionStatus
}

func (c *layoutTransitionClient) Status() client.SubResourceWriter { return &c.status }

type layoutTransitionStatus struct {
	client.SubResourceWriter
	writes int
	got    *v1alpha1.GPUNodeLayout
	patch  map[string]any
}

func (w *layoutTransitionStatus) Patch(_ context.Context, obj client.Object, p client.Patch, _ ...client.SubResourcePatchOption) error {
	w.writes++
	w.got = obj.(*v1alpha1.GPUNodeLayout).DeepCopy()
	data, err := p.Data(obj)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &w.patch)
}

func TestGPUNodeLayoutReconcileLateTransition(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(*metav1.PartialObjectMetadata)
	}{
		{"busy", "wait", func(n *metav1.PartialObjectMetadata) { n.Labels[v1alpha1.LabelMIGConfigState] = "pending" }},
		{"failure", "failed", func(n *metav1.PartialObjectMetadata) {
			n.Labels[v1alpha1.LabelMIGConfigState] = v1alpha1.MIGConfigStateFailed
		}},
		{"restore", "restore", func(n *metav1.PartialObjectMetadata) {
			n.Annotations = map[string]string{v1alpha1.AnnotationSavedMIGConfig: ""}
		}},
		{"saved", "restore", func(n *metav1.PartialObjectMetadata) {
			n.Annotations = map[string]string{v1alpha1.AnnotationSavedMIGConfig: "private-entry"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node, sl, layout := layoutFixture("preview-node")
			layout.ResourceVersion = "19"
			layout.Spec.Cards = []v1alpha1.GPUNodeLayoutCard{{Index: 0, UUID: "GPU-A", Mode: "Mig", Profiles: map[string]int32{"1g.10gb": 7}}}
			layout.Status = v1alpha1.GPUNodeLayoutStatus{Phase: "Ready", Plan: layout.Spec.Cards}
			reader := &layoutTransitionReader{layoutReader: layoutReader{node: node, slice: sl}, layout: layout, change: tc.change}
			writer := &layoutTransitionClient{}
			r := &gpuNodeLayoutReconciler{reader: reader, writer: writer, numbers: layoutFixtureNumbers()}
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(layout)})
			if err != nil {
				t.Fatal(err)
			}
			w := &writer.status
			if reader.reads != 2 || w.writes != 1 || w.got == nil {
				t.Fatalf("node reads %d, status writes %d", reader.reads, w.writes)
			}
			got := w.got.Status
			if got.Phase != "Refused" || len(got.Plan) != 0 || !strings.Contains(strings.ToLower(got.Reason), tc.want) || strings.Contains(got.Reason, "private-entry") {
				t.Fatal("late transition did not clear the old plan safely")
			}
			if got.ObservedGeneration != layout.Generation || got.NodeUID != string(node.UID) || len(got.Cards) != 2 || !reflect.DeepEqual(got.Changed, []int32{0}) || !reflect.DeepEqual(got.ModeChanges, []int32{0}) {
				t.Fatal("lost observation or restart warning")
			}
			metadata, _ := w.patch["metadata"].(map[string]any)
			status, _ := w.patch["status"].(map[string]any)
			plan, present := status["plan"]
			if len(w.patch) != 2 || metadata["resourceVersion"] != layout.ResourceVersion || status["phase"] != "Refused" || !present || plan != nil {
				t.Fatal("missing optimistic status patch clearing the previous plan")
			}
		})
	}
}
