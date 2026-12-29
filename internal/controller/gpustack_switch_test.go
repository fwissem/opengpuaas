package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// Unit tests of switchGPUStacks with a fake API (no envtest): the reviews of
// F13 part 3 (code H1, M1, M2, M3, L1; security L5).

const (
	stackTestDriver = "gpu.example.com"
	stackTestNode   = "n1"
)

// stackAPI plays the API server for the switch: nodes by name (a Get copies
// one, a merge patch of metadata changes it when its uid and version hold),
// pods and slices by node (a list that names no node is refused), the
// plugin's DaemonSets by name, the claims, the marked nodes' metadata, and errors to inject.
type stackAPI struct {
	client.Client
	nodes     map[string]*stackAPINode
	claims    []resourcev1.ResourceClaim
	pods      []corev1.Pod
	slices    []resourcev1.ResourceSlice
	getErr    error
	listErr   error
	podsErr   error
	slicesErr error
	patchErr  error
	// beforePatch, when set, runs once before the next patch: a change of
	// the node after the switch's last look.
	beforePatch func()
	// onClaims, when set, runs at each list of the claims.
	onClaims func()
	// onRead, when set, runs in each read ("node", "pods", "slices",
	// "claims", "daemonset"): time that passes before its answer.
	onRead    func(what string)
	bodies    []string
	listCalls int
	// The plugin's DaemonSets, the error of their Get and how often it ran.
	daemonSets []*appsv1.DaemonSet
	dsErr      error
	dsGets     int
}

// stackAPINode is a node the fake API keeps.
type stackAPINode struct{ corev1.Node }

func (a *stackAPI) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if ds, ok := obj.(*appsv1.DaemonSet); ok {
		if a.onRead != nil {
			a.onRead("daemonset")
		}
		return a.getDaemonSet(key, ds)
	}
	if a.onRead != nil {
		a.onRead("node")
	}
	if a.getErr != nil {
		return a.getErr
	}
	n, ok := a.nodes[key.Name]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, key.Name)
	}
	out, ok := obj.(*corev1.Node)
	if !ok {
		return errors.New("not a node")
	}
	n.DeepCopyInto(out)
	return nil
}

func (a *stackAPI) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	a.listCalls++
	o := client.ListOptions{}
	o.ApplyOptions(opts)
	node, byNode := "", false
	if o.FieldSelector != nil {
		node, byNode = o.FieldSelector.RequiresExactMatch("spec.nodeName")
	}
	if what := map[string]string{"*v1.PodList": "pods", "*v1.ResourceSliceList": "slices", "*v1.ResourceClaimList": "claims"}[fmt.Sprintf("%T", list)]; a.onRead != nil && what != "" {
		a.onRead(what)
	}
	switch l := list.(type) {
	case *corev1.PodList:
		if a.podsErr != nil || !byNode {
			return cmp.Or(a.podsErr, errors.New("pods of every node listed"))
		}
		for _, p := range a.pods {
			if p.Spec.NodeName == node {
				l.Items = append(l.Items, p)
			}
		}
	case *resourcev1.ResourceSliceList:
		if a.slicesErr != nil || !byNode {
			return cmp.Or(a.slicesErr, errors.New("slices of every node listed"))
		}
		for _, s := range a.slices {
			if ptr.Deref(s.Spec.NodeName, "") == node {
				l.Items = append(l.Items, s)
			}
		}
	case *resourcev1.ResourceClaimList:
		if a.onClaims != nil {
			a.onClaims()
		}
		if a.listErr != nil {
			return a.listErr
		}
		l.Items = a.claims
	case *metav1.PartialObjectMetadataList:
		for _, n := range a.nodes {
			if _, ok := n.Labels[v1alpha1.LabelGPUStack]; ok {
				l.Items = append(l.Items, metav1.PartialObjectMetadata{ObjectMeta: n.ObjectMeta})
			}
		}
	default:
		return errors.New("unexpected list")
	}
	return nil
}

func (a *stackAPI) Patch(_ context.Context, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
	body, err := patch.Data(obj)
	if err != nil {
		return err
	}
	a.bodies = append(a.bodies, string(body))
	if a.patchErr != nil {
		return a.patchErr
	}
	if do := a.beforePatch; do != nil {
		a.beforePatch = nil
		do()
	}
	var p struct {
		Metadata struct {
			UID         types.UID          `json:"uid"`
			Version     string             `json:"resourceVersion"`
			Labels      map[string]*string `json:"labels"`
			Annotations map[string]*string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return err
	}
	n, ok := a.nodes[obj.GetName()]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, obj.GetName())
	}
	if p.Metadata.UID != "" && p.Metadata.UID != n.UID {
		return apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, n.Name, errors.New("uid changed"))
	}
	if p.Metadata.Version != "" && p.Metadata.Version != n.ResourceVersion {
		return apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, n.Name, errors.New("the node changed"))
	}
	apply := func(m map[string]string, w map[string]*string) map[string]string {
		if m == nil {
			m = map[string]string{}
		}
		for k, v := range w {
			if v == nil {
				delete(m, k)
			} else {
				m[k] = *v
			}
		}
		return m
	}
	n.Labels, n.Annotations = apply(n.Labels, p.Metadata.Labels), apply(n.Annotations, p.Metadata.Annotations)
	n.changed()
	return nil
}

// changed gives the node its next resourceVersion.
func (n *stackAPINode) changed() { n.ResourceVersion += "1" }

// stackRig is a publisher with the switch's seams on a fake API and clock.
type stackRig struct {
	t      *testing.T
	api    *stackAPI
	p      *SizesPublisher
	clock  time.Time
	on     bool
	events *record.FakeRecorder
	// pools are the entries of this pass by pool; stored the published ones.
	pools, stored map[string][]v1alpha1.UnmanagedNodeStatus
	invs          map[string]*inventory.Pool
	// plugin is the DRA driver's plugin pod on the node, nil when it left;
	// gpuPods the node's other pods.
	plugin  *corev1.Pod
	gpuPods []corev1.Pod
}

