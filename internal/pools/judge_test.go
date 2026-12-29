package pools

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/poolguard"
)

const (
	cardA = "NVIDIA A100-SXM4-80GB"
	cardB = "NVIDIA H100-PCIE-80GB"
	// every is the node choice "all nodes".
	every = "*"
)

// poolWorld is what the operator finds in the cluster, and what it leaves
// there: the classes with their status, and the names noted.
type poolWorld struct {
	in      PoolClassInput
	created int
}

func newPoolWorld() *poolWorld {
	w := &poolWorld{}
	for _, n := range []string{"n1", "n2", "n3", "n4"} {
		w.in.Published = append(w.in.Published, PublishedCards{Model: cardA, Node: n}, PublishedCards{Model: cardB, Node: n})
	}
	return w
}

func (w *poolWorld) class(name string) *v1alpha1.GPUPoolClass {
	for i := range w.in.Classes {
		if w.in.Classes[i].Name == name {
			return &w.in.Classes[i]
		}
	}
	return nil
}

// create makes a class a second younger than the one before.
func (w *poolWorld) create(name, model string, nodes ...string) {
	w.created++
	c := v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{
		Name: name, UID: types.UID(fmt.Sprintf("uid-%d", w.created)), Generation: 1,
		CreationTimestamp: metav1.NewTime(time.Date(2026, 12, 25, 0, 0, w.created, 0, time.UTC)),
	}}
	c.Spec.Model = model
	w.in.Classes = append(w.in.Classes, c)
	w.choose(name, nodes...)
}

func (w *poolWorld) choose(name string, nodes ...string) {
	c := w.class(name)
	c.Spec.AllNodes, c.Spec.Nodes = slices.Equal(nodes, []string{every}), nil
	if !c.Spec.AllNodes {
		c.Spec.Nodes = nodes
	}
}

func (w *poolWorld) edit(name string, nodes ...string) {
	w.choose(name, nodes...)
	w.class(name).Generation++
}

// review confirms the spec as it is.
func (w *poolWorld) review(name string) {
	c := w.class(name)
	c.Generation++
	c.Spec.Reviewed = fmt.Sprint(c.Generation)
}

// gap is a time without the write protection, up to now.
func (w *poolWorld) gap() {
	w.in.Untrusted = map[types.UID]int64{}
	for _, c := range w.in.Classes {
		w.in.Untrusted[c.UID] = c.Generation
	}
}

// remove is a delete that waits for the pool to be empty.
func (w *poolWorld) remove(name string) {
	now := metav1.NewTime(time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC))
	w.class(name).DeletionTimestamp = &now
}

func (w *poolWorld) gone(name string) {
	w.in.Classes = slices.DeleteFunc(w.in.Classes, func(c v1alpha1.GPUPoolClass) bool { return c.Name == name })
}

// write does the first n writes of a judgement, as an operator that stops
// after them: the names are one write, then each verdict. The names are also
// written when there are none, but never while the list is lost.
func (w *poolWorld) write(j PoolClassJudgement, n int) {
	if n == 0 {
		return
	}
	if !j.NamesLost {
		w.in.Used = w.in.AddUsed(j.Note).Used
		w.in.NoUsedList, w.in.UsedListGarbled = false, false
	}
	for _, v := range j.Verdicts[:n-1] {
		c := w.class(v.Name)
		c.Status.Accepted, c.Status.ObservedGeneration = v.Nodes, c.Generation
		verdict := metav1.Condition{Type: poolguard.ConditionAccepted, Status: metav1.ConditionFalse, Reason: v.Reason, Message: v.Message}
		if v.Accepted {
			verdict.Status = metav1.ConditionTrue
		}
		c.Status.Conditions = []metav1.Condition{verdict}
	}
}

func (w *poolWorld) judge() PoolClassJudgement {
	j := JudgePoolClasses(w.in)
	w.write(j, len(j.Verdicts)+1)
	return j
}

func (w *poolWorld) copy() *poolWorld {
	c := *w
	c.in.Classes = nil
	for i := range w.in.Classes {
		c.in.Classes = append(c.in.Classes, *w.in.Classes[i].DeepCopy())
	}
	c.in.Used = slices.Clone(w.in.Used)
	return &c
}

func nodesText(n *v1alpha1.PoolClassNodes) string {
	switch {
	case n == nil:
		return "nothing"
	case n.AllNodes:
		return every
	}
	return strings.Join(n.Nodes, ",")
}

// outcome is, for each class, the reason and the nodes it has.
func outcome(j PoolClassJudgement) map[string]string {
	out := map[string]string{}
	for _, v := range j.Verdicts {
		out[v.Name] = v.Reason + " " + nodesText(v.Nodes)
		if v.Accepted != (v.Reason == ReasonPoolAccepted) {
			out[v.Name] += fmt.Sprintf(" accepted=%v", v.Accepted)
		}
	}
	return out
}

func verdictOf(t *testing.T, j PoolClassJudgement, name string) PoolClassVerdict {
	t.Helper()
	for _, v := range j.Verdicts {
		if v.Name == name {
			return v
		}
	}
	t.Fatalf("no verdict on %s", name)
	return PoolClassVerdict{}
}

func checkOutcome(t *testing.T, when string, got, want map[string]string) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Errorf("%s: got %v, want %v", when, got, want)
	}
}

