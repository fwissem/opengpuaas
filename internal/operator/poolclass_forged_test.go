package operator

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// forgeAccepted writes the status that somebody with the right on it can write
// while the protection is missing.
func (g *poolRig) forgeAccepted(name string, observed int64) {
	g.change(name, func(c *v1alpha1.GPUPoolClass) {
		c.Status.Accepted = &v1alpha1.PoolClassNodes{AllNodes: true}
		c.Status.ObservedGeneration = observed
		meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{Type: ConditionPoolAccepted, Status: metav1.ConditionTrue,
			Reason: ReasonPoolAccepted, Message: "The pool is accepted.", ObservedGeneration: observed})
	})
}

func (g *poolRig) accepted(name string) bool {
	return meta.IsStatusConditionTrue(g.class(name).Status.Conditions, ConditionPoolAccepted)
}

// blind keeps every look from knowing the cards: they cannot be read, or the
// resource pool of another driver stays incomplete.
func (g *poolRig) blind(half bool) {
	if g.noCards = !half; half {
		s := publishing("n9", 2, "a network card")
		s.Name, s.Spec.Driver = "nic", "nic.example.org"
		g.put(s)
	}
}

// blindLook is a look meanwhile: only cards that cannot be read are an error.
func (g *poolRig) blindLook() {
	g.t.Helper()
	if g.noCards {
		g.fails("cards unreadable")
		return
	}
	g.look()
}

func (g *poolRig) sees() {
	g.noCards = false
	delete(g.objs, "ResourceSlice/nic")
}

// TestPoolClassesQueue: slices that change without end leave the install its
// turn, and many changes make one look. The queue is the real one.
func TestPoolClassesQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := priorityqueue.New[ctrl.Request]("pool-classes-test")
		defer q.ShutDown()
		install := ctrl.Request{NamespacedName: types.NamespacedName{Name: v1alpha1.OpenGPUaaSName}}
		// As the controller has it from its first list on, at every resync too.
		low := priorityqueue.AddOpts{Priority: new(handler.LowPriority)}
		q.AddWithOpts(low, install)

		const lasts = time.Hour
		end := time.Now().Add(lasts)
		var changes sync.WaitGroup
		changes.Go(func() {
			slice := func(version int) client.Object {
				return &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "gpu-n1", ResourceVersion: fmt.Sprint(version)}}
			}
			for i := 0; time.Now().Before(end); i++ {
				poolClassesHandler.Update(t.Context(), event.UpdateEvent{ObjectOld: slice(i), ObjectNew: slice(i + 1)}, q)
				time.Sleep(200 * time.Millisecond)
			}
		})
		installs, looks := 0, 0
		for time.Now().Before(end.Add(-time.Minute)) {
			req, priority, _ := q.GetWithPriority()
			// The work, during which slices change. A look at a large cluster
			// can last longer than the delay, so the next one is due at once.
			time.Sleep(8 * time.Second)
			after := 10 * time.Minute
			if req == install {
				installs++
			} else {
				looks++
			}
			q.AddWithOpts(priorityqueue.AddOpts{Priority: &priority, After: after}, req)
			q.Done(req)
		}
		changes.Wait()
		if installs < 5 {
			t.Errorf("the install ran %d times in %s, want every 10 minutes", installs, lasts)
		}
		if most := int(lasts / (5 * time.Second)); looks == 0 || looks > most {
			t.Errorf("%d looks in %s, want some, and %d at most", looks, lasts, most)
		}
	})
}

