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

// TestReadUnmanagedNodes: the nodes outside OpenGPUaaS are those the API
// server returns for the label opengpuaas.io/managed=false, read as metadata
// only (no addresses, no status); a list error is returned.
func TestReadUnmanagedNodes(t *testing.T) {
	t.Parallel()
	if v1alpha1.LabelManaged != "opengpuaas.io/managed" {
		t.Errorf("LabelManaged = %q", v1alpha1.LabelManaged)
	}
	l := &nodeLister{items: []metav1.PartialObjectMetadata{
		{ObjectMeta: metav1.ObjectMeta{Name: "gpu-1"}}, {ObjectMeta: metav1.ObjectMeta{Name: "gpu-2"}},
	}}
	got, err := ReadUnmanagedNodes(context.Background(), l)
	if err != nil || len(got) != 2 || !got["gpu-1"] || !got["gpu-2"] {
		t.Errorf("ReadUnmanagedNodes = %v, %v; want gpu-1 and gpu-2", got, err)
	}
	if l.selector != "opengpuaas.io/managed=false" || l.kind != "/v1, Kind=NodeList" {
		t.Errorf("listed %q with selector %q, want /v1, Kind=NodeList with opengpuaas.io/managed=false", l.kind, l.selector)
	}

	l = &nodeLister{err: errors.New("forbidden")}
	if got, err := ReadUnmanagedNodes(context.Background(), l); err == nil || got != nil {
		t.Errorf("on a list error: %v, %v; want nil and the error", got, err)
	}
}
