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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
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
	v1alpha1.GPUStackDRAPluginOff: "a pod of the DRA driver's kubelet plugin or a slice of a pool's driver is still on the node, or was within the last minute: check that the DRA driver's kubelet plugin " +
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

// pluginSettle is how long the DRA plugin must have been away, at every look,
// before MIG goes off or the device plugin on: a debounce of a pod that comes
// back at once, no proof that none comes later. The publisher's settle, which
// the envtest suite shortens before the manager starts.
var pluginSettle = time.Minute

// stackLookGap is the longest time between two looks at a node that still
// count as one unbroken watch.
const stackLookGap = 45 * time.Second

// stackFacts is what this controller run knows of a node from its own looks
// and writes. In memory only: after a restart nothing is known, and the
// switch holds rather than guess. Two rules: every read changes the facts at
// once, so what it ends stays ended whatever becomes of the pass; the clocks
// away and steady last only from one whole pass to the next.
type stackFacts struct {
	uid types.UID
	// plugins is the DaemonSet of each driver's plugin that the node had when
	// this run took the plugin off, for the way out; nil: not known.
	plugins map[string]inventory.PluginOwner
	// untouched: since that write nobody changed MIG, no pod of the plugin
	// came back once it had left, and no slice once both were gone; for the
	// way back.
	untouched, left, gone bool
	// mig is what the last look saw; answered: MIG Manager left success since
	// that value was written, this run wrote it (migWritten then tells), or
	// the success lasted migSettle of unbroken looks.
	mig      stackMIG
	answered bool
	// blocked is the wait for the claims that started the settle time again.
	blocked pools.GPUStackMove
	// seen is when the first read of the last look ended; away and steady
	// when the unbroken looks without the plugin, and at the same mig, began.
	seen, away, steady time.Time
	// whole: the last pass looked at the node to its end.
	whole bool
}

// stackMIG is a node's nvidia.com/mig.config, absent or not, and its state.
type stackMIG struct {
	config string
	set    bool
	state  string
}

// watch comes first in every record of a read that ended now: too long after
// the look before, what needs an unbroken watch starts again or ends. steady
// starts now: a zero one would count as two minutes.
func (f *stackFacts) watch(now time.Time) {
	if now.Sub(f.seen) > stackLookGap {
		f.away, f.steady, f.untouched = time.Time{}, now, false
	}
}

// seeNode records a read of the node. A node that is not Ready is no look at
// a plugin gone.
func (f *stackFacts) seeNode(obj *corev1.Node, now time.Time) {
	f.watch(now)
	mig := stackMIG{state: obj.Labels[v1alpha1.LabelMIGConfigState]}
	mig.config, mig.set = obj.Labels[v1alpha1.LabelMIGConfig]
	sameConfig := mig.config == f.mig.config && mig.set == f.mig.set
	_, saved := obj.Annotations[v1alpha1.AnnotationSavedMIGConfig]
	f.untouched = f.untouched && mig == f.mig && !saved
	f.answered = sameConfig && (f.answered || mig.state != v1alpha1.MIGConfigStateSuccess)
	if f.steady.IsZero() || mig != f.mig {
		f.steady = now
	}
	if !outside(obj) {
		f.plugins = nil // turned round: out again needs a new look at the plugin
	}
	if !nodeReady(obj) {
		f.away = time.Time{}
	}
	if obj.Labels[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
		f.plugins, f.untouched = nil, false
	}
	f.mig = mig
}

// seeStack records a look at what is on the node obj; slices: they were read
// as well as the pods.
func (f *stackFacts) seeStack(obj *corev1.Node, look stackLook, slices bool, drivers []string, now time.Time) {
	f.watch(now)
	pod, slice := len(look.plugins) > 0, nodeHasSlices(look.slices, drivers, obj.Name)
	f.untouched = f.untouched && !(pod && f.left) && !(slice && f.gone)
	f.left = f.left || !pod
	f.gone = f.gone || slices && !pod && !slice
	if f.plugins != nil {
		f.plugins = look.identified(drivers, f.plugins)
	}
	switch {
	case pod || slice:
		f.away, f.blocked = time.Time{}, pools.GPUStackMove{}
	case f.away.IsZero() && nodeReady(obj):
		f.away = now
	}
}

// migAnswered tells whether a success is MIG Manager's answer to the present
// layout, as far as this run's looks tell.
func (f *stackFacts) migAnswered(now time.Time) bool {
	return f.answered || now.Sub(f.steady) >= migSettle
}