// The node starts with the DRA driver's plugin pod, unless labels already
// take it off.
func newStackRig(t *testing.T, labels map[string]string) *stackRig {
	t.Helper()
	r := &stackRig{t: t, clock: time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC), on: true,
		events: record.NewFakeRecorder(100),
		invs:   map[string]*inventory.Pool{"pool-a": {Name: "pool-a", Driver: stackTestDriver}}}
	r.api = &stackAPI{nodes: map[string]*stackAPINode{stackTestNode: {corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: stackTestNode, UID: "uid-1", ResourceVersion: "1", Labels: map[string]string{}},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}}}}
	r.api.daemonSets = []*appsv1.DaemonSet{stackDaemonSet("dra-plugin", "ds-1")}
	if labels[v1alpha1.LabelGPUStack] == "" {
		r.plugin = stackPlugin("dra-plugin", "ds-1")
	}
	maps.Copy(r.api.nodes[stackTestNode].Labels, labels)
	r.p = &SizesPublisher{nodeReader: r.api, writer: r.api, recorder: r.events, reservationsKnown: true, settle: settleTime,
		now: func() time.Time { return r.clock }, gpuStackOn: func() bool { return r.on }}
	r.outside(v1alpha1.NodePhaseUnmanaged)
	return r
}

// outside labels the node outside OpenGPUaaS and has pool-a list it with phase.
func (r *stackRig) outside(phase v1alpha1.UnmanagedNodePhase) {
	r.api.nodes[stackTestNode].Labels[v1alpha1.LabelManaged] = v1alpha1.LabelManagedFalse
	r.p.unmanaged = map[string]bool{stackTestNode: true}
	r.pools = map[string][]v1alpha1.UnmanagedNodeStatus{"pool-a": {{Node: stackTestNode, Phase: phase}}}
}

// back brings the node back to managed: no pool lists it this pass (no pod
// left), and pool-a published it before with step.
func (r *stackRig) back(step v1alpha1.GPUStackStep) {
	delete(r.api.nodes[stackTestNode].Labels, v1alpha1.LabelManaged)
	r.p.unmanaged = map[string]bool{}
	r.pools = map[string][]v1alpha1.UnmanagedNodeStatus{"pool-a": nil}
	r.stored = map[string][]v1alpha1.UnmanagedNodeStatus{"pool-a": {{Node: stackTestNode, Phase: v1alpha1.NodePhaseUnmanaged, GPUStack: step}}}
}

func (r *stackRig) label(k, v string) {
	r.api.nodes[stackTestNode].Labels[k] = v
	r.api.nodes[stackTestNode].changed()
}

func (r *stackRig) labels() map[string]string { return r.api.nodes[stackTestNode].Labels }

func (r *stackRig) annotate(k, v string) {
	n := r.api.nodes[stackTestNode]
	if n.Annotations == nil {
		n.Annotations = map[string]string{}
	}
	n.Annotations[k] = v
	n.changed()
}

// saved is the node's saved layout, and whether there is one.
func (r *stackRig) saved() (string, bool) {
	v, ok := r.api.nodes[stackTestNode].Annotations[v1alpha1.AnnotationSavedMIGConfig]
	return v, ok
}

// stackPlugin is a pod of the DRA driver's plugin DaemonSet.
func stackPlugin(ds string, uid types.UID) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "dra", Name: ds + "-x", OwnerReferences: []metav1.OwnerReference{
		{APIVersion: "apps/v1", Kind: "DaemonSet", Name: ds, UID: uid, Controller: new(true)}}},
		Spec: corev1.PodSpec{NodeName: stackTestNode,
			Containers: []corev1.Container{{Name: "plugin", Env: []corev1.EnvVar{{Name: "DRIVER_NAME", Value: stackTestDriver}},
				VolumeMounts: []corev1.VolumeMount{{Name: "plugins"}}}},
			Volumes: []corev1.Volume{{Name: "plugins", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/p"}}}}}}
}

// wait runs passes every 30 seconds for d, the last one at its end.
func (r *stackRig) wait(d time.Duration) (s stackState) {
	r.t.Helper()
	for end := r.clock.Add(d); r.clock.Before(end); {
		r.clock = r.clock.Add(min(30*time.Second, end.Sub(r.clock)))
		s, _ = r.pass()
	}
	return s
}

// leave takes a node without the switch's label off: the label written, the
// plugin gone, and the settle time over but for one pass, still to be run.
func (r *stackRig) leave() {
	r.t.Helper()
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDRAPluginOff || r.labels()[v1alpha1.LabelGPUStack] != v1alpha1.GPUStackWhole {
		r.t.Fatalf("first step: state %+v, labels %v", s, r.labels())
	}
	r.plugin = nil
	r.slices(false)
	r.pass()
	r.wait(settleTime - 30*time.Second)
	r.clock = r.clock.Add(30 * time.Second)
}

// restart forgets what the controller had in memory.
func (r *stackRig) restart() { r.p.stackFacts, r.p.migWritten, r.p.stackWaits = nil, nil, nil }

// gpus sets the node's allocatable device-plugin resources.
func (r *stackRig) gpus(names ...string) {
	al := corev1.ResourceList{}
	for _, n := range names {
		al[corev1.ResourceName(n)] = resource.MustParse("1")
	}
	r.api.nodes[stackTestNode].Status.Allocatable = al
}

// slices makes a slice of pool-a's driver name the node, or none; the
// slice publishes one device of each type ("gpu", "mig"), none for an empty
// slice.
func (r *stackRig) slices(on bool, types ...string) {
	r.p.passSlices, r.api.slices = nil, nil
	if !on {
		return
	}
	s := resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{Driver: stackTestDriver,
		Pool: resourcev1.ResourcePool{Name: stackTestNode, ResourceSliceCount: 1}, NodeName: ptr.To(stackTestNode)}}
	for i, typ := range types {
		s.Spec.Devices = append(s.Spec.Devices, resourcev1.Device{Name: fmt.Sprintf("dev-%d", i),
			Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"type": {StringValue: ptr.To(typ)}}})
	}
	r.api.slices = []resourcev1.ResourceSlice{s}
	r.p.passSlices = r.api.slices
}

