package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/poolguard"
)

// guardObjects are the policy that guards the GPUPoolClasses and its binding,
// with the record; a record without the two states gets those of the objects.
// Neither has an effect.
func guardObjects(rec poolguard.Record) []client.Object {
	about := metav1.ObjectMeta{Name: poolguard.Policy, Generation: 1}
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: about, Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
		MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule:       admissionregistrationv1.Rule{APIGroups: []string{"none.example.com"}, APIVersions: []string{"v1"}, Resources: []string{"nothings"}},
			},
		}}},
		Validations: []admissionregistrationv1.Validation{{Expression: "true"}},
	}}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: about, Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
		PolicyName: poolguard.Policy, ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}}}
	policy.UID, binding.UID = "uid-policy", "uid-binding"
	if rec.Policy == "" {
		rec.Policy, rec.Binding = poolguard.Applied(policy), poolguard.Applied(binding)
	}
	policy.Annotations = map[string]string{poolguard.AnnotationRecord: recordText(rec)}
	return []client.Object{policy, binding}
}

func recordText(rec poolguard.Record) string {
	if rec.Untrusted == nil {
		rec.Untrusted = map[types.UID]int64{}
	}
	text, err := json.Marshal(rec)
	if err != nil {
		panic(err)
	}
	return string(text)
}

// accept is the operator's verdict on the present version of the class.
func accept(class *v1alpha1.GPUPoolClass) {
	class.Status.ObservedGeneration = class.Generation
	class.Status.Accepted = &v1alpha1.PoolClassNodes{AllNodes: class.Spec.AllNodes, Nodes: slices.Sorted(slices.Values(class.Spec.Nodes))}
	meta.SetStatusCondition(&class.Status.Conditions, metav1.Condition{Type: poolguard.ConditionAccepted, Status: metav1.ConditionTrue, Reason: "Accepted"})
}

// refuse is the operator's refusal: the nodes accepted before stay.
func refuse(class *v1alpha1.GPUPoolClass, reason string) {
	class.Status.ObservedGeneration = class.Generation
	meta.SetStatusCondition(&class.Status.Conditions, metav1.Condition{Type: poolguard.ConditionAccepted, Status: metav1.ConditionFalse, Reason: reason})
}

// acceptedClass is the accepted class of a pool of these nodes, of every node
// without one.
func acceptedClass(pool string, generation int64, nodes ...string) *v1alpha1.GPUPoolClass {
	class := &v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: pool, UID: "uid-class", Generation: generation},
		Spec: v1alpha1.GPUPoolClassSpec{Model: "m", AllNodes: len(nodes) == 0, Nodes: nodes}}
	accept(class)
	return class
}

// nodesClient is a controller's client over a slotWorld that also makes and
// deletes, and counts the claims read from the API server.
type nodesClient struct {
	slotClient
	scheme *runtime.Scheme
}

func (c nodesClient) Scheme() *runtime.Scheme { return c.scheme }

func (c nodesClient) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	c.world.mu.Lock()
	_, there := c.world.objs[memKey(obj)]
	c.world.mu.Unlock()
	if there {
		return apierrors.NewAlreadyExists(schema.GroupResource{}, obj.GetName())
	}
	c.world.put(obj)
	return nil
}

func (c nodesClient) Delete(_ context.Context, obj client.Object, opts ...client.DeleteOption) error {
	asked := (&client.DeleteOptions{}).ApplyOptions(opts)
	c.world.mu.Lock()
	defer c.world.mu.Unlock()
	o, ok := c.world.objs[memKey(obj)]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{}, obj.GetName())
	}
	if p := asked.Preconditions; p != nil && (p.UID != nil && *p.UID != o.GetUID() || p.ResourceVersion != nil && *p.ResourceVersion != o.GetResourceVersion()) {
		return apierrors.NewConflict(schema.GroupResource{}, obj.GetName(), errors.New("changed"))
	}
	delete(c.world.objs, memKey(obj))
	return nil
}

// countingReader counts what is read from the API server.
type countingReader struct {
	client.Reader
	claims int
	fail   func(obj client.Object) error
	teams  func() error // before the GPUTeams are listed
}

func (c *countingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*v1alpha1.GPUTeamList); ok && c.teams != nil {
		if err := c.teams(); err != nil {
			return err
		}
	}
	return c.Reader.List(ctx, list, opts...)
}

func (c *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*resourcev1.ResourceClaim); ok {
		c.claims++
	}
	if c.fail != nil {
		if err := c.fail(obj); err != nil {
			return err
		}
	}
	return c.Reader.Get(ctx, key, obj, opts...)
}

// nodesWorld is a controller process with one waiting reservation and its
// claim, made for the nodes given.
type nodesWorld struct {
	*slotWorld
	*slotProcess
	live  *countingReader
	ga    *v1alpha1.GPUReservation
	claim *resourcev1.ResourceClaim
}

func newNodesWorld(t *testing.T, class *v1alpha1.GPUPoolClass, claimNodes ...string) *nodesWorld {
	t.Helper()
	w := newSlotWorld()
	w.put(class, openSettings(slotModelPool))
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{v1alpha1.AddToScheme, corev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	ga := w.request(0)
	claim := buildClaim(ga, slotModelPool, slotModelPool, nil)
	nameCards(claim, slotConfig.namedCards()[slotModelPool].text)
	claim.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(ga, v1alpha1.GroupVersion.WithKind("GPUReservation"))}
	if len(claimNodes) > 0 {
		claim.Annotations = map[string]string{AnnotationNodes: nodesText(claimNodes)}
	}
	w.put(claim)
	n := &nodesWorld{slotWorld: w, slotProcess: w.start("a"), ga: ga}
	n.live = &countingReader{Reader: w.memCluster}
	n.slotProcess.client = nodesClient{slotClient: slotClient{memCluster: n.copy, world: w}, scheme: scheme}
	n.slotProcess.apiReader, n.slots.live = n.live, n.live
	n.recorder = record.NewFakeRecorder(16)
	n.cached(t)
	return n
}