// TestJudgePoolClassesOneNode is the owner's rule for two pools that want one
// node: the pool that has it keeps it, and the edited one waits. Each case
// starts from pools in use, then all its edits are judged together, as when
// the operator was stopped meanwhile; and once more with the operator stopped
// after each of its writes.
func TestJudgePoolClassesOneNode(t *testing.T) {
	const (
		yes   = ReasonPoolAccepted + " "
		taken = ReasonPoolNodeTaken + " "
	)
	pools := func(model string, choices ...string) func(*poolWorld) {
		return func(w *poolWorld) {
			for i, c := range choices {
				w.create(string(rune('a'+i)), model, strings.Split(c, ",")...)
			}
		}
	}
	for _, tc := range []struct {
		name  string
		start func(*poolWorld)
		edits func(*poolWorld)
		want  map[string]string
	}{
		{"one edit", pools(cardA, "n1", "n2"),
			func(w *poolWorld) { w.edit("a", "n1", "n2") },
			map[string]string{"a": taken + "n1", "b": yes + "n2"}},
		{"both edited", pools(cardA, "n1", "n2"),
			func(w *poolWorld) { w.edit("a", "n1", "n2"); w.edit("b", "n2", "n3") },
			map[string]string{"a": taken + "n1", "b": yes + "n2,n3"}},
		{"swap", pools(cardA, "n1", "n2"),
			func(w *poolWorld) { w.edit("a", "n2"); w.edit("b", "n1") },
			map[string]string{"a": taken + "n1", "b": taken + "n2"}},
		{"refused, and a third pool asks for its node", pools(cardA, "n1", "n2"),
			func(w *poolWorld) { w.edit("a", "n2"); w.create("c", cardA, "n1") },
			map[string]string{"a": taken + "n1", "b": yes + "n2", "c": taken + "nothing"}},
		{"both add one free node", pools(cardA, "n1", "n2"),
			func(w *poolWorld) { w.edit("a", "n1", "n3"); w.edit("b", "n2", "n3") },
			map[string]string{"a": yes + "n1,n3", "b": taken + "n2"}},
		{"what a waiting pool asks for counts for nothing", pools(cardA, "n1", "n2"),
			func(w *poolWorld) { w.edit("a", "n1", "n2", "n3"); w.create("c", cardA, "n3") },
			map[string]string{"a": taken + "n1", "b": yes + "n2", "c": yes + "n3"}},
		{"chain: a node given up goes to the oldest that asks", pools(cardA, "n1", "n2,n3", "n4"),
			func(w *poolWorld) { w.edit("a", "n1", "n2"); w.edit("b", "n3"); w.edit("c", "n2", "n4") },
			map[string]string{"a": yes + "n1,n2", "b": yes + "n3", "c": taken + "n4"}},
		{"the holder is being deleted", pools(cardA, "n1", "n2"),
			func(w *poolWorld) { w.edit("a", "n1", "n2"); w.remove("b") },
			map[string]string{"a": taken + "n1", "b": ReasonPoolBeingRemoved + " n2"}},
		{"the holder is gone", pools(cardA, "n1", "n2"),
			func(w *poolWorld) { w.edit("a", "n1", "n2"); w.remove("b"); w.judge(); w.gone("b") },
			map[string]string{"a": yes + "n1,n2"}},
		{"an edit of a pool being deleted", pools(cardA, "n1,n2", "n3"),
			func(w *poolWorld) { w.remove("a"); w.edit("a", "n1"); w.edit("b", "n2", "n3") },
			map[string]string{"a": ReasonPoolBeingRemoved + " n1,n2", "b": taken + "n3"}},
		{"deleted before anything was accepted", pools(cardA, "n1"),
			func(w *poolWorld) { w.create("b", cardA, "n2"); w.remove("b"); w.create("c", cardA, "n2") },
			map[string]string{"a": yes + "n1", "b": ReasonPoolBeingRemoved + " nothing", "c": yes + "n2"}},
		{"all nodes against chosen nodes", pools(cardA, "n1", "n2"),
			func(w *poolWorld) { w.edit("a", every) },
			map[string]string{"a": taken + "n1", "b": yes + "n2"}},
		{"chosen nodes against all nodes", pools(cardA, every),
			func(w *poolWorld) { w.create("b", cardA, "n2") },
			map[string]string{"a": yes + every, "b": taken + "nothing"}},
		{"a node that is not there yet, against all nodes", pools(cardA, every),
			func(w *poolWorld) { w.create("b", cardA, "n9") },
			map[string]string{"a": yes + every, "b": taken + "nothing"}},
		{"all nodes against all nodes", pools(cardA, every),
			func(w *poolWorld) { w.create("b", cardA, every) },
			map[string]string{"a": yes + every, "b": taken + "nothing"}},
		{"all nodes to chosen nodes, the rest to a new pool", pools(cardA, every),
			func(w *poolWorld) { w.edit("a", "n1"); w.create("b", cardA, "n2") },
			map[string]string{"a": yes + "n1", "b": yes + "n2"}},
		{"another model on the same node", pools(cardA, every),
			func(w *poolWorld) { w.create("b", cardB, "n1"); w.create("c", cardB, "n1") },
			map[string]string{"a": yes + every, "b": yes + "n1", "c": taken + "nothing"}},
		{"an edit put back", pools(cardA, "n1", "n2"),
			func(w *poolWorld) { w.edit("a", "n2"); w.judge(); w.edit("a", "n1") },
			map[string]string{"a": yes + "n1", "b": yes + "n2"}},
		{"the same nodes in another order", pools(cardA, "n1,n2"),
			func(w *poolWorld) { w.edit("a", "n2", "n1") },
			map[string]string{"a": yes + "n1,n2"}},
		{"created in the same second: the name decides", func(*poolWorld) {},
			func(w *poolWorld) {
				w.create("z", cardA, "n1")
				w.create("y", cardA, "n1")
				w.class("y").CreationTimestamp = w.class("z").CreationTimestamp
			},
			map[string]string{"y": yes + "n1", "z": taken + "nothing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPoolWorld()
			tc.start(w)
			for name, got := range outcome(w.judge()) {
				if !strings.HasPrefix(got, yes) {
					t.Fatalf("the case does not start with pools in use: %s is %s", name, got)
				}
			}
			tc.edits(w)
			for stop := range len(w.in.Classes) + 1 {
				s := w.copy()
				s.write(JudgePoolClasses(s.in), stop)
				checkOutcome(t, fmt.Sprintf("stopped after %d writes", stop), outcome(s.judge()), tc.want)
				checkOutcome(t, "judged once more", outcome(s.judge()), tc.want)
			}
		})
	}
}