// pass runs one publication's switch and returns the node's state.
func (r *stackRig) pass() (stackState, bool) {
	r.t.Helper()
	r.api.pods = slices.Clone(r.gpuPods)
	if r.plugin != nil {
		r.api.pods = append(r.api.pods, *r.plugin)
	}
	states := r.p.switchGPUStacks(context.Background(), r.pools, r.stored, r.invs)
	s, ok := states[stackTestNode]
	return s, ok
}

// armedPass runs a pass like pass and also tells whether it armed the
// switch's re-check (gpuStackPoll).
func (r *stackRig) armedPass() (s stackState, ok, armed bool) {
	r.t.Helper()
	var arms []time.Duration
	r.p.armGrace = func(d time.Duration, _ func()) func() {
		arms = append(arms, d)
		return func() {}
	}
	s, ok = r.pass()
	return s, ok, slices.Contains(arms, gpuStackPoll)
}

// backRig is a node the switch took to whole cards, back to managed: the
// device plugin still on and advertising a GPU, the layout saved.
func backRig(t *testing.T) *stackRig {
	t.Helper()
	r := newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole,
		v1alpha1.LabelMIGConfig: v1alpha1.MIGConfigAllDisabled, v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
		v1alpha1.LabelDevicePlugin: "true"})
	r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
	r.gpus("nvidia.com/gpu")
	r.back(v1alpha1.GPUStackWholeCards)
	return r
}

// podsOn sets the node's pods beside the plugin (inventory.GPUPods: a
// terminal pod does not count, a terminating one does).
func (r *stackRig) podsOn(pods ...corev1.Pod) { r.gpuPods = pods }

// gpuPod is a pod of the node with a whole GPU of the device plugin, in
// phase, being deleted or not.
func gpuPod(name string, phase corev1.PodPhase, deleting bool) corev1.Pod {
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: name},
		Spec: corev1.PodSpec{NodeName: stackTestNode, Containers: []corev1.Container{{Name: "c",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}}}}},
		Status: corev1.PodStatus{Phase: phase}}
	if deleting {
		p.DeletionTimestamp = &metav1.Time{Time: time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)}
	}
	return p
}

// writes is the number of patches sent so far.
func (r *stackRig) writes() int { return len(r.api.bodies) }

// warnings drains the recorded Warning events.
func (r *stackRig) warnings() []string {
	var out []string
	for {
		select {
		case e := <-r.events.Events:
			if strings.HasPrefix(e, corev1.EventTypeWarning) {
				out = append(out, e)
			}
		default:
			return out
		}
	}
}

// migOffWritten is a node outside whose layout the switch saved and set to
// all-disabled, MIG Manager's state still the old success.
func migOffWritten(t *testing.T) *stackRig {
	t.Helper()
	r := newStackRig(t, map[string]string{v1alpha1.LabelMIGConfig: "all-3g.40gb",
		v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess, v1alpha1.LabelDevicePlugin: "false"})
	r.leave()
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGOff || r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		t.Fatalf("first pass: state %+v, labels %v", s, r.labels())
	}
	return r
}

// TestSwitchGPUStacksMIGUnanswered (code review H1(b)): MIG Manager slow or
// down past migSettle is never taken as its answer: the device plugin stays
// off and the entry says MIG Manager has not answered, once; the switch goes
// on when MIG Manager passes through another state and comes back to success.
func TestSwitchGPUStacksMIGUnanswered(t *testing.T) {
	r := migOffWritten(t)
	for _, after := range []time.Duration{time.Second, migSettle, 10 * migSettle} {
		r.clock = r.clock.Add(after)
		s, _ := r.pass()
		if r.labels()[v1alpha1.LabelDevicePlugin] != "false" || s.step != v1alpha1.GPUStackMIGOff {
			t.Fatalf("%s after the write: device plugin %q, state %+v", after, r.labels()[v1alpha1.LabelDevicePlugin], s)
		}
		if unanswered := strings.Contains(s.message, "MIG Manager has not answered"); unanswered != (after >= migSettle) {
			t.Errorf("%s after the write: message %q", after, s.message)
		}
	}
	if w := r.warnings(); len(w) != 1 || !strings.Contains(w[0], "has not answered") {
		t.Errorf("warnings %q, want one that MIG Manager has not answered", w)
	}
	r.label(v1alpha1.LabelMIGConfigState, "pending")
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGOff || s.message != "" {
		t.Errorf("pending: state %+v", s)
	}
	r.wait(settleTime) // the clock jumped above: a new unbroken watch
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDevicePluginOn || r.labels()[v1alpha1.LabelDevicePlugin] != "true" {
		t.Errorf("MIG Manager answered: state %+v, labels %v", s, r.labels())
	}
}