// cached brings the controller's copy up to date, as the cache would have it.
func (n *nodesWorld) cached(t *testing.T) {
	t.Helper()
	n.copy.catchUp(n.slotWorld.memCluster)
	for _, o := range n.copy.objs {
		if c, ok := o.(*resourcev1.ResourceClaim); ok {
			if _, err := trimClaim([]string{slotModelPool})(c); err != nil {
				t.Fatal(err)
			}
			n.claim = c.DeepCopy()
		}
	}
}

func (n *nodesWorld) stored(t *testing.T) *resourcev1.ResourceClaim {
	t.Helper()
	var c resourcev1.ResourceClaim
	switch err := n.slotWorld.Get(t.Context(), client.ObjectKeyFromObject(n.claim), &c); {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		t.Fatal(err)
	}
	return &c
}

func (n *nodesWorld) pod(t *testing.T) *corev1.Pod {
	t.Helper()
	var p corev1.Pod
	switch err := n.slotWorld.Get(t.Context(), client.ObjectKey{Namespace: n.ga.Namespace, Name: AllocationPodName(n.ga.Name)}, &p); {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		t.Fatal(err)
	}
	return &p
}

func longNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("%03d%s", i, strings.Repeat("n", 250))
	}
	return names
}

// TestClaimNodesHash: a claim of the cache and the same one read from the API
// server give one answer, with the longest list too, in whatever order the
// names are; the cache keeps no name; a claim without a list stays as it was.
func TestClaimNodesHash(t *testing.T) {
	names := longNames(256)
	pools := []string{slotModelPool}
	trim := func(c *resourcev1.ResourceClaim) *resourcev1.ResourceClaim {
		t.Helper()
		out, err := trimClaim(pools)(c.DeepCopy())
		if err != nil {
			t.Fatal(err)
		}
		return out.(*resourcev1.ResourceClaim)
	}
	ga := queueAssignment("r", slotModelPool, 0, v1alpha1.PhasePending, "")
	ga.Spec.Memory = sliceOf("20Gi")
	stored := buildClaim(&ga, slotModelPool, slotModelPool, nil)
	plain := trim(stored)
	if h := claimNodesHash(plain); h != "" || plain.Annotations[annotationNodesHash] != "" {
		t.Errorf("a claim without a list has the hash %q, annotations %v", h, plain.Annotations)
	}
	stored.Annotations = map[string]string{AnnotationNodes: nodesText(names)}
	cached := trim(stored)
	switch {
	case claimNodesHash(stored) == "" || claimNodesHash(stored) != claimNodesHash(cached):
		t.Errorf("stored %q, cached %q", claimNodesHash(stored), claimNodesHash(cached))
	case claimNodesHash(trim(cached)) != claimNodesHash(cached):
		t.Error("the cache transform given its own result changes the hash")
	case cached.Annotations[AnnotationNodes] != "":
		t.Error("the cache keeps the names")
	}
	other := slices.Clone(names)
	slices.Reverse(other)
	if nodesHash(other) != nodesHash(names) || nodesText(other) != nodesText(names) {
		t.Error("another order is another list")
	}
	if nodesHash(names[:255]) == nodesHash(names) {
		t.Error("a name less is the same list")
	}
	if nodesHash([]string{"a", "b"}) == nodesHash([]string{"ab"}) {
		t.Error("two names are the same as one")
	}
	// A claim of no pool of ours carries nothing.
	stranger := stored.DeepCopy()
	stranger.Spec.Devices.Requests[0].Exactly.DeviceClassName = "other.example.com"
	if got := trim(stranger); len(got.Annotations) != 0 {
		t.Errorf("a claim of another class keeps %v", got.Annotations)
	}
}