// TestJudgePoolClassesNames: a name belongs to one pool for ever.
func TestJudgePoolClassesNames(t *testing.T) {
	t.Run("a hand-made pool has the name", func(t *testing.T) {
		w := newPoolWorld()
		w.in.HandMade = []string{"a"}
		w.create("a", cardA, every)
		checkOutcome(t, "listed", outcome(w.judge()), map[string]string{"a": ReasonPoolNameTaken + " nothing"})
		w.in.HandMade = nil
		checkOutcome(t, "taken off the list", outcome(w.judge()), map[string]string{"a": ReasonPoolNameUsedBefore + " nothing"})
	})
	t.Run("another DeviceClass has the name", func(t *testing.T) {
		w := newPoolWorld()
		w.in.DeviceClasses = map[string]types.UID{"a": ""}
		w.create("a", cardA, every)
		checkOutcome(t, "", outcome(w.judge()), map[string]string{"a": ReasonPoolNameTaken + " nothing"})
	})
	t.Run("a pool in use is put on the hand-made list by mistake", func(t *testing.T) {
		w := newPoolWorld()
		w.create("a", cardA, every)
		w.judge()
		w.in.HandMade = []string{"a"}
		checkOutcome(t, "listed", outcome(w.judge()), map[string]string{"a": ReasonPoolNameTaken + " " + every})
		w.in.HandMade = nil
		checkOutcome(t, "taken off again", outcome(w.judge()), map[string]string{"a": ReasonPoolAccepted + " " + every})
	})
	t.Run("deleted and put back from Git", func(t *testing.T) {
		w := newPoolWorld()
		w.create("a", cardA, every)
		w.judge()
		w.gone("a")
		w.judge()
		w.create("a", cardA, every)
		checkOutcome(t, "", outcome(w.judge()), map[string]string{"a": ReasonPoolNameUsedBefore + " nothing"})
	})
	for _, alive := range []int{0, 1} {
		t.Run(fmt.Sprintf("noted for two classes, number %d is alive", alive), func(t *testing.T) {
			w := newPoolWorld()
			w.create("a", cardA, "n1")
			two := []UsedPoolName{{Name: "a", UID: "uid-other", Model: cardA}, {Name: "a", UID: "uid-other", Model: cardA}}
			two[alive].UID = w.class("a").UID
			w.in.Used = slices.Clone(two)
			j := w.judge()
			checkOutcome(t, "new", outcome(j), map[string]string{"a": ReasonPoolNameUsedBefore + " nothing"})
			if m := verdictOf(t, j, "a").Message; !strings.Contains(m, "two different pools") || !strings.Contains(m, AnnotationUsedPoolNames) {
				t.Errorf("message %q", m)
			}
			w.class("a").Status.Accepted = &v1alpha1.PoolClassNodes{Nodes: []string{"n1"}}
			checkOutcome(t, "in use", outcome(w.judge()), map[string]string{"a": ReasonPoolNameUsedBefore + " n1"})
			w.choose("a", "n2")
			checkOutcome(t, "changed", outcome(w.judge()), map[string]string{"a": ReasonPoolNameUsedBefore + " n1"})
			if !slices.Equal(w.in.Used, two) {
				t.Errorf("the names are %+v, want both as they were", w.in.Used)
			}
			corrected := w.copy()
			corrected.in.Used = two[alive : alive+1]
			checkOutcome(t, "corrected", outcome(corrected.judge()), map[string]string{"a": ReasonPoolAccepted + " n2"})
			w.remove("a")
			checkOutcome(t, "deleted", outcome(w.judge()), map[string]string{"a": ReasonPoolBeingRemoved + " n1"})
		})
	}
	for i, two := range [][2]string{{cardA, cardB}, {cardB, cardA}} {
		t.Run(fmt.Sprintf("noted with two models, order %d", i), func(t *testing.T) {
			w := newPoolWorld()
			w.create("a", cardA, "n1")
			used := []UsedPoolName{{Name: "a", UID: "uid-1", Model: two[0]}, {Name: "a", UID: "uid-1", Model: two[1]}}
			w.in.Used = slices.Clone(used)
			checkOutcome(t, "new", outcome(w.judge()), map[string]string{"a": ReasonPoolNameUsedBefore + " nothing"})
			w.class("a").Status.Accepted = &v1alpha1.PoolClassNodes{Nodes: []string{"n1"}}
			for _, model := range []string{cardA, cardB} {
				w.class("a").Spec.Model = model
				j := w.judge()
				checkOutcome(t, "in use, the spec says "+model, outcome(j), map[string]string{"a": ReasonPoolNameUsedBefore + " n1"})
				m := verdictOf(t, j, "a").Message
				if !strings.Contains(m, "two different card models") || !strings.Contains(m, "in one command") || strings.Contains(m, "Set it back") {
					t.Errorf("message %q", m)
				}
			}
			w.class("a").Spec.Model = cardA
			w.choose("a", "n2")
			checkOutcome(t, "changed", outcome(w.judge()), map[string]string{"a": ReasonPoolNameUsedBefore + " n1"})
			if !slices.Equal(w.in.Used, used) {
				t.Errorf("the names are %+v, want both as they were", w.in.Used)
			}
			// Nobody knows which model its nodes are of, so nobody gets them.
			w.create("b", cardA, "n1")
			w.create("c", cardB, "n1")
			held := map[string]string{"a": ReasonPoolNameUsedBefore + " n1", "b": ReasonPoolNodeTaken + " nothing", "c": ReasonPoolNodeTaken + " nothing"}
			checkOutcome(t, "its nodes", outcome(w.judge()), held)
			corrected := w.copy()
			corrected.in.Used = []UsedPoolName{{Name: "a", UID: "uid-1", Model: cardA}}
			checkOutcome(t, "corrected", outcome(corrected.judge()), map[string]string{
				"a": ReasonPoolAccepted + " n2", "b": ReasonPoolAccepted + " n1", "c": ReasonPoolAccepted + " n1",
			})
			w.remove("a")
			held["a"] = ReasonPoolBeingRemoved + " n1"
			checkOutcome(t, "deleted", outcome(w.judge()), held)
		})
	}
	t.Run("another pool in use beside one noted with two models", func(t *testing.T) {
		w := newPoolWorld()
		w.create("a", cardA, "n1")
		w.create("b", cardB, "n1")
		w.judge()
		want := map[string]string{"a": ReasonPoolNameUsedBefore + " n1", "b": ReasonPoolAccepted + " n1"}
		wrong := UsedPoolName{Name: "a", UID: "uid-1", Model: cardB}
		used := w.in.Used
		w.in.Used = slices.Concat(used, []UsedPoolName{wrong})
		checkOutcome(t, "the wrong entry last", outcome(w.judge()), want)
		w.in.Used = slices.Concat([]UsedPoolName{wrong}, used)
		checkOutcome(t, "the wrong entry first", outcome(w.judge()), want)
	})
	t.Run("two entries, one class", func(t *testing.T) {
		for what, second := range map[string]UsedPoolName{
			"once made by hand": {Name: "a"}, "two drivers": {Name: "a", UID: "uid-1", Model: cardA, Driver: "other"},
			"without a model": {Name: "a", UID: "uid-1", Driver: "other"},
		} {
			w := newPoolWorld()
			w.in.Published = driverCards("one/n1", "other/n1")
			w.create("a", cardA, "n1")
			w.in.Used = []UsedPoolName{{Name: "a", UID: "uid-1", Model: cardA, Driver: "one"}, second}
			checkOutcome(t, what, outcome(w.judge()), map[string]string{"a": ReasonPoolAccepted + " n1"})
		}
	})
	t.Run("never accepted, so never used", func(t *testing.T) {
		w := newPoolWorld()
		w.create("a", cardA, "n1")
		w.create("b", cardA, "n1")
		w.judge()
		w.gone("b")
		w.create("b", cardA, "n2")
		checkOutcome(t, "", outcome(w.judge()), map[string]string{"a": ReasonPoolAccepted + " n1", "b": ReasonPoolAccepted + " n2"})
	})
	t.Run("the operator stops around the note", func(t *testing.T) {
		w := newPoolWorld()
		w.create("a", cardA, every)
		j := JudgePoolClasses(w.in)
		if want := []UsedPoolName{{Name: "a", UID: "uid-1", Model: cardA}}; !slices.Equal(j.Note, want) {
			t.Fatalf("notes %v, want %v", j.Note, want)
		}
		w.write(j, 1) // the name is noted, the verdict is not written
		j = w.judge()
		checkOutcome(t, "noted before", outcome(j), map[string]string{"a": ReasonPoolAccepted + " " + every})
		if len(j.Note) != 0 {
			t.Errorf("noted twice: %v", j.Note)
		}
	})
	t.Run("the names are lost while a pool in use is on the hand-made list by mistake", func(t *testing.T) {
		w := newPoolWorld()
		w.create("a", cardA, every)
		w.judge()
		w.in.Used, w.in.HandMade = nil, []string{"a"}
		if j := w.judge(); len(j.Note) != 1 || j.Note[0].UID != "uid-1" {
			t.Errorf("notes %v, want the pool in use only", j.Note)
		}
		w.in.HandMade = nil
		checkOutcome(t, "taken off again", outcome(w.judge()), map[string]string{"a": ReasonPoolAccepted + " " + every})
	})
	t.Run("the pool's own entry counts, whatever else is noted", func(t *testing.T) {
		w := newPoolWorld()
		w.create("a", cardA, every)
		w.in.Used = []UsedPoolName{{Name: "a"}, {Name: "a", UID: "uid-1", Model: cardA}}
		checkOutcome(t, "", outcome(w.judge()), map[string]string{"a": ReasonPoolAccepted + " " + every})
	})
	t.Run("nodes in the status do not give a used name", func(t *testing.T) {
		w := newPoolWorld()
		w.create("a", cardA, every)
		w.in.Used = []UsedPoolName{{Name: "a", UID: "older"}}
		w.class("a").Status.Accepted = &v1alpha1.PoolClassNodes{AllNodes: true}
		j := w.judge()
		checkOutcome(t, "", outcome(j), map[string]string{"a": ReasonPoolUnprotectedWrite + " " + every}) // nodes and no verdict: not the operator's
		if len(j.Note) != 0 {
			t.Errorf("noted: %v", j.Note)
		}
		if m := j.Verdicts[0].Message; !strings.HasSuffix(m, "New requests in this pool wait until this is corrected. What runs goes on. Until then no reservation is made longer.") ||
			!strings.Contains(m, "This name was used before.") {
			t.Errorf("message %q", m)
		}
	})
	t.Run("a name is noted once", func(t *testing.T) {
		w := newPoolWorld()
		w.create("a", cardA, "n1")
		w.create("b", cardA, "n2")
		w.in.HandMade = []string{"hand"}
		if j := w.judge(); len(j.Note) != 3 {
			t.Fatalf("first look: notes %v, want three", j.Note)
		}
		for _, look := range []string{"second", "third"} {
			if j := w.judge(); len(j.Note) != 0 {
				t.Errorf("%s look: notes %v, want none", look, j.Note)
			}
		}
	})
	t.Run("a pool in use whose name was lost is noted again", func(t *testing.T) {
		w := newPoolWorld()
		w.create("a", cardA, every)
		w.judge()
		w.in.Used = nil
		w.remove("a")
		if j := w.judge(); len(j.Note) != 1 || j.Note[0].UID != "uid-1" {
			t.Errorf("notes %v", j.Note)
		}
	})
	t.Run("the driver of the cards the pool gets is noted, when there is one", func(t *testing.T) {
		cards := func(driver, node string) PublishedCards {
			return PublishedCards{Model: cardA, Node: node, Driver: driver}
		}
		for _, tc := range []struct {
			name      string
			published []PublishedCards
			nodes     []string
			second    []PublishedCards // that comes while the pool is in use
			want      string
		}{
			{"one driver", []PublishedCards{cards("d", "n1"), cards("d", "n2")}, []string{every}, nil, "d"},
			{"the other driver for another model", []PublishedCards{cards("d", "n1"), {Model: cardB, Node: "n1", Driver: "e"}}, []string{"n1"}, nil, "d"},
			{"none on its nodes yet", []PublishedCards{cards("d", "n1")}, []string{"n2"}, nil, "d"},
			{"cards published for several nodes", []PublishedCards{cards("d", "")}, []string{every}, nil, "d"},
			{"later the other driver on a node of another pool", []PublishedCards{cards("d", "n2")}, []string{"n2"}, []PublishedCards{cards("e", "n1")}, "d"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := newPoolWorld()
				w.in.Published = tc.published
				w.create("a", cardA, tc.nodes...)
				want := []UsedPoolName{{Name: "a", UID: "uid-1", Model: cardA, Driver: tc.want}}
				if j := w.judge(); !slices.Equal(j.Note, want) {
					t.Errorf("accepted: notes %+v, want %+v", j.Note, want)
				}
				w.in.Used, w.in.Published = nil, slices.Concat(w.in.Published, tc.second)
				if j := w.judge(); !slices.Equal(j.Note, want) {
					t.Errorf("in use and noted again: notes %+v, want %+v", j.Note, want)
				}
			})
		}
	})
	t.Run("in use and noted again, with two drivers on its nodes", func(t *testing.T) {
		w := newPoolWorld()
		w.in.Published = driverCards("d/n1")
		w.create("a", cardA, "n1")
		w.judge()
		w.in.Used, w.in.Published = nil, driverCards("d/n1", "e/n1")
		j := w.judge()
		if want := []UsedPoolName{{Name: "a", UID: "uid-1", Model: cardA}}; !slices.Equal(j.Note, want) {
			t.Errorf("notes %+v, want %+v", j.Note, want)
		}
		checkOutcome(t, "", outcome(j), map[string]string{"a": ReasonPoolAccepted + " n1"})
	})
	t.Run("without any class", func(t *testing.T) {
		w := newPoolWorld()
		w.in.HandMade = []string{"y", "x"}
		j := w.judge()
		if len(j.Verdicts) != 0 || !slices.Equal(j.Note, []UsedPoolName{{Name: "x"}, {Name: "y"}}) {
			t.Errorf("%+v", j)
		}
		if j = w.judge(); len(j.Note) != 0 {
			t.Errorf("noted twice: %v", j.Note)
		}
	})
}