// TestSwitchGPUStacksMIGWriteUnchanged (code review H1(a)): a MIG write that
// does not change the value (the node already all-disabled) waits for no
// answer; one that removes the label neither (MIG Manager answers no
// removal).
func TestSwitchGPUStacksMIGWriteUnchanged(t *testing.T) {
	r := newStackRig(t, map[string]string{
		v1alpha1.LabelMIGConfig: v1alpha1.MIGConfigAllDisabled, v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
		v1alpha1.LabelDevicePlugin: "false"})
	r.leave()
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGOff || r.api.nodes[stackTestNode].Annotations[v1alpha1.AnnotationSavedMIGConfig] != v1alpha1.MIGConfigAllDisabled {
		t.Fatalf("first pass: state %+v, node %+v", s, r.api.nodes[stackTestNode].ObjectMeta)
	}
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDevicePluginOn || r.labels()[v1alpha1.LabelDevicePlugin] != "true" {
		t.Errorf("an unchanged MIG value waited for MIG Manager: state %+v, labels %v", s, r.labels())
	}

	// Back with an empty saved layout: the label is removed, then the DRA
	// plugin comes back at the next pass.
	r = newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole,
		v1alpha1.LabelMIGConfig: v1alpha1.MIGConfigAllDisabled, v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
		v1alpha1.LabelDevicePlugin: "false"})
	r.annotate(v1alpha1.AnnotationSavedMIGConfig, "")
	r.back(v1alpha1.GPUStackDevicePluginOff)
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackMIGRestore {
		t.Fatalf("restore: state %+v, labels %v", s, r.labels())
	}
	if _, ok := r.labels()[v1alpha1.LabelMIGConfig]; ok {
		t.Fatalf("the empty saved layout did not remove the label: %v", r.labels())
	}
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDRAPluginOn || r.labels()[v1alpha1.LabelGPUStack] != "" {
		t.Errorf("after a removal the switch waited for MIG Manager: state %+v, labels %v", s, r.labels())
	}
}

// TestSwitchGPUStacksWholeCardsNeedEvidence (code review H1(c)): the device
// plugin advertising MIG devices is no whole card.
func TestSwitchGPUStacksWholeCardsNeedEvidence(t *testing.T) {
	r := newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole,
		v1alpha1.LabelMIGConfig: v1alpha1.MIGConfigAllDisabled, v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
		v1alpha1.LabelDevicePlugin: "true"})
	r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
	r.gpus("nvidia.com/mig-3g.40gb")
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDevicePluginOn || !strings.Contains(s.message, "nvidia.com/mig-") {
		t.Errorf("MIG devices advertised: state %+v", s)
	}
	r.gpus("nvidia.com/gpu")
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackWholeCards || s.message != "" {
		t.Errorf("whole GPUs advertised: state %+v", s)
	}
}

// TestSwitchGPUStacksOffHalfWay (code review M2, owner section 13): the
// setting turned off half way writes nothing, and the node keeps its step,
// marked as paused, out and back; a node the switch never touched shows no
// step.
func TestSwitchGPUStacksOffHalfWay(t *testing.T) {
	r := migOffWritten(t)
	r.stored = map[string][]v1alpha1.UnmanagedNodeStatus{"pool-a": {{Node: stackTestNode, Phase: v1alpha1.NodePhaseUnmanaged,
		GPUStack: v1alpha1.GPUStackMIGOff}}}
	r.on = false
	writes := r.writes()
	r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess)
	r.clock = r.clock.Add(time.Hour)
	s, ok := r.pass()
	if !ok || s.step != v1alpha1.GPUStackMIGOff || !strings.Contains(s.message, "switchGPUStack") || s.back {
		t.Errorf("off half way out: state %+v, %v", s, ok)
	}
	// Back with the setting off: the node stays Returning with its step.
	r.back(v1alpha1.GPUStackMIGOff)
	s, ok = r.pass()
	if !ok || s.step != v1alpha1.GPUStackMIGRestore || !strings.Contains(s.message, "switchGPUStack") || !s.back {
		t.Errorf("off half way back: state %+v, %v", s, ok)
	}
	got := withGPUStack(nil, r.stored["pool-a"], map[string]stackState{stackTestNode: s})
	if len(got) != 1 || got[0].Phase != v1alpha1.NodePhaseReturning || got[0].GPUStack != v1alpha1.GPUStackMIGRestore {
		t.Errorf("published entries %+v, want the node Returning at MIGRestore", got)
	}
	if r.writes() != writes {
		t.Errorf("the switch wrote while off: %v", r.api.bodies[writes:])
	}
	if w := r.warnings(); len(w) != 0 {
		t.Errorf("warnings while off: %q", w)
	}

	// A node outside that the switch never touched: no step while off.
	r = newStackRig(t, map[string]string{v1alpha1.LabelMIGConfig: "all-3g.40gb"})
	r.on = false
	if s, ok := r.pass(); ok {
		t.Errorf("a node never switched got a state while off: %+v", s)
	}
}

// TestSwitchGPUStacksHeldShowsProblem (code review L-2 of the fixes, owner
// decision section 13: "recovery required" stays visible): a node the switch
// holds, here with the setting off, whose step has a problem (MIG Manager
// failed) shows the hold and the problem, with no write and no event.
func TestSwitchGPUStacksHeldShowsProblem(t *testing.T) {
	r := newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole,
		v1alpha1.LabelMIGConfig: v1alpha1.MIGConfigAllDisabled, v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateFailed,
		v1alpha1.LabelDevicePlugin: "false"})
	r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
	r.stored = map[string][]v1alpha1.UnmanagedNodeStatus{"pool-a": {{Node: stackTestNode, Phase: v1alpha1.NodePhaseUnmanaged,
		GPUStack: v1alpha1.GPUStackMIGOff}}}
	r.on = false
	s, ok := r.pass()
	if !ok || s.step != v1alpha1.GPUStackMIGOff || !strings.Contains(s.message, "switchGPUStack") ||
		!strings.Contains(s.message, "; MIG Manager failed") {
		t.Errorf("held with MIG Manager failed: state %+v, %v; want the hold and the problem", s, ok)
	}
	if r.writes() != 0 {
		t.Errorf("the switch wrote while off: %v", r.api.bodies)
	}
	if w := r.warnings(); len(w) != 0 {
		t.Errorf("warnings while off: %q", w)
	}
}

