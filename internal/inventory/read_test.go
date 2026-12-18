package inventory

import (
	"context"
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// nodeLister answers a list of node metadata with items, and records the
// label selector and the kind it was asked for.
type nodeLister struct {
	client.Reader
	items    []metav1.PartialObjectMetadata
	err      error
	selector string
	kind     string
}

func (l *nodeLister) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	o := (&client.ListOptions{}).ApplyOptions(opts)
	if o.LabelSelector != nil {
		l.selector = o.LabelSelector.String()
	}
	m, ok := list.(*metav1.PartialObjectMetadataList)
	if !ok {
		return errors.New("not a metadata list")
	}
	l.kind = m.GroupVersionKind().String()
	m.Items = l.items
	return l.err
}

// labelledNode is the metadata of a node with the label
// opengpuaas.io/managed set to value.
func labelledNode(name, value string) metav1.PartialObjectMetadata {
	return metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1alpha1.LabelManaged: value}}}
}

// TestReadUnmanagedNodes: the nodes outside OpenGPUaaS are those labelled
// opengpuaas.io/managed=false, read as metadata only (no addresses, no
// status) among the nodes the API server returns for the label key. Only
// the exact value false takes a node out: true is managed, and any other
// value is managed too but returned apart, for a warning. A list error is
// returned.
func TestReadUnmanagedNodes(t *testing.T) {
	t.Parallel()
	if v1alpha1.LabelManaged != "opengpuaas.io/managed" {
		t.Errorf("LabelManaged = %q", v1alpha1.LabelManaged)
	}
	l := &nodeLister{items: []metav1.PartialObjectMetadata{
		labelledNode("gpu-1", "false"), labelledNode("gpu-2", "false"), labelledNode("gpu-3", "true"),
		labelledNode("gpu-4", "False"), labelledNode("gpu-5", "no"),
	}}
	got, other, err := ReadUnmanagedNodes(context.Background(), l)
	if err != nil || len(got) != 2 || !got["gpu-1"] || !got["gpu-2"] {
		t.Errorf("ReadUnmanagedNodes = %v, %v; want gpu-1 and gpu-2", got, err)
	}
	if len(other) != 2 || other["gpu-4"] != "False" || other["gpu-5"] != "no" {
		t.Errorf("other values %v, want gpu-4=False and gpu-5=no", other)
	}
	if l.selector != "opengpuaas.io/managed" || l.kind != "/v1, Kind=NodeList" {
		t.Errorf("listed %q with selector %q, want /v1, Kind=NodeList with opengpuaas.io/managed", l.kind, l.selector)
	}

	// None outside is known, not unknown: the publisher reads nil as unknown.
	if got, _, err := ReadUnmanagedNodes(context.Background(), &nodeLister{}); err != nil || got == nil {
		t.Errorf("with no node outside: %v, %v; want an empty map", got, err)
	}

	l = &nodeLister{err: errors.New("forbidden")}
	if got, other, err := ReadUnmanagedNodes(context.Background(), l); err == nil || got != nil || other != nil {
		t.Errorf("on a list error: %v, %v, %v; want nil, nil and the error", got, other, err)
	}
}

// podLister answers a list of pods with items, and records the field
// selector it was asked for.
type podLister struct {
	client.Reader
	items []corev1.Pod
	err   error
	field string
}

func (l *podLister) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	o := (&client.ListOptions{}).ApplyOptions(opts)
	if o.FieldSelector != nil {
		l.field = o.FieldSelector.String()
	}
	pl, ok := list.(*corev1.PodList)
	if !ok {
		return errors.New("not a pod list")
	}
	pl.Items = l.items
	return l.err
}

// TestReadGPUPods: the pods of the node, selected by the API server on
// spec.nodeName, that request nvidia.com/gpu in a limit or a request of any
// container, init containers included, and have not finished, sorted as
// namespace/name; a list error is returned.
func TestReadGPUPods(t *testing.T) {
	t.Parallel()
	gpu := corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
	pod := func(ns, name string, phase corev1.PodPhase, init bool, res corev1.ResourceRequirements) corev1.Pod {
		p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Status: corev1.PodStatus{Phase: phase}}
		c := []corev1.Container{{Name: "c", Resources: res}}
		if init {
			p.Spec.InitContainers = c
		} else {
			p.Spec.Containers = c
		}
		return p
	}
	l := &podLister{items: []corev1.Pod{
		pod("b", "limits", corev1.PodRunning, false, corev1.ResourceRequirements{Limits: gpu}),
		pod("a", "requests", corev1.PodPending, false, corev1.ResourceRequirements{Requests: gpu}),
		pod("a", "init", corev1.PodPending, true, corev1.ResourceRequirements{Limits: gpu}),
		pod("a", "done", corev1.PodSucceeded, false, corev1.ResourceRequirements{Limits: gpu}),
		pod("a", "failed", corev1.PodFailed, false, corev1.ResourceRequirements{Limits: gpu}),
		pod("a", "cpu", corev1.PodRunning, false, corev1.ResourceRequirements{Limits: corev1.ResourceList{"cpu": resource.MustParse("1")}}),
	}}
	got, err := ReadGPUPods(context.Background(), l, "gpu-1")
	if want := []string{"a/init", "a/requests", "b/limits"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("ReadGPUPods = %v, %v; want %v", got, err, want)
	}
	if l.field != "spec.nodeName=gpu-1" {
		t.Errorf("listed with field selector %q, want spec.nodeName=gpu-1", l.field)
	}
	if _, err := ReadGPUPods(context.Background(), &podLister{err: errors.New("forbidden")}, "gpu-1"); err == nil {
		t.Error("on a list error: no error")
	}
}

// TestGPUPodsEveryDevicePluginName (security review L1 of the F13 fixes): a
// pod that asks for any device-plugin GPU name, the shared GPU or a MIG
// device too, uses the node's device plugin; another name does not.
func TestGPUPodsEveryDevicePluginName(t *testing.T) {
	t.Parallel()
	for name, want := range map[corev1.ResourceName]bool{
		"nvidia.com/gpu":         true,
		"nvidia.com/gpu.shared":  true,
		"nvidia.com/mig-1g.10gb": true,
		"nvidia.com/mig-3g.40gb": true,
		"nvidia.com/gpu.example": false,
		"example.com/gpu":        false,
	} {
		t.Run(string(name), func(t *testing.T) {
			t.Parallel()
			p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "p"}, Status: corev1.PodStatus{Phase: corev1.PodRunning},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c",
					Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{name: resource.MustParse("1")}}}}}}
			if got := len(GPUPods([]corev1.Pod{p})) == 1; got != want {
				t.Errorf("GPUPods counts a pod asking for %s: %v, want %v", name, got, want)
			}
		})
	}
}