// TestJudgePoolClassesLimits: 32 pools of both kinds, 256 names.
func TestJudgePoolClassesLimits(t *testing.T) {
	crowd := func(handMade, classes int) *poolWorld {
		w := newPoolWorld()
		for i := range handMade {
			w.in.HandMade = append(w.in.HandMade, fmt.Sprintf("hand-%d", i))
		}
		for i := range classes {
			w.create(fmt.Sprintf("pool-%02d", i), cardA, fmt.Sprintf("n%d", i))
		}
		return w
	}
	t.Run("32 of both kinds, oldest first", func(t *testing.T) {
		w := crowd(30, 4)
		want := map[string]string{
			"pool-00": ReasonPoolAccepted + " n0", "pool-01": ReasonPoolAccepted + " n1",
			"pool-02": ReasonPoolTooMany + " nothing", "pool-03": ReasonPoolTooMany + " nothing",
		}
		checkOutcome(t, "full", outcome(w.judge()), want)
		w.edit("pool-00", "n0", "n9")
		want["pool-00"] = ReasonPoolAccepted + " n0,n9"
		checkOutcome(t, "an edit needs no place", outcome(w.judge()), want)
		w.remove("pool-00")
		want["pool-00"] = ReasonPoolBeingRemoved + " n0,n9"
		checkOutcome(t, "one is being deleted", outcome(w.judge()), want)
		w.gone("pool-00")
		delete(want, "pool-00")
		want["pool-02"] = ReasonPoolAccepted + " n2"
		checkOutcome(t, "it is gone", outcome(w.judge()), want)
		w.in.HandMade = append(w.in.HandMade, "hand-30", "hand-31")
		checkOutcome(t, "the hand-made list grows: nobody loses a pool", outcome(w.judge()), want)
	})
	t.Run("the DeviceClass of a pool that is gone keeps its place", func(t *testing.T) {
		full := map[string]string{"pool-00": ReasonPoolAccepted + " n0", "pool-01": ReasonPoolTooMany + " nothing"}
		room := map[string]string{"pool-00": ReasonPoolAccepted + " n0", "pool-01": ReasonPoolAccepted + " n1"}
		for name, tc := range map[string]struct {
			classes map[string]types.UID
			want    map[string]string
		}{
			"orphan":                    {map[string]types.UID{"old": "uid-old"}, full},
			"a stranger's":              {map[string]types.UID{"old": ""}, room},
			"names another pool class":  {map[string]types.UID{"old": "uid-forged"}, room},
			"of a pool that is counted": {map[string]types.UID{"pool-00": "uid-0"}, room},
			"none, the name is used up": {nil, room},
		} {
			w := crowd(30, 2)
			w.in.Used = append(w.in.Used, UsedPoolName{Name: "old", UID: "uid-old", Model: cardA}, UsedPoolName{Name: "old"})
			w.in.DeviceClasses = tc.classes
			if name == "of a pool that is counted" {
				w.in.DeviceClasses = map[string]types.UID{"pool-00": w.class("pool-00").UID}
				w.in.Used = append(w.in.Used, UsedPoolName{Name: "pool-00", UID: w.class("pool-00").UID, Model: cardA})
			}
			checkOutcome(t, name, outcome(w.judge()), tc.want)
		}
	})
	t.Run("a pool with the finalizer has its place before its first verdict", func(t *testing.T) {
		w := crowd(31, 2)
		c := w.class("pool-01")
		c.Finalizers = []string{PoolClassFinalizer}
		w.in.Used = append(w.in.Used, UsedPoolName{Name: "pool-01", UID: c.UID, Model: cardA})
		checkOutcome(t, "", outcome(w.judge()), map[string]string{
			"pool-00": ReasonPoolTooMany + " nothing", "pool-01": ReasonPoolAccepted + " n1",
		})
	})
	t.Run("a refused pool takes no place", func(t *testing.T) {
		w := crowd(31, 2)
		w.in.DeviceClasses = map[string]types.UID{"pool-00": ""}
		checkOutcome(t, "", outcome(w.judge()), map[string]string{
			"pool-00": ReasonPoolNameTaken + " nothing", "pool-01": ReasonPoolAccepted + " n1",
		})
	})
	t.Run("256 names", func(t *testing.T) {
		w := crowd(1, 3)
		for i := range 253 {
			w.in.Used = append(w.in.Used, UsedPoolName{Name: fmt.Sprintf("old-%d", i), UID: "x"})
		}
		want := map[string]string{
			"pool-00": ReasonPoolAccepted + " n0", "pool-01": ReasonPoolAccepted + " n1", "pool-02": ReasonPoolNamesExhausted + " nothing",
		}
		checkOutcome(t, "one hand-made name and two new ones fit", outcome(w.judge()), want)
		if len(w.in.Used) != MaxUsedPoolNames {
			t.Errorf("%d names", len(w.in.Used))
		}
		w.edit("pool-00", "n0", "n9")
		want["pool-00"] = ReasonPoolAccepted + " n0,n9"
		checkOutcome(t, "an edit needs no name", outcome(w.judge()), want)
		w.in.HandMade = append(w.in.HandMade, "late")
		if j := w.judge(); len(j.Note) != 0 {
			t.Errorf("the full list grows: %v", j.Note)
		}
	})
}