// TestSwitchGPUStacksBackWaitsForPods (code review M2 and M3, D2): a marked
// node back to managed with pods using nvidia.com/gpu is not written, and
// its entry says what it waits for.
func TestSwitchGPUStacksBackWaitsForPods(t *testing.T) {
	r := newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole,
		v1alpha1.LabelMIGConfig: v1alpha1.MIGConfigAllDisabled, v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
		v1alpha1.LabelDevicePlugin: "true"})
	r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
	r.gpus("nvidia.com/gpu")
	r.back(v1alpha1.GPUStackWholeCards)
	r.podsOn(gpuPod("a", corev1.PodRunning, false), gpuPod("b", corev1.PodRunning, false))
	s, ok := r.pass()
	if !ok || s.step != v1alpha1.GPUStackDevicePluginOff || !strings.Contains(s.message, "uses a device-plugin GPU (nvidia.com/gpu, nvidia.com/gpu.shared or nvidia.com/mig-*; 2 now)") || !s.back {
		t.Errorf("pods on the node: state %+v, %v", s, ok)
	}
	if r.writes() != 0 || r.labels()[v1alpha1.LabelDevicePlugin] != "true" {
		t.Errorf("the switch wrote while pods use nvidia.com/gpu: %v", r.api.bodies)
	}
	r.podsOn()
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDevicePluginOff || r.labels()[v1alpha1.LabelDevicePlugin] != "false" {
		t.Errorf("no pod left: state %+v, labels %v", s, r.labels())
	}
}

// TestSwitchGPUStacksBackHeldPolls (E78, decision 90): a marked node going
// back that the switch holds (pods using a device-plugin GPU) or keeps (its
// pods, the node or the reservations unknown) re-checks every gpuStackPoll
// with the switch on, so its step follows soon after the last pod ends; the
// hold stays read only (no wait, no bound, no event), pass after pass, also
// past the step's bound (the outside review of step 15, case 1: no repeated
// warning). With the switch off, or for a node the switch never marked,
// nothing is armed.
func TestSwitchGPUStacksBackHeldPolls(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*stackRig)
		arms  bool
	}{
		{"held by pods", func(r *stackRig) {
			r.podsOn(gpuPod("a", corev1.PodRunning, false), gpuPod("b", corev1.PodRunning, false))
		}, true},
		{"held by pods, switch off", func(r *stackRig) { r.podsOn(gpuPod("a", corev1.PodRunning, false)); r.on = false }, false},
		{"pods unreadable", func(r *stackRig) { r.api.podsErr = errors.New("connection refused") }, true},
		{"node unreadable", func(r *stackRig) { r.api.getErr = errors.New("connection refused") }, true},
		{"reservations unknown", func(r *stackRig) { r.p.reservationsKnown = false }, true},
		{"reservations unknown, switch off", func(r *stackRig) { r.p.reservationsKnown = false; r.on = false }, false},
		{"never marked", func(r *stackRig) {
			delete(r.labels(), v1alpha1.LabelGPUStack)
			delete(r.api.nodes[stackTestNode].Annotations, v1alpha1.AnnotationSavedMIGConfig)
			r.stored["pool-a"][0].GPUStack = ""
			r.podsOn(gpuPod("a", corev1.PodRunning, false))
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := backRig(t)
			tc.setup(r)
			for pass := 1; pass <= 2; pass++ {
				if _, _, armed := r.armedPass(); armed != tc.arms {
					t.Errorf("pass %d: re-check armed %v, want %v", pass, armed, tc.arms)
				}
				if w, ok := r.p.stackWaits[stackTestNode]; ok {
					t.Errorf("pass %d: a held or kept node has a wait (a step bound): %+v", pass, w)
				}
				// The next pass comes after the step's bound.
				r.clock = r.clock.Add(gpuStackBounds[v1alpha1.GPUStackDevicePluginOff] + time.Minute)
			}
			if r.writes() != 0 || len(r.events.Events) != 0 {
				t.Errorf("held or kept for two passes: %d writes, %d events; want none", r.writes(), len(r.events.Events))
			}
		})
	}
}

// TestSwitchGPUStacksBackPodsEnd (E78; the outside review of step 15, case
// 2): two GPU pods hold the switch back; one gone, or the other only
// being deleted (not yet terminal), still holds it, re-checked every
// gpuStackPoll with no write and no warning; the pass after the last one is
// gone or terminal (Succeeded, Failed) turns the device plugin off. The
// passes come 5 minutes apart, so the hold outlasts the step's bound.
func TestSwitchGPUStacksBackPodsEnd(t *testing.T) {
	for _, tc := range []struct {
		name string
		last []corev1.Pod // the node's pods once the last one has ended
	}{
		{"the last deleted", nil},
		{"the last succeeded", []corev1.Pod{gpuPod("b", corev1.PodSucceeded, true)}},
		{"the last failed", []corev1.Pod{gpuPod("b", corev1.PodFailed, false)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := backRig(t)
			for _, step := range []struct {
				what string
				pods []corev1.Pod
				want int
			}{
				{"two pods", []corev1.Pod{gpuPod("a", corev1.PodRunning, false), gpuPod("b", corev1.PodRunning, false)}, 2},
				{"one removed", []corev1.Pod{gpuPod("b", corev1.PodRunning, false)}, 1},
				{"the last terminating", []corev1.Pod{gpuPod("b", corev1.PodRunning, true)}, 1},
			} {
				r.podsOn(step.pods...)
				s, ok, armed := r.armedPass()
				if !ok || !s.back || s.step != v1alpha1.GPUStackDevicePluginOff || !strings.Contains(s.message, fmt.Sprintf("; %d now)", step.want)) {
					t.Errorf("%s: state %+v, %v; want held with %d pods", step.what, s, ok, step.want)
				}
				if !armed {
					t.Errorf("%s: the re-check is not armed: nothing would publish the pods' end", step.what)
				}
				if r.writes() != 0 || r.labels()[v1alpha1.LabelDevicePlugin] != "true" {
					t.Errorf("%s: the switch wrote while a pod uses a GPU: %v", step.what, r.api.bodies)
				}
				r.clock = r.clock.Add(5 * time.Minute)
			}
			r.podsOn(tc.last...)
			s, _, armed := r.armedPass()
			if s.step != v1alpha1.GPUStackDevicePluginOff || s.message != "" || r.labels()[v1alpha1.LabelDevicePlugin] != "false" || r.writes() != 1 {
				t.Errorf("no GPU pod left: state %+v, labels %v, writes %v", s, r.labels(), r.api.bodies)
			}
			if !armed {
				t.Error("no GPU pod left: the device plugin's wait is not re-checked")
			}
			if w := r.warnings(); len(w) != 0 {
				t.Errorf("warnings %q, want none (a hold has no bound)", w)
			}
		})
	}
}

