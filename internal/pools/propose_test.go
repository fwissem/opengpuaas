package pools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/poolguard"
)

// proposeWorld is a cluster with cards of both models on three nodes, an
// installation, and the protection in place. That the operator says the same
// of the same cluster is TestProposeAsOperator in internal/operator.
type proposeWorld struct {
	t *testing.T
	ClusterState
	used      []UsedPoolName
	untrusted map[types.UID]int64
	unsettled bool
}

func newProposeWorld(t *testing.T) *proposeWorld {
	w := &proposeWorld{t: t, untrusted: map[types.UID]int64{}}
	w.Install = &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName, UID: "uid-install", Generation: 1}}
	w.Install.Status.AppliedSpec = &v1alpha1.OpenGPUaaSSpec{}
	for _, n := range []string{"n1", "n2", "n3"} {
		w.Slices = append(w.Slices, cardsOn(n, "gpu.example.com", cardA, cardB))
	}
	return w
}

func cardsOn(node, driver string, models ...string) resourcev1.ResourceSlice {
	s := resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: driver + "-" + node}}
	s.Spec = resourcev1.ResourceSliceSpec{Driver: driver, NodeName: ptr.To(node), Pool: resourcev1.ResourcePool{Name: node, Generation: 1, ResourceSliceCount: 1}}
	for i, m := range models {
		s.Spec.Devices = append(s.Spec.Devices, resourcev1.Device{Name: fmt.Sprintf("gpu-%d", i),
			Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"model": {StringValue: ptr.To(m)}},
			Capacity:   map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse("80Gi")}}})
	}
	return s
}

// pool adds a class a second younger than the one before; accepted: it has its
// nodes, its name is noted, and it is open with its DeviceClass.
func (w *proposeWorld) pool(name string, accepted bool, nodes ...string) *v1alpha1.GPUPoolClass {
	n := len(w.Classes) + 1
	c := v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), Generation: 1,
		CreationTimestamp: metav1.NewTime(time.Date(2026, 12, 26, 0, 0, n, 0, time.UTC))}}
	c.Spec.Model, c.Spec.Nodes = cardA, nodes
	if accepted {
		c.Finalizers = []string{PoolClassFinalizer}
		c.Status.ObservedGeneration, c.Status.Accepted = 1, &v1alpha1.PoolClassNodes{Nodes: nodes}
		c.Status.Conditions = []metav1.Condition{{Type: poolguard.ConditionAccepted, Status: metav1.ConditionTrue, Reason: ReasonPoolAccepted}}
		w.used = append(w.used, UsedPoolName{Name: name, UID: c.UID, Model: cardA, Driver: "gpu.example.com", Made: true})
		dc, err := ManagedPool{Name: name, UID: c.UID, Driver: "gpu.example.com", Attribute: "model", Model: cardA}.DeviceClass()
		if err != nil {
			w.t.Fatal(err)
		}
		w.DeviceClasses = append(w.DeviceClasses, *dc)
	}
	w.Classes = append(w.Classes, c)
	return &w.Classes[n-1]
}

// propose writes the names and the record on the policy and its binding, and asks.
func (w *proposeWorld) propose(c PoolCandidate) (PoolProposal, error) {
	w.t.Helper()
	w.Policy, w.Binding = &unstructured.Unstructured{Object: map[string]any{}}, &unstructured.Unstructured{Object: map[string]any{}}
	names, err := UsedPoolNamesText(w.used)
	if err != nil {
		w.t.Fatal(err)
	}
	for i, u := range []*unstructured.Unstructured{w.Policy, w.Binding} {
		u.SetUID(types.UID(fmt.Sprint("uid-guard-", i)))
		u.SetGeneration(1)
		u.SetAnnotations(map[string]string{AnnotationUsedPoolNames: names})
	}
	record, err := json.Marshal(poolguard.Record{Policy: poolguard.Applied(w.Policy), Binding: poolguard.Applied(w.Binding), Settled: !w.unsettled, Untrusted: w.untrusted})
	if err != nil {
		w.t.Fatal(err)
	}
	w.Policy.SetAnnotations(map[string]string{AnnotationUsedPoolNames: names, poolguard.AnnotationRecord: string(record)})
	return Propose(w.t.Context(), w.ClusterState, c)
}

