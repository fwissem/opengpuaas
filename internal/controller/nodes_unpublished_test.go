package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// nodeLabels serves the metadata of the nodes it holds: NotFound for any
// other, Forbidden for every node when forbidden is set.
type nodeLabels struct {
	labels    map[string]map[string]string
	forbidden bool
	// down fails every read with a transient error.
	down bool
	gets int
}

func (r *nodeLabels) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	r.gets++
	gr := schema.GroupResource{Resource: "nodes"}
	switch {
	case r.forbidden:
		return apierrors.NewForbidden(gr, key.Name, errors.New("no get on nodes"))
	case r.down:
		return apierrors.NewServiceUnavailable("the API server is restarting")
	}
	l, ok := r.labels[key.Name]
	if !ok {
		return apierrors.NewNotFound(gr, key.Name)
	}
	m, isMeta := obj.(*metav1.PartialObjectMetadata)
	if !isMeta {
		return errors.New("want metadata only")
	}
	m.Name, m.Labels, m.UID = key.Name, l, types.UID("uid-"+key.Name)
	return nil
}

func (r *nodeLabels) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("no list on nodes")
}

func nodeSlice(driver, node string, devices ...string) resourcev1.ResourceSlice {
	s := resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{Driver: driver, NodeName: &node,
		Pool: resourcev1.ResourcePool{Name: node, Generation: 1}}}
	for _, d := range devices {
		s.Spec.Devices = append(s.Spec.Devices, resourcev1.Device{Name: d})
	}
	return s
}

func nodesWithoutDevicesValue(t *testing.T, driver string) float64 {
	t.Helper()
	var m dto.Metric
	if err := nodesWithoutDevices.WithLabelValues(driver).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetGauge().GetValue()
}

// TestFlagUnpublishedNodes: a node the GPU Operator labels as holding GPUs
// (the classic route's gpu.present or a MIG layout applied by MIG Manager)
// whose slices of a pool's driver publish no device is counted in
// opengpuaas_nodes_without_devices and gets one Warning event when it turns
// so (PH-2: the kubelet plugin started before the layout after a reboot).
// A node without those labels, with a device on another slice, of another
// driver, gone, or not readable, is not flagged.
func TestFlagUnpublishedNodes(t *testing.T) {
	const driver = "gpu.nvidia.com"
	pools := map[string]*inventory.Pool{"a100.gpu.nvidia.com": {Name: "a100.gpu.nvidia.com", Driver: driver}, "missing": nil}
	nodes := &nodeLabels{labels: map[string]map[string]string{
		"rebooted":  {"nvidia.com/mig.config.state": "success", "nvidia.com/mig.config": "all-balanced"},
		"new":       {"nvidia.com/gpu.present": "true"},
		"cpu-only":  {"kubernetes.io/os": "linux"},
		"published": {"nvidia.com/gpu.present": "true"},
		"other":     {"nvidia.com/gpu.present": "true"},
	}}
	rec := record.NewFakeRecorder(16)
	clock := &fakeClock{now: time.Now()}
	p := &SizesPublisher{nodeReader: nodes, recorder: rec, now: clock.Now, resync: 10 * time.Minute}
	// A series of a driver no pool lists any more must not stay behind.
	nodesWithoutDevices.WithLabelValues("gone.example.com").Set(3)
	slices := []resourcev1.ResourceSlice{
		nodeSlice(driver, "rebooted"),
		nodeSlice(driver, "new"),
		nodeSlice(driver, "cpu-only"),
		nodeSlice(driver, "published"), nodeSlice(driver, "published", "gpu-0-mig-1g10gb-19-2"),
		nodeSlice("other.example.com", "other"),
		nodeSlice(driver, "gone"),
	}
	events := func() []string {
		var out []string
		for {
			select {
			case e := <-rec.Events:
				out = append(out, e)
			default:
				return out
			}
		}
	}

	p.flagUnpublishedNodes(t.Context(), slices, pools)
	if v := nodesWithoutDevicesValue(t, driver); v != 2 {
		t.Errorf("nodes without devices = %v, want 2 (rebooted, new)", v)
	}
	got := events()
	if len(got) != 2 || !strings.HasPrefix(got[0], "Warning NoDevicesPublished") ||
		!strings.Contains(got[1], "Restart the driver's kubelet plugin pod") ||
		!strings.Contains(got[1], "after a node reboot") || !strings.Contains(got[1], "MIG Manager") {
		t.Errorf("events = %q; want one Warning NoDevicesPublished for each of the two nodes, saying to restart the plugin", got)
	}
	for _, m := range gather(t)[metricNodesWithoutDevices].GetMetric() {
		for _, l := range m.GetLabel() {
			if l.GetValue() == "gone.example.com" {
				t.Errorf("a series of driver gone.example.com is still served: %v", m)
			}
		}
	}

	// Still empty, slices unchanged: counted, no second event, no node read
	// again (each verdict is kept until the node's slices change or the
	// resync interval passes).
	gets := nodes.gets
	p.flagUnpublishedNodes(t.Context(), slices, pools)
	if v := nodesWithoutDevicesValue(t, driver); v != 2 {
		t.Errorf("nodes without devices = %v, want 2", v)
	}
	if got := events(); len(got) != 0 {
		t.Errorf("events = %q; want none while the nodes stay so", got)
	}
	if nodes.gets != gets {
		t.Errorf("node reads = %d more, want none while the slices are unchanged", nodes.gets-gets)
	}
	clock.add(10 * time.Minute)
	p.flagUnpublishedNodes(t.Context(), slices, pools)
	if nodes.gets == gets {
		t.Error("no node read after the resync interval; want the verdicts read again")
	}

	// A transient failure to read a flagged node whose slices changed keeps
	// its verdict: still counted, no second event.
	slices[0].ResourceVersion = "2"
	nodes.down = true
	p.flagUnpublishedNodes(t.Context(), slices, pools)
	nodes.down = false
	if v := nodesWithoutDevicesValue(t, driver); v != 2 {
		t.Errorf("nodes without devices while a read fails = %v, want 2", v)
	}
	if got := events(); len(got) != 0 {
		t.Errorf("events = %q; want none after a failed read", got)
	}

	// The plugin restarted on both: nothing left.
	slices[0], slices[1] = nodeSlice(driver, "rebooted", "gpu-0"), nodeSlice(driver, "new", "gpu-0")
	p.flagUnpublishedNodes(t.Context(), slices, pools)
	if v := nodesWithoutDevicesValue(t, driver); v != 0 {
		t.Errorf("nodes without devices = %v, want 0", v)
	}

	// The node may not be read: never flagged.
	slices[0] = nodeSlice(driver, "rebooted")
	nodes.forbidden = true
	p.flagUnpublishedNodes(t.Context(), slices, pools)
	if v := nodesWithoutDevicesValue(t, driver); v != 0 {
		t.Errorf("nodes without devices with the node unreadable = %v, want 0", v)
	}
	if got := events(); len(got) != 0 {
		t.Errorf("events = %q; want none", got)
	}
}