// TestSwitchGPUStacksBackPodListRecovers (E78; the outside review, case 3): a
// pod list that fails keeps the published step, writes nothing and re-checks
// in gpuStackPoll, though pods may be there; the next pass with a working
// list goes on.
func TestSwitchGPUStacksBackPodListRecovers(t *testing.T) {
	r := backRig(t)
	r.podsOn(gpuPod("a", corev1.PodRunning, false))
	r.api.podsErr = errors.New("connection refused")
	s, ok, armed := r.armedPass()
	if !ok || s.step != v1alpha1.GPUStackWholeCards || !s.back || r.writes() != 0 {
		t.Errorf("pods unreadable: state %+v, %v, writes %v; want the published step kept, no write", s, ok, r.api.bodies)
	}
	if !armed {
		t.Error("pods unreadable: the re-check is not armed")
	}
	r.api.podsErr = nil
	r.podsOn()
	if s, _, _ := r.armedPass(); s.step != v1alpha1.GPUStackDevicePluginOff || r.labels()[v1alpha1.LabelDevicePlugin] != "false" {
		t.Errorf("pods readable, none left: state %+v, labels %v", s, r.labels())
	}
}

// TestSwitchGPUStacksBackDevicePluginGPUsBlockMIG (the outside review, case 4):
// once the device plugin is off, a node still advertising a device-plugin GPU
// (nvidia.com/gpu, nvidia.com/gpu.shared, nvidia.com/mig-*) gets no MIG
// restore; when it advertises none, the switch back runs to its end, and the
// pass after it arms no re-check.
func TestSwitchGPUStacksBackDevicePluginGPUsBlockMIG(t *testing.T) {
	for _, gpu := range []string{"nvidia.com/gpu", "nvidia.com/gpu.shared", "nvidia.com/mig-1g.10gb"} {
		t.Run(gpu, func(t *testing.T) {
			r := backRig(t)
			r.label(v1alpha1.LabelDevicePlugin, "false")
			r.gpus(gpu)
			for range 2 {
				s, _, armed := r.armedPass()
				if s.step != v1alpha1.GPUStackDevicePluginOff || r.writes() != 0 || r.labels()[v1alpha1.LabelMIGConfig] != v1alpha1.MIGConfigAllDisabled {
					t.Fatalf("%s advertised: state %+v, labels %v, writes %v; want no MIG restore", gpu, s, r.labels(), r.api.bodies)
				}
				if !armed {
					t.Errorf("%s advertised: the wait is not re-checked", gpu)
				}
			}
			r.gpus()
			for _, step := range []struct {
				what string
				do   func()
				want v1alpha1.GPUStackStep
			}{
				{"no GPU advertised", func() {}, v1alpha1.GPUStackMIGRestore},
				{"MIG Manager applying", func() { r.label(v1alpha1.LabelMIGConfigState, "pending") }, v1alpha1.GPUStackMIGRestore},
				{"MIG Manager done", func() { r.label(v1alpha1.LabelMIGConfigState, v1alpha1.MIGConfigStateSuccess) }, v1alpha1.GPUStackDRAPluginOn},
				{"the DRA plugin publishing", func() { r.slices(true, "mig") }, v1alpha1.GPUStackDRAPluginOn},
			} {
				step.do()
				if s, _, armed := r.armedPass(); s.step != step.want || !armed {
					t.Fatalf("%s: state %+v, re-check armed %v; want %s, armed", step.what, s, armed, step.want)
				}
			}
			_, saved := r.api.nodes[stackTestNode].Annotations[v1alpha1.AnnotationSavedMIGConfig]
			if _, marked := r.labels()[v1alpha1.LabelGPUStack]; marked || saved || r.labels()[v1alpha1.LabelMIGConfig] != "all-3g.40gb" {
				t.Fatalf("the switch back did not end: labels %v, annotations %v", r.labels(), r.api.nodes[stackTestNode].Annotations)
			}
			for pass := 1; pass <= 2; pass++ {
				if s, ok, armed := r.armedPass(); ok || armed || len(r.p.stackWaits) != 0 {
					t.Errorf("pass %d after the end: state %+v, %v, re-check armed %v, waits %v; want none", pass, s, ok, armed, r.p.stackWaits)
				}
			}
		})
	}
}