// TestChooseNodes: the claim of a pool of every node is byte for byte the one
// before; one of a pool of chosen nodes has the sorted names, and rules out the
// cards elsewhere when all of them fit.
func TestChooseNodes(t *testing.T) {
	const driver, attribute = "gpu.example.com", "uuid"
	size := resource.MustParse("20Gi")
	card := func(node, id string) inventory.Card {
		return inventory.Card{ID: id, Node: node, Attribute: id, FullSize: resource.MustParse("80Gi"), Health: inventory.HealthOK,
			Sizes: []inventory.Size{{Memory: size, Total: 4, Free: 4}}}
	}
	ga := queueAssignment("r", "p", 0, v1alpha1.PhasePending, "")
	ga.Spec.Memory = sliceOf("20Gi")
	unlisted := func(n int) (cards []inventory.Card) {
		for i := range n {
			cards = append(cards, card("b", fmt.Sprintf("GPU-%04d", i)))
		}
		return cards
	}
	plain := buildClaim(&ga, "p", driver, nil)

	t.Run("no list", func(t *testing.T) {
		got := plain.DeepCopy()
		chooseNodes(got, nil, &inventory.Pool{Unlisted: unlisted(2)}, size, driver, attribute)
		if !equality.Semantic.DeepEqual(got, plain) {
			t.Errorf("the claim changed: %+v", got)
		}
	})
	t.Run("a list", func(t *testing.T) {
		pool := &inventory.Pool{Cards: []inventory.Card{card("a", "GPU-A"), card("a", "GPU-0001")}, Unlisted: append(unlisted(3), inventory.Card{ID: "no attribute", Sizes: unlisted(1)[0].Sizes},
			inventory.Card{ID: "other size", Attribute: "GPU-other-size"})}
		got := plain.DeepCopy()
		chooseNodes(got, []string{"b", "a", "b"}, pool, size, driver, attribute)
		if a := got.Annotations[AnnotationNodes]; a != "a,b" {
			t.Errorf("annotation %q, want a,b", a)
		}
		expr := got.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression
		ruledOut, ok := parseExclusion(expr, CELSelector(driver, size), driver, attribute)
		if !ok || len(ruledOut) != 2 || strings.Contains(expr, "GPU-0001") || strings.Contains(expr, "other-size") {
			t.Errorf("rules out %v (%t): want the two cards of other nodes, not one a chosen node has too", ruledOut, ok)
		}
		if diff := claimMismatch(got, plain, driver, attribute); diff != "" {
			t.Errorf("the claim is a mismatch: %s", diff)
		}
		if why := unsafeUnderMarking(got, nil, CELSelector(driver, size), driver, attribute); why != "" {
			t.Errorf("the claim would be made again: %s", why)
		}
	})
	t.Run("a preferred card", func(t *testing.T) {
		packed := buildClaim(&ga, "p", driver, &cardPreference{Attribute: attribute, Value: "GPU-A"})
		first := packed.Spec.Devices.Requests[0].FirstAvailable[0].Selectors[0].CEL.Expression
		chooseNodes(packed, []string{"a"}, &inventory.Pool{Unlisted: unlisted(1)}, size, driver, attribute)
		req := packed.Spec.Devices.Requests[0].FirstAvailable
		if req[0].Selectors[0].CEL.Expression != first || !strings.Contains(req[len(req)-1].Selectors[0].CEL.Expression, "GPU-0000") {
			t.Errorf("selectors %v, want only the last alternative to rule cards out", req)
		}
	})
	t.Run("all or none", func(t *testing.T) {
		most, n := 0, 0
		for n = 1; n < 2000; n++ {
			got := plain.DeepCopy()
			chooseNodes(got, []string{"a"}, &inventory.Pool{Unlisted: unlisted(n)}, size, driver, attribute)
			expr := got.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression
			if expr == plain.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression {
				break
			}
			if most = len(expr); most > maxSelectorBytes || strings.Count(expr, "GPU-") != n {
				t.Fatalf("%d cards: selector of %d bytes names %d", n, most, strings.Count(expr, "GPU-"))
			}
			if got.Annotations[AnnotationNodes] != "a" {
				t.Fatalf("%d cards: no list on the claim", n)
			}
		}
		if most < maxSelectorBytes-20 || n < 100 {
			t.Errorf("the cards are left out from %d on, at %d bytes; the limit is %d", n, most, maxSelectorBytes)
		}
	})
	t.Run("beside the cards that must be ruled out", func(t *testing.T) {
		bad := card("a", "GPU-BAD")
		bad.Health = inventory.HealthOther
		pool := &inventory.Pool{Cards: []inventory.Card{card("a", "GPU-A"), bad}, Unlisted: unlisted(1)}
		excl := exclusionFor(pool, size, attribute)
		got := buildClaimExcluding(&ga, "p", driver, nil, excl)
		chooseNodes(got, []string{"a"}, pool, size, driver, attribute)
		if why := unsafeUnderMarking(got, excl, CELSelector(driver, size), driver, attribute); why != "" {
			t.Errorf("a card that must be ruled out is not: %s", why)
		}
		if expr := got.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression; !strings.Contains(expr, "GPU-0000") {
			t.Errorf("selector %q", expr)
		}
	})
}

// TestPodNodesHash: only the affinity the controller builds is recognised.
func TestPodNodesHash(t *testing.T) {
	names := []string{"b", "a"}
	with := func(change func(*corev1.Affinity)) *corev1.Pod {
		a := nodeAffinity(names)
		change(a)
		return &corev1.Pod{Spec: corev1.PodSpec{Affinity: a}}
	}
	required := func(a *corev1.Affinity) *corev1.NodeSelector {
		return a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	}
	if h := podNodesHash(with(func(*corev1.Affinity) {})); h != nodesHash(names) {
		t.Errorf("hash %q, want that of the names", h)
	}
	if nodeAffinity(nil) != nil || podNodesHash(&corev1.Pod{}) != "" {
		t.Error("no list has an affinity")
	}
	for name, change := range map[string]func(*corev1.Affinity){
		"another name":  func(a *corev1.Affinity) { required(a).NodeSelectorTerms[0].MatchFields[0].Values[0] = "c" },
		"a name less":   func(a *corev1.Affinity) { required(a).NodeSelectorTerms = required(a).NodeSelectorTerms[1:] },
		"no term":       func(a *corev1.Affinity) { required(a).NodeSelectorTerms = nil },
		"an empty term": func(a *corev1.Affinity) { required(a).NodeSelectorTerms[0].MatchFields = nil },
		"not in": func(a *corev1.Affinity) {
			required(a).NodeSelectorTerms[0].MatchFields[0].Operator = corev1.NodeSelectorOpNotIn
		},
		"nothing required": func(a *corev1.Affinity) { a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = nil },
		"a preference": func(a *corev1.Affinity) {
			a.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution = []corev1.PreferredSchedulingTerm{{Weight: 1}}
		},
		"pods": func(a *corev1.Affinity) { a.PodAffinity = &corev1.PodAffinity{} },
	} {
		if h := podNodesHash(with(change)); h == nodesHash(names) || h == "" {
			t.Errorf("%s: hash %q", name, h)
		}
	}
}

