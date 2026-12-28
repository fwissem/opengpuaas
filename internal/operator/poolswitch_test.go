package operator

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const (
	guardKey        = vap + "/" + PoolClassProtectionPolicy
	guardBindingKey = vapBinding + "/" + PoolClassProtectionPolicy
)

func (g *poolRig) held(name string) bool {
	return slices.Contains(g.class(name).Finalizers, PoolClassFinalizer)
}

func (g *poolRig) says(name string) string {
	if c := meta.FindStatusCondition(g.class(name).Status.Conditions, ConditionPoolAccepted); c != nil {
		return c.Message
	}
	return ""
}

// TestPoolFinalizerFirst: a pool is accepted only when its name is noted twice
// and the operator's finalizer holds it. An operator that stops anywhere
// before leaves nothing accepted, and the next look goes on.
func TestPoolFinalizerFirst(t *testing.T) {
	t.Parallel()
	for _, stop := range []string{"patch " + guardKey, "patch " + guardBindingKey, "patch GPUPoolClass/a", "status GPUPoolClass/a"} {
		g := newPoolRig(t)
		g.add("a", cardA)
		// The first patch of the policy and of the binding takes out what
		// narrows them, the second is the list.
		pass := 0
		if strings.HasSuffix(stop, PoolClassProtectionPolicy) {
			pass = 1
		}
		g.before = func(r string) error {
			if r != stop {
				return nil
			}
			if pass--; pass >= 0 {
				return nil
			}
			return errors.New("stopped")
		}
		_, _ = g.r.ReconcilePoolClasses(t.Context())
		if c := g.class("a"); c.Status.Accepted != nil || len(c.Status.Conditions) > 0 {
			t.Errorf("stopped at %s: accepted all the same", stop)
		}
		if g.held("a") != strings.HasPrefix(stop, "status") {
			t.Errorf("stopped at %s: the finalizer is there: %v", stop, g.held("a"))
		}
		g.before = nil
		g.look()
		g.want("the next look after "+stop, "a", true, ReasonPoolAccepted)
		if !g.held("a") {
			t.Errorf("the next look after %s: no finalizer", stop)
		}
	}

	g := newPoolRig(t)
	g.add("a", cardA)
	g.add("b", cardA)
	g.look()
	g.want("no node for it", "b", false, ReasonPoolNodeTaken)
	if g.held("b") {
		t.Error("a pool that was never accepted has the finalizer")
	}

	// Deleted between the note and the finalizer: it goes, its name is used.
	g = newPoolRig(t)
	g.add("a", cardA)
	g.before = func(r string) error {
		if r == "patch GPUPoolClass/a" {
			delete(g.objs, "GPUPoolClass/a")
		}
		return nil
	}
	if res, err := g.r.ReconcilePoolClasses(t.Context()); err != nil || res.RequeueAfter != time.Second {
		t.Errorf("deleted meanwhile: %+v, %v", res, err)
	}
	g.before = nil
	g.wantNames("deleted meanwhile", "a")
}