// TestSwitchGPUStacksUnknownKeepsStep (code review M2, E13): a node, its
// pods or the claims that cannot be read keep the published step; a node
// that is gone is dropped (E14).
func TestSwitchGPUStacksUnknownKeepsStep(t *testing.T) {
	published := v1alpha1.UnmanagedNodeStatus{Node: stackTestNode, Phase: v1alpha1.NodePhaseUnmanaged,
		GPUStack: v1alpha1.GPUStackMIGOff, GPUStackMessage: "a message"}
	for _, tc := range []struct {
		name  string
		setup func(*stackRig)
	}{
		{"node unreadable", func(r *stackRig) { r.api.getErr = errors.New("connection refused") }},
		{"claims unreadable", func(r *stackRig) { r.api.listErr = errors.New("connection refused") }},
		{"pods unreadable", func(r *stackRig) {
			r.back(v1alpha1.GPUStackMIGOff)
			r.label(v1alpha1.LabelGPUStack, v1alpha1.GPUStackWhole)
			r.api.podsErr = errors.New("connection refused")
		}},
		{"reservations unknown", func(r *stackRig) { r.p.reservationsKnown = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newStackRig(t, map[string]string{v1alpha1.LabelMIGConfig: "all-3g.40gb"})
			r.stored = map[string][]v1alpha1.UnmanagedNodeStatus{"pool-a": {published}}
			tc.setup(r)
			r.stored["pool-a"][0].GPUStack, r.stored["pool-a"][0].GPUStackMessage = published.GPUStack, published.GPUStackMessage
			s, ok := r.pass()
			if !ok || s.step != published.GPUStack || s.message != published.GPUStackMessage {
				t.Errorf("state %+v, %v; want the published step kept", s, ok)
			}
			if r.writes() != 0 {
				t.Errorf("wrote on unknown data: %v", r.api.bodies)
			}
		})
	}
	r := newStackRig(t, nil)
	r.stored = map[string][]v1alpha1.UnmanagedNodeStatus{"pool-a": {published}}
	delete(r.api.nodes, stackTestNode)
	if s, ok := r.pass(); ok {
		t.Errorf("a node that is gone kept a state: %+v", s)
	}
}

// TestSwitchGPUStacksRefusedWrite (code review M3): a refused write is the
// entry's message and one Warning event, and nothing is remembered of it.
func TestSwitchGPUStacksRefusedWrite(t *testing.T) {
	r := newStackRig(t, map[string]string{v1alpha1.LabelMIGConfig: "all-3g.40gb", v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess})
	r.api.patchErr = apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, stackTestNode, errors.New("refused by policy"))
	for range 2 {
		s, _ := r.pass()
		if s.step != v1alpha1.GPUStackDRAPluginOff || !strings.Contains(s.message, "could not write the node") {
			t.Errorf("refused write: state %+v", s)
		}
	}
	if w := r.warnings(); len(w) != 1 {
		t.Errorf("warnings %q, want one", w)
	}
	if _, ok := r.labels()[v1alpha1.LabelGPUStack]; ok || len(r.p.migWritten) != 0 {
		t.Errorf("a refused write changed the node or was remembered: %v, %v", r.labels(), r.p.migWritten)
	}
}

// TestSwitchGPUStacksPoolsDisagree (code review M3, part 2 review C2): a
// node one pool lists Unmanaged and another Draining is not written.
func TestSwitchGPUStacksPoolsDisagree(t *testing.T) {
	r := newStackRig(t, map[string]string{v1alpha1.LabelMIGConfig: "all-3g.40gb", v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess})
	r.invs["pool-b"] = &inventory.Pool{Name: "pool-b", Driver: stackTestDriver}
	r.pools["pool-b"] = []v1alpha1.UnmanagedNodeStatus{{Node: stackTestNode, Phase: v1alpha1.NodePhaseDraining, Reservations: 1}}
	if s, ok := r.pass(); ok || r.writes() != 0 {
		t.Errorf("pools disagree: state %+v, %v, writes %v", s, ok, r.api.bodies)
	}
	r.pools["pool-b"][0] = v1alpha1.UnmanagedNodeStatus{Node: stackTestNode, Phase: v1alpha1.NodePhaseUnmanaged}
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDRAPluginOff || r.writes() != 1 {
		t.Errorf("pools agree: state %+v, writes %v", s, r.api.bodies)
	}
}

// TestSwitchGPUStacksPoolWithoutInventory (code review L1, E13): a pool that
// lists the node but has no inventory now (its DeviceClass missing) makes
// its slices and claims unknown: the node is not written this pass.
func TestSwitchGPUStacksPoolWithoutInventory(t *testing.T) {
	r := newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole, v1alpha1.LabelMIGConfig: "all-3g.40gb",
		v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess})
	r.invs = map[string]*inventory.Pool{"pool-a": nil}
	if _, ok := r.pass(); ok || r.writes() != 0 {
		t.Errorf("a pool without inventory: wrote %v", r.api.bodies)
	}
}

// TestSwitchGPUStacksBothFailsTowardOne (code review M1): slices back at
// whole cards turn the device plugin off.
func TestSwitchGPUStacksBothFailsTowardOne(t *testing.T) {
	r := newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole,
		v1alpha1.LabelMIGConfig: v1alpha1.MIGConfigAllDisabled, v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
		v1alpha1.LabelDevicePlugin: "true"})
	r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
	r.gpus("nvidia.com/gpu")
	r.slices(true)
	s, _ := r.pass()
	if r.labels()[v1alpha1.LabelDevicePlugin] != "false" || !strings.Contains(s.message, "both") {
		t.Errorf("both stacks: state %+v, labels %v", s, r.labels())
	}
}

// TestPatchNodeStackBody (security review L5): the patch carries the node's
// uid and version, so a node made again under the same name is not written with a move
// computed for the old one, and only the move's keys.
func TestPatchNodeStackBody(t *testing.T) {
	r := newStackRig(t, map[string]string{v1alpha1.LabelMIGConfig: "all-3g.40gb", v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess})
	r.pass()
	if len(r.api.bodies) != 1 {
		t.Fatalf("bodies %v, want one", r.api.bodies)
	}
	var body map[string]map[string]any
	if err := json.Unmarshal([]byte(r.api.bodies[0]), &body); err != nil {
		t.Fatal(err)
	}
	if len(body) != 1 || body["metadata"]["uid"] != "uid-1" || body["metadata"]["resourceVersion"] != "1" || len(body["metadata"]) != 3 {
		t.Errorf("body %s, want metadata with the uid, the version and the labels only", r.api.bodies[0])
	}
	// The node made again: the next write is refused, not applied to it.
	r.api.nodes[stackTestNode].UID = "uid-2"
	obj := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: stackTestNode, UID: "uid-1"}}
	if err := r.p.patchNodeStack(context.Background(), obj, stackMoveOf(v1alpha1.LabelGPUStack, v1alpha1.GPUStackWhole)); err == nil {
		t.Error("a patch for the old node's uid went through")
	}
}