// TestAllocateOnChosenNodes: the allocation pod asks for the nodes of its
// claim, read once from the API server; one that differs from its claim, or that
// the scheduler set aside, is made again.
func TestAllocateOnChosenNodes(t *testing.T) {
	now := time.Unix(1_800_000_100, 0)
	allocate := func(t *testing.T, n *nodesWorld) time.Duration {
		t.Helper()
		after, err := n.allocate(t.Context(), n.ga, n.claim, now, false)
		if err != nil {
			t.Fatal(err)
		}
		return after
	}
	// made is a world whose pod exists, and is in the controller's copy.
	made := func(t *testing.T, change func(*corev1.Pod)) *nodesWorld {
		t.Helper()
		n := newNodesWorld(t, acceptedClass(slotModelPool, 1, "a", "b"), "a", "b")
		allocate(t, n)
		pod := n.pod(t)
		change(pod)
		n.put(pod)
		n.cached(t)
		return n
	}
	aside := func(age time.Duration, node string) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.CreationTimestamp, p.Spec.NodeName = metav1.NewTime(now.Add(-age)), node
			p.Status = corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
				Reason: corev1.PodReasonUnschedulable, Message: "0/2 nodes are available: 2 resourceclaim in the process of being allocated.", LastTransitionTime: metav1.NewTime(now)}}}
		}
	}

	t.Run("no list", func(t *testing.T) {
		n := newNodesWorld(t, acceptedClass(slotModelPool, 1))
		allocate(t, n)
		want := buildAllocationPod(n.ga, n.claim.Name, "", nil)
		if got := n.pod(t); got == nil || !equality.Semantic.DeepEqual(got.Spec, want.Spec) || n.live.claims != 0 {
			t.Errorf("pod %+v, %d reads of the claim; want the pod as without a list, and no read", got, n.live.claims)
		}
	})
	t.Run("the names of the claim", func(t *testing.T) {
		names := longNames(256)
		n := newNodesWorld(t, acceptedClass(slotModelPool, 2, "another"), names...)
		allocate(t, n)
		got := n.pod(t)
		if got == nil || !equality.Semantic.DeepEqual(got.Spec.Affinity, nodeAffinity(names)) {
			t.Fatal("the pod does not ask for the 256 nodes of its claim")
		}
		if terms := got.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms; len(terms) != 256 || len(terms[0].MatchFields[0].Values) != 1 {
			t.Errorf("%d terms", len(terms))
		}
		n.cached(t)
		allocate(t, n)
		if n.live.claims != 1 {
			t.Errorf("%d reads of the claim, want one", n.live.claims)
		}
	})
	t.Run("the claim is another one by now", func(t *testing.T) {
		for name, change := range map[string]func(*nodesWorld){
			"gone": func(n *nodesWorld) { n.drop(n.claim) },
			"made again": func(n *nodesWorld) {
				c := n.stored(t)
				c.UID = "another"
				n.put(c)
			},
			"given another list": func(n *nodesWorld) {
				c := n.stored(t)
				c.Annotations[AnnotationNodes] = "b"
				n.put(c)
			},
		} {
			n := newNodesWorld(t, acceptedClass(slotModelPool, 1, "a"), "a")
			change(n)
			if after := allocate(t, n); after <= 0 || n.pod(t) != nil {
				t.Errorf("%s: pod %v, looks again after %s", name, n.pod(t), after)
			}
		}
	})
	t.Run("stopped after the claim was deleted", func(t *testing.T) {
		for name, affinity := range map[string]*corev1.Affinity{"another list": nodeAffinity([]string{"c"}), "no list": nil} {
			n := made(t, func(p *corev1.Pod) { p.Spec.Affinity = affinity })
			if after := allocate(t, n); after <= 0 || n.pod(t) != nil {
				t.Errorf("%s: the old pod stays, looks again after %s", name, after)
			}
			n.cached(t)
			allocate(t, n)
			if got := n.pod(t); got == nil || podNodesHash(got) != claimNodesHash(n.claim) {
				t.Errorf("%s: the next pod is %+v", name, got)
			}
		}
	})
	t.Run("set aside", func(t *testing.T) {
		n := made(t, aside(29*time.Second, ""))
		if after := allocate(t, n); after != time.Second || n.pod(t) == nil {
			t.Errorf("after 29 seconds: pod there %t, looks again after %s, want one second", n.pod(t) != nil, after)
		}
		n = made(t, aside(30*time.Second, ""))
		if after := allocate(t, n); after <= 0 || n.pod(t) != nil {
			t.Errorf("after 30 seconds: pod there %t, looks again after %s", n.pod(t) != nil, after)
		}
		n = made(t, aside(time.Hour, "a"))
		if allocate(t, n); n.pod(t) == nil {
			t.Error("a pod that is placed was deleted")
		}
		n = made(t, aside(time.Hour, ""))
		placed := n.pod(t)
		placed.Spec.NodeName = "a"
		n.put(placed) // not in the controller's copy yet
		if allocate(t, n); n.pod(t) == nil {
			t.Error("a pod placed meanwhile was deleted")
		}
		n = made(t, func(p *corev1.Pod) {
			aside(time.Hour, "")(p)
			p.Status.Conditions[0].Message = "0/2 nodes are available: 2 cannot allocate all claims."
		})
		if allocate(t, n); n.pod(t) == nil {
			t.Error("a pod that is only waiting was deleted")
		}
	})
}