// TestPoolStoppedAfterFinalizer: an operator that stops between the finalizer
// and the first verdict leaves a class without a status. When the used names
// are lost then, the finalizer tells that there were some, and a confirmation
// takes the name back, so that the pool can be removed.
func TestPoolStoppedAfterFinalizer(t *testing.T) {
	t.Parallel()
	for how, lose := range map[string]func(*removalRig){
		"both lists taken off": func(g *removalRig) {
			g.annotate(vap, AnnotationUsedPoolNames, nil)
			g.annotate(vapBinding, AnnotationUsedPoolNames, nil)
		},
		"both lists garbled": func(g *removalRig) {
			g.annotate(vap, AnnotationUsedPoolNames, ptr("{"))
			g.annotate(vapBinding, AnnotationUsedPoolNames, ptr("{"))
		},
		"the policy and its binding deleted": func(g *removalRig) { g.lose() },
	} {
		for _, deleted := range []bool{false, true} {
			when := fmt.Sprintf("%s, the class deleted %v", how, deleted)
			g := newRemovalRig(t)
			g.settle()
			s := publishing("n1", 1, cardA)
			a := s.Spec.Devices[0].Attributes
			a["productName"] = a["model"] // the attribute of this install
			g.put(s)
			g.add("a", cardA)
			g.failOn("status GPUPoolClass/a")
			g.fails(when)
			g.before = nil
			if c := g.class("a"); !g.held("a") || everAnswered(c) {
				t.Fatalf("%s: not stopped between the two: %+v, %+v", when, c.Finalizers, c.Status)
			}
			uid := g.class("a").UID
			if deleted {
				g.change("a", func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = ptr(metav1.NewTime(g.now)) })
			}
			g.restart()
			lose(g)
			g.settle()
			g.want(when, "a", false, ReasonPoolNamesLost)
			if lists, err := g.r.poolNameLists(t.Context()); !errors.Is(err, errPoolNamesLost) || !slices.Contains(lists[managedNamesList], "a") {
				t.Errorf("%s: the lists are %v, %v", when, lists, err)
			}
			g.annotate(vap, usedPoolNamesConfirmed, ptr("me"))
			g.look()
			if text, _ := g.annotation(vap, AnnotationUsedPoolNames); !strings.Contains(text, `"name":"a","uid":"`+string(uid)+`"`) {
				t.Errorf("%s: confirmed, the names are %s", when, text)
			}
			if !deleted {
				if strings.HasPrefix(how, "the policy") {
					g.review("a")
					g.look()
				}
				g.want(when+", confirmed", "a", true, ReasonPoolAccepted)
				continue
			}
			for end := g.now.Add(10 * time.Minute); g.there("a") && g.now.Before(end); g.later(20 * time.Second) {
				g.look()
			}
			if g.there("a") {
				t.Errorf("%s, confirmed: never removed: %q", when, g.says("a"))
			}
			g.wantIn(when, reservationPolicy, "a")
		}
	}
}

// TestPoolRemovalNamesAfterReview: the policy was lost and made again, and the
// binding has an older list without the name. A pool being deleted waits, and
// says that a change of spec.reviewed ends the wait; it does.
func TestPoolRemovalNamesAfterReview(t *testing.T) {
	t.Parallel()
	g := newRemovalRig(t)
	g.settle()
	s := publishing("n1", 1, cardA)
	a := s.Spec.Devices[0].Attributes
	a["productName"] = a["model"] // the attribute of this install
	g.put(s)
	g.add("a", cardA)
	g.look()
	g.want("in use", "a", true, ReasonPoolAccepted)
	g.change("a", func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = ptr(metav1.NewTime(g.now)) })
	delete(g.objs, vap+"/"+PoolClassProtectionPolicy)
	g.annotate(vapBinding, AnnotationUsedPoolNames, ptr("[]"))
	looks := func(d time.Duration) {
		for end := g.now.Add(d); g.there("a") && g.now.Before(end); g.later(20 * time.Second) {
			g.look()
		}
	}
	looks(20 * time.Minute)
	if !g.there("a") || !strings.Contains(g.says("a"), "change its spec.reviewed") {
		t.Fatalf("there %v, it says %q", g.there("a"), g.says("a"))
	}
	g.review("a")
	looks(20 * time.Minute)
	if g.there("a") {
		t.Errorf("reviewed, and never removed: %q", g.says("a"))
	}
}

// everAnswered tells whether the operator wrote a verdict on the class.
func everAnswered(c *v1alpha1.GPUPoolClass) bool {
	return c.Status.ObservedGeneration != 0 || len(c.Status.Conditions) > 0 || c.Status.Accepted != nil
}

