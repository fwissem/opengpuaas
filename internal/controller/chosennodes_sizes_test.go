package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// sizesReader is the publisher's cache: one card on each of three nodes, the
// DeviceClass of every pool, and at most one GPUPoolClass.
type sizesReader struct {
	client.Reader
	class    *v1alpha1.GPUPoolClass
	classErr error
	asked    int
}

func (r *sizesReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch o := obj.(type) {
	case *resourcev1.DeviceClass:
		*o = resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: key.Name}, Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{
			{CEL: &resourcev1.CELDeviceSelector{Expression: `device.driver == "a"`}}}}}
	case *v1alpha1.GPUPoolClass:
		r.asked++
		if r.classErr != nil {
			return r.classErr
		}
		if r.class == nil || r.class.Name != key.Name {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "gpupoolclasses"}, key.Name)
		}
		r.class.DeepCopyInto(o)
	default:
		return fmt.Errorf("unexpected get of %T", obj)
	}
	return nil
}

func (r *sizesReader) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	if l, ok := list.(*resourcev1.ResourceSliceList); ok {
		for _, node := range []string{"n1", "n2", "n3"} {
			s := healthSlices("", cardWhole)[0]
			s.Spec.Pool.Name, s.Spec.NodeName = node, ptr.To(node)
			for i := range s.Spec.Devices {
				d := &s.Spec.Devices[i]
				d.Attributes = map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"parentUUID": {StringValue: ptr.To("GPU-" + node)}}
			}
			l.Items = append(l.Items, s)
		}
	}
	return nil
}

// TestPublishedSizesOfChosenNodes: the figures of a managed pool count the
// cards of the nodes the operator accepted, whatever the spec asks for; with
// nothing accepted, or no class, there are none; a class that cannot be read
// publishes nothing at all, so the previous figures stay (E13). A pool that is
// not managed has every node and no class is read for it.
func TestPublishedSizesOfChosenNodes(t *testing.T) {
	const pool = "p.example.com"
	edited := acceptedClass(pool, 2, "n1")
	edited.Generation, edited.Spec.Nodes = 3, []string{"n1", "n2", "n3"}
	never := acceptedClass(pool, 1, "n1")
	never.Status = v1alpha1.GPUPoolClassStatus{}
	for _, tt := range []struct {
		name    string
		managed bool
		class   *v1alpha1.GPUPoolClass
		err     error
		want    []string
		fails   bool
	}{
		{name: "not managed", class: acceptedClass(pool, 1, "n1"), want: []string{"n1", "n2", "n3"}},
		{name: "two nodes", managed: true, class: acceptedClass(pool, 1, "n1", "n3"), want: []string{"n1", "n3"}},
		{name: "every node", managed: true, class: acceptedClass(pool, 1), want: []string{"n1", "n2", "n3"}},
		{name: "an edit not accepted yet", managed: true, class: edited, want: []string{"n1"}},
		{name: "never accepted", managed: true, class: never},
		{name: "a node without a card", managed: true, class: acceptedClass(pool, 1, "n9")},
		{name: "no class", managed: true},
		{name: "a class that cannot be read", managed: true, err: errors.New("connection refused"), fails: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &sizesReader{class: tt.class, classErr: tt.err}
			cfg := Config{Pools: []string{pool}, CardAttribute: "parentUUID"}
			if tt.managed {
				cfg.ManagedPools = cfg.Pools
			}
			p := NewSizesPublisher(nil, nil, cfg)
			p.reader, p.nodeReader = r, &nodeMetaList{}
			invs, _, err := p.inventories(t.Context(), nil, map[string]map[string]time.Time{})
			if tt.fails {
				if err == nil {
					t.Fatal("no error: the figures would change")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := nodesOf(invs[pool])
			if !slices.Equal(got, tt.want) {
				t.Errorf("cards of %v, want %v", got, tt.want)
			}
			if want := 2 * len(tt.want); sizesTotal(invs[pool]) != want {
				t.Errorf("%d slices counted, want %d", sizesTotal(invs[pool]), want)
			}
			if len(p.outsideCards[pool]) != 0 {
				t.Errorf("cards reported outside OpenGPUaaS: %+v", p.outsideCards[pool])
			}
			if !tt.managed && r.asked != 0 {
				t.Errorf("the class of a pool that is not managed was read %d times", r.asked)
			}
		})
	}
}

func nodesOf(p *inventory.Pool) []string {
	var nodes []string
	for i := range p.Cards {
		nodes = append(nodes, p.Cards[i].Node)
	}
	slices.Sort(nodes)
	return nodes
}

func sizesTotal(p *inventory.Pool) int {
	n := 0
	for _, s := range p.Sizes {
		n += s.Total
	}
	return n
}

// TestSizesPublisherWatchesTheClasses: the GPUPoolClasses are watched only
// where there is a managed pool. Elsewhere their kind may not be installed.
func TestSizesPublisherWatchesTheClasses(t *testing.T) {
	for _, managed := range [][]string{nil, {"p.example.com"}} {
		p := NewSizesPublisher(nil, nil, Config{Pools: []string{"p.example.com"}, ManagedPools: managed})
		p.informerTimeout = 50 * time.Millisecond
		c := &sliceHangsCache{}
		p.Watch(t.Context(), c)
		if got := slices.Contains(c.handlers(), "*v1alpha1.GPUPoolClass"); got != (managed != nil) {
			t.Errorf("managed pools %v: classes watched %t (%v)", managed, got, c.handlers())
		}
	}
}