// TestNodesChanged: a waiting claim is made again when the list in force is
// another one, and only then. A refused edit, one not judged, a copy that is
// behind and a verdict that cannot be relied on leave it, with its UID. In a
// pool being removed a claim without a GPU goes, whatever its list: it would
// hold the pool, and could still get a GPU.
func TestNodesChanged(t *testing.T) {
	class := func(generation int64, nodes ...string) *v1alpha1.GPUPoolClass {
		return acceptedClass(slotModelPool, generation, nodes...)
	}
	edited := func(change func(*v1alpha1.GPUPoolClass)) *v1alpha1.GPUPoolClass {
		c := class(2, "a", "b")
		c.Generation, c.Spec.Nodes = 3, []string{"z"}
		change(c)
		return c
	}
	removed := func(c *v1alpha1.GPUPoolClass) *v1alpha1.GPUPoolClass {
		c.DeletionTimestamp = &metav1.Time{Time: time.Unix(1_800_000_000, 0)}
		return c
	}
	tests := []struct {
		name  string
		class *v1alpha1.GPUPoolClass
		claim []string
		do    func(*testing.T, *nodesWorld)
		again bool
		later bool // stays on another list than the accepted one
	}{
		{name: "the same list", class: class(1, "a", "b"), claim: []string{"a", "b"}},
		{name: "in another order", class: class(1, "b", "a"), claim: []string{"a", "b"}},
		{name: "a node added", class: class(2, "a", "b"), claim: []string{"a"}, again: true},
		{name: "a node removed", class: class(2, "a"), claim: []string{"a", "b"}, again: true},
		{name: "all nodes to chosen ones", class: class(2, "a"), again: true},
		{name: "chosen nodes to all", class: class(2), claim: []string{"a"}, again: true},
		{name: "all nodes", class: class(1)},
		{name: "allocated", class: class(2, "b"), claim: []string{"a"}, do: func(t *testing.T, n *nodesWorld) {
			c := n.stored(t)
			c.Status.Allocation = &resourcev1.AllocationResult{}
			n.put(c)
			n.cached(t)
		}},
		{name: "allocated, and the copy does not show it", class: class(2, "b"), claim: []string{"a"}, again: true, do: func(t *testing.T, n *nodesWorld) {
			c := n.stored(t)
			c.Status.Allocation = &resourcev1.AllocationResult{}
			n.put(c)
		}},
		{name: "an edit refused", class: edited(func(c *v1alpha1.GPUPoolClass) { refuse(c, "Refused") }), claim: []string{"a", "b"}},
		{name: "an edit not judged", class: edited(func(*v1alpha1.GPUPoolClass) {}), claim: []string{"a", "b"}},
		{name: "another list, refused", class: edited(func(c *v1alpha1.GPUPoolClass) { refuse(c, "Refused") }), claim: []string{"a"}, later: true},
		{name: "another list, not judged", class: edited(func(*v1alpha1.GPUPoolClass) {}), claim: []string{"a"}, later: true},
		{name: "a node removed, then an edit refused", class: edited(func(c *v1alpha1.GPUPoolClass) { refuse(c, "Refused") }), claim: []string{"a", "c"}, again: true},
		{name: "a node removed, then an edit not judged", class: edited(func(*v1alpha1.GPUPoolClass) {}), claim: []string{"a", "c"}, again: true},
		{name: "all nodes to chosen ones, then an edit refused", class: edited(func(c *v1alpha1.GPUPoolClass) { refuse(c, "Refused") }), again: true},
		{name: "chosen nodes to all, then an edit refused", class: edited(func(c *v1alpha1.GPUPoolClass) {
			c.Status.Accepted = &v1alpha1.PoolClassNodes{AllNodes: true}
			refuse(c, "Refused")
		}), claim: []string{"a"}, later: true},
		{name: "a list that may be a stranger's", class: edited(func(c *v1alpha1.GPUPoolClass) { refuse(c, poolguard.ReasonWrittenUnprotected) }), claim: []string{"a", "c"}, later: true},
		{name: "a list without a verdict", class: edited(func(c *v1alpha1.GPUPoolClass) { c.Status.Conditions = nil }), claim: []string{"a", "c"}, later: true},
		{name: "a node removed, then an edit refused, and the record trusts nothing", class: edited(func(c *v1alpha1.GPUPoolClass) { refuse(c, "Refused") }), claim: []string{"a", "c"}, later: true, do: func(_ *testing.T, n *nodesWorld) {
			n.put(guardObjects(poolguard.Record{Settled: true, Untrusted: map[types.UID]int64{"uid-class": 3}})...)
		}},
		{name: "nothing accepted", class: edited(func(c *v1alpha1.GPUPoolClass) { c.Status.Accepted = nil }), claim: []string{"a"}, later: true},
		{name: "the pool is being removed", class: removed(edited(func(*v1alpha1.GPUPoolClass) {})), claim: []string{"a"}, again: true},
		{name: "the pool is being removed, the same list", class: removed(class(1, "a")), claim: []string{"a"}, again: true},
		{name: "the pool is being removed, all nodes", class: removed(class(1)), again: true},
		{name: "the pool is being removed, and the verdict is not to be relied on", class: removed(class(2, "a")), claim: []string{"a"}, again: true, do: func(_ *testing.T, n *nodesWorld) {
			n.put(guardObjects(poolguard.Record{Settled: true, Untrusted: map[types.UID]int64{"uid-class": 2}})...)
		}},
		{name: "the pool is gone", class: class(1, "a"), claim: []string{"a"}, again: true, do: func(t *testing.T, n *nodesWorld) {
			n.drop(n.class())
			n.cached(t)
		}},
		{name: "the pool is being removed, allocated", class: removed(class(1, "a")), claim: []string{"a"}, do: func(t *testing.T, n *nodesWorld) {
			c := n.stored(t)
			c.Status.Allocation = &resourcev1.AllocationResult{}
			n.put(c)
			n.cached(t)
		}},
		{name: "the pool is being removed, allocated, and the copy does not show it", class: removed(class(1, "a")), claim: []string{"a"}, again: true, do: func(t *testing.T, n *nodesWorld) {
			c := n.stored(t)
			c.Status.Allocation = &resourcev1.AllocationResult{}
			n.put(c)
		}},
		{name: "the copy shows a pool being removed, made again since", class: removed(class(1, "a")), claim: []string{"a"}, do: func(_ *testing.T, n *nodesWorld) {
			again := class(1, "a")
			again.UID = "uid-again"
			n.put(append(guardObjects(poolguard.Record{Settled: true}), again)...)
		}},
		{name: "a verdict not to be relied on", class: class(2, "forged"), claim: []string{"a"}, later: true, do: func(_ *testing.T, n *nodesWorld) {
			n.put(guardObjects(poolguard.Record{Settled: true, Untrusted: map[types.UID]int64{"uid-class": 2}})...)
		}},
		{name: "the copy is behind", class: class(1, "a"), claim: []string{"b"}, do: func(_ *testing.T, n *nodesWorld) {
			n.put(class(2, "b"))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := newNodesWorld(t, tt.class, tt.claim...)
			if _, err := n.allocate(t.Context(), n.ga, n.claim, time.Now(), false); err != nil {
				t.Fatal(err)
			}
			n.cached(t)
			if tt.do != nil {
				tt.do(t, n)
			}
			before := n.stored(t)
			want := map[bool]time.Duration{tt.again: shortRequeue, tt.later: noCapacityRequeue}[true]
			nodes, again, wait, err := n.nodesChanged(t.Context(), n.ga, n.claim)
			if err != nil || again != tt.again || wait != want {
				t.Fatalf("again %t in %s, %v, want %t in %s", again, wait, err, tt.again, want)
			}
			if !again && n.claim.Status.Allocation == nil && !maps.Equal(nodes, nodeSet(tt.claim)) {
				t.Errorf("the claim is judged by the nodes %v, want its own, %v", nodes, tt.claim)
			}
			after, allocated := n.stored(t), before.Status.Allocation != nil
			if gone := after == nil; gone != (tt.again && !allocated) {
				t.Errorf("the claim is gone: %t", gone)
			} else if !gone && after.UID != before.UID {
				t.Errorf("another claim")
			}
			if gone := n.pod(t) == nil; gone != (tt.again && !allocated) {
				t.Errorf("the pod is gone: %t", gone)
			}
		})
	}
}

