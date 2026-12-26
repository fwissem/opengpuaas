package operator

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// cluster is what the portal reads of this cluster.
func (g *poolRig) cluster() pools.ClusterState {
	g.t.Helper()
	var s pools.ClusterState
	var classes v1alpha1.GPUPoolClassList
	var deviceClasses resourcev1.DeviceClassList
	var published resourcev1.ResourceSliceList
	cr, err := g.r.installObject(g.t.Context())
	if err = errors.Join(err, g.List(g.t.Context(), &classes), g.List(g.t.Context(), &deviceClasses), g.List(g.t.Context(), &published)); err != nil {
		g.t.Fatal(err)
	}
	s.Classes, s.Install, s.DeviceClasses, s.Slices = classes.Items, cr, deviceClasses.Items, published.Items
	if u := g.objs[vap+"/"+PoolClassProtectionPolicy]; u != nil {
		s.Policy = u.DeepCopy()
	}
	if u := g.objs[vapBinding+"/"+PoolClassProtectionPolicy]; u != nil {
		s.Binding = u.DeepCopy()
	}
	return s
}

// candidate is a new pool, or, without a model, a change of the one there.
func (g *poolRig) candidate(name, model string, nodes ...string) pools.PoolCandidate {
	c := pools.PoolCandidate{Name: name, Model: model, Nodes: v1alpha1.PoolClassNodes{AllNodes: len(nodes) == 0, Nodes: nodes}}
	if model == "" {
		c.UID = g.class(name).UID
	}
	return c
}

func (g *poolRig) write(c pools.PoolCandidate) {
	if c.UID == "" {
		g.later(time.Second)
		g.put(pools.NewPoolClass(c.Name, c.Model, c.Nodes))
		return
	}
	g.change(c.Name, func(pc *v1alpha1.GPUPoolClass) { pc.Spec.AllNodes, pc.Spec.Nodes = c.Nodes.AllNodes, c.Nodes.Nodes })
}

// verdictOf is what the operator wrote.
func (g *poolRig) verdictOf(name string) metav1.Condition {
	g.t.Helper()
	cond := meta.FindStatusCondition(g.class(name).Status.Conditions, ConditionPoolAccepted)
	if cond == nil {
		g.t.Fatalf("%s has no verdict", name)
	}
	return *cond
}