func newOn(nodes ...string) PoolCandidate {
	return PoolCandidate{Name: "new", Model: cardA, Nodes: v1alpha1.PoolClassNodes{Nodes: nodes}}
}

func changeTo(name string, nodes ...string) PoolCandidate {
	return PoolCandidate{UID: types.UID("uid-" + name), Name: name, Nodes: v1alpha1.PoolClassNodes{Nodes: nodes}}
}

func TestPropose(t *testing.T) {
	t.Parallel()
	many := func(n int) []UsedPoolName {
		var out []UsedPoolName
		for i := range n {
			out = append(out, UsedPoolName{Name: fmt.Sprintf("old-%d", i), UID: types.UID(fmt.Sprintf("uid-old-%d", i))})
		}
		return out
	}
	for _, tt := range []struct {
		name  string
		setup func(w *proposeWorld)
		ask   PoolCandidate
		want  string // the reason
		cards int    // on the nodes asked for; 0: not good
	}{
		{"new", nil, newOn("n1", "n2"), ReasonPoolPreparing, 2},
		{"new, every node", nil, PoolCandidate{Name: "new", Model: cardA, Nodes: v1alpha1.PoolClassNodes{AllNodes: true}}, ReasonPoolPreparing, 3},
		{"new, on a node without cards", nil, newOn("n1", "n9"), ReasonPoolPreparing, 1},
		{"new, no nodes", nil, newOn(), ReasonPoolNodesNotSaid, 0},
		{"new, nobody publishes the model", func(w *proposeWorld) { w.Slices = nil }, newOn("n1"), ReasonPoolModelNotPublished, 0},
		// The candidate must not pass for the class without UID that a name of a
		// pool made by hand is noted with.
		{"new, the name of a pool once made by hand", func(w *proposeWorld) { w.used = []UsedPoolName{{Name: "new"}} }, newOn("n1"), ReasonPoolNameUsedBefore, 0},
		{"new, a name used before", func(w *proposeWorld) { w.used = []UsedPoolName{{Name: "new", UID: "uid-gone", Model: cardA}} }, newOn("n1"), ReasonPoolNameUsedBefore, 0},
		{"new, the name of a pool there is", func(w *proposeWorld) { w.pool("new", false, "n2") }, newOn("n1"), ReasonPoolNameTaken, 0},
		{"new, made by hand", func(w *proposeWorld) { w.Install.Spec.Pools = []string{"new"} }, newOn("n1"), ReasonPoolNameTaken, 0},
		{"new, a protected name", func(w *proposeWorld) { w.Install.Spec.ProtectedDeviceClasses = []string{"new"} }, newOn("n1"), ReasonPoolNameTaken, 0},
		{"new, a DeviceClass of somebody else", func(w *proposeWorld) { w.DeviceClasses = []resourcev1.DeviceClass{class("new", "true")} }, newOn("n1"), ReasonPoolNameTaken, 0},
		{"new, 32 pools", func(w *proposeWorld) {
			for i := range MaxPools {
				w.Install.Spec.Pools = append(w.Install.Spec.Pools, fmt.Sprintf("hand-%d", i))
			}
		}, newOn("n1"), ReasonPoolTooMany, 0},
		{"new, 256 names", func(w *proposeWorld) { w.used = many(MaxUsedPoolNames) }, newOn("n1"), ReasonPoolNamesExhausted, 0},
		{"new, the last name", func(w *proposeWorld) { w.used = many(MaxUsedPoolNames - 1) }, newOn("n1"), ReasonPoolPreparing, 1},
		{"new, the node of another pool", func(w *proposeWorld) { w.pool("a", true, "n1") }, newOn("n1"), ReasonPoolNodeTaken, 0},
		// The candidate is the youngest: an older pool that has no answer yet
		// comes first.
		{"new, the node an older pool waits for", func(w *proposeWorld) { w.pool("z", false, "n1") }, newOn("n1"), ReasonPoolNodeTaken, 0},
		{"new, the node of a pool that only another tool holds", func(w *proposeWorld) {
			c := w.pool("a", true, "n1")
			c.DeletionTimestamp, c.Finalizers = &metav1.Time{Time: time.Unix(1, 0)}, []string{"example.com/other"}
			w.DeviceClasses = nil
		}, newOn("n1"), ReasonPoolPreparing, 1},
		{"new, the node of a pool whose DeviceClass is left", func(w *proposeWorld) {
			c := w.pool("a", true, "n1")
			c.DeletionTimestamp, c.Finalizers = &metav1.Time{Time: time.Unix(1, 0)}, []string{"example.com/other"}
		}, newOn("n1"), ReasonPoolNodeTaken, 0},
		{"new, the node of a pool being removed", func(w *proposeWorld) {
			w.pool("a", true, "n1").DeletionTimestamp = &metav1.Time{Time: time.Unix(1, 0)}
			w.DeviceClasses = nil
		}, newOn("n1"), ReasonPoolNodeTaken, 0},
		{"new, protection not settled", func(w *proposeWorld) { w.unsettled = true }, newOn("n1"), ReasonPoolUnprotectedWrite, 0},
		{"new, install object not reviewed", func(w *proposeWorld) { w.Install.Status.UntrustedGeneration = 1 }, newOn("n1"), ReasonPoolInstallUntrusted, 0},
		{"new, install object reviewed", func(w *proposeWorld) { w.Install.Generation, w.Install.Status.UntrustedGeneration = 2, 1 }, newOn("n1"), ReasonPoolPreparing, 1},
		{"new, not installed", func(w *proposeWorld) { w.Install = nil }, newOn("n1"), ReasonPoolWaitingForInstall, 0},
		{"new, a way around", func(w *proposeWorld) {
			w.DeviceClasses = []resourcev1.DeviceClass{class("vendor", `device.driver == "gpu.example.com"`)}
		}, newOn("n1"), ReasonUnprotectedDeviceClasses, 0},
		{"new, the way around is protected in the spec only", func(w *proposeWorld) {
			w.DeviceClasses = []resourcev1.DeviceClass{class("vendor", `device.driver == "gpu.example.com"`)}
			w.Install.Spec.ProtectedDeviceClasses = []string{"vendor"}
		}, newOn("n1"), ReasonUnprotectedDeviceClasses, 0},
		{"new, the way around is acknowledged", func(w *proposeWorld) {
			w.DeviceClasses = []resourcev1.DeviceClass{class("vendor", `device.attributes["x.example.com"].kind == "network"`)}
			w.Install.Spec.AcknowledgedDeviceClasses = []string{"vendor"}
		}, newOn("n1"), ReasonPoolPreparing, 1},

		{"change", func(w *proposeWorld) { w.pool("a", true, "n1") }, changeTo("a", "n1", "n2"), ReasonPoolAccepted, 2},
		// A change raises the generation: that is what makes the spec trusted.
		{"change, not reviewed before", func(w *proposeWorld) {
			w.pool("a", true, "n1")
			w.untrusted["uid-a"] = 1
		}, changeTo("a", "n2"), ReasonPoolAccepted, 1},
		{"change, protection not settled", func(w *proposeWorld) {
			w.pool("a", true, "n1")
			w.unsettled = true
		}, changeTo("a", "n2"), ReasonPoolUnprotectedWrite, 0},
		{"change to the node of another pool", func(w *proposeWorld) {
			w.pool("a", true, "n1")
			w.pool("b", true, "n2")
		}, changeTo("a", "n1", "n2"), ReasonPoolNodeTaken, 0},
		{"change of a pool that is not open yet", func(w *proposeWorld) {
			w.pool("a", true, "n1").Status.Conditions[0].Status = metav1.ConditionFalse
		}, changeTo("a", "n2"), ReasonPoolPreparing, 1},
		{"change of a pool whose DeviceClass is gone", func(w *proposeWorld) {
			w.pool("a", true, "n1")
			w.DeviceClasses = nil
		}, changeTo("a", "n2"), ReasonPoolPreparing, 1},
		// The change does not make it, and the operator applies the change.
		{"change, a way around", func(w *proposeWorld) {
			w.pool("a", true, "n1")
			w.DeviceClasses = append(w.DeviceClasses, class("vendor", `device.driver == "gpu.example.com"`))
		}, changeTo("a", "n2"), ReasonUnprotectedDeviceClasses, 1},
		{"change of a pool being removed", func(w *proposeWorld) {
			w.pool("a", true, "n1").DeletionTimestamp = &metav1.Time{Time: time.Unix(1, 0)}
		}, changeTo("a", "n2"), ReasonPoolBeingRemoved, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := newProposeWorld(t)
			if tt.setup != nil {
				tt.setup(w)
			}
			before := slices.Clone(w.Classes)
			got, err := w.propose(tt.ask)
			if err != nil {
				t.Fatal(err)
			}
			if got.Verdict.Reason != tt.want || got.Verdict.Message == "" || got.Verdict.Name != tt.ask.Name || got.Good() != (tt.cards > 0) {
				t.Errorf("good %v, %+v, want %s", got.Good(), got.Verdict, tt.want)
			}
			cards := 0
			if got.Cards != nil {
				cards = len(got.Cards.Cards)
				if len(got.Cards.Sizes) != 1 || got.Cards.Sizes[0].Total != cards || got.Cards.Model != cardA {
					t.Errorf("cards %+v, want %d of 80Gi", got.Cards, cards)
				}
			}
			if cards != tt.cards {
				t.Errorf("%d cards, want %d", cards, tt.cards)
			}
			if !equality.Semantic.DeepEqual(before, w.Classes) {
				t.Error("the classes given were changed")
			}
		})
	}
}

