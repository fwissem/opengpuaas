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
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// devicePluginGPUNames are the GPU Operator device plugin's resource names, as
// the default devicePluginResourceNames of gpu-extended-resource-protection
// (operator.DefaultDevicePluginResourceNames; a test pins them together): a
// name ending in * is a prefix.
var devicePluginGPUNames = []string{"nvidia.com/gpu", "nvidia.com/gpu.shared", "nvidia.com/mig-*"}

// eventDevicePluginGPUs is the Warning event on a pool node that advertises
// device-plugin GPUs.
const eventDevicePluginGPUs = "DevicePluginGPUs"

// devicePluginGPUs returns the device-plugin GPU names of allocatable with a
// count above zero, sorted.
func devicePluginGPUs(allocatable corev1.ResourceList) []string {
	var out []string
	for name, q := range allocatable {
		n := string(name)
		listed := slices.ContainsFunc(devicePluginGPUNames, func(p string) bool {
			prefix, isPrefix := strings.CutSuffix(p, "*")
			return n == p || (isPrefix && strings.HasPrefix(n, prefix))
		})
		if listed && q.Sign() > 0 {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// flagDevicePluginNodes counts, by driver of the listed pools, the nodes
// named by a ResourceSlice of that driver (spec.nodeName) whose allocatable
// resources hold a device-plugin GPU, into
// opengpuaas_pool_nodes_with_device_plugin_gpus, and writes a Warning event
// on each node when it turns so (decision 69, S18 L8). There the device
// plugin hands cards of the pool to any pod that asks for those names, and
// gpu-extended-resource-protection refuses them only in namespaces with a
// team, so a pod of a namespace with no team gets a card outside any
// reservation, which the driver may also allocate to one. A policy cannot
// see the node a pod lands on, and the GPU Operator's own pods request the
// names on other nodes, so this is signalled, not refused; preflight check
// 23 makes the same check at install time. Each node is read by name,
// uncached (get on nodes, decision 49), and its verdict kept until its slices
// of the driver change or the resync interval passes (the plugin can be
// switched on with no change of the slices); a node that cannot be read is
// not counted, except that a transient failure keeps the verdict last read.
func (p *SizesPublisher) flagDevicePluginNodes(ctx context.Context, sl []resourcev1.ResourceSlice, pools map[string]*inventory.Pool) {
	if p.nodeReader == nil {
		return
	}
	var drivers []string
	for _, pool := range pools {
		if pool != nil && !slices.Contains(drivers, pool.Driver) {
			drivers = append(drivers, pool.Driver)
		}
	}
	signature := map[string]string{}
	for i := range sl {
		s := &sl[i].Spec
		if s.NodeName == nil || *s.NodeName == "" || !slices.Contains(drivers, s.Driver) {
			continue
		}
		k := s.Driver + "/" + *s.NodeName
		signature[k] += sl[i].Name + "@" + sl[i].ResourceVersion + ";"
	}
	now := p.now()
	checks := map[string]pluginCheck{}
	count := map[string]int{}
	for key, sig := range signature {
		driver, nodeName, _ := strings.Cut(key, "/")
		c, cached := p.pluginChecks[key]
		if !cached || c.signature != sig || (p.resync > 0 && now.Sub(c.at) >= p.resync) {
			node, names, ok := p.readPluginNode(ctx, nodeName)
			switch {
			case ok:
				c = pluginCheck{signature: sig, at: now, node: node, names: names}
			case !cached:
				continue
			}
		}
		checks[key] = c
		if len(c.names) == 0 {
			continue
		}
		count[driver]++
		if len(p.pluginChecks[key].names) == 0 && p.recorder != nil {
			p.recorder.Event(c.node, corev1.EventTypeWarning, eventDevicePluginGPUs, fmt.Sprintf(
				"this node holds cards of the DRA driver %s's pools, and it also advertises %s through a device plugin: a pod of a "+
					"namespace with no team can take a card there outside any reservation (and the DRA driver may hand the same card "+
					"to a reservation). Switch the device plugin off on this node (preflight check 23)", driver, strings.Join(c.names, ", ")))
		}
	}
	p.pluginChecks = checks
	// A driver no listed pool uses any more keeps no series.
	poolNodesWithDevicePluginGPUs.Reset()
	for _, d := range drivers {
		poolNodesWithDevicePluginGPUs.WithLabelValues(d).Set(float64(count[d]))
	}
}

// pluginCheck is the verdict on a node of a pool's driver: the device-plugin
// GPU names it advertises (none: not flagged), read at at for the slices of
// signature.
type pluginCheck struct {
	signature string
	at        time.Time
	node      *corev1.Node
	names     []string
}

// readPluginNode reads a node and its device-plugin GPU names: none when it
// advertises none, is gone or may not be read (a refusal is warned about
// once); ok false when it could not be read for another reason (logged).
// Only the identity the event needs is kept.
func (p *SizesPublisher) readPluginNode(ctx context.Context, name string) (*corev1.Node, []string, bool) {
	node := &corev1.Node{}
	err := p.nodeReader.Get(ctx, client.ObjectKey{Name: name}, node)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil, true
	case apierrors.IsForbidden(err):
		if nodeForbiddenWarned.CompareAndSwap(false, true) {
			logf.FromContext(ctx).Info("warning: the controller may not get nodes, so GPU nodes whose driver publishes no device, "+
				"pool nodes that advertise device-plugin GPUs and reservations whose node is gone are not flagged; grant get on nodes "+
				"to its ClusterRole", "node", name, "error", err.Error())
		}
		return nil, nil, true
	case err != nil:
		logf.FromContext(ctx).Error(err, "read a node of a pool's driver; its last verdict stands", "node", name)
		return nil, nil, false
	}
	names := devicePluginGPUs(node.Status.Allocatable)
	if len(names) == 0 {
		return nil, nil, true
	}
	ref := &corev1.Node{}
	ref.Name, ref.UID = node.Name, node.UID
	return ref, names, true
}