// cardsOnAB is what the driver publishes for card GPU-A of node a and card
// GPU-B of node b, each in two slices of 20Gi.
func cardsOnAB() (out []resourcev1.ResourceSlice) {
	for _, c := range [][2]string{{"a", "GPU-A"}, {"b", "GPU-B"}} {
		s := testSlice(slotModelPool, c[0], healthSlices("", cardWhole)[0].Spec.Devices...)
		s.Spec.AllNodes, s.Spec.NodeName = nil, new(c[0])
		for i := range s.Spec.Devices {
			s.Spec.Devices[i].Attributes["parentUUID"] = resourcev1.DeviceAttribute{StringValue: new(c[1])}
			s.Spec.Devices[i].Capacity["memory"] = resourcev1.DeviceCapacity{Value: resource.MustParse("20Gi")}
		}
		out = append(out, *s)
	}
	return out
}

// TestDeviceNumberedOnChosenNodes: a card has the number the portal gives it,
// which counts the cards of the chosen nodes. One on a node that left keeps its
// name.
func TestDeviceNumberedOnChosenNodes(t *testing.T) {
	for _, tt := range []struct {
		name, prev, want string
		nodes            []string
	}{
		{name: "every node", want: "m #2"},
		{name: "its node only", nodes: []string{"b"}, want: "m #1"},
		{name: "a node that left", nodes: []string{"a"}, prev: "old #2, 20Gi slice", want: "old #2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNodesWorld(t, acceptedClass(slotModelPool, 1, tt.nodes...))
			n.cfg.CardAttribute = "parentUUID"
			n.put(&resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: slotModelPool}},
				&v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: slotModelPool}, Spec: v1alpha1.GPUPoolSpec{Enabled: new(true), Default: new(false), DisplayName: "m"}})
			n.cached(t)
			res := resourcev1.DeviceRequestAllocationResult{Driver: slotModelPool, Pool: "b", Device: "gpu-0-p0"}
			if got := n.readableDevice(t.Context(), cardsOnAB(), slotModelPool, "", res, nil, tt.prev); !strings.HasPrefix(got, tt.want) {
				t.Errorf("named %q, want %s", got, tt.want)
			}
		})
	}
}

// TestClaimJudgedByItsOwnNodes: a claim that stays on another list than the
// accepted one is made again for a card it could be placed on, and not for one
// on a node added since. A claim that is right comes back to be looked at.
func TestClaimJudgedByItsOwnNodes(t *testing.T) {
	for down, again := range map[string]bool{"GPU-A": true, "GPU-B": false} {
		t.Run(down+" in maintenance", func(t *testing.T) {
			class := acceptedClass(slotModelPool, 2, "a", "b")
			class.Generation = 3
			refuse(class, "Refused")
			n := newNodesWorld(t, class, "a")
			n.cfg.Pools, n.cfg.CardAttribute = []string{slotModelPool}, "parentUUID"
			n.put(&resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: slotModelPool}},
				&v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: slotModelPool}, Spec: v1alpha1.GPUPoolSpec{Enabled: new(true), Default: new(false), Maintenance: []v1alpha1.CardMaintenance{{Card: down, From: metav1.Now()}}}})
			for _, s := range cardsOnAB() {
				n.put(&s)
			}
			n.cached(t)
			ok, look, err := n.verifyClaim(t.Context(), n.ga, n.claim)
			want := map[bool]time.Duration{true: shortRequeue, false: noCapacityRequeue}[again]
			if err != nil || ok == again || look != want || (n.stored(t) == nil) != again {
				t.Errorf("right %t, looked at again in %s, %v; the claim is gone: %t; want made again %t", ok, look, err, n.stored(t) == nil, again)
			}
		})
	}
}

const guardUnread = "the policy cannot be read"

// guardCases are the states of the protection in which no verdict counts.
var guardCases = map[string]func(*nodesWorld){
	"the policy is missing":  func(n *nodesWorld) { n.drop(guardObjects(poolguard.Record{})[0]) },
	"the binding is missing": func(n *nodesWorld) { n.drop(guardObjects(poolguard.Record{})[1]) },
	"the policy was loosened": func(n *nodesWorld) {
		o := guardObjects(poolguard.Record{Settled: true})[0]
		o.SetGeneration(2)
		n.put(o)
	},
	"the policy was deleted and made again": func(n *nodesWorld) {
		o := guardObjects(poolguard.Record{Settled: true})[0]
		o.SetUID("another")
		n.put(o)
	},
	"the binding was changed": func(n *nodesWorld) {
		o := guardObjects(poolguard.Record{Settled: true})[1]
		o.SetGeneration(2)
		n.put(o)
	},
	"there is no record": func(n *nodesWorld) {
		o := guardObjects(poolguard.Record{Settled: true})[0]
		o.SetAnnotations(nil)
		n.put(o)
	},
	"the record cannot be read": func(n *nodesWorld) {
		o := guardObjects(poolguard.Record{Settled: true})[0]
		o.SetAnnotations(map[string]string{poolguard.AnnotationRecord: "{"})
		n.put(o)
	},
	"the operator has just repaired it": func(n *nodesWorld) { n.put(guardObjects(poolguard.Record{})...) },
	"this version may be a stranger's": func(n *nodesWorld) {
		n.put(guardObjects(poolguard.Record{Settled: true, Untrusted: map[types.UID]int64{"uid-class": 5}})...)
	},
	guardUnread: func(n *nodesWorld) {
		n.live.fail = func(obj client.Object) error {
			if _, ok := obj.(*metav1.PartialObjectMetadata); ok {
				return errNoAnswer
			}
			return nil
		}
	},
}