// TestPoolClassesHandlerEvents: every kind of event, and the start, asks for
// one look at low priority, a few seconds late, also in a queue without priorities.
func TestPoolClassesHandlerEvents(t *testing.T) {
	send := map[string]func(poolClassesQueue){
		"create":  func(q poolClassesQueue) { poolClassesHandler.Create(t.Context(), event.CreateEvent{}, q) },
		"update":  func(q poolClassesQueue) { poolClassesHandler.Update(t.Context(), event.UpdateEvent{}, q) },
		"delete":  func(q poolClassesQueue) { poolClassesHandler.Delete(t.Context(), event.DeleteEvent{}, q) },
		"generic": func(q poolClassesQueue) { poolClassesHandler.Generic(t.Context(), event.GenericEvent{}, q) },
		"start": func(q poolClassesQueue) {
			if err := poolClassesStart(t.Context(), q); err != nil {
				t.Error(err)
			}
		},
	}
	queues := map[string]func() poolClassesQueue{
		"priorities": func() poolClassesQueue { return priorityqueue.New[ctrl.Request]("pool-classes-test") },
		"plain": func() poolClassesQueue {
			return workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[ctrl.Request]())
		},
	}
	for kind, make := range queues {
		for name, event := range send {
			t.Run(kind+" "+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					q := make()
					defer q.ShutDown()
					event(q)
					event(q)
					time.Sleep(time.Second)
					if n := q.Len(); n != 0 {
						t.Errorf("%d requests at once, want none before a few seconds", n)
					}
					time.Sleep(9 * time.Second)
					if n := q.Len(); n != 1 { // Get would wait for ever
						t.Fatalf("%d requests after 10 seconds, want 1", n)
					}
					var req ctrl.Request
					if pq, ok := q.(priorityqueue.PriorityQueue[ctrl.Request]); ok {
						var priority int
						if req, priority, _ = pq.GetWithPriority(); priority != handler.LowPriority {
							t.Errorf("priority %d, want %d, that of an install nothing changed", priority, handler.LowPriority)
						}
					} else {
						req, _ = q.Get()
					}
					if req != poolClassesRequest {
						t.Errorf("%v, want %v", req, poolClassesRequest)
					}
					q.Done(req)
					time.Sleep(time.Minute)
					if n := q.Len(); n != 0 {
						t.Errorf("%d more requests, want one for both events", n)
					}
				})
			})
		}
	}
}

// TestPoolClassesNoSliceListWithoutClass: a site without managed pools does
// not pay for a list of all slices at each change of one.
func TestPoolClassesNoSliceListWithoutClass(t *testing.T) {
	g := newPoolRig(t)
	lists := 0
	g.before = func(r string) error {
		if r == "list ResourceSlice" {
			lists++
		}
		return nil
	}
	g.look()
	if lists != 0 {
		t.Errorf("%d lists of the slices without any class", lists)
	}
	g.add("a", cardA)
	g.look()
	if lists != 1 {
		t.Errorf("%d lists of the slices with a class, want 1", lists)
	}
}

// TestPoolNamesOfForgedClasses: a gap in which classes with nodes were made
// uses up no name.
func TestPoolNamesOfForgedClasses(t *testing.T) {
	g := newPoolRig(t)
	g.add("in-use", cardB)
	g.look()
	g.wantNames("before", "in-use")
	delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy)
	for i := range maxUsedPoolNames {
		name := fmt.Sprintf("x%03d", i)
		g.add(name, cardA)
		g.forgeAccepted(name, 1)
	}
	g.settle()
	g.want("a forged pool", "x000", false, ReasonPoolUnprotectedWrite)
	g.wantNames("forged pools", "in-use")
	for i := range maxUsedPoolNames - 1 {
		delete(g.objs, fmt.Sprintf("GPUPoolClass/x%03d", i))
	}
	g.look()
	g.add("honest", cardA)
	g.look()
	g.want("one forged pool left", "honest", false, ReasonPoolNodeTaken)
	// Checked and kept: now its name counts.
	last := fmt.Sprintf("x%03d", maxUsedPoolNames-1)
	g.review(last)
	g.look()
	g.want("checked", last, true, ReasonPoolAccepted)
	g.wantNames("checked", "in-use", last)
	delete(g.objs, "GPUPoolClass/"+last)
	g.look()
	g.want("after the forged ones", "honest", true, ReasonPoolAccepted)
}