// TestProposeUnprotected: with the policy or its binding missing or changed,
// every class counts as written without them.
func TestProposeUnprotected(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]func(*ClusterState){
		"no policy":       func(s *ClusterState) { s.Policy = nil },
		"no binding":      func(s *ClusterState) { s.Binding = nil },
		"changed binding": func(s *ClusterState) { s.Binding.SetGeneration(2) },
		"no record":       func(s *ClusterState) { s.Policy.SetAnnotations(s.Binding.GetAnnotations()) },
	} {
		w := newProposeWorld(t)
		w.pool("a", true, "n1")
		if _, err := w.propose(newOn("n2")); err != nil {
			t.Fatal(err)
		}
		lose(&w.ClusterState)
		for _, c := range []PoolCandidate{newOn("n2"), changeTo("a", "n2")} {
			got, err := Propose(t.Context(), w.ClusterState, c)
			if err != nil || got.Good() || got.Cards != nil || got.Verdict.Reason != ReasonPoolUnprotectedWrite {
				t.Errorf("%s, %s: %+v, %v", name, c.Name, got.Verdict, err)
			}
		}
	}
	w := newProposeWorld(t)
	w.pool("a", true, "n1")
	if _, err := w.propose(newOn("n2")); err != nil {
		t.Fatal(err)
	}
	w.Policy, w.Binding = nil, nil
	if got, err := Propose(t.Context(), w.ClusterState, newOn("n2")); err != nil || got.Verdict.Reason != ReasonPoolNamesLost {
		t.Errorf("both gone: %+v, %v", got.Verdict, err)
	}
}

