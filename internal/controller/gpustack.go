package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// The events of the GPU stack switch on a Node (decision 90).
const (
	eventGPUStackSwitch = "GPUStackSwitch"
	eventGPUStackStuck  = "GPUStackStuck"
)

// gpuStackBounds is how long each wait of the switch may last before the
// node's entry and a Warning event say it is stuck; the step still goes on
// once its condition holds. MIG allows for the reboot a cloud VM needs.
var gpuStackBounds = map[v1alpha1.GPUStackStep]time.Duration{
	v1alpha1.GPUStackDRAPluginOff:    10 * time.Minute,
	v1alpha1.GPUStackMIGOff:          30 * time.Minute,
	v1alpha1.GPUStackDevicePluginOn:  10 * time.Minute,
	v1alpha1.GPUStackDevicePluginOff: 10 * time.Minute,
	v1alpha1.GPUStackMIGRestore:      30 * time.Minute,
	v1alpha1.GPUStackDRAPluginOn:     15 * time.Minute,
}

// gpuStackHints say what to check when a wait passes its bound.
var gpuStackHints = map[v1alpha1.GPUStackStep]string{
	v1alpha1.GPUStackDRAPluginOff: "a slice of a pool's driver still names the node: check that the DRA driver's kubelet plugin " +
		"DaemonSet has the node affinity opengpuaas.io/gpu-stack NotIn [whole] (docs/install.md)",
	v1alpha1.GPUStackMIGOff: "nvidia.com/mig.config.state is not success: check MIG Manager on the node",
	v1alpha1.GPUStackDevicePluginOn: "the node advertises no nvidia.com/gpu: check that the ClusterPolicy runs the device plugin " +
		"where nvidia.com/gpu.deploy.device-plugin=true",
	v1alpha1.GPUStackDevicePluginOff: "the node still advertises nvidia.com/gpu or nvidia.com/mig-*: check the device plugin pod on the node",
	v1alpha1.GPUStackMIGRestore:      "nvidia.com/mig.config.state is not success: check MIG Manager on the node",
	v1alpha1.GPUStackDRAPluginOn: "no slice of a pool's driver names the node again: restart the DRA driver's kubelet plugin pod " +
		"of the node (docs/known-issues.md, Empty ResourceSlice on a new node)",
}

// gpuStackPoll is how soon a publication runs again while a switch waits:
// nothing watches the GPU Operator's labels or the node's resources. A
// variable for the envtest suite, which shortens it before the manager starts.
var gpuStackPoll = 15 * time.Second

// migSettle is how long after its own write of nvidia.com/mig.config the
// switch takes an unchanged nvidia.com/mig.config.state=success as MIG
// Manager's answer, when it never saw the state leave success. A variable
// for the envtest suite.
var migSettle = 2 * time.Minute

// stackWait is a node's wait: its step, since when, and the problem last
// sent as an event (one event per problem).
type stackWait struct {
	step     v1alpha1.GPUStackStep
	since    time.Time
	reported string
}

// stackState is a node's switch as published in status.unmanagedNodes.
type stackState struct {
	step    v1alpha1.GPUStackStep
	message string
	// back: the node is back to managed; its entry stays Returning while
	// the switch back is not done.
	back bool
}