// outside tells whether the node is labelled outside OpenGPUaaS.
func outside(n *corev1.Node) bool {
	return n.Labels[v1alpha1.LabelManaged] == v1alpha1.LabelManagedFalse
}

// stackLook is a fresh look at what is on a node: its slices, the plugins'
// DaemonSets by driver and the number of pods with a device-plugin GPU; then
// the claims that are, or may be, on it, once read.
type stackLook struct {
	slices          []resourcev1.ResourceSlice
	plugins         map[string][]inventory.PluginOwner
	gpuPods         int
	claims, unclear int
	// what holds the way out about the plugins' DaemonSets (pluginHold)
	pluginProblem, pluginNote string
}

// lookAtNode reads the node's pods and slices from the API server; plugins is
// nil only when the pods could not be read.
func (p *SizesPublisher) lookAtNode(ctx context.Context, node string, drivers []string) (stackLook, error) {
	var pods corev1.PodList
	if err := p.nodeReader.List(ctx, &pods, client.MatchingFields{"spec.nodeName": node}); err != nil {
		return stackLook{}, fmt.Errorf("list the pods on node %s: %w", node, err)
	}
	look := stackLook{plugins: inventory.DRAPlugins(pods.Items, drivers), gpuPods: len(inventory.GPUPods(pods.Items))}
	var sl resourcev1.ResourceSliceList
	if err := p.nodeReader.List(ctx, &sl, client.MatchingFields{resourcev1.ResourceSliceSelectorNodeName: node}); err != nil {
		return look, fmt.Errorf("list the slices of node %s: %w", node, err)
	}
	look.slices = sl.Items
	return look, nil
}

// identified returns the DaemonSet of each driver's plugin, known (nil: none
// yet) extended by the look; nil when the look does not fit: two DaemonSets
// for a driver, one that known does not have, slices of a driver without
// one, a driver no pool has any more, or no plugin at all.
func (l stackLook) identified(drivers []string, known map[string]inventory.PluginOwner) map[string]inventory.PluginOwner {
	out := map[string]inventory.PluginOwner{}
	for _, d := range drivers {
		owners := l.plugins[d]
		have, ok := known[d]
		switch {
		case len(owners) > 1, len(owners) == 1 && known != nil && have != owners[0]:
			return nil
		case len(owners) == 1:
			out[d] = owners[0]
		case ok:
			out[d] = have
		case slices.ContainsFunc(l.slices, func(s resourcev1.ResourceSlice) bool { return s.Spec.Driver == d }):
			return nil
		}
	}
	if len(out) == 0 || len(out) < len(known) {
		return nil
	}
	return out
}

// What pluginHold says of a plugin's DaemonSet, namespace/name.
const (
	problemNoRight = "OpenGPUaaS is not allowed to read the GPU plugin's DaemonSet %s, so it cannot check that the plugin stays off this node. " +
		"Nothing more is written. A cluster administrator runs scripts/grant-rights.sh (docs/install.md); the switch then goes on by itself. " +
		"Or bring the node back to OpenGPUaaS."
	problemNoRule = "The GPU plugin's DaemonSet %s can start the plugin again on this node: a required node affinity term does not exclude " +
		"opengpuaas.io/gpu-stack=whole. Nothing more is written. Add the rule to every term (docs/install.md); the switch then goes on by itself. " +
		"Or bring the node back to OpenGPUaaS."
	problemPluginGone = "The GPU plugin's DaemonSet %s was deleted or installed again. Nothing more is written. " +
		"Bring the node back to OpenGPUaaS, then take it out again."
	notePluginChanged = "The GPU plugin's DaemonSet %s was just changed: the switch waits until Kubernetes has applied the change."
)