// TestProposeNoVerdict: what cannot be told is said in words, and is never a
// verdict, also where a part of the answer is known.
func TestProposeNoVerdict(t *testing.T) {
	t.Parallel()
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tt := range []struct {
		name  string
		ctx   context.Context
		setup func(*proposeWorld)
		ask   PoolCandidate
		want  string
	}{
		{"half published", t.Context(), func(w *proposeWorld) { w.Slices[1].Spec.Pool.ResourceSliceCount = 2 }, newOn("n1"),
			"Driver gpu.example.com is still publishing the cards of node n2. The pool is judged when that is done."},
		{"half published, and refused anyway", t.Context(), func(w *proposeWorld) {
			w.Slices[1].Spec.Pool.ResourceSliceCount = 2
			w.Install.Spec.Pools = []string{"new"}
		}, newOn("n1"), "is still publishing the cards of node n2"},
		{"half published, a pool in use", t.Context(), func(w *proposeWorld) {
			w.pool("a", true, "n1")
			w.Slices[1].Spec.Pool.ResourceSliceCount = 2
		}, changeTo("a", "n2"), "is still publishing the cards of node n2"},
		{"half published, and the pool exists", t.Context(), func(w *proposeWorld) {
			w.pool("new", true, "n1")
			w.Slices[1].Spec.Pool.ResourceSliceCount = 2
		}, newOn("n1"), "is still publishing the cards of node n2"},
		{"the pool is gone", t.Context(), nil, changeTo("a", "n1"), "The pool is not there any more."},
		{"cut short", ended, nil, newOn("n1"), "canceled"},
	} {
		w := newProposeWorld(t)
		if tt.setup != nil {
			tt.setup(w)
		}
		if _, err := w.propose(newOn("n3")); tt.name == "cut short" && err != nil {
			t.Fatal(err)
		} // it writes the policy
		got, err := Propose(tt.ctx, w.ClusterState, tt.ask)
		var none *NoVerdictError
		if !errors.As(err, &none) || !strings.Contains(none.Why, tt.want) || got.Good() || got.Cards != nil || got.Verdict.Reason != "" {
			t.Errorf("%s: %+v, %v, want %q", tt.name, got, err, tt.want)
		}
	}
}