// TestPoolClassesForgedUnreadable: also when no look can read everything, a
// class that may have been written unprotected does not stay accepted, and a
// review of its spec does not put a forged verdict in force.
func TestPoolClassesForgedUnreadable(t *testing.T) {
	for _, half := range []bool{false, true} {
		t.Run(fmt.Sprintf("half published %t", half), func(t *testing.T) { testForgedUnreadable(t, half) })
	}
}

func testForgedUnreadable(t *testing.T, half bool) {
	t.Helper()
	t.Run("a gap", func(t *testing.T) {
		g := newPoolRig(t)
		g.add("a", cardA)
		g.look()
		g.add("b", cardB)
		g.look()
		delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy)
		g.forgeAccepted("a", 2) // the generation after the review to come
		g.blind(half)
		g.blindLook()
		for _, name := range []string{"a", "b"} {
			g.want("unreadable", name, false, ReasonPoolUnprotectedWrite)
			if a := g.class(name).Status.Accepted; a == nil || !a.AllNodes {
				t.Errorf("%s lost its nodes: %+v", name, a)
			}
		}
		g.later(time.Minute)
		g.blindLook()
		g.writes = nil
		g.blindLook()
		g.wantNoWrite("refused already")
		g.review("a")
		g.blindLook()
		if g.accepted("a") {
			t.Error("the review of the spec put the forged verdict in force")
		}
		g.sees()
		g.look()
		g.want("readable again", "a", true, ReasonPoolAccepted)
		g.want("not reviewed", "b", false, ReasonPoolUnprotectedWrite)
	})
	t.Run("a pool being removed", func(t *testing.T) {
		g := newPoolRig(t)
		g.add("a", cardA)
		g.look()
		g.change("a", func(c *v1alpha1.GPUPoolClass) {
			c.Finalizers, c.DeletionTimestamp = []string{PoolClassFinalizer}, new(metav1.NewTime(g.now))
		})
		g.blind(half)
		g.look() // an error is logged: the removal needs its next look soon
		g.want("unreadable", "a", false, ReasonPoolBeingRemoved)
	})
	t.Run("the names lost", func(t *testing.T) {
		g := newPoolRig(t)
		g.add("a", cardA)
		g.look()
		for _, kind := range []string{vap, vapBinding} {
			g.annotate(kind, AnnotationUsedPoolNames, nil)
		}
		g.blind(half)
		g.fails("the names lost")
		g.want("unreadable", "a", false, ReasonPoolNamesLost)
	})
	for what, other := range map[string]string{
		"noted for two classes": `[{"name":"a","uid":"uid-other","model":"` + cardA + `"}]`,
		"noted with two models": "",
	} {
		t.Run(what, func(t *testing.T) {
			g := newPoolRig(t)
			g.add("a", cardA)
			g.look()
			if other == "" {
				other = `[{"name":"a","uid":"` + string(g.class("a").UID) + `","model":"` + cardB + `"}]`
			}
			g.annotate(vapBinding, AnnotationUsedPoolNames, &other)
			g.blind(half)
			g.blindLook()
			g.want("unreadable", "a", false, ReasonPoolNameUsedBefore)
			if a := g.class("a").Status.Accepted; a == nil || !a.AllNodes {
				t.Errorf("it lost its nodes: %+v", a)
			}
			g.sees()
			g.look()
			g.want("readable again", "a", false, ReasonPoolNameUsedBefore)
			onPolicy, _ := g.annotation(vap, AnnotationUsedPoolNames)
			onBinding, _ := g.annotation(vapBinding, AnnotationUsedPoolNames)
			if n := strings.Count(onPolicy, `"name":"a"`); n != 2 || onPolicy != onBinding {
				t.Errorf("the names are %s and %s, want both entries on both", onPolicy, onBinding)
			}
		})
	}
	t.Run("a forged verdict on a class noted twice", func(t *testing.T) {
		g := newPoolRig(t)
		g.add("a", cardA)
		g.look()
		delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy)
		g.forgeAccepted("a", 2)
		g.blind(half)
		g.blindLook()
		g.want("a gap", "a", false, ReasonPoolUnprotectedWrite)
		g.later(time.Minute)
		g.blindLook() // the gap is over
		g.review("a")
		g.annotate(vapBinding, AnnotationUsedPoolNames, ptr(`[{"name":"a","uid":"uid-other"}]`))
		g.blindLook()
		g.want("its nodes are still not vouched for", "a", false, ReasonPoolUnprotectedWrite)
		last := meta.FindStatusCondition(g.class("a").Status.Conditions, ConditionPoolAccepted)
		if !strings.Contains(last.Message, "for two different pools") {
			t.Errorf("message %q", last.Message)
		}
	})
	t.Run("the record cannot hold all classes", func(t *testing.T) {
		g := newPoolRig(t)
		g.add("a", cardA)
		g.look()
		delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy)
		g.forgeAccepted("a", 1)
		patches := 0
		g.before = func(r string) error {
			// What narrows the policy; the gap; the classes.
			if r == "patch "+vap+"/"+PoolClassProtectionPolicy {
				if patches++; patches%3 == 0 {
					return apierrors.NewInvalid(vapGVK.GroupKind(), PoolClassProtectionPolicy, nil)
				}
			}
			return nil
		}
		g.fails("too many classes")
		g.want("too many classes", "a", false, ReasonPoolUnprotectedWrite)
	})
	t.Run("the gap itself cannot be recorded", func(t *testing.T) {
		g := newPoolRig(t)
		g.add("a", cardA)
		g.look()
		g.add("fresh", cardB) // no verdict yet, and none is due
		delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy)
		patches := 0
		g.before = func(r string) error {
			if r == "patch "+vap+"/"+PoolClassProtectionPolicy {
				if patches++; patches > 1 {
					return apierrors.NewServiceUnavailable("injected")
				}
			}
			return nil
		}
		g.fails("no record")
		g.want("no record", "a", false, ReasonPoolUnprotectedWrite)
		if s := g.class("fresh").Status; len(s.Conditions) > 0 {
			t.Errorf("a class without a verdict got %+v: without a list that would look like lost names", s)
		}
	})
	t.Run("one refusal that cannot be written does not stop the others", func(t *testing.T) {
		g := newPoolRig(t)
		g.add("a", cardA)
		g.look()
		g.add("b", cardB)
		g.look()
		delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy)
		g.blind(half)
		g.before = func(r string) error {
			if r == "status GPUPoolClass/a" {
				return apierrors.NewServiceUnavailable("injected")
			}
			return nil
		}
		g.fails("a write fails")
		g.want("unreadable", "b", false, ReasonPoolUnprotectedWrite)
	})
}

