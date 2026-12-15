package inventory

import (
	"context"
	"errors"
	"testing"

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

	l = &nodeLister{err: errors.New("forbidden")}
	if got, other, err := ReadUnmanagedNodes(context.Background(), l); err == nil || got != nil || other != nil {
		t.Errorf("on a list error: %v, %v, %v; want nil, nil and the error", got, other, err)
	}
}
