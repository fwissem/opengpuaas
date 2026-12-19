package controller

import (
	"cmp"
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
// switch waits for MIG Manager to take the state off success before the
// node's entry and a Warning event say MIG Manager has not answered. An
// unchanged success is never taken as the answer (code review H1 of part 3):
// the switch goes on once the state was seen leaving success.
var migSettle = 2 * time.Minute

// gpuStackOffMessage is the entry of a node the switch had touched while the
// setting is off (owner decision, section 13: paused by configuration).
const gpuStackOffMessage = "the GPU stack switch is off (the setting switchGPUStack): the node stays as it is and " +
	"nothing is written until it is turned on again"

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
// cards, a node back to managed with no pod using a device-plugin GPU goes
// back, if the switch marked it. A marked node it does not write (the setting
// off, pods still using a device-plugin GPU, a pool that does not list it
// Unmanaged) keeps its step, read only, with what it waits for and the
// step's problem if any (owner decision, section 13). When the labels, the reservations, a node, its
// pods, the claims or a pool's inventory are unknown, the published step is
// kept and nothing is written (E13); a node that is gone is dropped (E14).
// Each write is a merge patch of the Node's labels and annotations only,
// checked by pools.GPUStackOut and GPUStackBack; the policy
// gpu-stack-node-writes fences them. It returns the state of each node it
// handled.
func (p *SizesPublisher) switchGPUStacks(ctx context.Context, entries, stored map[string][]v1alpha1.UnmanagedNodeStatus,
	invs map[string]*inventory.Pool, gpuPods func(string) ([]string, error)) map[string]stackState {
	if p.nodeReader == nil || p.writer == nil {
		p.stackWaits = nil
		return nil
	}
	kept := keptStacks(stored, p.unmanaged)
	on := p.gpuStackOn != nil && p.gpuStackOn()
	if p.unmanaged == nil || !p.reservationsKnown {
		p.recheckStacks(on && anyBack(kept))
		return kept
	}
	phases := map[string][]v1alpha1.UnmanagedNodePhase{}
	noInventory := map[string]bool{}
	for pool, list := range entries {
		for _, e := range list {
			phases[e.Node] = append(phases[e.Node], e.Phase)
			noInventory[e.Node] = noInventory[e.Node] || invs[pool] == nil
		}
	}
	// Off, only the nodes with a published step: nothing else is read.
	candidates := map[string]bool{}
	for node := range kept {
		candidates[node] = true
	}
	if on {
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
	}
	drivers := poolDrivers(invs)
	var claims []resourcev1.ResourceClaim
	claimsRead := false
	out := map[string]stackState{}
	keep := func(node string) {
		if s, ok := kept[node]; ok {
			out[node] = s
		}
	}
	waits := map[string]stackWait{}
	for _, node := range slices.Sorted(maps.Keys(candidates)) {
		// hold: why the switch only shows the node's step this pass.
		var hold string
		if !on {
			hold = gpuStackOffMessage
		}
		back := !p.unmanaged[node]
		if back {
			pods, err := gpuPods(node)
			if err != nil {
				keep(node)
				continue
			}
			if len(pods) > 0 && hold == "" {
				hold = fmt.Sprintf("the switch back waits until no pod on the node uses a device-plugin GPU "+
					"(nvidia.com/gpu, nvidia.com/gpu.shared or nvidia.com/mig-*; %d now)", len(pods))
			}
		} else {
			if noInventory[node] {
				// A pool's slices and claims are unknown (code review L1).
				keep(node)
				continue
			}
			// Every pool must agree the node is free (C2 of the part 2 review).
			ph := phases[node]
			notFree := len(ph) == 0 || slices.ContainsFunc(ph, func(x v1alpha1.UnmanagedNodePhase) bool { return x != v1alpha1.NodePhaseUnmanaged })
			if hold == "" && notFree {
				hold = "the switch waits until every pool lists the node Unmanaged (no reservation or claim left on it)"
			}
		}
		obj := &corev1.Node{}
		if err := p.nodeReader.Get(ctx, client.ObjectKey{Name: node}, obj); err != nil {
			if !apierrors.IsNotFound(err) {
				logf.FromContext(ctx).Error(err, "read a node for the GPU stack switch; it waits for the next publication", "node", node)
				keep(node)
			}
			continue
		}
		gpus := devicePluginGPUs(obj.Status.Allocatable)
		n := pools.GPUStackNode{Labels: obj.Labels, Annotations: obj.Annotations,
			DevicePluginGPUs: len(gpus) > 0,
			MIGDevices:       slices.ContainsFunc(gpus, func(g string) bool { return strings.HasPrefix(g, "nvidia.com/mig-") }),
			Slices:           nodeHasSlices(p.passSlices, drivers, node),
			Published:        nodePublished(p.passSlices, drivers, node, p.opts)}
		if n.Labels == nil {
			n.Labels = map[string]string{}
		}
		if n.Annotations == nil {
			n.Annotations = map[string]string{}
		}
		// A success is MIG Manager's answer once it was seen leaving success
		// after the controller's write; past migSettle the entry says MIG
		// Manager has not answered. shortcut: after a restart a success is
		// taken at once (the write is remembered in memory only, owner
		// decision section 10: no persistent state); on the way out the
		// device plugin's MIG devices still hold WholeCards.
		written, awaited := p.migWritten[node]
		if awaited && n.Labels[v1alpha1.LabelMIGConfigState] != v1alpha1.MIGConfigStateSuccess {
			delete(p.migWritten, node)
			awaited = false
		}
		n.StaleMIGState = awaited
		if (back || hold != "") && !pools.Marked(n) {
			// A node the switch never touched shows no step.
			continue
		}
		var m pools.GPUStackMove
		switch {
		case back:
			m = pools.GPUStackBack(n)
		case hold != "":
			m = pools.GPUStackOut(n)
		default:
			// Every claim, read live and only before a write: the cache
			// holds the controller's own claims only, trimmed.
			if m = pools.GPUStackOut(n); m.Writes() {
				if !claimsRead {
					var list resourcev1.ResourceClaimList
					if err := p.nodeReader.List(ctx, &list); err != nil {
						logf.FromContext(ctx).Error(err, "list the claims for the GPU stack switch; no node is switched this time")
						keep(node)
						continue
					}
					claimsRead, claims = true, list.Items
				}
				n.Claims = claimsOnNode(claims, p.passSlices, drivers, node)
				m = pools.GPUStackOut(n)
			}
		}
		// MIG Manager still applying an earlier value, or not yet answering
		// the controller's last write: its next success would answer that one,
		// not a write made now (owner decision W22-F13-INTEGRATION-01, section
		// 10). The write waits until it settles; for the controller's own
		// write at most migSettle, as a pending shorter than a publication is
		// never seen (MIG Manager then already applied it, or applies the
		// latest value once back).
		var note string
		if _, mig := m.Labels[v1alpha1.LabelMIGConfig]; mig &&
			(migBusy(n.Labels[v1alpha1.LabelMIGConfigState]) || awaited && p.now().Sub(written) < migSettle) {
			m = pools.GPUStackMove{Step: m.Step, Wait: true}
			note = "the switch waits until MIG Manager has finished with the previous nvidia.com/mig.config before it writes the next one"
		}
		if hold != "" {
			// Read only: no write, no event, no bound; a problem stays
			// visible beside the hold (code review L-2 of the F13 fixes).
			if m.Step != "" {
				msg := hold
				if m.Problem != "" {
					msg += "; " + m.Problem
				}
				out[node] = stackState{step: m.Step, message: msg, back: back}
			}
			continue
		}
		problem := m.Problem
		migWait := m.Step == v1alpha1.GPUStackMIGOff || m.Step == v1alpha1.GPUStackMIGRestore
		if awaited && m.Wait && migWait && problem == "" && p.now().Sub(written) >= migSettle {
			problem = fmt.Sprintf("MIG Manager has not answered nvidia.com/mig.config=%s within %s of the controller's write "+
				"(nvidia.com/mig.config.state stayed success): the switch waits; check the MIG Manager pod of this node and its log "+
				"(restarting it applies the layout again)", n.Labels[v1alpha1.LabelMIGConfig], migSettle)
		}
		if m.Writes() {
			if err := p.patchNodeStack(ctx, obj, m); err != nil {
				problem = "the controller could not write the node: " + err.Error()
			} else {
				p.noteMIGWrite(node, obj.Labels, m)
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
			// A note is no problem: no event (code review RH, L4).
			out[node] = stackState{step: m.Step, message: truncate(cmp.Or(problem, note), 1024), back: back}
		}
	}
	p.stackWaits = waits
	p.recheckStacks(len(waits) > 0 || (on && anyBack(out)))
	return out
}

// recheckStacks arms the next pass of the switch in gpuStackPoll when poll:
// while a node waits for a step, and while a node going back is held (pods
// using a device-plugin GPU) or kept (something unknown) with a published
// step, as nothing else publishes when its pods end (pods are not watched).
func (p *SizesPublisher) recheckStacks(poll bool) {
	if !poll || p.armGrace == nil {
		return
	}
	if p.stopStackPoll != nil {
		p.stopStackPoll()
	}
	p.stopStackPoll = p.armGrace(gpuStackPoll, p.Notify)
}

// anyBack tells whether a node of states is going back to managed.
func anyBack(states map[string]stackState) bool {
	for _, s := range states {
		if s.back {
			return true
		}
	}
	return false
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

// noteMIGWrite remembers a write of nvidia.com/mig.config that changed its
// value (labels: the node's before the write), so that the switch waits
// until MIG Manager takes the state off success. A write of the same value
// or a removal waits for nothing: MIG Manager answers neither (code review
// H1(a) of part 3).
func (p *SizesPublisher) noteMIGWrite(node string, labels map[string]string, m pools.GPUStackMove) {
	v, wrote := m.Labels[v1alpha1.LabelMIGConfig]
	if !wrote {
		return
	}
	if cur, had := labels[v1alpha1.LabelMIGConfig]; v == nil || had && cur == *v {
		delete(p.migWritten, node)
		return
	}
	if p.migWritten == nil {
		p.migWritten = map[string]time.Time{}
	}
	p.migWritten[node] = p.now()
}

// migBusy tells whether MIG Manager is applying a layout (pending,
// rebooting): a state that is set and neither success nor failed.
func migBusy(state string) bool {
	return state != "" && state != v1alpha1.MIGConfigStateSuccess && state != v1alpha1.MIGConfigStateFailed
}

// keptStacks are the published steps, by node, for a pass that cannot
// compute them (E13). A node is on its way back when it is no longer
// outside, or, with the labels unknown, when it was published Returning.
func keptStacks(stored map[string][]v1alpha1.UnmanagedNodeStatus, unmanaged map[string]bool) map[string]stackState {
	out := map[string]stackState{}
	for _, list := range stored {
		for _, e := range list {
			if e.GPUStack == "" {
				continue
			}
			back := e.Phase == v1alpha1.NodePhaseReturning
			if unmanaged != nil {
				back = !unmanaged[e.Node]
			}
			out[e.Node] = stackState{step: e.GPUStack, message: e.GPUStackMessage, back: back}
		}
	}
	return out
}

// patchNodeStack writes the move's labels and annotations with a merge
// patch (null removes a key): no other field, no read-modify-write. The
// node's uid in the patch is a precondition (security review L5): a node
// made again under the same name since the read refuses it, as a uid is
// immutable.
func (p *SizesPublisher) patchNodeStack(ctx context.Context, obj *corev1.Node, m pools.GPUStackMove) error {
	node := obj.Name
	meta := map[string]any{"uid": obj.UID}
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

// nodePublished is how the slices of the drivers that name the node publish
// its devices (inventory.Detect, per driver): ModeUnknown when they publish
// no device (an empty slice after a reboot, E59) or are still being
// published; ModeMixed when two drivers disagree.
func nodePublished(sl []resourcev1.ResourceSlice, drivers []string, node string, opts inventory.Options) inventory.Mode {
	byDriver := map[string][]resourcev1.ResourceSlice{}
	devices := map[string]int{}
	for _, s := range sl {
		if s.Spec.NodeName != nil && *s.Spec.NodeName == node && slices.Contains(drivers, s.Spec.Driver) {
			byDriver[s.Spec.Driver] = append(byDriver[s.Spec.Driver], s)
			devices[s.Spec.Driver] += len(s.Spec.Devices)
		}
	}
	out := inventory.ModeUnknown
	for driver, own := range byDriver {
		if devices[driver] == 0 {
			continue
		}
		mode, err := inventory.Detect(own, driver, opts)
		switch {
		case err != nil:
			return inventory.ModeUnknown
		case out != inventory.ModeUnknown && mode != out:
			return inventory.ModeMixed
		}
		out = mode
	}
	return out
}

// nodeHasSlices tells whether a slice of one of the drivers names the node,
// even one that publishes no device: enough to hold the way out.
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