// TestPoolFinalizerPutBack: a finalizer that was lost on a pool in use is back
// at the next look, and only on a pool that the operator accepted, with an
// OpenGPUaaS.
func TestPoolFinalizerPutBack(t *testing.T) {
	t.Parallel()
	lose := func(c *v1alpha1.GPUPoolClass) { c.Finalizers = []string{"example.com/other"} }
	rig := func() *poolRig {
		g := newPoolRig(t)
		g.add("a", cardA)
		g.look()
		g.change("a", lose)
		g.writes = nil
		return g
	}
	g := rig()
	g.look()
	if got := g.class("a").Finalizers; !slices.Equal(got, []string{"example.com/other", PoolClassFinalizer}) {
		t.Errorf("finalizers %q", got)
	}
	g.writes = nil
	g.failOn("patch GPUPoolClass/a")
	g.look() // does not even ask
	g.wantNoWrite("nothing is missing")

	g = rig()
	g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Spec.Model = cardB })
	g.look()
	g.want("refused, with nodes", "a", false, ReasonPoolModelChanged)
	if !g.held("a") {
		t.Error("a pool in use whose change is refused is not held")
	}

	g = rig()
	delete(g.objs, "OpenGPUaaS/"+v1alpha1.OpenGPUaaSName)
	g.look()
	g.want("no install", "a", true, ReasonPoolAccepted)
	if g.held("a") {
		t.Error("a finalizer without an OpenGPUaaS")
	}

	g = rig()
	g.change("a", g.deleted)
	g.look()
	if g.held("a") {
		t.Error("a finalizer on a class being deleted")
	}

	// Noted, and then refused before it had a node: nothing to hold.
	g = newPoolRig(t)
	g.add("a", cardA)
	g.failOn("patch GPUPoolClass/a")
	g.fails("stopped after the note")
	g.before = nil
	g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Spec.Model = "no such card" })
	g.look()
	if c := g.class("a"); c.Status.Accepted != nil || len(c.Status.Conditions) == 0 || g.held("a") {
		t.Errorf("refused, without nodes: held %v, %+v", g.held("a"), c.Status)
	}

	// Nodes that a stranger wrote, under a name that was never noted, or was
	// noted for an older class: the removal of such a class could never end.
	g = newPoolRig(t)
	g.add("again", cardA)
	g.look()
	delete(g.objs, "GPUPoolClass/again")
	g.look()
	delete(g.objs, guardBindingKey)
	for _, name := range []string{"forged", "again"} {
		g.add(name, cardA)
		g.change(name, func(c *v1alpha1.GPUPoolClass) {
			c.UID = "uid-second-" + c.UID
			c.Status.Accepted = &v1alpha1.PoolClassNodes{AllNodes: true}
		})
	}
	for range 3 {
		g.look()
		g.later(time.Minute)
		for _, name := range []string{"forged", "again"} {
			if g.class(name).Status.Accepted == nil {
				t.Errorf("%s lost its nodes, so this test shows nothing", name)
			}
			if g.held(name) {
				t.Errorf("a finalizer on %s, whose name is not noted for it", name)
			}
		}
	}
	g.want("forged in a gap", "forged", false, ReasonPoolUnprotectedWrite)
}

// TestPoolRemovedByTheLooks: the looks alone remove a deleted pool, whatever
// happens to another class or to the cards; the class says what it waits for.
func TestPoolRemovedByTheLooks(t *testing.T) {
	t.Parallel()
	for name, trouble := range map[string]func(*removalRig){
		"nothing else":                    func(*removalRig) {},
		"another class cannot be written": func(g *removalRig) { g.add("z", cardB); g.failOn("status GPUPoolClass/z") },
		"the cards are half published": func(g *removalRig) {
			s := publishing("n9", 2, cardA)
			a := s.Spec.Devices[0].Attributes
			a["productName"] = a["model"] // the attribute of this install
			g.put(s)
		},
		"the cards cannot be read": func(g *removalRig) { g.failOn("list ResourceSlice") },
	} {
		g := newRemovalRig(t, "a")
		g.reservation("a", "r1", func(ga *v1alpha1.GPUReservation) { ga.Status.Phase = v1alpha1.PhaseReserved })
		trouble(g)
		l := &errorLog{}
		looks := func(d time.Duration) {
			t.Helper()
			for end := g.now.Add(d); !g.now.After(end) && g.there("a"); {
				res, err := g.r.ReconcilePoolClasses(ctrl.LoggerInto(t.Context(), logr.New(l)))
				if err != nil && g.there("a") {
					t.Fatalf("%s: the error %v puts off the next look", name, err)
				}
				if g.there("a") && (res.RequeueAfter == 0 || res.RequeueAfter > removalLook) {
					t.Fatalf("%s: the next look is in %s", name, res.RequeueAfter)
				}
				g.later(max(res.RequeueAfter, time.Second))
			}
		}
		looks(10 * time.Minute)
		g.want(name, "a", false, ReasonPoolBeingRemoved)
		g.wantText(name, g.says("a"), "It still has: 1 running.")
		if quiet := name == "nothing else" || name == "the cards are half published"; (len(l.errs) > 0) == quiet {
			t.Errorf("%s: logged %q", name, l.errs)
		}
		written := len(g.own())
		looks(10 * time.Minute)
		if len(g.own()) != written {
			t.Errorf("%s: nothing changed, and written: %q", name, g.own()[written:])
		}
		delete(g.objs, "GPUReservation/r1")
		looks(time.Minute)
		g.wantText(name, g.says("a"), "until no older request can arrive")
		looks(5 * time.Minute)
		if g.there("a") {
			t.Errorf("%s: the pool is not removed", name)
		}
		g.wantIn(name, reservationPolicy, "a")
	}
}