// stackMoveOf is a move that sets one label.
func stackMoveOf(k, v string) pools.GPUStackMove {
	return pools.GPUStackMove{Step: v1alpha1.GPUStackDRAPluginOff, Labels: map[string]*string{k: &v}}
}

// TestSwitchGPUStacksBackNeedsPublishedLayout (owner note of 18 Dec 2026
// 01:24, item 1): on the way back an empty slice (after a reboot or after
// the MIG restore, E59) is no inventory: the saved layout stays until the
// DRA plugin publishes devices of it.
func TestSwitchGPUStacksBackNeedsPublishedLayout(t *testing.T) {
	r := newStackRig(t, map[string]string{v1alpha1.LabelMIGConfig: "all-3g.40gb",
		v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess, v1alpha1.LabelDevicePlugin: "false"})
	r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
	r.back(v1alpha1.GPUStackDRAPluginOn)
	r.pass()
	r.wait(migSettle) // a restarted controller: how old the success is, is not known
	for _, when := range []string{"after the MIG restore", "after a reboot"} {
		r.slices(true)
		s, _ := r.pass()
		if s.step != v1alpha1.GPUStackDRAPluginOn || r.writes() != 0 {
			t.Errorf("an empty slice %s: state %+v, writes %v", when, s, r.api.bodies)
		}
	}
	r.slices(true, "mig")
	if s, _ := r.pass(); s.step != v1alpha1.GPUStackDRAPluginOn || r.writes() != 1 {
		t.Errorf("MIG devices of the saved layout: state %+v, writes %v", s, r.api.bodies)
	}
	if _, ok := r.api.nodes[stackTestNode].Annotations[v1alpha1.AnnotationSavedMIGConfig]; ok {
		t.Error("the saved layout stayed once its devices were published")
	}
}

// TestSwitchGPUStacksRestartStaleSuccess (owner note of 18 Dec 2026 01:24,
// item 2; code review L4): after a controller restart neither way completes
// silently on a MIG success written before it: out, the device plugin's MIG
// devices hold WholeCards; back, the success counts only after migSettle of
// unbroken looks, and devices of another layout keep the saved layout. Both
// say so in the entry and one Warning event.
func TestSwitchGPUStacksRestartStaleSuccess(t *testing.T) {
	// Out: MIG Manager never applied all-disabled; the controller restarted
	// after the device plugin came on, which advertises MIG devices.
	r := newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole,
		v1alpha1.LabelMIGConfig: v1alpha1.MIGConfigAllDisabled, v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
		v1alpha1.LabelDevicePlugin: "true"})
	r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
	r.pass()
	r.gpus("nvidia.com/mig-3g.40gb")
	for range 3 {
		r.clock = r.clock.Add(time.Hour)
		if s, _ := r.pass(); s.step != v1alpha1.GPUStackDevicePluginOn || !strings.Contains(s.message, "nvidia.com/mig-") {
			t.Errorf("out on a stale success: state %+v", s)
		}
	}
	if w := r.warnings(); len(w) != 1 {
		t.Errorf("out: warnings %q, want one", w)
	}

	// Back: MIG Manager never restored all-3g.40gb; the restarted
	// controller brings the DRA plugin back, which publishes whole GPUs.
	r = newStackRig(t, map[string]string{v1alpha1.LabelGPUStack: v1alpha1.GPUStackWhole,
		v1alpha1.LabelMIGConfig: "all-3g.40gb", v1alpha1.LabelMIGConfigState: v1alpha1.MIGConfigStateSuccess,
		v1alpha1.LabelDevicePlugin: "false"})
	r.annotate(v1alpha1.AnnotationSavedMIGConfig, "all-3g.40gb")
	r.back(v1alpha1.GPUStackMIGRestore)
	r.pass()
	if s := r.wait(migSettle - time.Second); s.step != v1alpha1.GPUStackMIGRestore || r.writes() != 0 {
		t.Fatalf("back on a success of unknown age: state %+v, writes %v", s, r.api.bodies)
	}
	r.clock = r.clock.Add(time.Minute) // a gap: the two minutes start again
	r.pass()
	if s := r.wait(migSettle - time.Second); s.step != v1alpha1.GPUStackMIGRestore || r.writes() != 0 {
		t.Fatalf("back on a success seen with a gap: state %+v, writes %v", s, r.api.bodies)
	}
	if s := r.wait(time.Second); s.step != v1alpha1.GPUStackDRAPluginOn || r.labels()[v1alpha1.LabelGPUStack] != "" {
		t.Fatalf("back on a stale success: state %+v, labels %v", s, r.labels())
	}
	r.slices(true, "gpu", "gpu")
	for range 3 {
		r.clock = r.clock.Add(time.Hour)
		s, _ := r.pass()
		if s.step != v1alpha1.GPUStackDRAPluginOn || !strings.Contains(s.message, "saved layout") || !s.back {
			t.Errorf("back on a stale success: state %+v", s)
		}
	}
	if r.api.nodes[stackTestNode].Annotations[v1alpha1.AnnotationSavedMIGConfig] != "all-3g.40gb" {
		t.Error("the saved layout was dropped on devices of another layout")
	}
	if w := r.warnings(); len(w) != 1 {
		t.Errorf("back: warnings %q, want one", w)
	}
}