// TestPoolClassGapNotSettledOverAForgedVerdict: the API server enforces a
// policy a moment after it is put back, so a verdict can be forged, for the
// generation after the review to come, just before the record of the gap is
// settled. Settled over it, the record would vouch for it from the review on;
// the controller reads the two and not the operator, which may stop right then.
func TestPoolClassGapNotSettledOverAForgedVerdict(t *testing.T) {
	for _, reason := range []string{ReasonPoolAccepted, ReasonPoolModelNotPublished, ReasonPoolBeingRemoved} {
		t.Run(reason, func(t *testing.T) { gapNotSettledOver(t, reason) })
	}
}

func gapNotSettledOver(t *testing.T, reason string) {
	g := newPoolRig(t)
	g.add("a", cardA)
	g.look()
	delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy)
	g.look()
	g.want("after the gap", "a", false, ReasonPoolUnprotectedWrite)
	g.forgeAccepted("a", 2)
	if reason != ReasonPoolAccepted {
		g.change("a", func(c *v1alpha1.GPUPoolClass) {
			c.Status.Conditions[0].Status, c.Status.Conditions[0].Reason = metav1.ConditionFalse, reason
		})
	}
	g.later(time.Minute)
	g.before = func(r string) error {
		if r == "status GPUPoolClass/a" {
			return apierrors.NewServiceUnavailable("the operator stopped here")
		}
		return nil
	}
	g.fails("the operator stopped here")
	settled := func() bool {
		text, _ := g.annotation(vap, AnnotationPoolClassRecord)
		return strings.Contains(text, `"settled":true`)
	}
	if got := g.class("a").Status.Conditions[0].Reason; got != reason || settled() {
		t.Fatalf("verdict %s, record settled %t, want the forged %s and false", got, settled(), reason)
	}

	g.before = nil
	g.look()
	g.want("the operator is back", "a", false, ReasonPoolUnprotectedWrite)
	g.look()
	if !settled() {
		t.Error("the record is not settled once no such verdict is left")
	}
	g.review("a")
	g.look()
	g.want("reviewed", "a", true, ReasonPoolAccepted)
}