// TestProposeAsOperator asks Propose about a pool, writes that pool, and lets
// the operator judge it: the same reason and the same words, for every reason.
// What only the operator adds to the words is compared by its beginning.
func TestProposeAsOperator(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	pool := func(name string, nodes ...string) func(*poolRig) {
		return func(g *poolRig) {
			g.write(g.candidate(name, cardA, nodes...))
			g.look()
		}
	}
	all := func(steps ...func(*poolRig)) func(*poolRig) {
		return func(g *poolRig) {
			for _, s := range steps {
				s(g)
			}
		}
	}
	cr := func(f func(*v1alpha1.OpenGPUaaS)) func(*poolRig) {
		return func(g *poolRig) {
			o, err := g.r.installObject(g.t.Context())
			if err != nil {
				g.t.Fatal(err)
			}
			f(o)
			g.put(o)
		}
	}
	type ask struct {
		name, model string
		nodes       []string
	}
	fresh, change := ask{"new", cardA, []string{"n1"}}, ask{"a", "", []string{"n2"}}
	for _, tt := range []struct {
		name   string
		setup  func(*poolRig)
		ask    ask
		reason string
		begins bool // the operator says more
	}{
		{"new", nil, fresh, ReasonPoolPreparing, true},
		{"change", pool("a", "n1"), change, ReasonPoolPreparing, true},
		{"made by hand", func(g *poolRig) { g.install("new"); g.look() }, fresh, ReasonPoolNameTaken, false},
		{"a listed DeviceClass", cr(func(o *v1alpha1.OpenGPUaaS) { o.Spec.ProtectedDeviceClasses = []string{"new"} }), fresh, ReasonPoolNameTaken, false},
		{"a DeviceClass of somebody else", func(g *poolRig) { g.put(labelledClass("new", "true", nil)) }, fresh, ReasonPoolNameTaken, false},
		{"a name used before", all(pool("new", "n1"), func(g *poolRig) { delete(g.objs, "GPUPoolClass/new") }), fresh, ReasonPoolNameUsedBefore, false},
		{"a name once made by hand", func(g *poolRig) { g.install("new"); g.look(); g.install(); g.look() }, fresh, ReasonPoolNameUsedBefore, false},
		{"a list that contradicts itself", all(pool("a", "n1"), func(g *poolRig) {
			text := fmt.Sprintf(`[{"name":"a","uid":%q,"model":%q},{"name":"a","uid":"other","model":%q}]`, g.class("a").UID, cardA, cardA)
			g.annotate(vap, AnnotationUsedPoolNames, &text)
			g.annotate(vapBinding, AnnotationUsedPoolNames, &text)
		}), change, ReasonPoolNameUsedBefore, false},
		{"the lists are lost", all(pool("a", "n1"), (*poolRig).lose), fresh, ReasonPoolNamesLost, false},
		{"the lists are garbled", func(g *poolRig) {
			text := "{"
			g.annotate(vap, AnnotationUsedPoolNames, &text)
			g.annotate(vapBinding, AnnotationUsedPoolNames, &text)
		}, fresh, ReasonPoolNamesLost, false},
		{"one list is garbled", all(pool("new", "n1"), func(g *poolRig) {
			delete(g.objs, "GPUPoolClass/new")
			text := "{"
			g.annotate(vap, AnnotationUsedPoolNames, &text)
		}), fresh, ReasonPoolNameUsedBefore, false},
		{"no protection", (*poolRig).lose, fresh, ReasonPoolUnprotectedWrite, false},
		{"nodes that may be a stranger's", all(pool("a", "n1"), pool("b", "n2"), func(g *poolRig) {
			text, _ := g.annotation(vap, AnnotationUsedPoolNames)
			g.lose()
			g.look()
			g.annotate(vap, AnnotationUsedPoolNames, &text)
			g.annotate(vapBinding, AnnotationUsedPoolNames, &text)
			g.settle()
		}), change, ReasonPoolUnprotectedWrite, false},
		{"another model", all(pool("a", "n1"), func(g *poolRig) {
			g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Spec.Model = cardB })
		}), change, ReasonPoolModelChanged, false},
		{"no nodes", nil, ask{"new", cardA, []string{}}, ReasonPoolNodesNotSaid, false},
		{"256 names", func(g *poolRig) {
			var list []UsedPoolName
			for i := range maxUsedPoolNames {
				list = append(list, UsedPoolName{Name: fmt.Sprintf("old-%d", i), UID: types.UID(fmt.Sprintf("uid-old-%d", i))})
			}
			text, err := pools.UsedPoolNamesText(list)
			if err != nil {
				g.t.Fatal(err)
			}
			g.annotate(vap, AnnotationUsedPoolNames, &text)
			g.annotate(vapBinding, AnnotationUsedPoolNames, &text)
		}, fresh, ReasonPoolNamesExhausted, false},
		{"32 pools", func(g *poolRig) {
			var hand []string
			for i := range maxPools {
				hand = append(hand, fmt.Sprintf("hand-%d", i))
			}
			g.install(hand...)
			g.look()
		}, fresh, ReasonPoolTooMany, false},
		{"the node of another pool", pool("b", "n1"), fresh, ReasonPoolNodeTaken, false},
		{"the node an older pool waits for", func(g *poolRig) { g.write(g.candidate("z", cardA, "n1")) }, fresh, ReasonPoolNodeTaken, false},
		{"a change to the node of another pool", all(pool("a", "n1"), pool("b", "n2")), change, ReasonPoolNodeTaken, false},
		{"cards of a pool made by hand", func(g *poolRig) {
			g.put(labelledClass("hand", `device.driver == "gpu.example.com"`, nil))
			g.install("hand")
			g.look()
		}, fresh, ReasonPoolCardsInHandMade, false},
		{"two drivers", func(g *poolRig) {
			s := publishing("n2", 1, cardA)
			s.Name, s.Spec.Driver = "other", "other.example.com"
			g.put(s)
		}, fresh, ReasonPoolModelFromTwoDrivers, false},
		{"another driver", all(pool("a", "n1"), func(g *poolRig) {
			s := publishing("n1", 1, cardA)
			s.Spec.Driver = "other.example.com"
			g.put(s)
		}), change, ReasonPoolDriverChanged, false},
		{"a model that no selector can name", func(g *poolRig) { g.put(publishing("n2", 1, `a "card"`)) }, ask{"new", `a "card"`, []string{"n2"}}, ReasonPoolModelNotSelectable, false},
		{"nobody publishes the model", nil, ask{"new", "Nothing", []string{"n1"}}, ReasonPoolModelNotPublished, false},
		{"not installed", func(g *poolRig) { delete(g.objs, "OpenGPUaaS/"+v1alpha1.OpenGPUaaSName) }, fresh, ReasonPoolWaitingForInstall, false},
		{"a change while not installed", all(pool("a", "n1"), func(g *poolRig) { delete(g.objs, "OpenGPUaaS/"+v1alpha1.OpenGPUaaSName) }), change, ReasonPoolWaitingForInstall, false},
		{"an install object nobody reviewed", all(func(g *poolRig) {
			delete(g.objs, vap+"/"+WriteProtectionPolicy)
			if _, err := g.r.Protect(g.t.Context()); err != nil {
				g.t.Fatal(err)
			}
		}, cr(func(o *v1alpha1.OpenGPUaaS) {
			// As the install pass reports it.
			o.Status.UntrustedGeneration = o.Generation
		})), fresh, ReasonPoolInstallUntrusted, false},
		{"being removed", all(pool("a", "n1"), func(g *poolRig) {
			g.change("a", func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = &metav1.Time{Time: g.now} })
		}), change, ReasonPoolBeingRemoved, true},
	} {
		seen[tt.reason] = true
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := newPoolRig(t)
			if tt.setup != nil {
				tt.setup(g)
			}
			c := g.candidate(tt.ask.name, tt.ask.model, tt.ask.nodes...)
			if tt.ask.nodes != nil {
				c.Nodes.AllNodes = false
			}
			got, err := pools.Propose(t.Context(), g.cluster(), c)
			if err != nil {
				t.Fatal(err)
			}
			g.write(c)
			g.look()
			want := g.verdictOf(c.Name)
			same := got.Verdict.Message == want.Message || tt.begins && strings.HasPrefix(want.Message, "This pool is being ")
			if got.Verdict.Reason != tt.reason || want.Reason != tt.reason || !same || got.Verdict.Accepted != (want.Status == metav1.ConditionTrue) {
				t.Errorf("want %s\nproposed: %+v\noperator: %s, %s: %s", tt.reason, got.Verdict, want.Status, want.Reason, want.Message)
			}
		})
	}
	// The rest: TestProposeInstalled and TestProposeHalfPublished.
	for _, reason := range []string{ReasonPoolPreparing, ReasonPoolBeingRemoved, ReasonPoolUnprotectedWrite, ReasonPoolModelChanged, ReasonPoolNameTaken, ReasonPoolNameUsedBefore,
		ReasonPoolNamesExhausted, ReasonPoolNamesLost, ReasonPoolTooMany, ReasonPoolNodesNotSaid, ReasonPoolNodeTaken, ReasonPoolCardsInHandMade, ReasonPoolInstallUntrusted,
		ReasonPoolWaitingForInstall, ReasonPoolModelNotPublished, ReasonPoolModelFromTwoDrivers, ReasonPoolModelNotSelectable, ReasonPoolDriverChanged} {
		if !seen[reason] {
			t.Errorf("no case for %s", reason)
		}
	}
}

