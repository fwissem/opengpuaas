package controller

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// The node labels by which the GPU Operator says a node holds GPUs: GPU
// feature discovery's, and MIG Manager's once it applied the node's layout
// (the classic route).
const (
	labelGPUPresent     = "nvidia.com/gpu.present"
	labelMIGConfigState = "nvidia.com/mig.config.state"
)

// eventNoDevicesPublished is the Warning event on a GPU node whose driver
// publishes no device.
const eventNoDevicesPublished = "NoDevicesPublished"

// flagUnpublishedNodes counts, by driver of the listed pools, the nodes
// whose ResourceSlices of that driver (spec.nodeName) publish no device
// while the GPU Operator labels the node as holding GPUs, into
// opengpuaas_nodes_without_devices, and writes a Warning event on each node
// when it turns so (decision 59). That is NVIDIA's kubelet plugin started
// before the GPU or its MIG layout was ready (after a reboot, MIG Manager
// cuts the layout after the plugin published), and it stays so until the
// plugin pod is restarted. A node with no slice of the driver at all (no
// plugin there) is not counted. Each such node is read once per publish, by
// name and uncached (get on nodes, decision 49); a node that cannot be read
// is not counted, and a refusal is warned about once.
func (p *SizesPublisher) flagUnpublishedNodes(ctx context.Context, sl []resourcev1.ResourceSlice, pools map[string]*inventory.Pool) {
	if p.nodeReader == nil {
		return
	}
	var drivers []string
	for _, pool := range pools {
		if pool != nil && !slices.Contains(drivers, pool.Driver) {
			drivers = append(drivers, pool.Driver)
		}
	}
	// published is, by driver and node, whether a slice there has a device.
	published := map[[2]string]bool{}
	for i := range sl {
		s := &sl[i].Spec
		if s.NodeName == nil || *s.NodeName == "" || !slices.Contains(drivers, s.Driver) {
			continue
		}
		k := [2]string{s.Driver, *s.NodeName}
		published[k] = published[k] || len(s.Devices) > 0
	}
	flagged := map[string]bool{}
	count := map[string]int{}
	for k, has := range published {
		if has {
			continue
		}
		driver, nodeName := k[0], k[1]
		node := &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}}
		if err := p.nodeReader.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
			switch {
			case apierrors.IsForbidden(err):
				if nodeForbiddenWarned.CompareAndSwap(false, true) {
					logf.FromContext(ctx).Info("warning: the controller may not get nodes, so GPU nodes whose driver publishes no device "+
						"and reservations whose node is gone are not flagged; grant get on nodes to its ClusterRole", "node", nodeName, "error", err.Error())
				}
			case !apierrors.IsNotFound(err):
				logf.FromContext(ctx).Error(err, "read a node whose driver publishes no device", "node", nodeName)
			}
			continue
		}
		if node.Labels[labelGPUPresent] != "true" && node.Labels[labelMIGConfigState] != "success" {
			continue
		}
		count[driver]++
		key := driver + "/" + nodeName
		flagged[key] = true
		if !p.unpublished[key] && p.recorder != nil {
			p.recorder.Event(node, corev1.EventTypeWarning, eventNoDevicesPublished, fmt.Sprintf(
				"the GPU Operator labels this node as holding GPUs, but the DRA driver %s publishes no device for it, so no reservation "+
					"can use its GPUs: its kubelet plugin started before the GPU or its MIG layout was ready. Restart the driver's "+
					"kubelet plugin pod on this node (known issues, \"Empty ResourceSlice\")", driver))
		}
	}
	p.unpublished = flagged
	for _, d := range drivers {
		nodesWithoutDevices.WithLabelValues(d).Set(float64(count[d]))
	}
}