// TestPoolClassGapSettledBesideARemoval: a class that is long in deletion says
// "being removed", which is not one of the verdicts that name the gap. It is no
// reason to keep the record of the gap open: until it is settled, every new
// pool would need a review.
func TestPoolClassGapSettledBesideARemoval(t *testing.T) {
	g := newPoolRig(t)
	g.add("leaving", cardA)
	g.look()
	g.change("leaving", func(c *v1alpha1.GPUPoolClass) {
		c.Finalizers, c.DeletionTimestamp = []string{PoolClassFinalizer}, new(metav1.NewTime(g.now))
	})
	delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy)
	g.look()
	g.want("after the gap", "leaving", false, ReasonPoolBeingRemoved)
	g.later(time.Minute)
	g.look()
	if text, _ := g.annotation(vap, AnnotationPoolClassRecord); !strings.Contains(text, `"settled":true`) {
		t.Errorf("record %s, want it settled beside a class in deletion", text)
	}
	g.add("new", cardB)
	g.look()
	g.want("made after the gap", "new", true, ReasonPoolAccepted)
}

// TestPoolClassForgedListAfterReview: the review of a class vouches for its
// spec, not for the nodes a stranger put in its status. While the spec cannot
// replace them the class stays "written while unprotected", so that the
// controller makes nothing longer on them.
func TestPoolClassForgedListAfterReview(t *testing.T) {
	forge := map[string]func(*v1alpha1.GPUPoolClass){
		"an accepted verdict": func(*v1alpha1.GPUPoolClass) {},
		"an ordinary refusal": func(c *v1alpha1.GPUPoolClass) {
			c.Status.Conditions[0].Status, c.Status.Conditions[0].Reason = metav1.ConditionFalse, ReasonPoolNodeTaken
		},
		"no verdict": func(c *v1alpha1.GPUPoolClass) { c.Status.Conditions = nil },
	}
	for name, change := range forge {
		for _, cards := range []string{"readable", "unreadable", "half published"} {
			t.Run(name+", cards "+cards, func(t *testing.T) {
				g := newPoolRig(t)
				g.add("a", cardA)
				g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Spec.AllNodes, c.Spec.Nodes = false, []string{"n1"} })
				g.look()
				g.want("before", "a", true, ReasonPoolAccepted)
				delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy)
				g.forgeAccepted("a", 9)
				g.change("a", change)
				if cards != "readable" {
					g.blind(cards == "half published")
				}
				g.blindLook()
				g.later(time.Minute)
				g.blindLook()
				g.sees()
				g.want("the gap", "a", false, ReasonPoolUnprotectedWrite)
				cards := map[string]*unstructured.Unstructured{}
				for k, o := range g.objs { // the driver restarts
					if strings.HasPrefix(k, "ResourceSlice/") {
						cards[k] = o
						delete(g.objs, k)
					}
				}
				g.look() // settles the record
				g.review("a")
				for _, when := range []string{"reviewed", "looked at again"} {
					g.look()
					g.want(when, "a", false, ReasonPoolUnprotectedWrite)
					if c := g.class("a"); !strings.Contains(c.Status.Conditions[0].Message, "No node publishes cards") || !c.Status.Accepted.AllNodes {
						t.Errorf("%s: %+v", when, c.Status)
					}
				}
				g.writes = nil
				g.look()
				g.wantNoWrite("nothing changed")
				maps.Copy(g.objs, cards)
				g.look()
				g.want("the cards are back", "a", true, ReasonPoolAccepted)
				if a := g.class("a").Status.Accepted; a.AllNodes || !slices.Equal(a.Nodes, []string{"n1"}) {
					t.Errorf("accepted %+v, want the nodes of the spec", a)
				}
				g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Spec.Model = cardB })
				g.look()
				g.want("refused later, for its own reason", "a", false, ReasonPoolModelChanged)
			})
		}
	}
}