// TestJudgePoolClassesModel: a pool waits for its model, and keeps it.
func TestJudgePoolClassesModel(t *testing.T) {
	t.Run("not published yet", func(t *testing.T) {
		w := newPoolWorld()
		published := w.in.Published
		w.in.Published = nil
		w.create("a", cardA, "n1")
		checkOutcome(t, "waits, and has no node", outcome(w.judge()), map[string]string{"a": ReasonPoolModelNotPublished + " nothing"})
		w.in.Published = published
		w.create("b", cardA, "n1")
		checkOutcome(t, "published", outcome(w.judge()), map[string]string{"a": ReasonPoolAccepted + " n1", "b": ReasonPoolNodeTaken + " nothing"})
	})
	t.Run("not published any more", func(t *testing.T) {
		w := newPoolWorld()
		w.create("a", cardA, "n1")
		w.judge()
		w.in.Published = nil
		w.create("b", cardA, "n1")
		want := map[string]string{"a": ReasonPoolModelNotPublished + " n1 accepted=true", "b": ReasonPoolNodeTaken + " nothing"}
		checkOutcome(t, "keeps its nodes and stays accepted", outcome(w.judge()), want)
		w.edit("a", "n1", "n2")
		want["a"] = ReasonPoolModelNotPublished + " n1"
		checkOutcome(t, "an edit waits", outcome(w.judge()), want)
	})
	t.Run("changed past the check of the kind", func(t *testing.T) {
		w := newPoolWorld()
		w.create("a", cardA, "n1")
		w.judge()
		w.class("a").Spec.Model = cardB
		w.edit("a", "n1", "n2")
		w.create("b", cardB, "n1")
		w.create("c", cardA, "n1")
		checkOutcome(t, "it keeps the nodes for its first model only", outcome(w.judge()), map[string]string{
			"a": ReasonPoolModelChanged + " n1", "b": ReasonPoolAccepted + " n1", "c": ReasonPoolNodeTaken + " nothing",
		})
		if m := verdictOf(t, w.judge(), "a").Message; !strings.Contains(m, "This change is not applied, and new requests in this pool wait") {
			t.Errorf("message %q", m)
		}
	})
}

// TestJudgePoolClassesUnprotected: a spec that anybody may have written is not
// acted on until it is written again.
func TestJudgePoolClassesUnprotected(t *testing.T) {
	w := newPoolWorld()
	w.create("a", cardA, "n1")
	w.judge()
	w.edit("a", "n1", "n2")
	w.create("b", cardA, "n3")
	w.in.Untrusted = map[types.UID]int64{"uid-1": 2, "uid-2": 1}
	checkOutcome(t, "written meanwhile", outcome(w.judge()), map[string]string{
		"a": ReasonPoolUnprotectedWrite + " n1", "b": ReasonPoolUnprotectedWrite + " nothing",
	})
	w.review("a")
	w.review("b")
	checkOutcome(t, "reviewed", outcome(w.judge()), map[string]string{
		"a": ReasonPoolAccepted + " n1,n2", "b": ReasonPoolAccepted + " n3",
	})
}

// TestJudgePoolClassesReview: the administrator who does what the message says
// after a gap in the protection gets the pool back, with its nodes and name.
func TestJudgePoolClassesReview(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*poolWorld)
		want  map[string]string
	}{
		{"in use, and another pool waits for its nodes", func(w *poolWorld) {
			w.judge()
			w.gap()
			w.create("b", cardA, "n2")
		}, map[string]string{"a": ReasonPoolAccepted + " " + every, "b": ReasonPoolNodeTaken + " nothing"}},
		{"its nodes were taken out meanwhile", func(w *poolWorld) {
			w.judge()
			w.class("a").Status.Accepted = nil
			w.gap()
		}, map[string]string{"a": ReasonPoolAccepted + " " + every}},
		{"the operator stopped between the name and the verdict", func(w *poolWorld) {
			w.write(JudgePoolClasses(w.in), 1)
			w.gap()
		}, map[string]string{"a": ReasonPoolAccepted + " " + every}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPoolWorld()
			w.create("a", cardA, every)
			tc.setup(w)
			v := verdictOf(t, w.judge(), "a")
			if v.Accepted || v.Reason != ReasonPoolUnprotectedWrite || v.Message != unprotectedMessage {
				t.Errorf("before the review: %+v", v)
			}
			w.review("a")
			checkOutcome(t, "reviewed", outcome(w.judge()), tc.want)
		})
	}
}