// TestReleasedPoolFreesNodes: another tool's finalizer keeps the object, not
// its nodes. What still has a DeviceClass of the operator, or its finalizer,
// or cannot be told, keeps them.
func TestReleasedPoolFreesNodes(t *testing.T) {
	t.Parallel()
	rig := func() *poolRig {
		g := newPoolRig(t)
		g.add("a", cardA)
		g.look()
		g.add("b", cardA)
		g.look()
		g.want("before", "b", false, ReasonPoolNodeTaken)
		g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Finalizers = []string{"example.com/other"}; g.deleted(c) })
		g.writes = nil
		return g
	}
	g := rig()
	g.look()
	g.want("released", "a", false, ReasonPoolBeingRemoved)
	g.want("released", "b", true, ReasonPoolAccepted)
	if a := g.class("a").Status.Accepted; a != nil {
		t.Errorf("a still has the nodes %+v", a)
	}
	first, second := slices.Index(g.writes, "status GPUPoolClass/a"), slices.Index(g.writes, "status GPUPoolClass/b")
	if first < 0 || second < first {
		t.Errorf("written %q: want the pool that gives up the nodes first", g.writes)
	}
	g.wantNames("released", "a", "b")

	for what, keep := range map[string]func(*poolRig){
		"the operator's finalizer": func(g *poolRig) {
			g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Finalizers = append(c.Finalizers, PoolClassFinalizer) })
		},
		"a DeviceClass of the operator": func(g *poolRig) {
			dc := ourClass("a")
			dc.Annotations[AnnotationPoolClassUID] = string(g.class("a").UID)
			g.put(dc)
		},
		// Read again by the judgement, so only the first answer fails.
		"a part that could not be read": func(g *poolRig) {
			g.once("list DeviceClass", func() error { return errors.New("injected") })
		},
		"names that were lost at the first read": func(g *poolRig) {
			dc := ourClass("a")
			dc.Annotations[AnnotationPoolClassUID] = string(g.class("a").UID)
			g.put(dc)
			kept := g.objs[guardKey].GetAnnotations()[AnnotationUsedPoolNames]
			g.annotate(vap, AnnotationUsedPoolNames, nil)
			g.annotate(vapBinding, AnnotationUsedPoolNames, nil)
			g.once("list DeviceClass", func() error { g.annotate(vap, AnnotationUsedPoolNames, &kept); return nil })
		},
	} {
		g := rig()
		keep(g)
		_, _ = g.r.ReconcilePoolClasses(t.Context())
		if g.class("a").Status.Accepted == nil {
			t.Errorf("%s: a lost its nodes", what)
		}
		if g.class("b").Status.Accepted != nil {
			t.Errorf("%s: b got the nodes of a", what)
		}
		if g.held("a") != (what == "the operator's finalizer") {
			t.Errorf("%s: a finalizer was added to a class being deleted", what)
		}
	}

	// The finalizer went in this very look.
	r := newRemovalRig(t, "a")
	r.change("a", func(c *v1alpha1.GPUPoolClass) { c.Finalizers = append(c.Finalizers, "example.com/other") })
	for range 40 {
		r.look()
		if !r.held("a") {
			break
		}
		r.later(20 * time.Second)
	}
	if c := r.class("a"); r.held("a") || c.Status.Accepted != nil {
		t.Errorf("released: finalizers %q, nodes %+v", c.Finalizers, c.Status.Accepted)
	}
	r.want("released", "a", false, ReasonPoolBeingRemoved)
}