// TestPoolClassesGapWithinLook: the protection goes after the operator checked
// it and before it reads the classes. What is written then is not accepted.
func TestPoolClassesGapWithinLook(t *testing.T) {
	for _, kind := range []string{vap, vapBinding} {
		t.Run(kind, func(t *testing.T) {
			g := newPoolRig(t)
			g.add("a", cardA)
			g.look()
			lists := 0
			g.before = func(r string) error {
				if r != "list GPUPoolClass" {
					return nil
				}
				// The first list is for the removals, the second is judged.
				if lists++; lists == 2 {
					delete(g.objs, kind+"/"+PoolClassProtectionPolicy)
					g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Spec.Reviewed = "a stranger" })
				}
				return nil
			}
			g.fails("the protection is gone")
			g.want("same look", "a", false, ReasonPoolUnprotectedWrite)
			g.look()
			g.want("next look", "a", false, ReasonPoolUnprotectedWrite)
		})
	}
}

// TestPoolClassesInstallForged: with the install object written without its own
// protection, a pool made by hand may be missing in it. No pool gets a node
// then; one that has its nodes keeps them.
func TestPoolClassesInstallForged(t *testing.T) {
	g := newPoolRig(t)
	g.install("hand")
	g.put(labelledClass("hand", `device.attributes["gpu.example.com"].model == "`+cardA+`"`, nil))
	g.add("in-use", cardB)
	g.add("a", cardA)
	g.look()
	g.want("before", "a", false, ReasonPoolCardsInHandMade)
	g.want("before", "in-use", true, ReasonPoolAccepted)
	cr := &v1alpha1.OpenGPUaaS{}
	read := func() {
		t.Helper()
		if err := g.Get(t.Context(), client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, cr); err != nil {
			t.Fatal(err)
		}
	}
	read()
	for _, kind := range []string{vap, vapBinding} {
		delete(g.objs, kind+"/"+WriteProtectionPolicy)
	}
	cr.Spec.Pools, cr.Status.AppliedSpec = []string{"zz"}, nil
	g.put(cr)
	g.look()
	g.want("forged", "a", false, ReasonPoolInstallUntrusted)
	g.want("forged", "in-use", true, ReasonPoolAccepted)
	for range 2 {
		if _, err := g.r.Protect(t.Context()); err != nil {
			t.Fatal(err)
		}
		g.look()
		g.want("protected again, not reviewed", "a", false, ReasonPoolInstallUntrusted)
		g.later(time.Minute)
	}
	if m := g.class("a").Status.Conditions[0].Message; !strings.Contains(m, "spec.reviewed") || !strings.Contains(m, "OpenGPUaaS") {
		t.Errorf("message %q does not say what to do", m)
	}
	read()
	cr.Spec.Pools, cr.Spec.Reviewed = []string{"hand"}, "yes"
	g.put(cr)
	g.look()
	g.want("reviewed", "a", false, ReasonPoolCardsInHandMade)
	read()
	cr.Spec.Pools = nil
	cr.Status.AppliedSpec = cr.Spec.DeepCopy() // by the install pass
	g.put(cr)
	g.look()
	g.want("no pool made by hand", "a", true, ReasonPoolAccepted)
}