// TestJudgePoolClassesDriverLater: a pool that was noted without its driver
// gets it at the first look at which one driver publishes its cards, once and
// for all, and only when it never had a DeviceClass.
func TestJudgePoolClassesDriverLater(t *testing.T) {
	by := func(drivers ...string) []PublishedCards {
		var out []PublishedCards
		for i, d := range drivers {
			out = append(out, PublishedCards{Model: cardA, Node: fmt.Sprintf("n%d", i+1), Driver: d})
		}
		return out
	}
	const one, two = "one.example.com", "two.example.com"
	for name, tc := range map[string]struct {
		entry   func(*UsedPoolName)
		change  func(*poolWorld)
		cards   []PublishedCards
		drivers []string // on the entries of the pool afterwards
	}{
		"published by one driver":     {cards: by(one, one), drivers: []string{one}},
		"not published yet":           {drivers: []string{""}},
		"published by two":            {cards: by(one, two), drivers: []string{""}},
		"only another model":          {cards: []PublishedCards{{Model: cardB, Node: "n1", Driver: one}}, drivers: []string{""}},
		"it has a driver already":     {entry: func(u *UsedPoolName) { u.Driver = two }, cards: by(one), drivers: []string{two}},
		"it had its DeviceClass once": {entry: func(u *UsedPoolName) { u.Made = true }, cards: by(one), drivers: []string{""}},
		"it has its DeviceClass": {change: func(w *poolWorld) {
			w.in.DeviceClasses = map[string]types.UID{"a": w.class("a").UID}
		}, cards: by(one), drivers: []string{""}},
		"cards still being published":  {change: func(w *poolWorld) { w.in.BeingPublished = "wait" }, cards: by(one), drivers: []string{""}},
		"no DeviceClass can select it": {cards: []PublishedCards{{Model: cardA, Node: "n1", Driver: one, NoSelector: "why"}}, drivers: []string{""}},
		"being removed":                {change: func(w *poolWorld) { w.remove("a") }, cards: by(one), drivers: []string{""}},
		"not reviewed":                 {change: func(w *poolWorld) { w.gap() }, cards: by(one), drivers: []string{""}},
		"the list is full": {change: func(w *poolWorld) {
			for i := len(w.in.Used); i < MaxUsedPoolNames; i++ {
				w.in.Used = append(w.in.Used, UsedPoolName{Name: fmt.Sprint("old-", i), UID: "x"})
			}
		}, cards: by(one), drivers: []string{one}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPoolWorld()
			w.create("a", cardA, every)
			w.class("a").Status.Accepted = &v1alpha1.PoolClassNodes{Nodes: []string{"n9"}}
			entry := UsedPoolName{Name: "a", UID: w.class("a").UID, Model: cardA}
			if tc.entry != nil {
				tc.entry(&entry)
			}
			w.in.Used, w.in.UsedListFound, w.in.Published = []UsedPoolName{entry}, true, tc.cards
			if tc.change != nil {
				tc.change(w)
			}
			before := slices.Clone(w.in.Used)
			first := JudgePoolClasses(w.in)
			w.write(first, 1)
			var drivers []string
			for _, u := range w.in.Used {
				if u.Name == "a" {
					drivers = append(drivers, u.Driver)
				}
			}
			if !slices.Equal(drivers, tc.drivers) || len(w.in.Used) != len(before) {
				t.Errorf("the drivers %q on %d entries, want %q on %d", drivers, len(w.in.Used), tc.drivers, len(before))
			}
			// Another driver that comes later changes nothing.
			w.in.Published = by(two)
			w.write(JudgePoolClasses(w.in), 1)
			if d := NotedPool(w.in.Used, "a", entry.UID).Driver; tc.drivers[0] == one && d != one {
				t.Errorf("the driver is %q later", d)
			}
		})
	}
}

// TestJudgePoolClassesNamesLost: with both lists of the used names lost the
// write protection was missing too, so a status may be forged. No pool is
// accepted until an administrator confirms a new list.
func TestJudgePoolClassesNamesLost(t *testing.T) {
	const lost = ReasonPoolNamesLost + " "
	w := newPoolWorld()
	w.create("a", cardA, "n1")
	w.create("b", cardA, "n2")
	w.judge()
	w.in.HandMade = []string{"hand"}
	w.create("new", cardA, "n4")
	w.create("late", cardB, every)
	w.create("leaving", cardB, "n1")
	w.remove("leaving")
	w.in.Untrusted = map[types.UID]int64{w.class("late").UID: 1}
	forged := w.class("a")
	forged.Status.Accepted = &v1alpha1.PoolClassNodes{Nodes: []string{"n1", "n3"}}
	forged.Status.Conditions = []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue}}
	w.in.Used, w.in.NoUsedList = nil, true

	for _, look := range []string{"first", "second"} {
		j := w.judge()
		checkOutcome(t, look+" look", outcome(j), map[string]string{
			"a": lost + "n1,n3", "b": lost + "n2", "new": lost + "nothing", "late": lost + "nothing", "leaving": lost + "nothing",
		})
		if len(j.Note) != 0 || !j.NamesLost {
			t.Errorf("%s look: names lost %v, notes %v; a forged status must not start the list", look, j.NamesLost, j.Note)
		}
		for _, v := range j.Verdicts {
			if v.Message != namesLostMessage {
				t.Errorf("%s: message %q", v.Name, v.Message)
			}
		}
	}

	w.in.NoUsedList = false
	j := w.judge()
	if j.NamesLost {
		t.Error("confirmed: the names are still lost")
	}
	checkOutcome(t, "confirmed", outcome(j), map[string]string{
		"a": ReasonPoolAccepted + " n1", "b": ReasonPoolAccepted + " n2", "new": ReasonPoolAccepted + " n4",
		"late": ReasonPoolUnprotectedWrite + " nothing", "leaving": ReasonPoolBeingRemoved + " nothing",
	})
	var noted []string
	for _, u := range j.Note {
		noted = append(noted, u.Name)
	}
	if slices.Sort(noted); !slices.Equal(noted, []string{"a", "b", "hand", "new"}) {
		t.Errorf("the new list has %v", noted)
	}
}

// TestJudgePoolClassesGarbledList: a list that cannot be understood proves
// that there was one, so it is lost even when no class carries a status.
func TestJudgePoolClassesGarbledList(t *testing.T) {
	w := newPoolWorld()
	w.create("old", cardA, "n1")
	w.judge()
	w.gone("old")
	w.in.Used, w.in.UsedListGarbled = nil, true
	if j := w.judge(); !j.NamesLost || len(j.Note) != 0 || len(j.Verdicts) != 0 {
		t.Errorf("no class: %+v, want the names lost and nothing else", j)
	}
	w.create("old", cardA, "n1")
	for _, look := range []string{"first", "second"} {
		j := w.judge()
		checkOutcome(t, look+" look", outcome(j), map[string]string{"old": ReasonPoolNamesLost + " nothing"})
		if !j.NamesLost || len(j.Note) != 0 {
			t.Errorf("%s look: names lost %v, notes %v", look, j.NamesLost, j.Note)
		}
		if m := verdictOf(t, j, "old").Message; m != namesLostMessage {
			t.Errorf("%s look: message %q", look, m)
		}
	}

	w.in.UsedListGarbled = false
	j := w.judge()
	checkOutcome(t, "confirmed", outcome(j), map[string]string{"old": ReasonPoolAccepted + " n1"})
	if j.NamesLost || len(j.Note) != 1 || j.Note[0].UID != w.class("old").UID {
		t.Errorf("confirmed: names lost %v, notes %v", j.NamesLost, j.Note)
	}
}