// TestProposeHalfPublished: where the operator says that it cannot tell yet,
// Propose gives its words and no verdict.
func TestProposeHalfPublished(t *testing.T) {
	t.Parallel()
	g := newPoolRig(t)
	g.put(publishing("n1", 2, cardA))
	c := g.candidate("new", cardA, "n1")
	_, err := pools.Propose(t.Context(), g.cluster(), c)
	g.write(c)
	g.look()
	if want := g.verdictOf("new"); want.Reason != ReasonPoolCardsBeingPublished || err == nil || err.Error() != want.Message {
		t.Errorf("proposed: %v\noperator: %s: %s", err, want.Reason, want.Message)
	}
}

// TestProposeInstalled is the same with an installation behind it: a pool that
// is open, the cards of the answer, and a way around the pools.
func TestProposeInstalled(t *testing.T) {
	t.Parallel()
	vendor := labelledClass("vendor", `device.driver == "gpu.example.com"`, nil)
	propose := func(g *switchRig, c pools.PoolCandidate) pools.PoolProposal {
		t.Helper()
		got, err := pools.Propose(t.Context(), g.cluster(), c)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	same := func(when string, g *switchRig, got pools.PoolProposal, reason string) {
		t.Helper()
		want := g.verdictOf(got.Verdict.Name)
		if got.Verdict.Reason != reason || want.Reason != reason || got.Verdict.Message != want.Message || got.Verdict.Accepted != (want.Status == metav1.ConditionTrue) {
			t.Errorf("%s: want %s\nproposed: %+v\noperator: %s, %s: %s", when, reason, got.Verdict, want.Status, want.Reason, want.Message)
		}
	}

	g := openRig(t)
	c := g.candidate("a", "", "n1")
	got := propose(g, c)
	g.write(c)
	if err := g.round(); err != nil {
		t.Fatal(err)
	}
	same("open, a change", g, got, ReasonPoolAccepted)
	if got.Cards == nil || len(got.Cards.Cards) != 1 || got.Cards.Model != cardA {
		t.Errorf("cards %+v", got.Cards)
	}

	g.put(vendor)
	c = g.candidate("a", "")
	got = propose(g, c)
	g.write(c)
	if err := g.round(); err != nil {
		t.Fatal(err)
	}
	same("open, a way around", g, got, ReasonUnprotectedDeviceClasses)

	// The operator says it once the pool is rolled out.
	g = newSwitchRig(t)
	c = g.candidate("a", cardA)
	around := g.cluster()
	around.DeviceClasses = append(around.DeviceClasses, *vendor)
	got, err := pools.Propose(t.Context(), around, c)
	if err != nil {
		t.Fatal(err)
	}
	g.write(c)
	g.until("rolled out", func() bool { return strings.HasSuffix(g.says("a"), "3 minutes of waiting.") })
	g.put(vendor)
	if err := g.round(); err != nil {
		t.Fatal(err)
	}
	same("new, a way around", g, got, ReasonUnprotectedDeviceClasses)
}