// TestNoClaimWithoutAVerdict: under the pool's lock, a claim is made only for a
// pool whose present version was accepted, by a verdict that can be relied on.
func TestNoClaimWithoutAVerdict(t *testing.T) {
	enter := func(t *testing.T, n *nodesWorld) error {
		t.Helper()
		turn, _, err := n.enter(t.Context(), n.ga)
		if err == nil {
			turn.done()
		}
		if n.slot() != "" {
			t.Errorf("the slot is taken")
		}
		return err
	}
	waits := func(t *testing.T, err error, told string) {
		t.Helper()
		wantWait(t, "the request", err)
		if err.Error() != told {
			t.Errorf("the request is told %q, want %q", err, told)
		}
	}
	world := func(t *testing.T, change func(*v1alpha1.GPUPoolClass)) *nodesWorld {
		class := acceptedClass(slotModelPool, 5, "a")
		change(class)
		return newNodesWorld(t, class, "a")
	}
	t.Run("accepted", func(t *testing.T) {
		if err := enter(t, world(t, func(*v1alpha1.GPUPoolClass) {})); err != nil {
			t.Error(err)
		}
	})
	t.Run("accepted again after a review", func(t *testing.T) {
		n := world(t, func(c *v1alpha1.GPUPoolClass) { c.Generation = 6; accept(c) })
		guardCases["this version may be a stranger's"](n)
		if err := enter(t, n); err != nil {
			t.Error(err)
		}
	})
	for name, change := range map[string]func(*v1alpha1.GPUPoolClass){
		"never judged":     func(c *v1alpha1.GPUPoolClass) { c.Status = v1alpha1.GPUPoolClassStatus{} },
		"not judged yet":   func(c *v1alpha1.GPUPoolClass) { c.Generation = 6 },
		"refused":          func(c *v1alpha1.GPUPoolClass) { refuse(c, "Refused") },
		"nothing accepted": func(c *v1alpha1.GPUPoolClass) { c.Status.Accepted = nil },
		"an empty list":    func(c *v1alpha1.GPUPoolClass) { c.Status.Accepted = &v1alpha1.PoolClassNodes{} },
		// The verdict was written for a version that did not exist yet.
		"judged ahead of time": func(c *v1alpha1.GPUPoolClass) { c.Status.ObservedGeneration = 6 },
	} {
		t.Run(name, func(t *testing.T) {
			n, told := world(t, change), poolReviewText
			var c v1alpha1.GPUPoolClass
			if err := n.Get(t.Context(), client.ObjectKey{Name: slotModelPool}, &c); err != nil {
				t.Fatal(err)
			}
			if c.Status.ObservedGeneration != c.Generation {
				told = poolChangingText
			}
			waits(t, enter(t, n), told)
		})
	}
	for name, change := range guardCases {
		t.Run(name, func(t *testing.T) {
			n := world(t, func(*v1alpha1.GPUPoolClass) {})
			change(n)
			told := poolReviewText
			if name == guardUnread {
				told = poolUncheckedText
			}
			waits(t, enter(t, n), told)
			t.Cleanup(func() { poolRequestsHeld.DeleteLabelValues(slotModelPool) })
			if err := n.tendSlot(t.Context(), slotModelPool); err != nil {
				t.Fatal(err)
			}
			var m dto.Metric
			if err := poolRequestsHeld.WithLabelValues(slotModelPool).Write(&m); err != nil {
				t.Fatal(err)
			}
			if m.GetGauge().GetValue() != 1 {
				t.Error("the metric of the alert says that the pool places requests")
			}
		})
	}
	// A verdict written ahead by a stranger comes true with the administrator's
	// own review, whether the operator runs or not: the record has it.
	t.Run("forged for the next version, then a review", func(t *testing.T) {
		n := world(t, func(c *v1alpha1.GPUPoolClass) {
			c.Status.Accepted, c.Status.ObservedGeneration, c.Generation = &v1alpha1.PoolClassNodes{Nodes: []string{"forged"}}, 6, 6
		})
		guardCases["the policy was loosened"](n)
		waits(t, enter(t, n), poolReviewText) // the operator is down
		n.put(guardObjects(poolguard.Record{Settled: true, Untrusted: map[types.UID]int64{"uid-class": 6}})...)
		waits(t, enter(t, n), poolReviewText) // it has seen the gap
	})
}