// switchGPUStacks runs one step of the GPU stack switch (F13 part 3,
// decision 90) on each node of entries (this pass's status.unmanagedNodes
// by pool) and of stored (the published ones), when the setting
// switchGPUStack is on: a node every pool publishes Unmanaged goes to whole
// cards, a node back to managed with no pod using nvidia.com/gpu goes back,
// if the switch marked it. Nothing is done when the labels, the
// reservations or a node are unknown (E13), and a node that is gone is
// dropped (E14). Each write is a merge patch of the Node's labels and
// annotations only, checked by pools.GPUStackOut and GPUStackBack; the
// policy gpu-stack-node-writes fences them. It returns the state of each
// node it handled.
func (p *SizesPublisher) switchGPUStacks(ctx context.Context, entries, stored map[string][]v1alpha1.UnmanagedNodeStatus,
	invs map[string]*inventory.Pool, gpuPods func(string) ([]string, error)) map[string]stackState {
	on := p.gpuStackOn != nil && p.gpuStackOn()
	if !on || p.unmanaged == nil || !p.reservationsKnown || p.nodeReader == nil || p.writer == nil {
		p.stackWaits = nil
		return nil
	}
	phases := map[string][]v1alpha1.UnmanagedNodePhase{}
	for _, list := range entries {
		for _, e := range list {
			phases[e.Node] = append(phases[e.Node], e.Phase)
		}
	}
	candidates := map[string]bool{}
	for _, list := range stored {
		for _, e := range list {
			candidates[e.Node] = true
		}
	}
	for node := range phases {
		candidates[node] = true
	}
	for _, node := range p.markedNodes(ctx) {
		candidates[node] = true
	}
	drivers := poolDrivers(invs)
	var claims []resourcev1.ResourceClaim
	claimsRead := false
	out := map[string]stackState{}
	waits := map[string]stackWait{}
	for _, node := range slices.Sorted(maps.Keys(candidates)) {
		var back bool
		switch {
		case p.unmanaged[node]:
			// Every pool must agree the node is free (C2 of the part 2 review).
			ph := phases[node]
			if len(ph) == 0 || slices.ContainsFunc(ph, func(x v1alpha1.UnmanagedNodePhase) bool { return x != v1alpha1.NodePhaseUnmanaged }) {
				continue
			}
		default:
			pods, err := gpuPods(node)
			if err != nil || len(pods) > 0 {
				continue
			}
			back = true
		}
		obj := &corev1.Node{}
		if err := p.nodeReader.Get(ctx, client.ObjectKey{Name: node}, obj); err != nil {
			if !apierrors.IsNotFound(err) {
				logf.FromContext(ctx).Error(err, "read a node for the GPU stack switch; it waits for the next publication", "node", node)
			}
			continue
		}
		n := pools.GPUStackNode{Labels: obj.Labels, Annotations: obj.Annotations,
			DevicePluginGPUs: len(devicePluginGPUs(obj.Status.Allocatable)) > 0,
			Slices:           nodeHasSlices(p.passSlices, drivers, node)}
		if n.Labels == nil {
			n.Labels = map[string]string{}
		}
		if n.Annotations == nil {
			n.Annotations = map[string]string{}
		}
		// A success is MIG Manager's answer once it was seen leaving success
		// after the controller's write, or once migSettle has passed (a short
		// pending between two publications is missed). shortcut: after a
		// restart a success is taken at once; the window is one publication
		// after a write of the label.
		written, ok := p.migWritten[node]
		if ok && (n.Labels[v1alpha1.LabelMIGConfigState] != v1alpha1.MIGConfigStateSuccess || p.now().Sub(written) >= migSettle) {
			delete(p.migWritten, node)
			ok = false
		}
		n.StaleMIGState = ok
		var m pools.GPUStackMove
		if back {
			if !pools.Marked(n) {
				continue
			}
			m = pools.GPUStackBack(n)
		} else {
			// Every claim, read live and only before a write: the cache
			// holds the controller's own claims only, trimmed.
			if m = pools.GPUStackOut(n); m.Writes() {
				if !claimsRead {
					var list resourcev1.ResourceClaimList
					if err := p.nodeReader.List(ctx, &list); err != nil {
						logf.FromContext(ctx).Error(err, "list the claims for the GPU stack switch; no node is switched this time")
						continue
					}
					claimsRead, claims = true, list.Items
				}
				n.Claims = claimsOnNode(claims, p.passSlices, drivers, node)
				m = pools.GPUStackOut(n)
			}
		}
		problem := m.Problem
		if m.Writes() {
			if err := p.patchNodeStack(ctx, node, m); err != nil {
				problem = "the controller could not write the node: " + err.Error()
			} else {
				if _, ok := m.Labels[v1alpha1.LabelMIGConfig]; ok {
					if p.migWritten == nil {
						p.migWritten = map[string]time.Time{}
					}
					p.migWritten[node] = p.now()
				}
				if p.recorder != nil {
					p.recorder.Event(obj, corev1.EventTypeNormal, eventGPUStackSwitch, stackWriteMessage(m, back))
				}
			}
		}
		w := p.stackWaits[node]
		if w.step != m.Step {
			w = stackWait{step: m.Step, since: p.now()}
		}
		if m.Wait && problem == "" && p.now().Sub(w.since) > gpuStackBounds[m.Step] {
			problem = fmt.Sprintf("step %s has waited more than %s: %s", m.Step, gpuStackBounds[m.Step], gpuStackHints[m.Step])
		}
		if problem != "" && problem != w.reported && p.recorder != nil {
			p.recorder.Event(obj, corev1.EventTypeWarning, eventGPUStackStuck, problem)
		}
		w.reported = problem
		if m.Step != "" && m.Step != v1alpha1.GPUStackWholeCards {
			waits[node] = w
		}
		if m.Step != "" {
			out[node] = stackState{step: m.Step, message: truncate(problem, 1024), back: back}
		}
	}
	p.stackWaits = waits
	if len(waits) > 0 && p.armGrace != nil {
		if p.stopStackPoll != nil {
			p.stopStackPoll()
		}
		p.stopStackPoll = p.armGrace(gpuStackPoll, p.Notify)
	}
	return out
}

// markedNodes lists the nodes that carry the label opengpuaas.io/gpu-stack,
// metadata only: a node half way back is found even when no GPUPool
// remembers it. A failed list is logged; the published entries still
// name such nodes.
func (p *SizesPublisher) markedNodes(ctx context.Context) []string {
	var list metav1.PartialObjectMetadataList
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("NodeList"))
	if err := p.nodeReader.List(ctx, &list, client.HasLabels{v1alpha1.LabelGPUStack}); err != nil {
		logf.FromContext(ctx).Error(err, "list the nodes the GPU stack switch has marked")
		return nil
	}
	out := make([]string, 0, len(list.Items))
	for _, m := range list.Items {
		out = append(out, m.Name)
	}
	return out
}

