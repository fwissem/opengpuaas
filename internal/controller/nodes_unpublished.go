package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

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
// plugin there) is not counted. Such a node is read by name, uncached (get
// on nodes, decision 49), and its verdict kept until its slices of the
// driver change or the resync interval passes. A node that cannot be read is
// not counted (a refusal is warned about once), except that a transient
// failure keeps the verdict last read.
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
	// published is, by driver/node, whether a slice there has a device;
	// signature tells when that node's slices of the driver change.
	published := map[string]bool{}
	signature := map[string]string{}
	for i := range sl {
		s := &sl[i].Spec
		if s.NodeName == nil || *s.NodeName == "" || !slices.Contains(drivers, s.Driver) {
			continue
		}
		k := s.Driver + "/" + *s.NodeName
		published[k] = published[k] || len(s.Devices) > 0
		signature[k] += fmt.Sprintf("%s@%s#%d;", sl[i].Name, sl[i].ResourceVersion, len(s.Devices))
	}
	now := p.now()
	checks := map[string]nodeCheck{}
	count := map[string]int{}
	for key, has := range published {
		if has {
			continue
		}
		driver, nodeName, _ := strings.Cut(key, "/")
		c, cached := p.nodeChecks[key]
		if !cached || c.signature != signature[key] || (p.resync > 0 && now.Sub(c.at) >= p.resync) {
			read, ok := p.readGPUNode(ctx, nodeName)
			switch {
			case ok:
				c = nodeCheck{signature: signature[key], at: now, gpuNode: read}
			case !cached:
				continue
			}
		}
		checks[key] = c
		if c.gpuNode == nil {
			continue
		}
		count[driver]++
		if !p.nodeChecks[key].flagged() && p.recorder != nil {
			p.recorder.Event(c.gpuNode, corev1.EventTypeWarning, eventNoDevicesPublished, fmt.Sprintf(
				"the GPU Operator labels this node as holding GPUs, but the DRA driver %s publishes no device for it, so no reservation "+
					"can use its GPUs: its kubelet plugin started before the GPU or its MIG layout was ready (after a node reboot, before MIG Manager "+
					"restored the layout). Restart the driver's kubelet plugin pod on this node (known issues, \"Empty ResourceSlice\")", driver))
		}
	}
	p.nodeChecks = checks
	// A driver no listed pool uses any more keeps no series.
	nodesWithoutDevices.Reset()
	for _, d := range drivers {
		nodesWithoutDevices.WithLabelValues(d).Set(float64(count[d]))
	}
}

// nodeCheck is the verdict on a node whose slices of a driver publish no
// device: the node's metadata when the GPU Operator labels it as holding
// GPUs (nil otherwise), read at at for the slices of signature.
type nodeCheck struct {
	signature string
	at        time.Time
	gpuNode   *metav1.PartialObjectMetadata
}

// flagged reports whether the node was counted.
func (c nodeCheck) flagged() bool { return c.gpuNode != nil }

// readGPUNode reads a node's metadata: the node when the GPU Operator labels
// it as holding GPUs, nil when not or when it is gone; ok false when it
// could not be read (a refusal is warned about once, another error logged).
func (p *SizesPublisher) readGPUNode(ctx context.Context, name string) (*metav1.PartialObjectMetadata, bool) {
	node := &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}}
	err := p.nodeReader.Get(ctx, client.ObjectKey{Name: name}, node)
	switch {
	case apierrors.IsNotFound(err):
		return nil, true
	case apierrors.IsForbidden(err):
		if nodeForbiddenWarned.CompareAndSwap(false, true) {
			logf.FromContext(ctx).Info("warning: the controller may not get nodes, so GPU nodes whose driver publishes no device "+
				"and reservations whose node is gone are not flagged; grant get on nodes to its ClusterRole", "node", name, "error", err.Error())
		}
		return nil, true
	case err != nil:
		logf.FromContext(ctx).Error(err, "read a node whose driver publishes no device; its last verdict stands", "node", name)
		return nil, false
	case node.Labels[labelGPUPresent] != "true" && node.Labels[labelMIGConfigState] != "success":
		return nil, true
	}
	return node, true
}