// TestLongerHold: what holds a longer reservation in a managed pool.
func TestLongerHold(t *testing.T) {
	running := func(node string) func(*v1alpha1.GPUReservation) {
		return func(ga *v1alpha1.GPUReservation) { ga.Status.Device, ga.Status.Node = "gpu-0", node }
	}
	waiting := func(*v1alpha1.GPUReservation) {}
	class := func(change func(*v1alpha1.GPUPoolClass), nodes ...string) *v1alpha1.GPUPoolClass {
		c := acceptedClass(slotModelPool, 5, nodes...)
		change(c)
		return c
	}
	asIs := func(*v1alpha1.GPUPoolClass) {}
	tests := []struct {
		name  string
		class *v1alpha1.GPUPoolClass
		ga    func(*v1alpha1.GPUReservation)
		want  string
	}{
		{name: "on a node of the list", class: class(asIs, "a", "b"), ga: running("b")},
		{name: "on a node that left", class: class(asIs, "a"), ga: running("b"), want: nodeLeftHold},
		{name: "on a node not known", class: class(asIs, "a"), ga: running(""), want: nodeUnknownHold},
		{name: "waiting", class: class(asIs, "a"), ga: waiting},
		{name: "every node, node not known", class: class(asIs), ga: running("")},
		{name: "an edit refused", class: class(func(c *v1alpha1.GPUPoolClass) { c.Spec.Nodes = []string{"z"}; refuse(c, "Refused") }, "a"), ga: running("a")},
		{name: "an edit refused, node left before", class: class(func(c *v1alpha1.GPUPoolClass) { refuse(c, "Refused") }, "a"), ga: running("b"), want: nodeLeftHold},
		{name: "an edit not judged", class: class(func(c *v1alpha1.GPUPoolClass) { c.Generation = 6 }, "a"), ga: running("a")},
		{name: "written while unprotected", class: class(func(c *v1alpha1.GPUPoolClass) { refuse(c, poolguard.ReasonWrittenUnprotected) }, "a"), ga: running("a"), want: poolReviewHold},
		{name: "the used names are lost", class: class(func(c *v1alpha1.GPUPoolClass) { refuse(c, poolguard.ReasonUsedNamesLost) }, "a"), ga: running("a"), want: poolReviewHold},
		{name: "a list without a verdict", class: class(func(c *v1alpha1.GPUPoolClass) { c.Status.Conditions = nil }, "a"), ga: running("a"), want: poolReviewHold},
		{name: "nothing accepted", class: class(func(c *v1alpha1.GPUPoolClass) { c.Status.Accepted = nil }, "a"), ga: running("a"), want: poolReviewHold},
		{name: "being removed", class: class(func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = &metav1.Time{Time: time.Now()} }, "a"), ga: running("a"),
			want: "pool " + slotModelPool + " is being removed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := newNodesWorld(t, tt.class, "a")
			tt.ga(n.ga)
			if got := n.longerHold(t.Context(), n.ga, poolRulesState{}); got != tt.want {
				t.Errorf("held by %q, want %q", got, tt.want)
			}
		})
	}
	for name, change := range guardCases {
		t.Run(name, func(t *testing.T) {
			n := newNodesWorld(t, class(asIs, "a"), "a")
			change(n)
			running("a")(n.ga)
			want := poolReviewHold
			if name == guardUnread {
				want = poolUncheckedHold
			}
			if got := n.longerHold(t.Context(), n.ga, poolRulesState{}); got != want {
				t.Errorf("held by %q, want %q", got, want)
			}
		})
	}
	t.Run("the class cannot be read", func(t *testing.T) {
		n := newNodesWorld(t, class(asIs, "a"), "a")
		n.live.fail = func(client.Object) error { return errNoAnswer }
		running("a")(n.ga)
		if got := n.longerHold(t.Context(), n.ga, poolRulesState{}); got != poolUncheckedHold {
			t.Errorf("held by %q, want %q", got, poolUncheckedHold)
		}
	})
	t.Run("a pool without a GPUPoolClass", func(t *testing.T) {
		n := newNodesWorld(t, class(asIs, "a"), "a")
		n.slots = nil
		running("b")(n.ga)
		if got := n.longerHold(t.Context(), n.ga, poolRulesState{}); got != "" {
			t.Errorf("held by %q", got)
		}
	})
}

// TestAsksForLonger: only what makes a reservation longer is asked about; a
// shorter one and one already settled never wait for the pool.
func TestAsksForLonger(t *testing.T) {
	ga := func(d time.Duration, change func(*v1alpha1.GPUReservation)) *v1alpha1.GPUReservation {
		g := queueAssignment("r", slotModelPool, 0, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
		g.Generation = 2
		g.Spec.Duration = &metav1.Duration{Duration: d}
		g.Status.ObservedGeneration = 1
		g.Status.ExpiresAt = &metav1.Time{Time: g.CreationTimestamp.Add(time.Hour)}
		if change != nil {
			change(&g)
		}
		return &g
	}
	decided := func(d v1alpha1.ApprovalDecision) func(*v1alpha1.GPUReservation) {
		return func(g *v1alpha1.GPUReservation) {
			g.Spec.Kind, g.Spec.Approval = v1alpha1.KindLifetime, &v1alpha1.Approval{Decision: d}
		}
	}
	for _, tt := range []struct {
		name string
		ga   *v1alpha1.GPUReservation
		want bool
	}{
		{"longer", ga(2*time.Hour, nil), true},
		{"shorter", ga(30*time.Minute, nil), false},
		{"the same", ga(time.Hour, nil), false},
		{"longer, settled", ga(2*time.Hour, func(g *v1alpha1.GPUReservation) { g.Status.ObservedGeneration = 2 }), false},
		{"no expiry yet", ga(2*time.Hour, func(g *v1alpha1.GPUReservation) { g.Status.ExpiresAt = nil }), false},
		{"a Lifetime approved", ga(time.Hour, decided(v1alpha1.DecisionApproved)), true},
		{"a Lifetime refused", ga(time.Hour, decided("Refused")), false},
	} {
		if got := asksForLonger(tt.ga, 24*time.Hour, nil); got != tt.want {
			t.Errorf("%s: %t, want %t", tt.name, got, tt.want)
		}
	}
}

// TestPoolClassChanged: the slot, written twice per claim, wakes nobody.
func TestPoolClassChanged(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*v1alpha1.GPUPoolClass)
		want   bool
	}{
		{"the slot", func(c *v1alpha1.GPUPoolClass) {
			c.Status.Allocation = &v1alpha1.PoolAllocation{Controller: "a", Slot: &v1alpha1.PoolAllocationSlot{Name: "r"}}
		}, false},
		{"an edit", func(c *v1alpha1.GPUPoolClass) { c.Generation++ }, true},
		{"judged", func(c *v1alpha1.GPUPoolClass) { c.Status.ObservedGeneration++ }, true},
		{"refused", func(c *v1alpha1.GPUPoolClass) { refuse(c, "Refused") }, true},
		{"other nodes", func(c *v1alpha1.GPUPoolClass) { c.Status.Accepted.Nodes = []string{"b"} }, true},
		{"no nodes", func(c *v1alpha1.GPUPoolClass) { c.Status.Accepted = nil }, true},
	} {
		o := acceptedClass("p", 1, "a")
		n := o.DeepCopy()
		tt.change(n)
		if got := poolClassChanged(o, n); got != tt.want {
			t.Errorf("%s: %t, want %t", tt.name, got, tt.want)
		}
	}
}