// patchNodeStack writes the move's labels and annotations with a merge
// patch (null removes a key): no other field, no read-modify-write.
func (p *SizesPublisher) patchNodeStack(ctx context.Context, node string, m pools.GPUStackMove) error {
	meta := map[string]any{}
	if len(m.Labels) > 0 {
		meta["labels"] = m.Labels
	}
	if len(m.Annotations) > 0 {
		meta["annotations"] = m.Annotations
	}
	body, err := json.Marshal(map[string]any{"metadata": meta})
	if err != nil {
		return err
	}
	return p.writer.Patch(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}, client.RawPatch(types.MergePatchType, body))
}

// stackWriteMessage is the Normal event of a write, in plain words.
func stackWriteMessage(m pools.GPUStackMove, back bool) string {
	var keys []string
	for _, w := range []map[string]*string{m.Labels, m.Annotations} {
		for _, k := range slices.Sorted(maps.Keys(w)) {
			if w[k] == nil {
				keys = append(keys, k+" removed")
			} else {
				keys = append(keys, k+"="+*w[k])
			}
		}
	}
	way := "to whole cards (outside OpenGPUaaS)"
	if back {
		way = "back to OpenGPUaaS"
	}
	return fmt.Sprintf("GPU stack switch %s, step %s: %s", way, m.Step, strings.Join(keys, ", "))
}

// poolDrivers are the DRA drivers of the pools with an inventory.
func poolDrivers(invs map[string]*inventory.Pool) []string {
	var out []string
	for _, pool := range invs {
		if pool != nil && !slices.Contains(out, pool.Driver) {
			out = append(out, pool.Driver)
		}
	}
	return out
}

// nodeHasSlices tells whether a slice of one of the drivers names the node.
func nodeHasSlices(sl []resourcev1.ResourceSlice, drivers []string, node string) bool {
	return slices.ContainsFunc(sl, func(s resourcev1.ResourceSlice) bool {
		return s.Spec.NodeName != nil && *s.Spec.NodeName == node && slices.Contains(drivers, s.Spec.Driver)
	})
}

// claimsOnNode tells whether a claim holds a device of a pool's driver on
// the node: a result of that driver whose pool a slice of the node publishes,
// or whose allocation's node selector names the node (as the scheduler
// writes it for a node-local pool; it stays once the slices are gone). Any
// such claim counts, whatever its reservation says (the part 2 review's C1:
// E10, E17); another driver's claims do not.
func claimsOnNode(claims []resourcev1.ResourceClaim, sl []resourcev1.ResourceSlice, drivers []string, node string) bool {
	nodePools := map[string]bool{}
	for _, s := range sl {
		if s.Spec.NodeName != nil && *s.Spec.NodeName == node && slices.Contains(drivers, s.Spec.Driver) {
			nodePools[s.Spec.Driver+"/"+s.Spec.Pool.Name] = true
		}
	}
	for i := range claims {
		a := claims[i].Status.Allocation
		if a == nil {
			continue
		}
		onNode := a.NodeSelector != nil && slices.ContainsFunc(a.NodeSelector.NodeSelectorTerms, func(term corev1.NodeSelectorTerm) bool {
			return slices.ContainsFunc(term.MatchFields, func(f corev1.NodeSelectorRequirement) bool {
				return f.Key == "metadata.name" && slices.Contains(f.Values, node)
			})
		})
		for _, r := range a.Devices.Results {
			if slices.Contains(drivers, r.Driver) && (onNode || nodePools[r.Driver+"/"+r.Pool]) {
				return true
			}
		}
	}
	return false
}

// withGPUStack puts the switch's state into a pool's entries; a node on its
// way back that the pool published before and that left the computed list
// stays Returning while the switch back is not done.
func withGPUStack(list, stored []v1alpha1.UnmanagedNodeStatus, states map[string]stackState) []v1alpha1.UnmanagedNodeStatus {
	if states == nil {
		return list
	}
	out := slices.Clone(list)
	have := map[string]bool{}
	for i := range out {
		have[out[i].Node] = true
		if s, ok := states[out[i].Node]; ok {
			out[i].GPUStack, out[i].GPUStackMessage = s.step, s.message
		}
	}
	for _, e := range stored {
		if s, ok := states[e.Node]; ok && s.back && !have[e.Node] {
			out = append(out, v1alpha1.UnmanagedNodeStatus{Node: e.Node, Phase: v1alpha1.NodePhaseReturning,
				GPUStack: s.step, GPUStackMessage: s.message})
		}
	}
	slices.SortFunc(out, func(a, b v1alpha1.UnmanagedNodeStatus) int { return strings.Compare(a.Node, b.Node) })
	return out
}