// TestJudgePoolClassesFirstList: without a list, any sign of an earlier
// verdict means that it was lost, and none means a first install.
func TestJudgePoolClassesFirstList(t *testing.T) {
	for name, tc := range map[string]struct {
		status v1alpha1.GPUPoolClassStatus
		want   string
	}{
		"no status":  {v1alpha1.GPUPoolClassStatus{}, ReasonPoolAccepted + " n1"},
		"generation": {v1alpha1.GPUPoolClassStatus{ObservedGeneration: 1}, ReasonPoolNamesLost + " nothing"},
		"condition":  {v1alpha1.GPUPoolClassStatus{Conditions: []metav1.Condition{{Type: "Ready"}}}, ReasonPoolNamesLost + " nothing"},
		"nodes":      {v1alpha1.GPUPoolClassStatus{Accepted: &v1alpha1.PoolClassNodes{AllNodes: true}}, ReasonPoolNamesLost + " nothing"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPoolWorld()
			w.in.NoUsedList = true
			w.create("a", cardA, "n1")
			w.create("other", cardB, every)
			w.class("other").Status = tc.status
			if got := outcome(w.judge())["a"]; got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
	t.Run("only refused pools, second look", func(t *testing.T) {
		w := newPoolWorld()
		w.in.NoUsedList, w.in.DeviceClasses = true, map[string]types.UID{"a": ""}
		w.create("a", cardA, every)
		for _, look := range []string{"first", "second"} {
			j := w.judge()
			checkOutcome(t, look+" look", outcome(j), map[string]string{"a": ReasonPoolNameTaken + " nothing"})
			if j.NamesLost || len(j.Note) != 0 {
				t.Errorf("%s look: names lost %v, notes %v", look, j.NamesLost, j.Note)
			}
		}
	})
	w := newPoolWorld()
	w.in.NoUsedList, w.in.HandMade = true, []string{"hand"}
	if j := w.judge(); !slices.Equal(j.Note, []UsedPoolName{{Name: "hand"}}) {
		t.Errorf("without any class: notes %v", j.Note)
	}
}

const namesLostMessage = "The list of the pool names used before is lost. Check the pools, then add the annotation opengpuaas.io/used-pool-names-confirmed (a date or a name) " +
	"to the ValidatingAdmissionPolicy gpupoolclass-write-protection. Names of pools already removed will not be on the new list: do not use them again. " +
	"Until then new requests wait in every pool, and no reservation is made longer. What runs goes on."

const unprotectedMessage = "This pool may have been written while its write protection was missing. Check it, then change spec.reviewed (a date or a name). " +
	"Until then new requests in this pool wait, and no reservation is made longer. What runs goes on."

// TestJudgePoolClassesHandMadeCards: a pool never shares a card with one made
// by hand, also when the card comes later.
func TestJudgePoolClassesHandMadeCards(t *testing.T) {
	w := newPoolWorld()
	w.in.HandMade = []string{"hand"}
	w.in.Published = []PublishedCards{
		{Model: cardA, Node: "n1"}, {Model: cardA, Node: "n2", HandMadePools: []string{"hand"}}, {Model: cardB, Node: "n1", HandMadePools: []string{"hand"}},
	}
	w.create("a", cardA, "n1")
	w.create("b", cardA, "n2")
	w.create("c", cardB, every)
	checkOutcome(t, "at the start", outcome(w.judge()), map[string]string{
		"a": ReasonPoolAccepted + " n1", "b": ReasonPoolCardsInHandMade + " nothing", "c": ReasonPoolCardsInHandMade + " nothing",
	})
	w.gone("b")
	w.gone("c")
	w.edit("a", every)
	checkOutcome(t, "an edit reaches the card", outcome(w.judge()), map[string]string{"a": ReasonPoolCardsInHandMade + " n1"})
	w.edit("a", "n1", "n3")
	w.judge()
	w.in.Published = append(w.in.Published, PublishedCards{Model: cardA, Node: "n3", HandMadePools: []string{"hand"}})
	checkOutcome(t, "a node arrives: no new requests, the nodes stay", outcome(w.judge()), map[string]string{"a": ReasonPoolCardsInHandMade + " n1,n3"})
	w.edit("a", "n1")
	checkOutcome(t, "corrected", outcome(w.judge()), map[string]string{"a": ReasonPoolAccepted + " n1"})

	w.in.Published = []PublishedCards{{Model: cardA, HandMadePools: []string{"hand"}}}
	checkOutcome(t, "cards of several nodes are in no list", outcome(w.judge()), map[string]string{"a": ReasonPoolAccepted + " n1"})
	w.edit("a", every)
	checkOutcome(t, "but in all nodes", outcome(w.judge()), map[string]string{"a": ReasonPoolCardsInHandMade + " n1"})
}

// TestJudgePoolClassesChosenNodes: chosen nodes are accepted as the operator
// judges, for a new pool and for one that had every node.
func TestJudgePoolClassesChosenNodes(t *testing.T) {
	w := newPoolWorld()
	w.create("a", cardA, every)
	w.create("b", cardB, "n1")
	j := JudgePoolClasses(w.in)
	want := map[string]string{"a": ReasonPoolAccepted + " " + every, "b": ReasonPoolAccepted + " n1"}
	checkOutcome(t, "new", outcome(j), want)
	w.write(j, len(j.Verdicts)+1)
	w.edit("a", "n1")
	want["a"] = ReasonPoolAccepted + " n1"
	checkOutcome(t, "edited", outcome(JudgePoolClasses(w.in)), want)
}

// TestJudgePoolClassesMessages: what the administrator reads.
func TestJudgePoolClassesMessages(t *testing.T) {
	const tail = " This change is not applied, and new requests in this pool wait until the list is corrected. " +
		"What runs goes on, and a request already being placed can still get its GPU on the pool's present nodes."
	w := newPoolWorld()
	w.in.HandMade = []string{"hand"}
	w.create("a", cardA, "n1", "n2")
	w.create("b", cardA, "n3")
	w.create("c", cardB, every)
	w.judge()
	w.in.Used = append(w.in.Used, UsedPoolName{Name: "old", UID: "x"})
	w.edit("b", "n3", "n2", "n1")
	w.create("old", cardA, "n4")
	w.create("hand", cardA, "n4")
	w.create("new", cardA, "n2")
	w.create("both", cardB, every)
	w.create("typo", "NVIDIA A1000", every)
	w.create("late", cardA, "n4")
	w.in.Untrusted = map[types.UID]int64{w.class("late").UID: 1}
	j := w.judge()
	for name, want := range map[string]string{
		"a":    "The pool is accepted.",
		"b":    "Node n1 already belongs to pool a." + tail,
		"old":  "This name was used before. Choose another name; the name shown to users can stay the same.",
		"hand": "The name hand belongs to a pool that was made by hand. Choose another name; the name shown to users can stay the same.",
		"new":  "Node n2 already belongs to pool a. This pool gives no GPU until this is solved.",
		"both": "Every node with this card model already belongs to pool c. This pool gives no GPU until this is solved.",
		"typo": `No node publishes cards of the model "NVIDIA A1000". The pool starts by itself when one does. If the model is misspelt, delete the pool and create it again.`,
		"late": unprotectedMessage,
	} {
		if got := verdictOf(t, j, name).Message; got != want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, want)
		}
	}
	for _, v := range j.Verdicts {
		if v.Message == "" || v.Reason == "" {
			t.Errorf("%s has no reason or no message", v.Name)
		}
	}
}

// TestJudgePoolClassesBadNodes: what the schema refuses is refused here too,
// and an empty accepted list is nothing, never every node.
func TestJudgePoolClassesBadNodes(t *testing.T) {
	w := newPoolWorld()
	w.create("a", cardA)
	w.create("b", cardA, "n1")
	w.class("b").Spec.AllNodes = true
	w.create("c", cardA, every)
	w.class("a").Status.Accepted = &v1alpha1.PoolClassNodes{}
	checkOutcome(t, "", outcome(w.judge()), map[string]string{
		"a": ReasonPoolNodesNotSaid + " nothing", "b": ReasonPoolNodesNotSaid + " nothing", "c": ReasonPoolAccepted + " " + every,
	})
}

// poolsShareANode tells whether two node choices have a node in common.
func poolsShareANode(a, b *v1alpha1.PoolClassNodes) bool {
	if a == nil || b == nil {
		return false
	}
	return a.AllNodes || b.AllNodes || slices.ContainsFunc(a.Nodes, func(n string) bool { return slices.Contains(b.Nodes, n) })
}