// TestProposeNoDriver: a pool noted without its driver may be changed, and
// nobody can tell its cards.
func TestProposeNoDriver(t *testing.T) {
	t.Parallel()
	w := newProposeWorld(t)
	w.pool("a", true, "n1")
	w.used[0].Driver = ""
	if got, err := w.propose(changeTo("a", "n2")); err != nil || !got.Good() || got.Verdict.Reason != ReasonPoolPreparing || got.Cards != nil {
		t.Errorf("%+v, %v", got, err)
	}
}

// TestProposeSameNodes: the same nodes are no write, so the generation that
// nobody reviewed stays, and the operator goes on refusing it.
func TestProposeSameNodes(t *testing.T) {
	t.Parallel()
	every := PoolCandidate{UID: "uid-a", Name: "a", Nodes: v1alpha1.PoolClassNodes{AllNodes: true}}
	for _, tt := range []struct {
		name string
		all  bool
		ask  PoolCandidate
		want string
	}{
		{"same list", false, changeTo("a", "n1", "n2"), ReasonPoolUnprotectedWrite},
		{"another order", false, changeTo("a", "n2", "n1"), ReasonPoolUnprotectedWrite},
		{"every node again", true, every, ReasonPoolUnprotectedWrite},
		{"one node less", false, changeTo("a", "n1"), ReasonPoolAccepted},
		{"from a list to every node", false, every, ReasonPoolAccepted},
	} {
		w := newProposeWorld(t)
		c := w.pool("a", true, "n1", "n2")
		if tt.all {
			c.Spec.AllNodes, c.Spec.Nodes = true, nil
			c.Status.Accepted = &v1alpha1.PoolClassNodes{AllNodes: true}
		}
		w.untrusted["uid-a"] = 1
		if got, err := w.propose(tt.ask); err != nil || got.Verdict.Reason != tt.want || got.Good() != (tt.want == ReasonPoolAccepted) {
			t.Errorf("%s: good %v, %+v, %v, want %s", tt.name, got.Good(), got.Verdict, err, tt.want)
		}
	}
}