// pluginHold reads the DaemonSet of each plugin the node has, or had, and
// says why the way out may not write on: a problem, or a note while the
// DaemonSet controller has not taken a change up yet; both empty: every one
// keeps its plugin off. The name comes from the pod's owner, never from the
// Role (scripts/grant-rights.sh): a missing or stale right is only a refusal.
func (p *SizesPublisher) pluginHold(ctx context.Context, plugins map[string]inventory.PluginOwner) (problem, note string, err error) {
	for _, d := range slices.Sorted(maps.Keys(plugins)) {
		o := plugins[d]
		name := o.Namespace + "/" + o.Name
		var ds appsv1.DaemonSet
		err := p.nodeReader.Get(ctx, client.ObjectKey{Namespace: o.Namespace, Name: o.Name}, &ds)
		switch {
		case apierrors.IsForbidden(err):
			return fmt.Sprintf(problemNoRight, name), "", nil
		case err != nil && !apierrors.IsNotFound(err):
			return "", "", fmt.Errorf("get the DaemonSet %s: %w", name, err)
		case err != nil || ds.UID != o.UID || !ds.DeletionTimestamp.IsZero():
			return fmt.Sprintf(problemPluginGone, name), "", nil //nolint:nilerr // not found is the node's reason to wait, not a failure of this call
		case !inventory.StaysOff(&ds):
			return fmt.Sprintf(problemNoRule, name), "", nil
		case ds.Status.ObservedGeneration < ds.Generation:
			note = cmp.Or(note, fmt.Sprintf(notePluginChanged, name))
		}
	}
	return "", note, nil
}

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
// back, if the switch marked it. The device plugin goes off whatever holds
// the switch when it and the DRA plugin both serve a marked node. A marked
// node it does not write otherwise (the setting
// off, pods still using a device-plugin GPU, a pool that does not list it
// Unmanaged) keeps its step, read only, with what it waits for and the
// step's problem if any (owner decision, section 13). When the labels, the reservations, a node, its
// pods, the claims or a pool's inventory are unknown, the published step is
// kept and nothing is written (E13); a node that is gone is dropped (E14).
// A guarded write (pools.GPUStackMove.Guarded) is decided again on what is
// then read live, for that node alone: its pods and slices, every claim, on
// the way out the DaemonSets of its plugins (pluginHold), the node last. The
// way back never reads a DaemonSet. Each write is a merge patch of the Node's labels and
// annotations only, for the node as read, checked by pools.GPUStackOut and
// GPUStackBack; the policy gpu-stack-node-writes fences them. It returns the
// state of each node it handled.
func (p *SizesPublisher) switchGPUStacks(ctx context.Context, entries, stored map[string][]v1alpha1.UnmanagedNodeStatus,
	invs map[string]*inventory.Pool) map[string]stackState {
	if p.nodeReader == nil || p.writer == nil {
		p.stackWaits = nil
		return nil
	}
	for node, f := range p.stackFacts {
		if !f.whole {
			f.away, f.steady = time.Time{}, time.Time{}
		}
		f.whole = false
		if p.unmanaged != nil && !p.unmanaged[node] {
			f.plugins = nil // turned round
		}
	}
	kept := keptStacks(stored, p.unmanaged)
	on := p.gpuStackOn != nil && p.gpuStackOn()
	if p.unmanaged == nil || !p.reservationsKnown {
		p.recheckStacks(on && len(kept) > 0)
		return kept
	}
	phases := map[string][]v1alpha1.UnmanagedNodePhase{}
	for _, list := range entries {
		for _, e := range list {
			phases[e.Node] = append(phases[e.Node], e.Phase)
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
	// retry: a node could not be read or is held on its way out; looked at
	// again in gpuStackPoll, before what this run knows of it ends.
	retry := false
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
		// known: every pool of the node has an inventory. Without one its slices
		// and claims are unknown (code review L1): no step, no look counts.
		known := inventoryKnown(node, invs, entries, stored)
		if !on && !known {
			keep(node)
			continue
		}
		// Every pool must agree the node is free (C2 of the part 2 review).
		ph := phases[node]
		notFree := len(ph) == 0 || slices.ContainsFunc(ph, func(x v1alpha1.UnmanagedNodePhase) bool { return x != v1alpha1.NodePhaseUnmanaged })
		if !back && hold == "" && notFree {
			hold = "the switch waits until every pool lists the node Unmanaged (no reservation or claim left on it)"
		}
		// read gives the node as it is now, recorded in f; false: it is gone,
		// or kept.
		var f *stackFacts
		read := func() (*corev1.Node, bool) {
			obj := &corev1.Node{}
			err := p.nodeReader.Get(ctx, client.ObjectKey{Name: node}, obj)
			switch {
			case apierrors.IsNotFound(err):
				delete(p.stackFacts, node)
			case err != nil:
				logf.FromContext(ctx).Error(err, "read a node for the GPU stack switch; it waits for the next publication", "node", node)
				keep(node)
				retry = true
			default:
				f = p.factsOf(obj)
				f.seeNode(obj, p.now())
			}
			return obj, err == nil
		}
		obj, ok := read()
		if !ok {
			continue
		}
		if (back || hold != "") && !pools.Marked(pools.GPUStackNode{Labels: obj.Labels, Annotations: obj.Annotations}) {
			// A node the switch never touched shows no step.
			delete(p.stackFacts, node)
			continue
		}
		first := p.now()
		look, drivers := stackLook{slices: p.passSlices}, drivers
		if !known {
			// A driver without an inventory now is still looked for where its
			// plugin was identified.
			drivers = slices.Concat(drivers, slices.Collect(maps.Keys(f.plugins)))
			// Not identified (always so on the way back), the plugin could come
			// back unseen.
			f.untouched = f.untouched && f.plugins != nil
		}
		if on {
			var err error
			look, err = p.lookAtNode(ctx, node, drivers)
			if look.plugins != nil {
				f.seeStack(obj, look, err == nil, drivers, p.now())
			}
			if err != nil {
				logf.FromContext(ctx).Error(err, "look at a node for the GPU stack switch; it waits for the next publication", "node", node)
				keep(node)
				retry = true
				continue
			}
			if back && look.gpuPods > 0 {
				hold = fmt.Sprintf("the switch back waits until no pod on the node uses a device-plugin GPU "+
					"(nvidia.com/gpu, nvidia.com/gpu.shared or nvidia.com/mig-*; %d now)", look.gpuPods)
			}
		}
		if on && known {
			f.seen = first
		}
		decide := func() (pools.GPUStackNode, pools.GPUStackMove) {
			n := p.stackNode(obj, look, f, drivers, back, on, hold != "")
			m := p.stackMove(n, obj, f, back)
			if outside(obj) == back {
				m = pools.GPUStackMove{Step: m.Step, Wait: true} // turned round: the next pass
			}
			return n, m
		}
		n, m := decide()
		// The device plugin off while both stacks serve the node waits for no
		// hold (security review M1, M2).
		correct := on && m.Writes() && m.Problem != ""
		if !known && !correct {
			keep(node)
			retry = true
			continue
		}
		if hold == "" && m.Guarded() {
			// The last look before a write: every claim, read live for this
			// node (the cache holds the controller's own claims only, trimmed),
			// on the way out the plugins' DaemonSets, then the node.
			var list resourcev1.ResourceClaimList
			if err := p.nodeReader.List(ctx, &list); err != nil {
				logf.FromContext(ctx).Error(err, "list the claims for the GPU stack switch; the node is not switched this time", "node", node)
				keep(node)
				retry = true
				continue
			}
			look.claims, look.unclear = claimsOnNode(list.Items, look.slices, drivers, node)
			if !back {
				plugins := f.plugins
				if plugins == nil { // the label is still to be written
					plugins = look.identified(drivers, nil)
				}
				var err error
				if look.pluginProblem, look.pluginNote, err = p.pluginHold(ctx, plugins); err != nil {
					logf.FromContext(ctx).Error(err, "read a DaemonSet for the GPU stack switch; the node is not switched this time", "node", node)
					keep(node)
					retry = true
					continue
				}
			}
			uid := obj.UID
			if obj, ok = read(); !ok {
				continue
			}
			f.blocked = pools.GPUStackMove{}
			if obj.UID != uid {
				keep(node) // another node under this name: the next pass
				retry = true
				continue
			}
			n, m = decide()
			if look.claims+look.unclear > 0 {
				f.away = time.Time{}
				if !back && m.Problem != "" {
					f.blocked = m
				}
			}
		}
		if on && known {
			f.answered, f.whole = f.migAnswered(p.now()), true
		}
		written, awaited := p.migWritten[node]
		if hold != "" && !correct {
			// Read only: no write, no event, no bound; a problem stays
			// visible beside the hold (code review L-2 of the F13 fixes).
			if m.Step != "" {
				msg := hold
				if m.Problem != "" {
					msg += "; " + m.Problem
				}
				out[node] = stackState{step: m.Step, message: msg, back: back}
				retry = retry || on && m.Step != v1alpha1.GPUStackWholeCards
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
			layout, mig := m.Labels[v1alpha1.LabelMIGConfig]
			if mig {
				f.untouched = false // before the attempt: a lost answer may hide a write
			}
			err := p.patchNodeStack(ctx, obj, m)
			if mig && !refused(err) {
				p.noteMIGWrite(node, obj.Labels, m)
				f.mig.config, f.mig.set, f.answered = ptr.Deref(layout, ""), layout != nil, true
			}
			switch {
			case apierrors.IsConflict(err):
				// The node changed since the look: nothing written, no problem.
				m.Wait = true
			case err != nil:
				problem = "the controller could not write the node: " + err.Error()
			default:
				if v := m.Labels[v1alpha1.LabelGPUStack]; v != nil {
					f.plugins, f.untouched, f.left, f.gone = look.identified(drivers, nil), !migBusy(f.mig.state), false, false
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
			problem = fmt.Sprintf("step %s has waited more than %s: %s", m.Step, gpuStackBounds[m.Step], cmp.Or(m.Note, gpuStackHints[m.Step]))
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
			out[node] = stackState{step: m.Step, message: truncate(cmp.Or(problem, m.Note), 1024), back: back}
		}
	}
	p.stackWaits = waits
	p.recheckStacks(len(waits) > 0 || on && retry)
	return out
}

// factsOf returns what this run knows of the node: nothing yet when another
// node had its name.
func (p *SizesPublisher) factsOf(obj *corev1.Node) *stackFacts {
	f := p.stackFacts[obj.Name]
	if f == nil || f.uid != obj.UID {
		if f != nil {
			delete(p.migWritten, obj.Name)
		}
		if p.stackFacts == nil {
			p.stackFacts = map[string]*stackFacts{}
		}
		f = &stackFacts{uid: obj.UID}
		p.stackFacts[obj.Name] = f
	}
	return f
}

// stackNode is the node as the switch decides on it: obj as just read, the
// look before it and what this run knows (f).
// held: the step is only shown, so the settle time does not matter.
func (p *SizesPublisher) stackNode(obj *corev1.Node, look stackLook, f *stackFacts, drivers []string, back, on, held bool) pools.GPUStackNode {
	node := obj.Name
	gpus := devicePluginGPUs(obj.Status.Allocatable)
	n := pools.GPUStackNode{Labels: obj.Labels, Annotations: obj.Annotations,
		DevicePluginGPUs: len(gpus) > 0,
		MIGDevices:       slices.ContainsFunc(gpus, func(g string) bool { return strings.HasPrefix(g, "nvidia.com/mig-") }),
		Slices:           nodeHasSlices(look.slices, drivers, node),
		Published:        nodePublished(look.slices, drivers, node, p.opts),
		PluginPod:        len(look.plugins) > 0,
		GPUPods:          look.gpuPods,
		Claims:           look.claims, UnclearClaims: look.unclear,
		PluginProblem: look.pluginProblem, PluginNote: look.pluginNote}
	if n.Labels == nil {
		n.Labels = map[string]string{}
	}
	if n.Annotations == nil {
		n.Annotations = map[string]string{}
	}
	now := p.now()
	known := f.plugins
	if !pools.Marked(n) { // the label is still to be written
		known = look.identified(drivers, nil)
	}
	n.Identified, n.Untouched = known != nil, f.untouched
	n.Settled = held || !f.away.IsZero() && now.Sub(f.away) >= p.settle
	// A success is MIG Manager's answer once it was seen leaving success
	// after the controller's write; past migSettle the entry says MIG Manager
	// has not answered. After a restart the time of the write is lost: on the
	// way back a success then counts only once it has lasted migSettle.
	_, awaited := p.migWritten[node]
	if awaited && n.Labels[v1alpha1.LabelMIGConfigState] != v1alpha1.MIGConfigStateSuccess {
		delete(p.migWritten, node)
		awaited = false
	}
	n.StaleMIGState = awaited || back && on && !f.migAnswered(now)
	return n
}

// stackMove is the node's next step. MIG Manager still applying an earlier
// value, or not yet answering the controller's last write: its next success
// would answer that one, not a write made now (owner decision
// W22-F13-INTEGRATION-01, section 10). The write waits until it settles; for
// the controller's own write at most migSettle, as a pending shorter than a
// publication is never seen (MIG Manager then already applied it, or applies
// the latest value once back). While the settle time runs again because of a
// claim, the move still says so.
func (p *SizesPublisher) stackMove(n pools.GPUStackNode, obj *corev1.Node, f *stackFacts, back bool) pools.GPUStackMove {
	m := pools.GPUStackOut(n)
	if back {
		m = pools.GPUStackBack(n)
	}
	leaving := !back && m.Step == v1alpha1.GPUStackDRAPluginOff && m.Wait && m.Problem == ""
	switch {
	case (leaving || m.Guarded()) && !nodeReady(obj):
		return pools.GPUStackMove{Step: m.Step, Wait: true, Note: "the node is not Ready: the switch waits until it is"}
	case leaving && !n.Settled && f.blocked.Step != "":
		return f.blocked
	}
	written, awaited := p.migWritten[obj.Name]
	if _, mig := m.Labels[v1alpha1.LabelMIGConfig]; mig &&
		(migBusy(n.Labels[v1alpha1.LabelMIGConfigState]) || awaited && p.now().Sub(written) < migSettle) {
		return pools.GPUStackMove{Step: m.Step, Wait: true,
			Note: "the switch waits until MIG Manager has finished with the previous nvidia.com/mig.config before it writes the next one; if that lasts, check MIG Manager on the node"}
	}
	return m
}

// inventoryKnown tells whether every pool that lists the node, now or as
// published, has an inventory; for a node no pool lists, every pool.
func inventoryKnown(node string, invs map[string]*inventory.Pool, lists ...map[string][]v1alpha1.UnmanagedNodeStatus) bool {
	listed, known, all := false, true, true
	for pool, inv := range invs {
		all = all && inv != nil
		for _, l := range lists {
			if slices.ContainsFunc(l[pool], func(e v1alpha1.UnmanagedNodeStatus) bool { return e.Node == node }) {
				listed, known = true, known && inv != nil
			}
		}
	}
	return listed && known || !listed && all
}

// nodeReady tells whether the node's kubelet reports: without it, pods may
// still run there whatever the API says.
func nodeReady(n *corev1.Node) bool {
	return slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

// recheckStacks arms the next pass of the switch in gpuStackPoll when poll:
// while a node waits for a step, is held or could not be read, and while a
// node going back is held (pods using a device-plugin GPU) or kept (something
// unknown) with a published step, as nothing else publishes when its pods end
// (pods are not watched).
func (p *SizesPublisher) recheckStacks(poll bool) {
	if !poll || p.armGrace == nil {
		return
	}
	if p.stopStackPoll != nil {
		p.stopStackPoll()
	}
	p.stopStackPoll = p.armGrace(gpuStackPoll, p.Notify)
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
	v := m.Labels[v1alpha1.LabelMIGConfig]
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
// patch (null removes a key): no other field. The node's uid and version in
// the patch are preconditions: a node made again under the same name
// (security review L5) or changed since the look refuses it.
func (p *SizesPublisher) patchNodeStack(ctx context.Context, obj *corev1.Node, m pools.GPUStackMove) error {
	node := obj.Name
	meta := map[string]any{"uid": obj.UID, "resourceVersion": obj.ResourceVersion}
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

// claimsOnNode counts the claims allocated on a device of a pool's driver on
// the node, and those that may be. A claim is elsewhere only when every term
// of its allocation's own node selector names other nodes, as the scheduler
// writes it for a node-local pool. A slice never places a claim elsewhere:
// this node's are gone once the plugin left. It is on the node when a term
// names the node, or, without a selector, when the node publishes its pool.
// Everything else is unclear, also a selector that names other nodes while
// this node publishes the pool. What a claim's reservation says does not
// matter (the part 2 review's C1: E10, E17).
func claimsOnNode(claims []resourcev1.ResourceClaim, sl []resourcev1.ResourceSlice, drivers []string, node string) (on, unclear int) {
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
		ours, published := false, false
		for _, r := range a.Devices.Results {
			ours = ours || slices.Contains(drivers, r.Driver)
			published = published || nodePools[r.Driver+"/"+r.Pool]
		}
		if !ours {
			continue
		}
		here, elsewhere := published, false
		if a.NodeSelector != nil {
			here, elsewhere = false, len(a.NodeSelector.NodeSelectorTerms) > 0
			for _, t := range a.NodeSelector.NodeSelectorTerms {
				others := false
				for _, f := range t.MatchFields {
					if f.Key == metav1.ObjectNameField && f.Operator == corev1.NodeSelectorOpIn {
						here = here || slices.Contains(f.Values, node)
						others = others || len(f.Values) > 0 && !slices.Contains(f.Values, node) && !slices.Contains(f.Values, "")
					}
				}
				elsewhere = elsewhere && others
			}
		}
		if here {
			on++
		} else if !elsewhere || published {
			unclear++
		}
	}
	return on, unclear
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