// checkNobodyShares looks at the statuses as they are stored.
func (w *poolWorld) checkNobodyShares(t *testing.T, when string) {
	t.Helper()
	for i := range w.in.Classes {
		for k := range i {
			a, b := &w.in.Classes[i], &w.in.Classes[k]
			if a.Spec.Model == b.Spec.Model && poolsShareANode(a.Status.Accepted, b.Status.Accepted) {
				t.Fatalf("%s: %s has %s and %s has %s", when, a.Name, nodesText(a.Status.Accepted), b.Name, nodesText(b.Status.Accepted))
			}
		}
	}
}

// TestJudgePoolClassesRandomEdits: over random lives of pools, whatever is
// created, edited, deleted, plugged in or out, and wherever the operator
// stops: two pools of a model never have the same node; a pool loses a node
// only by its own edit; a wait has a true cause; the judgement ends, says the
// same twice, and depends neither on the order of the classes nor on where
// the operator was stopped.
func TestJudgePoolClassesRandomEdits(t *testing.T) {
	accepted, waited, refusedEdits := 0, 0, 0
	for seed := range uint64(300) {
		r := rand.New(rand.NewPCG(seed, 2)) //nolint:gosec // a repeatable test, no secret
		w := newPoolWorld()
		choice := func() []string {
			if r.IntN(6) == 0 {
				return []string{every}
			}
			var out []string
			for _, n := range []string{"n1", "n2", "n3", "n4", "n5"} {
				if r.IntN(3) == 0 {
					out = append(out, n)
				}
			}
			if out == nil {
				out = []string{"n1"}
			}
			r.Shuffle(len(out), func(i, k int) { out[i], out[k] = out[k], out[i] })
			return out
		}
		step := func() {
			if len(w.in.Classes) == 0 || r.IntN(5) == 0 {
				w.create(fmt.Sprintf("p%d", 9-w.created%10+10*(w.created/10)), []string{cardA, cardA, cardB}[r.IntN(3)], choice()...)
				if n := len(w.in.Classes); n > 1 && r.IntN(3) == 0 {
					w.in.Classes[n-1].CreationTimestamp = w.in.Classes[n-2].CreationTimestamp
				}
				return
			}
			c := &w.in.Classes[r.IntN(len(w.in.Classes))]
			switch r.IntN(8) {
			case 0:
				w.remove(c.Name)
			case 1:
				if !c.DeletionTimestamp.IsZero() {
					w.gone(c.Name)
				}
			case 2:
				p := &w.in.Published[r.IntN(len(w.in.Published))]
				if p.HandMadePools = nil; r.IntN(4) == 0 {
					p.HandMadePools = []string{"hand"}
				}
			default:
				w.edit(c.Name, choice()...)
			}
		}
		for look := range 12 {
			for range 1 + r.IntN(4) {
				step()
			}
			when := fmt.Sprintf("seed %d, look %d", seed, look)
			before := w.copy()
			j := JudgePoolClasses(w.in)
			if !reflect.DeepEqual(before.in, w.copy().in) {
				t.Fatalf("%s: the judgement changed its input", when)
			}
			if len(j.Verdicts) != len(w.in.Classes) {
				t.Fatalf("%s: %d verdicts on %d classes", when, len(j.Verdicts), len(w.in.Classes))
			}

			shuffled := w.copy()
			r.Shuffle(len(shuffled.in.Classes), func(i, k int) {
				shuffled.in.Classes[i], shuffled.in.Classes[k] = shuffled.in.Classes[k], shuffled.in.Classes[i]
			})
			if again := JudgePoolClasses(shuffled.in); !reflect.DeepEqual(j, again) {
				t.Fatalf("%s: another order of the classes gives another result:\n%+v\n%+v", when, j, again)
			}

			for stop := range len(j.Verdicts) + 2 {
				s := w.copy()
				s.write(j, stop)
				s.checkNobodyShares(t, fmt.Sprintf("%s, stopped after %d writes", when, stop))
				if got := outcome(s.judge()); !maps.Equal(got, outcome(j)) {
					t.Fatalf("%s, stopped after %d writes, then judged again: %v, want %v", when, stop, got, outcome(j))
				}
			}

			// Somebody edits a pool between two writes: the write of its verdict
			// fails, and those behind it are not made.
			if len(j.Verdicts) == 0 {
				continue
			}
			s, edited, at := w.copy(), j.Verdicts[r.IntN(len(j.Verdicts))].Name, r.IntN(len(j.Verdicts))
			s.write(j, 1)
			for i := range j.Verdicts {
				if i == at {
					s.edit(edited, choice()...)
				}
				if i >= at && j.Verdicts[i].Name == edited {
					break
				}
				s.write(PoolClassJudgement{Verdicts: j.Verdicts[i:]}, 2)
				s.checkNobodyShares(t, when+", edited between two writes")
			}
			s.judge()
			s.checkNobodyShares(t, when+", edited between two writes, then judged again")

			w.write(j, len(j.Verdicts)+1)
			names := map[string]bool{}
			for _, u := range w.in.Used {
				if names[u.Name] {
					t.Fatalf("%s: the name %s is noted twice", when, u.Name)
				}
				names[u.Name] = true
			}
			for _, v := range j.Verdicts {
				old, now := before.class(v.Name), w.class(v.Name)
				own := &v1alpha1.PoolClassNodes{AllNodes: now.Spec.AllNodes, Nodes: slices.Sorted(slices.Values(now.Spec.Nodes))}
				switch {
				case v.Accepted:
					accepted++
					if nodesText(v.Nodes) != nodesText(own) {
						t.Fatalf("%s: %s is accepted with %s, its spec says %s", when, v.Name, nodesText(v.Nodes), nodesText(own))
					}
				case nodesText(v.Nodes) != nodesText(old.Status.Accepted):
					t.Fatalf("%s: %s is refused and has %s instead of %s", when, v.Name, nodesText(v.Nodes), nodesText(old.Status.Accepted))
				case v.Nodes != nil:
					refusedEdits++
				}
				if v.Reason != ReasonPoolNodeTaken {
					continue
				}
				waited++
				if !slices.ContainsFunc(w.in.Classes, func(o v1alpha1.GPUPoolClass) bool {
					return o.Name != v.Name && o.Spec.Model == now.Spec.Model && poolsShareANode(own, o.Status.Accepted)
				}) {
					t.Fatalf("%s: %s waits for a node nobody has", when, v.Name)
				}
			}
		}
	}
	if accepted < 1000 || waited < 1000 || refusedEdits < 500 {
		t.Errorf("the lives are too quiet to prove anything: %d accepted, %d waited, %d refused edits", accepted, waited, refusedEdits)
	}
}

// BenchmarkJudgePoolClasses is the largest cluster the limits allow: 32 pools
// of 256 nodes each. The operator judges again whenever a card changes.
func BenchmarkJudgePoolClasses(b *testing.B) {
	w := newPoolWorld()
	for p := range MaxPools {
		var nodes []string
		for n := range 256 {
			nodes = append(nodes, fmt.Sprintf("node-%03d-%02d", n, p))
		}
		w.create(fmt.Sprintf("pool-%02d", p), cardA, nodes...)
	}
	w.judge()
	for b.Loop() {
		JudgePoolClasses(w.in)
	}
}
