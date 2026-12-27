package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/operator"
)

// TestDevicePluginGPUNamesAgreeWithOperator: the controller flags the names
// the operator writes by default into gpu-extended-resource-protection.
func TestDevicePluginGPUNamesAgreeWithOperator(t *testing.T) {
	if !slices.Equal(devicePluginGPUNames, operator.DefaultDevicePluginResourceNames) {
		t.Errorf("devicePluginGPUNames = %v, operator.DefaultDevicePluginResourceNames = %v; want the same",
			devicePluginGPUNames, operator.DefaultDevicePluginResourceNames)
	}
}

// nodeAllocatable serves the nodes it holds, with their allocatable
// resources: NotFound for any other, Forbidden for every node when forbidden
// is set.
type nodeAllocatable struct {
	allocatable map[string]corev1.ResourceList
	forbidden   bool
	gets        int
}

func (r *nodeAllocatable) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	r.gets++
	gr := schema.GroupResource{Resource: "nodes"}
	if r.forbidden {
		return apierrors.NewForbidden(gr, key.Name, errors.New("no get on nodes"))
	}
	a, ok := r.allocatable[key.Name]
	if !ok {
		return apierrors.NewNotFound(gr, key.Name)
	}
	n, isNode := obj.(*corev1.Node)
	if !isNode {
		return errors.New("want a Node")
	}
	n.Name, n.Status.Allocatable = key.Name, a
	return nil
}

func (r *nodeAllocatable) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("no list on nodes")
}

func devicePluginNodesValue(t *testing.T, driver string) float64 {
	t.Helper()
	var m dto.Metric
	if err := poolNodesWithDevicePluginGPUs.WithLabelValues(driver).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetGauge().GetValue()
}

// TestFlagDevicePluginNodes (decision 69, S18 L8): a node of a pool's driver
// (a ResourceSlice of the driver names it) whose allocatable resources hold
// a device-plugin GPU name (nvidia.com/gpu, nvidia.com/gpu.shared,
// nvidia.com/mig-*) above zero is counted in
// opengpuaas_pool_nodes_with_device_plugin_gpus and gets one Warning event
// when it turns so: a pod of a namespace with no team could get a card of
// the pool outside any reservation. A zero count, another resource, a node
// of another driver only, a node gone or not readable are not flagged.
func TestFlagDevicePluginNodes(t *testing.T) {
	const driver = "gpu.nvidia.com"
	one := resource.MustParse("1")
	pools := map[string]*inventory.Pool{"a100.gpu.nvidia.com": {Name: "a100.gpu.nvidia.com", Driver: driver}, "missing": nil}
	nodes := &nodeAllocatable{allocatable: map[string]corev1.ResourceList{
		"plugin":  {"nvidia.com/gpu": one, corev1.ResourceCPU: one},
		"mig":     {"nvidia.com/mig-1g.10gb": resource.MustParse("2")},
		"shared":  {"nvidia.com/gpu.shared": resource.MustParse("4")},
		"zero":    {"nvidia.com/gpu": resource.MustParse("0")},
		"clean":   {corev1.ResourceCPU: one, "example.com/gpu": one},
		"other":   {"nvidia.com/gpu": one},
		"migless": {"nvidia.com/migrated": one},
	}}
	rec := record.NewFakeRecorder(16)
	clock := &fakeClock{now: time.Now()}
	p := &SizesPublisher{nodeReader: nodes, recorder: rec, now: clock.Now, resync: 10 * time.Minute}
	poolNodesWithDevicePluginGPUs.WithLabelValues("gone.example.com").Set(3)
	slices := []resourcev1.ResourceSlice{
		nodeSlice(driver, "plugin", "gpu-0"),
		nodeSlice(driver, "mig"),
		nodeSlice(driver, "shared", "gpu-0"), nodeSlice(driver, "shared", "gpu-1"),
		nodeSlice(driver, "zero", "gpu-0"),
		nodeSlice(driver, "clean", "gpu-0"),
		nodeSlice(driver, "migless", "gpu-0"),
		nodeSlice("other.example.com", "other", "gpu-0"),
		nodeSlice(driver, "gone", "gpu-0"),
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

	p.flagDevicePluginNodes(t.Context(), slices, pools)
	if v := devicePluginNodesValue(t, driver); v != 3 {
		t.Errorf("pool nodes with device-plugin GPUs = %v, want 3 (plugin, mig, shared)", v)
	}
	got := events()
	if len(got) != 3 {
		t.Fatalf("events = %q; want one for each of the three nodes", got)
	}
	for _, e := range got {
		if !strings.HasPrefix(e, "Warning DevicePluginGPUs") || !strings.Contains(e, "outside any reservation") {
			t.Errorf("event %q; want a Warning DevicePluginGPUs saying a card can be taken outside any reservation", e)
		}
	}
	if !strings.Contains(strings.Join(got, "\n"), "nvidia.com/mig-1g.10gb") {
		t.Errorf("events = %q; want the resource name in the message", got)
	}
	for _, m := range gather(t)[metricPoolNodesWithDevicePluginGPUs].GetMetric() {
		for _, l := range m.GetLabel() {
			if l.GetValue() == "gone.example.com" {
				t.Errorf("a series of driver gone.example.com is still served: %v", m)
			}
		}
	}

	// Unchanged slices: counted, no second event, no node read again until
	// the resync interval (the device plugin may be switched on with no
	// change of the slices).
	gets := nodes.gets
	p.flagDevicePluginNodes(t.Context(), slices, pools)
	if v := devicePluginNodesValue(t, driver); v != 3 {
		t.Errorf("pool nodes with device-plugin GPUs = %v, want 3", v)
	}
	if got := events(); len(got) != 0 {
		t.Errorf("events = %q; want none while the nodes stay so", got)
	}
	if nodes.gets != gets {
		t.Errorf("node reads = %d more, want none while the slices are unchanged", nodes.gets-gets)
	}
	nodes.allocatable["clean"]["nvidia.com/gpu"] = one
	clock.add(10 * time.Minute)
	p.flagDevicePluginNodes(t.Context(), slices, pools)
	if v := devicePluginNodesValue(t, driver); v != 4 {
		t.Errorf("pool nodes with device-plugin GPUs after the resync = %v, want 4 (the plugin switched on on clean)", v)
	}
	if got := events(); len(got) != 1 || !strings.Contains(got[0], "nvidia.com/gpu") {
		t.Errorf("events = %q; want one for clean", got)
	}

	// The plugin switched off on every node, the slices republished.
	for name := range nodes.allocatable {
		nodes.allocatable[name] = corev1.ResourceList{corev1.ResourceCPU: one}
	}
	for i := range slices {
		slices[i].ResourceVersion = "2"
	}
	p.flagDevicePluginNodes(t.Context(), slices, pools)
	if v := devicePluginNodesValue(t, driver); v != 0 {
		t.Errorf("pool nodes with device-plugin GPUs = %v, want 0", v)
	}

	// The nodes may not be read: never flagged.
	nodes.allocatable["plugin"] = corev1.ResourceList{"nvidia.com/gpu": one}
	nodes.forbidden = true
	for i := range slices {
		slices[i].ResourceVersion = "3"
	}
	p.flagDevicePluginNodes(t.Context(), slices, pools)
	if v := devicePluginNodesValue(t, driver); v != 0 {
		t.Errorf("pool nodes with device-plugin GPUs with the nodes unreadable = %v, want 0", v)
	}
	if got := events(); len(got) != 0 {
		t.Errorf("events = %q; want none", got)
	}
}
