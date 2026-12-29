package operator

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// switchRig is an installed application, with the hand-made pool mine, on a
// cluster with cards of both models, that takes managed pools.
type switchRig struct {
	*passRig
	// passed is what the last install pass saw, and passAgain when the next one
	// comes although nothing asks for it.
	passed    string
	passAgain time.Time
}

func newSwitchRig(t *testing.T) *switchRig {
	t.Helper()
	g := &switchRig{passRig: newPassRig(t)}
	g.put(labelledClass("mine", `device.driver == "gpu.example.com" && device.attributes["gpu.example.com"].productName == "by hand"`, nil))
	g.cards(cardA, cardB)
	g.passes("the installation")
	g.settle()
	g.writes = nil
	return g
}

// cards publishes these models under the attribute of this install.
func (g *switchRig) cards(models ...string) {
	s := publishing("n1", 1, models...)
	for _, d := range s.Spec.Devices {
		d.Attributes["productName"] = d.Attributes["model"]
	}
	g.put(s)
}

func (g *switchRig) wantText(when, got, want string) {
	g.t.Helper()
	if !strings.Contains(got, want) {
		g.t.Errorf("%s: the class says %q, want %q", when, got, want)
	}
}

func (g *switchRig) deviceClass(name string) *resourcev1.DeviceClass {
	g.t.Helper()
	u := g.objs["DeviceClass/"+name]
	if u == nil {
		return nil
	}
	var dc resourcev1.DeviceClass
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.DeepCopy().Object, &dc); err != nil {
		g.t.Fatal(err)
	}
	return &dc
}

func (g *switchRig) changeClass(name string, f func(*resourcev1.DeviceClass)) {
	dc := g.deviceClass(name)
	f(dc)
	g.put(dc)
}

func (g *switchRig) wanted(name string) *resourcev1.DeviceClass {
	g.t.Helper()
	c := g.class(name)
	dc, err := pools.ManagedPool{Name: name, UID: c.UID, Driver: "gpu.example.com", Attribute: "productName", Model: c.Spec.Model}.DeviceClass()
	if err != nil {
		g.t.Fatal(err)
	}
	return dc
}

// open says whether the pool is Accepted; false also without its class.
func (g *switchRig) open(name string) bool { return g.there(name) && pools.PoolOpen(g.class(name)) }

// made says on how many of the two objects it is noted that the DeviceClass
// was made.
func (g *switchRig) made(name string) int {
	n := 0
	for _, kind := range []string{vap, vapBinding} {
		text, _ := g.annotation(kind, AnnotationUsedPoolNames)
		list, _ := pools.ParseUsedPoolNames(text)
		if slices.ContainsFunc(list, func(u UsedPoolName) bool { return u.Name == name && u.Made }) {
			n++
		}
	}
	return n
}

// round is one look and one install pass, as the queue runs them, and the time
// to the next look. What must hold after each of them is checked: a pool is
// open only with the right DeviceClass, noted as made.
func (g *switchRig) round() error {
	g.t.Helper()
	res, err := g.r.ReconcilePoolClasses(g.ctx)
	if g.before != nil {
		if stopped := g.before("get OpenGPUaaS/" + v1alpha1.OpenGPUaaSName); stopped != nil {
			return errors.Join(err, stopped)
		}
	}
	// A pass comes when a pool comes or goes or the spec changes, goes on until
	// it is through, and else comes from time to time.
	sees := fmt.Sprint(g.kube.rolled, g.objs["OpenGPUaaS/"+v1alpha1.OpenGPUaaSName].GetGeneration())
	for _, name := range []string{"a", "b"} {
		sees += fmt.Sprint(g.there(name) && g.held(name), g.objs["DeviceClass/"+name] != nil)
	}
	var passErr error
	if sees != g.passed || !g.now.Before(g.passAgain) {
		passErr = g.pass()
		if passErr == nil {
			g.passed, g.passAgain = sees, g.now.Add(3*time.Minute)
		}
	}
	for _, name := range []string{"a", "b"} {
		if g.open(name) && g.before == nil {
			if dc := g.deviceClass(name); dc == nil || pools.DeviceClassDifference(dc, g.wanted(name)) != "" {
				g.t.Errorf("%s is open, and its DeviceClass is %+v", name, dc)
			}
			if n := g.made(name); n != 2 {
				g.t.Errorf("%s is open, and its DeviceClass is noted as made on %d objects", name, n)
			}
		}
	}
	err = errors.Join(err, passErr)
	if err != nil {
		g.later(classLook) // the queue waits longer after each failure
	} else {
		g.later(max(time.Second, min(res.RequeueAfter, classLook)))
	}
	return err
}

// until goes on until this holds, and says for how long it did not.
func (g *switchRig) until(what string, holds func() bool) time.Duration {
	g.t.Helper()
	start := g.now
	for !holds() {
		if g.now.Sub(start) > 10*time.Minute {
			g.t.Fatalf("%s: not after 10 minutes; a says %q", what, g.says("a"))
		}
		if err := g.round(); err != nil {
			g.t.Fatalf("%s: %v", what, err)
		}
	}
	return g.now.Sub(start)
}

// holds goes on for five minutes in which this must stay so.
func (g *switchRig) stays(what string, holds func() bool) {
	g.t.Helper()
	for end := g.now.Add(5 * time.Minute); g.now.Before(end); {
		_ = g.round()
		if !holds() {
			g.t.Fatalf("%s: no longer; a says %q", what, g.says("a"))
		}
	}
}

func openRig(t *testing.T) *switchRig {
	t.Helper()
	g := newSwitchRig(t)
	g.add("a", cardA)
	g.until("open", func() bool { return g.open("a") })
	g.writes = nil
	return g
}

func (g *switchRig) classWrites() []string {
	return slices.DeleteFunc(slices.Clone(g.writes), func(w string) bool { return !strings.Contains(w, " DeviceClass/") })
}

// claimFor is a claim that names a DeviceClass; of is the reservation it
// belongs to, nil for none.
func (g *switchRig) claimFor(name, class string, alternative bool, of *v1alpha1.GPUReservation) {
	c := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team"}}
	r := resourcev1.DeviceRequest{Name: "gpu", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: class}}
	if alternative {
		r = resourcev1.DeviceRequest{Name: "gpu", FirstAvailable: []resourcev1.DeviceSubRequest{{Name: "x", DeviceClassName: "other"}, {Name: "y", DeviceClassName: class}}}
	}
	c.Spec.Devices.Requests = []resourcev1.DeviceRequest{r}
	if of != nil {
		c.OwnerReferences = []metav1.OwnerReference{{APIVersion: "opengpuaas.io/v1alpha1", Kind: "GPUReservation", Name: of.Name, UID: of.UID, Controller: ptr(true)}}
	}
	g.put(c)
}

func (g *switchRig) reserved(name, pool string) *v1alpha1.GPUReservation {
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team", UID: types.UID("uid-" + name)}}
	ga.Spec.Pool, ga.Status.ClaimName, ga.Status.Phase = pool, "claim-"+name, v1alpha1.PhaseReserved
	g.put(ga)
	return ga
}

// TestSwitchNewPool is the way of a pool from its file to Accepted.
func TestSwitchNewPool(t *testing.T) {
	t.Parallel()
	g := newSwitchRig(t)
	g.add("a", cardA)
	g.kube.rolled = false
	_ = g.round()
	g.wantVerdict("first look", "a", false, ReasonPoolPreparing)
	g.wantText("first look", g.says("a"), "This pool is being prepared. This takes about five minutes. Next: protection")
	if c := g.class("a"); c.Status.Accepted == nil || !g.held("a") {
		t.Errorf("first look: nodes %+v, finalizers %q", c.Status.Accepted, c.Finalizers)
	}
	g.stays("not rolled out", func() bool { return g.deviceClass("a") == nil && !g.open("a") })
	g.wantText("not rolled out", g.says("a"), "Next: roll-out.")

	// The clock ran meanwhile, as the protection was in place.
	g.kube.rolled = true
	if d := g.until("rolled out at last", func() bool { return g.open("a") }); d > 3*classLook {
		t.Errorf("open only %s after the roll-out", d)
	}

	g = newSwitchRig(t)
	g.add("a", cardA)
	var said []string
	var created time.Time
	inPlace := g.now
	for !g.open("a") {
		if g.now.Sub(inPlace) > 10*time.Minute {
			t.Fatalf("not open: %q", said)
		}
		at := g.now
		if err := g.round(); err != nil {
			t.Fatal(err)
		}
		if text := g.says("a"); len(said) == 0 || said[len(said)-1] != text {
			said = append(said, text)
		}
		if g.deviceClass("a") != nil && created.IsZero() {
			created = at
			if g.open("a") {
				t.Error("accepted in the look that made the DeviceClass")
			}
		}
	}
	if d := created.Sub(inPlace); d < classProtected || d > classProtected+2*classLook {
		t.Errorf("made %s after everything was in place", d)
	}
	for i, next := range []string{"protection (the policy gpu-claim-template-write-protection does not have its name).", "3 minutes of waiting.", "card class.", "The pool is accepted."} {
		if i >= len(said) || !strings.HasSuffix(said[i], next) {
			t.Fatalf("it said %q, want %q at %d", said, next, i)
		}
	}
	if diff := pools.DeviceClassDifference(g.deviceClass("a"), g.wanted("a")); diff != "" {
		t.Errorf("the DeviceClass differs: %s", diff)
	}
	if w := g.classWrites(); !slices.Equal(w, []string{"create DeviceClass/a"}) {
		t.Errorf("written %q", w)
	}

	// Nothing more to do, also for a new process, which has no clock.
	quiet := func(when string) {
		t.Helper()
		g.writes = nil
		g.stays(when, func() bool { return g.open("a") })
		for _, w := range g.writes {
			if !strings.HasPrefix(w, "apply ") {
				t.Errorf("%s: %s", when, w)
			}
		}
	}
	quiet("open")
	g.restart()
	quiet("a new process")
}

// TestSwitchStopped: an operator that stops at any of its writes on the way,
// before it or just after it, leaves nothing that the next one does not finish.
// The DeviceClass is made once, and round checks what an open pool has.
func TestSwitchStopped(t *testing.T) {
	t.Parallel()
	mutates := func(r string) bool {
		verb, _, _ := strings.Cut(r, " ")
		return slices.Contains([]string{"create", "patch", "status", "delete"}, verb)
	}
	count := 0
	g := newSwitchRig(t)
	g.add("a", cardA)
	g.before = func(r string) error {
		if mutates(r) {
			count++
		}
		return nil
	}
	g.until("counted", func() bool { return g.open("a") })
	if count < 10 {
		t.Fatalf("only %d writes", count)
	}
	for n := range count {
		for _, stored := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d, stored %v", n, stored), func(t *testing.T) {
				t.Parallel()
				g := newSwitchRig(t)
				g.add("a", cardA)
				stopped, seen := false, 0
				g.before = func(r string) error {
					if stopped {
						return errors.New("stopped")
					}
					if mutates(r) {
						if seen++; seen == n+1 {
							stopped = !stored
							if stored {
								// The write is done; its answer and all after it are not.
								g.before = func(string) error { return errors.New("stopped") }
								return nil
							}
							return errors.New("stopped")
						}
					}
					return nil
				}
				for i := 0; g.before != nil && !stopped && i < 100 && !g.open("a"); i++ {
					if err := g.round(); err != nil {
						break
					}
				}
				g.before = nil
				g.restart()
				g.until("goes on", func() bool { return g.open("a") })
				creates := 0
				for _, w := range g.classWrites() {
					if w != "create DeviceClass/a" {
						t.Errorf("written %q", w)
					}
					creates++
				}
				if creates != 1 {
					t.Errorf("made %d times", creates)
				}
			})
		}
	}
}

// TestSwitchClaims: no claim may name a pool that never had its DeviceClass,
// whoever it belongs to; when the class is made again, those of the pool's
// reservations may, and only while it is noted that there was one.
func TestSwitchClaims(t *testing.T) {
	t.Parallel()
	for what, claim := range map[string]func(*switchRig){
		"exact":            func(g *switchRig) { g.claimFor("x", "a", false, nil) },
		"an alternative":   func(g *switchRig) { g.claimFor("x", "a", true, nil) },
		"of a reservation": func(g *switchRig) { g.claimFor("claim-r", "a", false, g.reserved("r", "a")) },
	} {
		g := newSwitchRig(t)
		claim(g)
		g.add("a", cardA)
		g.stays(what, func() bool { return g.deviceClass("a") == nil && !g.open("a") })
		g.wantText(what, g.says("a"), "1 claim already names this pool: an administrator must delete it first.")
		for key := range g.objs {
			if strings.HasPrefix(key, "ResourceClaim/") {
				delete(g.objs, key)
			}
		}
		if d := g.until(what+", deleted", func() bool { return g.open("a") }); d > 2*classLook+2*time.Second {
			t.Errorf("%s: opened only %s after the claim went", what, d)
		}
	}

	type repair struct {
		change func(*switchRig)
		opens  bool
	}
	own := func(g *switchRig) { g.claimFor("claim-r", "a", false, g.reserved("r", "a")) }
	for what, c := range map[string]repair{
		"the claim of a reservation": {own, true},
		"another claim":              {func(g *switchRig) { own(g); g.claimFor("x", "a", true, nil) }, false},
		"with labels only": {func(g *switchRig) {
			g.reserved("r", "a")
			g.claimFor("claim-r", "a", false, nil)
		}, false},
		"of a reservation of another pool": {func(g *switchRig) { g.claimFor("claim-r", "a", false, g.reserved("r", "mine")) }, false},
		"of a reservation that is gone": {func(g *switchRig) {
			own(g)
			delete(g.objs, "GPUReservation/r")
		}, false},
		"not noted as made": {func(g *switchRig) {
			own(g)
			g.unmake()
		}, false},
	} {
		g := openRig(t)
		c.change(g)
		delete(g.objs, "DeviceClass/a")
		if !c.opens {
			g.stays(what, func() bool { return g.deviceClass("a") == nil })
			g.wantVerdict(what, "a", false, ReasonPoolPreparing)
			continue
		}
		g.until(what, func() bool { return !g.open("a") })
		g.until(what, func() bool { return g.open("a") })
	}
}

// unmake takes the key made off both lists.
func (g *switchRig) unmake() {
	for _, kind := range []string{vap, vapBinding} {
		text, _ := g.annotation(kind, AnnotationUsedPoolNames)
		text = strings.ReplaceAll(text, `,"made":true`, "")
		g.annotate(kind, AnnotationUsedPoolNames, &text)
	}
}

// TestSwitchBypass: a pool does not open while its cards can be had without a
// reservation; one that is open says so and goes on.
func TestSwitchBypass(t *testing.T) {
	t.Parallel()
	vendor := labelledClass("vendor", `device.driver == "gpu.example.com"`, nil)
	g := openRig(t)
	g.put(vendor)
	g.stays("open, a class that is not protected", func() bool { return g.open("a") })
	g.wantVerdict("open", "a", true, ReasonUnprotectedDeviceClasses)
	g.wantText("open", g.says("a"), "The DeviceClass vendor can give the cards of this pool without a reservation.")

	// Protected in the spec is not protected yet. Only a class that names no
	// driver can be said to be harmless.
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.ProtectedDeviceClasses = []string{"vendor"} })
	g.failOn("apply " + vap + "/" + userPolicy)
	_ = g.round()
	g.wantVerdict("only the spec protects it", "a", true, ReasonUnprotectedDeviceClasses)
	g.before = nil
	g.put(labelledClass("vendor", `device.attributes["x.example.com"].kind == "network"`, nil))
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
		cr.Spec.ProtectedDeviceClasses, cr.Spec.AcknowledgedDeviceClasses = nil, []string{"vendor"}
	})
	if err := g.round(); err != nil {
		t.Fatal(err)
	}
	g.wantVerdict("acknowledged", "a", true, ReasonPoolAccepted)

	for what, bypass := range map[string]func(*switchRig){
		"a class": func(g *switchRig) { g.put(vendor) },
		// The policies do not refuse claims through it before they have it.
		"a class that only the spec protects": func(g *switchRig) {
			g.put(vendor)
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.ProtectedDeviceClasses = []string{"vendor"} })
			g.failOn("apply " + vap + "/" + userPolicy)
		},
		"an old claim through a protected class": func(g *switchRig) {
			g.put(vendor)
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.ProtectedDeviceClasses = []string{"vendor"} })
			g.claimFor("old", "vendor", false, nil)
		},
	} {
		g := newSwitchRig(t)
		g.add("a", cardA)
		g.until("rolled out", func() bool { return strings.HasSuffix(g.says("a"), "3 minutes of waiting.") })
		bypass(g)
		g.stays(what, func() bool { return g.deviceClass("a") == nil && !g.open("a") })
		if what != "a class that only the spec protects" {
			g.wantVerdict(what, "a", false, ReasonUnprotectedDeviceClasses)
		}
	}
}

// TestSwitchLastLook: what changes between the count of the claims and the
// create stops the create, and what changes the protection starts the wait
// again.
func TestSwitchLastLook(t *testing.T) {
	t.Parallel()
	const again, soon = true, false // whether the wait starts again
	for what, c := range map[string]struct {
		change func(*switchRig)
		waits  bool
	}{
		"nothing":                   {func(*switchRig) {}, soon},
		"a binding goes":            {func(g *switchRig) { delete(g.objs, vapBinding+"/"+userPolicy) }, again},
		"a binding only warns":      {func(g *switchRig) { g.changeSpec(vapBinding+"/"+userPolicy, warnOnly) }, again},
		"the fence goes":            {func(g *switchRig) { delete(g.objs, fenceKey) }, again},
		"its binding goes":          {func(g *switchRig) { delete(g.objs, fenceBindingKey) }, again},
		"the name goes from a list": {func(g *switchRig) { g.setVariable(userPolicy, managedNamesList, "[]") }, again},
		// In place, but nobody knows since when: the time counts from the last look at it.
		"a policy is written again": {func(g *switchRig) {
			u := g.objs[vap+"/"+userPolicy]
			u.SetGeneration(u.GetGeneration() + 1)
			g.once("get "+vap+"/"+userPolicy, func() error { g.later(100 * time.Second); return nil })
		}, again},
		"a policy is made again": {func(g *switchRig) { g.objs[vap+"/"+userPolicy].SetUID("another") }, again},
		"the name comes into the spec": {func(g *switchRig) {
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Pools = append(cr.Spec.Pools, "a") })
		}, again},
		"the class is changed": {func(g *switchRig) { g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Spec.Reviewed = "x" }) }, soon},
		"the class is made anew": {func(g *switchRig) {
			c := g.class("a")
			delete(g.objs, "GPUPoolClass/a")
			c.UID, c.ResourceVersion = "uid-new", ""
			g.put(c)
		}, again},
		"OpenGPUaaS is being deleted": {func(g *switchRig) {
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.DeletionTimestamp = ptr(metav1.NewTime(g.now)) })
		}, again},
		"the rules cannot be read again": {func(g *switchRig) { g.once("get "+vap+"/"+userPolicy, func() error { return errors.New("injected") }) }, soon},
		"a DeviceClass without protection": {func(g *switchRig) {
			g.put(labelledClass("vendor", `device.driver == "gpu.example.com"`, nil))
		}, again},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			g := newSwitchRig(t)
			g.add("a", cardA)
			g.until("the wait", func() bool { return strings.HasSuffix(g.says("a"), "3 minutes of waiting.") })
			g.later(classProtected)
			g.once("list GPUReservation", func() error { g.before = nil; c.change(g); return nil })
			g.writes = nil
			if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil {
				t.Fatal(err)
			}
			if got := g.deviceClass("a") != nil; got != (what == "nothing") {
				t.Fatalf("the DeviceClass is made: %v", got)
			}
			if what == "nothing" {
				return
			}
			g.before = nil
			if !g.open("a") && c.waits {
				for end := g.now.Add(classProtected - 2*classLook); g.now.Before(end); {
					_ = g.round()
					if g.deviceClass("a") != nil {
						t.Fatal("made again without the whole wait")
					}
				}
				return
			}
			g.until("goes on", func() bool { return g.open("a") })
		})
	}
}

func warnOnly(spec map[string]any) { spec["validationActions"] = []any{"Warn"} }

// TestSwitchNoted: a pool opens only when it is noted on both objects that its
// DeviceClass was made, and that is noted only of one that was as wanted.
func TestSwitchNoted(t *testing.T) {
	t.Parallel()
	newClass := func() *switchRig {
		g := newSwitchRig(t)
		g.add("a", cardA)
		g.until("made", func() bool { return g.deviceClass("a") != nil })
		return g
	}
	for _, kind := range []string{vap, vapBinding} {
		g := newClass()
		counted := false // only the note is written then, not the protection
		g.before = func(r string) error {
			if counted && strings.HasPrefix(r, "patch "+kind+"/") {
				counted = false
				return errors.New("injected")
			}
			counted = counted || r == "list GPUReservation"
			return nil
		}
		// The next look puts right a binding that lacks the note, before anything else.
		g.stays("the note fails on "+kind, func() bool { return !g.open("a") || kind == vapBinding && g.made("a") == 2 })
		g.before = nil
		g.until("the note is written", func() bool { return g.open("a") })
	}
	// Either of the two objects tells it, and a DeviceClass that only says so
	// of itself comes on no list that is there.
	made := UsedPoolName{Name: "a", UID: "x", Made: true}
	if list := pools.JoinUsedPoolName([]UsedPoolName{made}, UsedPoolName{Name: "a", UID: "x"}); !list[0].Made {
		t.Error("the note is lost when the second object lacks it")
	}
	forged := openRig(t)
	orphan := labelledClass("orphan", `device.driver == "x.example.com"`, map[string]string{ManagedByLabel: ManagedByValue})
	orphan.Annotations = map[string]string{pools.AnnotationPoolClassUID: "gone"}
	forged.put(orphan)
	forged.stays("a DeviceClass that names a pool that never was", func() bool {
		text, _ := forged.annotation(vap, AnnotationUsedPoolNames)
		return forged.open("a") && !strings.Contains(text, "orphan")
	})

	g := newClass()
	g.claimFor("claim-r", "a", false, g.reserved("r", "a"))
	g.changeClass("a", func(c *resourcev1.DeviceClass) { c.Spec.Selectors[0].CEL.Expression = "true" })
	g.stays("changed before it was read back", func() bool { return g.made("a") == 0 && !g.open("a") })
}

// TestSwitchPrepared: no DeviceClass without what must be there before it: the
// nodes stored in the class, and the finalizer.
func TestSwitchPrepared(t *testing.T) {
	t.Parallel()
	g := newSwitchRig(t)
	g.add("a", cardA)
	g.failOn("status GPUPoolClass/a")
	g.stays("the nodes are not stored", func() bool { return g.deviceClass("a") == nil })
	g.before = nil
	g.until("stored", func() bool { return g.open("a") })

	g = newSwitchRig(t)
	g.add("a", cardA)
	g.until("the wait", func() bool { return strings.HasSuffix(g.says("a"), "3 minutes of waiting.") })
	g.later(classProtected)
	g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Finalizers = nil })
	if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil {
		t.Fatal(err)
	}
	if g.deviceClass("a") != nil {
		t.Error("made without the finalizer")
	}
	g.until("the finalizer is back", func() bool { return g.open("a") && g.held("a") })
}

// TestSwitchLateClaim: a claim made just after the first empty count, before
// the create, is not one of the look that counts: the wait after the protection
// is what keeps it out. One that is there at the last count stops the create.
func TestSwitchLateClaim(t *testing.T) {
	t.Parallel()
	g := newSwitchRig(t)
	g.add("a", cardA)
	g.until("the wait", func() bool { return strings.HasSuffix(g.says("a"), "3 minutes of waiting.") })
	g.claimFor("late", "a", false, nil)
	g.stays("a claim during the wait", func() bool { return g.deviceClass("a") == nil })
	g.wantText("a claim during the wait", g.says("a"), "1 claim already names this pool")
}

// TestSwitchChanged: a DeviceClass that was changed closes the pool, stored
// before anything else, and is then deleted and made again.
func TestSwitchChanged(t *testing.T) {
	t.Parallel()
	for what, change := range map[string]func(*resourcev1.DeviceClass){
		"selector":     func(c *resourcev1.DeviceClass) { c.Spec.Selectors[0].CEL.Expression = "true" },
		"a second one": func(c *resourcev1.DeviceClass) { c.Spec.Selectors = append(c.Spec.Selectors, c.Spec.Selectors[0]) },
		"no selector":  func(c *resourcev1.DeviceClass) { c.Spec.Selectors = nil },
		"another model": func(c *resourcev1.DeviceClass) {
			c.Spec.Selectors[0].CEL.Expression = pools.ProductSelector("gpu.example.com", "productName", cardB)
		},
		"another driver": func(c *resourcev1.DeviceClass) {
			c.Spec.Selectors[0].CEL.Expression = pools.ProductSelector("other.example.com", "productName", cardA)
		},
		"extended name": func(c *resourcev1.DeviceClass) { c.Spec.ExtendedResourceName = ptr("example.com/gpu") },
		"configuration": func(c *resourcev1.DeviceClass) { c.Spec.Config = []resourcev1.DeviceClassConfiguration{{}} },
		"a finalizer":   func(c *resourcev1.DeviceClass) { c.Finalizers = []string{"example.com/x"} },
		"an owner":      func(c *resourcev1.DeviceClass) { c.OwnerReferences = []metav1.OwnerReference{{Name: "x", UID: "x"}} },
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			g := openRig(t)
			own := g.reserved("r", "a")
			g.claimFor("claim-r", "a", false, own)
			g.changeClass("a", change)
			if err := g.round(); err != nil {
				t.Fatal(err)
			}
			g.wantVerdict("closed", "a", false, ReasonPoolDeviceClassChanged)
			if w := g.classWrites(); len(w) > 0 {
				t.Fatalf("written in the look that closes the pool: %q", w)
			}
			g.until("again", func() bool { return g.open("a") })
			if w := g.classWrites(); !slices.Equal(w, []string{"delete DeviceClass/a", "create DeviceClass/a"}) {
				t.Errorf("written %q", w)
			}
		})
	}
	// The noted driver publishes the model no more, another one does.
	moved := openRig(t)
	s := publishing("n1", 1, cardA)
	s.Spec.Driver = "other.example.com"
	s.Spec.Devices[0].Attributes["productName"] = s.Spec.Devices[0].Attributes["model"]
	moved.put(s)
	delete(moved.objs, "DeviceClass/a")
	moved.stays("another driver", func() bool { return len(moved.classWrites()) == 0 })

	// More labels and annotations select nothing.
	g := openRig(t)
	g.changeClass("a", func(c *resourcev1.DeviceClass) { c.Labels["x"], c.Annotations["y"] = "x", "y" })
	g.stays("a label more", func() bool { return g.open("a") && len(g.classWrites()) == 0 })
}

// TestSwitchHoldsRepair: a DeviceClass that is not right, and that the operator
// may not or cannot make again, stays, and the pool is closed.
func TestSwitchHoldsRepair(t *testing.T) {
	t.Parallel()
	drift := func(g *switchRig) {
		g.changeClass("a", func(c *resourcev1.DeviceClass) { c.Spec.Selectors[0].CEL.Expression = "true" })
	}
	for what, c := range map[string]struct {
		change       func(*switchRig)
		reason, text string
	}{
		"the cards are not published": {func(g *switchRig) { drift(g); g.cards(cardB) }, ReasonPoolDeviceClassChanged, "The cards of this pool are not published as productName = " + cardA + "."},
		"another claim names it":      {func(g *switchRig) { drift(g); g.claimFor("x", "a", false, nil) }, ReasonPoolDeviceClassChanged, "1 claim already names this pool"},
		"being deleted, held": {func(g *switchRig) {
			g.changeClass("a", func(c *resourcev1.DeviceClass) {
				c.Finalizers, c.DeletionTimestamp = []string{"example.com/x"}, ptr(metav1.NewTime(g.now))
			})
		}, ReasonPoolDeviceClassChanged, "held by the finalizer example.com/x"},
		"without our label": {func(g *switchRig) { g.changeClass("a", func(c *resourcev1.DeviceClass) { c.Labels = nil }) }, ReasonPoolNameTaken, "was not made by OpenGPUaaS"},
		"with another UID": {func(g *switchRig) {
			g.changeClass("a", func(c *resourcev1.DeviceClass) { c.Annotations[AnnotationPoolClassUID] = "uid-other" })
		}, ReasonPoolNameTaken, "was not made by OpenGPUaaS"},
	} {
		g := openRig(t)
		c.change(g)
		g.stays(what, func() bool { return len(g.classWrites()) == 0 })
		g.wantVerdict(what, "a", false, c.reason)
		g.wantText(what, g.says("a"), c.text)
	}
}

// TestSwitchReplaced: the DeviceClass that was read is the one that is
// deleted, never one that took its place.
func TestSwitchReplaced(t *testing.T) {
	t.Parallel()
	g := openRig(t)
	g.changeClass("a", func(c *resourcev1.DeviceClass) { c.Spec.Selectors[0].CEL.Expression = "true" })
	g.once("delete DeviceClass/a", func() error {
		right := g.wanted("a")
		delete(g.objs, "DeviceClass/a")
		g.put(right)
		return nil
	})
	g.until("closed", func() bool { return !g.open("a") })
	g.until("again", func() bool { return g.open("a") })
	if w := g.classWrites(); len(w) > 0 {
		t.Errorf("written %q", w)
	}

	// Somebody was faster with the create.
	g = newSwitchRig(t)
	g.add("a", cardA)
	g.once("create DeviceClass/a", func() error {
		g.put(labelledClass("a", "true", nil))
		return nil
	})
	g.until("taken", func() bool { return strings.Contains(g.says("a"), "was not made by OpenGPUaaS") })
	if w := g.classWrites(); len(w) > 0 {
		t.Errorf("written %q", w)
	}
}

// edited changes the nodes of the pool to the one that has the cards, and gives
// what the operator said before.
func (g *switchRig) edited(name string) v1alpha1.GPUPoolClassStatus {
	before := g.class(name).Status
	g.change(name, func(c *v1alpha1.GPUPoolClass) { c.Spec.AllNodes, c.Spec.Nodes = false, []string{"n1"} })
	return before
}

// TestSwitchUnread: what cannot be read changes no verdict, moves no node and
// writes nothing about a DeviceClass. A fault that is known all the same closes
// the pool.
func TestSwitchUnread(t *testing.T) {
	t.Parallel()
	for _, request := range []string{
		"list DeviceClass", "list ResourceClaim", "list GPUReservation", "get " + vap + "/" + userPolicy, "get " + vapBinding + "/" + userPolicy,
		"get " + fenceKey, "get " + fenceBindingKey, "get " + vap + "/" + settingsPolicy, "list ResourceSlice",
	} {
		t.Run(request, func(t *testing.T) {
			t.Parallel()
			g := openRig(t)
			before := g.edited("a")
			g.failOn(request)
			g.stays("a change of the nodes", func() bool {
				return equality.Semantic.DeepEqual(g.class("a").Status, before) && len(g.classWrites()) == 0
			})
			g.before = nil
			g.until("the change is judged", func() bool {
				st := g.class("a").Status
				return g.open("a") && st.ObservedGeneration == g.class("a").Generation && slices.Equal(st.Accepted.Nodes, []string{"n1"})
			})

			delete(g.objs, "DeviceClass/a")
			g.failOn(request)
			if request == "list DeviceClass" {
				g.stays("no DeviceClass, and nobody can know", func() bool { return g.open("a") && len(g.classWrites()) == 0 })
			} else {
				g.until("no DeviceClass", func() bool { _ = g.round(); return !g.open("a") })
				g.stays("closed", func() bool { return !g.open("a") && len(g.classWrites()) == 0 })
			}
			g.before = nil
			g.until("closed", func() bool { return !g.open("a") })
			g.until("open again", func() bool { return g.open("a") })

			g.changeSpec(vapBinding+"/"+"gpu-claim-template-write-protection", warnOnly)
			g.failOn(request, "apply "+vapBinding+"/"+"gpu-claim-template-write-protection")
			for range 3 {
				_, _ = g.r.ReconcilePoolClasses(g.ctx)
			}
			if g.open("a") {
				t.Error("open, although a binding that was read only warns")
			}

			n := newSwitchRig(t)
			n.add("a", cardA)
			n.until("the wait", func() bool { return strings.HasSuffix(n.says("a"), "3 minutes of waiting.") })
			n.failOn(request)
			n.stays(request, func() bool { return !n.open("a") && n.deviceClass("a") == nil })
		})
	}

	// The DeviceClasses are read once more after the verdict: what only that
	// read fails on is not absent.
	twice := openRig(t)
	judged := false
	twice.before = func(r string) error {
		if judged && r == "list DeviceClass" {
			judged = false
			return errors.New("injected")
		}
		judged = judged || r == "list ResourceSlice"
		return nil
	}
	for range 3 {
		judged = false
		if _, err := twice.r.ReconcilePoolClasses(twice.ctx); err == nil {
			t.Error("the second list: no error")
		}
		if !twice.open("a") {
			t.Fatalf("the second list closed the pool: %q", twice.says("a"))
		}
	}

	// Only the last look at the protection, just before the create, fails.
	late := newSwitchRig(t)
	late.add("a", cardA)
	late.until("the wait", func() bool { return strings.HasSuffix(late.says("a"), "3 minutes of waiting.") })
	late.later(classProtected)
	before := late.edited("a")
	confirming := false
	late.before = func(r string) error {
		confirming = confirming || r == "list GPUReservation"
		if confirming && r == "get "+vap+"/"+userPolicy {
			return errors.New("injected")
		}
		return nil
	}
	_, _ = late.r.ReconcilePoolClasses(late.ctx)
	if late.deviceClass("a") != nil {
		t.Error("made without the last look at the protection")
	}
	if st := late.class("a").Status; !equality.Semantic.DeepEqual(st, before) {
		t.Errorf("judged without the last look at the protection: %+v, was %+v", st, before)
	}

	// Without the used names nobody knows whose the DeviceClass is.
	names := openRig(t)
	names.failOn("get "+vap+"/"+PoolClassProtectionPolicy, "get "+vapBinding+"/"+PoolClassProtectionPolicy)
	c := names.class("a")
	ready, _, err := names.r.keepDeviceClasses(names.ctx, PoolClassInput{Classes: []v1alpha1.GPUPoolClass{*c}}, []*v1alpha1.GPUPoolClass{c}, "")
	if err == nil || !ready[c.UID].Unsure {
		t.Errorf("the used names cannot be read: %+v, %v", ready[c.UID], err)
	}
}

// TestSwitchTypesPending: a change of the nodes of an open pool waits for a type
// check that is not there, and nothing it has is lost.
func TestSwitchTypesPending(t *testing.T) {
	t.Parallel()
	g := openRig(t)
	before := g.edited("a")
	g.kube.types = map[string]map[string]any{userPolicy: {}}
	for range 3 {
		if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if st := g.class("a").Status; !equality.Semantic.DeepEqual(st, before) {
		t.Errorf("status %+v, was %+v", st, before)
	}
	g.kube.types = nil
	g.until("checked", func() bool { return g.class("a").Status.ObservedGeneration == g.class("a").Generation })
	if !g.open("a") {
		t.Errorf("not open: %q", g.says("a"))
	}
}

// TestSwitchKeepsNodes: while nobody can tell whether a pool may have its new
// nodes, no other pool gets the ones it has.
func TestSwitchKeepsNodes(t *testing.T) {
	t.Parallel()
	g := openRig(t)
	n2 := publishing("n2", 1, cardA)
	n2.Spec.Devices[0].Attributes["productName"] = n2.Spec.Devices[0].Attributes["model"]
	g.put(n2)
	g.edited("a")
	g.add("b", cardA)
	g.change("b", func(c *v1alpha1.GPUPoolClass) { c.Spec.AllNodes, c.Spec.Nodes = false, []string{"n2"} })
	// Nor while it cannot be stored that the pool gives them up.
	for _, request := range []string{"list ResourceClaim", "status GPUPoolClass/a"} {
		g.failOn(request)
		_, _ = g.r.ReconcilePoolClasses(g.ctx)
		if a, b := g.class("a").Status.Accepted, g.class("b").Status.Accepted; !a.AllNodes || b != nil {
			t.Errorf("%s: a has %+v, b %+v", request, a, b)
		}
	}
	g.before = nil
	g.until("both", func() bool { return g.open("a") && g.open("b") })
}

// TestSwitchCardsInDoubt: while cards are being published, or cannot be read, a
// pool keeps its verdict and its nodes. A fault of its DeviceClass or of its
// protection closes it; the repair waits until the cards are known.
func TestSwitchCardsInDoubt(t *testing.T) {
	t.Parallel()
	half := publishing("n9", 2, cardA)
	half.Spec.Devices[0].Attributes["productName"] = half.Spec.Devices[0].Attributes["model"]
	for what, fault := range map[string]func(*switchRig){
		"none":     nil,
		"no class": func(g *switchRig) { delete(g.objs, "DeviceClass/a") },
		"a configuration": func(g *switchRig) {
			g.changeClass("a", func(c *resourcev1.DeviceClass) { c.Spec.Config = []resourcev1.DeviceClassConfiguration{{}} })
		},
		"of another": func(g *switchRig) { g.changeClass("a", func(c *resourcev1.DeviceClass) { c.Labels = nil }) },
		"a binding warns": func(g *switchRig) {
			g.changeSpec(vapBinding+"/"+userPolicy, warnOnly)
			g.failOn("apply " + vapBinding + "/" + userPolicy)
		},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			g := openRig(t)
			g.put(half.DeepCopy())
			if fault == nil {
				before := g.edited("a")
				same := func() bool { return equality.Semantic.DeepEqual(g.class("a").Status, before) }
				g.stays("a change of the nodes", same)
				g.failOn("list ResourceClaim")
				g.stays("a change of the nodes, and the claims cannot be read", same)
				g.before = nil
			} else {
				fault(g)
				if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil && g.before == nil {
					t.Fatal(err)
				}
				if g.open("a") || !g.class("a").Status.Accepted.AllNodes {
					t.Fatalf("open %v, nodes %+v", g.open("a"), g.class("a").Status.Accepted)
				}
				g.before = nil
				g.stays("closed", func() bool { return !g.open("a") && len(g.classWrites()) == 0 })
			}
			delete(g.objs, "ResourceSlice/"+half.Name)
			if what != "of another" {
				g.until("published", func() bool { return g.open("a") && g.class("a").Status.ObservedGeneration == g.class("a").Generation })
			}
		})
	}
}

// TestSwitchRefusalWaitsForNoWrite: a pool with a fault is closed although the
// verdict of the pool before it cannot be written, or its own finalizer.
func TestSwitchRefusalWaitsForNoWrite(t *testing.T) {
	t.Parallel()
	g := openRig(t)
	g.add("b", cardB)
	g.until("both", func() bool { return g.open("b") })
	delete(g.objs, "DeviceClass/a")
	delete(g.objs, "DeviceClass/b")
	for _, first := range []string{"a", "b"} {
		g.failOn("status GPUPoolClass/" + first)
		_, _ = g.r.ReconcilePoolClasses(g.ctx)
	}
	if g.open("a") || g.open("b") {
		t.Errorf("a open %v, b open %v", g.open("a"), g.open("b"))
	}

	// Its own verdict, with other nodes in it, fails once.
	g = openRig(t)
	nodes := g.edited("a").Accepted
	delete(g.objs, "DeviceClass/a")
	g.once("status GPUPoolClass/a", func() error { return errors.New("injected") })
	_, _ = g.r.ReconcilePoolClasses(g.ctx)
	if got := g.class("a").Status.Accepted; g.open("a") || !equality.Semantic.DeepEqual(got, nodes) {
		t.Errorf("open %v, nodes %+v, had %+v", g.open("a"), got, nodes)
	}

	g = openRig(t)
	g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Finalizers = nil })
	delete(g.objs, "DeviceClass/a")
	g.failOn("patch GPUPoolClass/a")
	_, _ = g.r.ReconcilePoolClasses(g.ctx)
	if g.open("a") {
		t.Error("open, as its finalizer cannot be written")
	}
}

// TestSwitchFaultCloses: a pool whose fault is proven is closed in the same look,
// on the nodes it has, whatever fails for another pool or for the list of names
// that all share. The other pool then gets nothing, and no node moves.
func TestSwitchFaultCloses(t *testing.T) {
	t.Parallel()
	const guard, record = vap + "/" + PoolClassProtectionPolicy, vapBinding + "/" + PoolClassProtectionPolicy
	injected := errors.New("injected")
	of := schema.GroupResource{Resource: "gpupoolclasses"}
	conflict, gone := apierrors.NewConflict(of, "b", injected), apierrors.NewNotFound(of, "b")
	faults := map[string]func(*switchRig){
		"no DeviceClass": func(g *switchRig) { delete(g.objs, "DeviceClass/a") },
		"its protection only warns": func(g *switchRig) {
			g.changeSpec(vapBinding+"/"+userPolicy, warnOnly)
		},
		"no DeviceClass, and other nodes asked for": func(g *switchRig) {
			delete(g.objs, "DeviceClass/a")
			g.edited("a")
		},
	}
	for what, c := range map[string]struct {
		requests []string
		err      error
		soon     bool // the next look comes at once, and there is no error
	}{
		"the names, on the policy":        {[]string{"patch " + guard}, injected, false},
		"the names, on the binding":       {[]string{"patch " + record}, injected, false},
		"the finalizer, a conflict":       {[]string{"patch GPUPoolClass/b"}, conflict, true},
		"the finalizer, the class gone":   {[]string{"patch GPUPoolClass/b"}, gone, true},
		"the finalizer":                   {[]string{"patch GPUPoolClass/b"}, injected, false},
		"the status, a conflict":          {[]string{"status GPUPoolClass/b"}, conflict, true},
		"the status, the class gone":      {[]string{"status GPUPoolClass/b"}, gone, true},
		"the status":                      {[]string{"status GPUPoolClass/b"}, injected, false},
		"the policy with the names, read": {[]string{"get " + guard, "get " + record}, injected, false},
	} {
		for fault, spoil := range faults {
			t.Run(what+": "+fault, func(t *testing.T) {
				t.Parallel()
				g := openRig(t)
				nodes := g.class("a").Status.Accepted
				g.add("b", cardB)
				// The verdict of the older pool is written first.
				g.change("b", func(c *v1alpha1.GPUPoolClass) { c.CreationTimestamp = metav1.NewTime(g.now.Add(-time.Hour)) })
				spoil(g)
				judging := false // the record of the gap goes on the same policy before
				g.before = func(r string) error {
					judging = judging || r == "list ResourceSlice"
					if judging && slices.Contains(c.requests, r) {
						return c.err
					}
					if r == "apply "+vapBinding+"/"+userPolicy {
						return injected
					}
					return nil
				}
				res, err := g.r.ReconcilePoolClasses(g.ctx)
				if g.open("a") {
					t.Errorf("open, says %q", g.says("a"))
				}
				if got := g.class("a").Status.Accepted; !equality.Semantic.DeepEqual(got, nodes) {
					t.Errorf("a has the nodes %+v, had %+v", got, nodes)
				}
				if b := g.class("b"); b.Status.Accepted != nil || g.open("b") {
					t.Errorf("b got %+v", b.Status)
				}
				if w := g.classWrites(); len(w) > 0 {
					t.Errorf("written %q", w)
				}
				// A binding that cannot be put back is an error of its own.
				soon := c.soon && fault != "its protection only warns"
				if soon && (err != nil || res.RequeueAfter != time.Second) || !soon && err == nil {
					t.Errorf("the next look after %s, %v", res.RequeueAfter, err)
				}
				g.before = nil
				if what == "the policy with the names, read" {
					return // the look after a gap starts the protection again
				}
				g.until("both", func() bool { return g.open("a") && g.open("b") })
			})
		}
	}
}

// TestSwitchRefusesAll: with everything read, every refusal is proven, also when
// the protection of the pool classes cannot be written. A pool that has no answer
// yet waits: its name may not be on the list.
func TestSwitchRefusesAll(t *testing.T) {
	t.Parallel()
	g := openRig(t)
	g.add("b", cardB)
	g.change("b", func(c *v1alpha1.GPUPoolClass) { c.Spec.AllNodes = false }) // no nodes said
	g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Spec.Model = cardB })
	g.failOn("apply " + vap + "/" + PoolClassProtectionPolicy)
	if _, err := g.r.ReconcilePoolClasses(g.ctx); err == nil {
		t.Error("no error")
	}
	g.wantVerdict("another model", "a", false, ReasonPoolModelChanged)
	if a := g.class("a").Status.Accepted; a == nil || !a.AllNodes {
		t.Errorf("a has %+v", a)
	}
	if b := g.class("b"); pools.EverJudged(*b) {
		t.Errorf("b got %+v, %q", b.Status, b.Finalizers)
	}

	// What is read only in part proves none of that.
	g = openRig(t)
	before := g.edited("a")
	g.cards()
	g.failOn("get OpenGPUaaS/" + v1alpha1.OpenGPUaaSName)
	_, _ = g.r.ReconcilePoolClasses(g.ctx)
	if st := g.class("a").Status; !equality.Semantic.DeepEqual(st, before) {
		t.Errorf("judged on half of it: %+v", st)
	}
}

// TestSwitchFaultOfARival: a pool that is only refused as long as another one
// gets the node they both ask for has a fault of its own too. When the other
// one's verdict cannot be written, that fault is what closes it.
func TestSwitchFaultOfARival(t *testing.T) {
	t.Parallel()
	g := newSwitchRig(t)
	delete(g.objs, "ResourceSlice/gpu-n1")
	for _, node := range []string{"n1", "n2", "n3"} {
		s := publishing(node, 1, cardA)
		s.Spec.Devices[0].Attributes["productName"] = s.Spec.Devices[0].Attributes["model"]
		g.put(s)
	}
	on := func(name string, nodes ...string) {
		g.change(name, func(c *v1alpha1.GPUPoolClass) { c.Spec.AllNodes, c.Spec.Nodes = false, nodes })
	}
	g.add("a", cardA)
	on("a", "n1")
	g.later(time.Second)
	g.add("b", cardA)
	on("b", "n3")
	g.until("both", func() bool { return g.open("a") && g.open("b") })
	g.writes = nil

	on("a", "n1", "n2")
	on("b", "n2", "n3")
	delete(g.objs, "DeviceClass/b")
	g.failOn("status GPUPoolClass/a")
	if _, err := g.r.ReconcilePoolClasses(g.ctx); err == nil {
		t.Error("no error")
	}
	g.wantVerdict("no DeviceClass", "b", false, ReasonPoolPreparing)
	if a, b := g.class("a").Status.Accepted.Nodes, g.class("b").Status.Accepted.Nodes; !slices.Equal(a, []string{"n1"}) || !slices.Equal(b, []string{"n3"}) {
		t.Errorf("a has %q, b %q", a, b)
	}
	if w := g.classWrites(); len(w) > 0 {
		t.Errorf("written %q", w)
	}
}

// TestSwitchSelectorTried: a DeviceClass is neither made nor deleted while the
// selector it would get does not work on the cards there are.
func TestSwitchSelectorTried(t *testing.T) {
	t.Parallel()
	g := openRig(t)
	rules, err := g.r.readClassRules(g.ctx)
	if err != nil {
		t.Fatal(err)
	}
	class := g.class("a")
	look := classLookInput{began: g.now, ended: g.now, published: []PublishedCards{{Model: cardA, Node: "n1", Driver: "gpu.example.com", NoSelector: "device x: no such key"}}}
	s := rules.state(look, class)
	s.Open, s.Confirmed = false, true
	s.Live.Spec.Selectors[0].CEL.Expression = "true"
	d, _ := NextClassStep(s, ClassMemory{Protection: s.Protection, Since: g.now.Add(-time.Hour)})
	if d.Step != ClassWait || !strings.Contains(d.Text, "device x: no such key") {
		t.Errorf("%+v", d)
	}
	look.published[0].NoSelector = ""
	s = rules.state(look, class)
	s.Open, s.Confirmed = false, true
	if d, _ := NextClassStep(s, ClassMemory{Protection: s.Protection, Since: g.now.Add(-time.Hour)}); d.Step != ClassDelete {
		t.Errorf("with a selector that works: %+v", d)
	}
}

// TestSwitchStoppedBeforeAWrite: a process that was stopped between the last
// look at the protection and the write does not write on what it saw then.
func TestSwitchStoppedBeforeAWrite(t *testing.T) {
	t.Parallel()
	g := newSwitchRig(t)
	g.add("a", cardA)
	g.until("the wait", func() bool { return strings.HasSuffix(g.says("a"), "3 minutes of waiting.") })
	g.later(classProtected)
	lists := 0
	g.before = func(r string) error {
		if r == "list DeviceClass" {
			if lists++; lists == 4 { // of the last look: the look at the removals, the verdict, the rules, and this
				g.later(classWriteLimit)
			}
		}
		return nil
	}
	if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil {
		t.Fatal(err)
	}
	if g.deviceClass("a") != nil || lists < 4 {
		t.Errorf("made on a look that is %s old, %d lists", classWriteLimit, lists)
	}
	g.before = nil
	g.until("made after a new look", func() bool { return g.open("a") })
}

// TestSwitchStoppedBeforeSending: nor when it is stopped after the look was good,
// with only the sending left.
func TestSwitchStoppedBeforeSending(t *testing.T) {
	t.Parallel()
	for request, rig := range map[string]func(*testing.T) *switchRig{
		"create DeviceClass/a": func(t *testing.T) *switchRig {
			g := newSwitchRig(t)
			g.add("a", cardA)
			return g
		},
		"delete DeviceClass/a": func(t *testing.T) *switchRig {
			g := openRig(t)
			g.changeClass("a", func(c *resourcev1.DeviceClass) { c.Spec.Selectors[0].CEL.Expression = "true" })
			return g
		},
	} {
		g := rig(t)
		stopped, at := false, time.Time{}
		g.once(request, func() error { stopped = true; g.later(classWriteLimit); at = g.now; return nil })
		g.until(request, func() bool { return stopped })
		if next := g.now.Sub(at); next != time.Second {
			t.Errorf("%s: the next look after %s", request, next)
		}
		if w := g.classWrites(); len(w) > 0 {
			t.Errorf("sent on a look that is %s old: %q", classWriteLimit, w)
		}
		g.until("goes on", func() bool { return g.open("a") })
	}
}

// TestSwitchProtection: what is missing in the protection is put back in the
// look, so that an open pool stays open; what cannot be put back closes it.
func TestSwitchProtection(t *testing.T) {
	t.Parallel()
	type state struct {
		damage func(*switchRig)
		// fails is the write that would put it back; empty: none can.
		fails string
	}
	states := map[string]state{
		"no fence":             {func(g *switchRig) { delete(g.objs, fenceKey) }, "create " + fenceKey},
		"no fence binding":     {func(g *switchRig) { delete(g.objs, fenceBindingKey) }, "create " + fenceBindingKey},
		"the fence only warns": {func(g *switchRig) { g.changeSpec(fenceBindingKey, warnOnly) }, "patch " + fenceBindingKey},
		"another selector there": {func(g *switchRig) {
			g.setVariable(DeviceClassProtectionPolicy, poolClassesVariable, `{"a": {"uid": "x", "selector": "true"}}`)
		}, "patch " + fenceKey},
		"no entry":             {func(g *switchRig) { g.setVariable(DeviceClassProtectionPolicy, poolClassesVariable, `{}`) }, "patch " + fenceKey},
		"not a map":            {func(g *switchRig) { g.setVariable(DeviceClassProtectionPolicy, poolClassesVariable, `dyn({})`) }, "patch " + fenceKey},
		"no name in the fence": {func(g *switchRig) { g.setVariable(DeviceClassProtectionPolicy, managedNamesList, `[]`) }, "patch " + fenceKey},
		"another condition": {func(g *switchRig) {
			g.changeSpec(fenceKey, func(spec map[string]any) { spec["matchConditions"].([]any)[0].(map[string]any)["expression"] = "false" })
		}, "patch " + fenceKey},
	}
	entry := func(g *switchRig) string {
		return policyVariable(g.objs[fenceKey], poolClassesVariable)["expression"].(string)
	}
	states["its entry in another text"] = state{func(g *switchRig) {
		g.setVariable(DeviceClassProtectionPolicy, poolClassesVariable, "true ? {} : "+entry(g))
	}, "patch " + fenceKey}
	for policy, list := range namePolicies {
		if list != managedNamesList {
			continue
		}
		states["no "+policy] = state{func(g *switchRig) { delete(g.objs, vap+"/"+policy) }, "create " + vap + "/" + policy}
		states["no binding of "+policy] = state{func(g *switchRig) { delete(g.objs, vapBinding+"/"+policy) }, "apply " + vapBinding + "/" + policy}
		states[policy+" only warns"] = state{func(g *switchRig) { g.changeSpec(vapBinding+"/"+policy, warnOnly) }, "apply " + vapBinding + "/" + policy}
		states["no name in "+policy] = state{func(g *switchRig) { g.setVariable(policy, list, "[]") }, "patch " + vap + "/" + policy}
	}
	for what, s := range states {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			g := openRig(t)
			s.damage(g)
			if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil {
				t.Fatal(err)
			}
			g.wantVerdict("put back", "a", true, ReasonPoolAccepted)
			g.stays("put back", func() bool { return g.open("a") && len(g.classWrites()) == 0 })

			s.damage(g)
			g.failOn(s.fails)
			_, _ = g.r.ReconcilePoolClasses(g.ctx)
			g.wantVerdict("not put back", "a", false, ReasonPoolPreparing)
			g.wantText("not put back", g.says("a"), "Next: protection (")
			if w := g.classWrites(); len(w) > 0 {
				t.Errorf("written %q", w)
			}
			g.before = nil
			if d := g.until("back", func() bool { return g.open("a") }); d < classProtected {
				t.Errorf("open again %s after its protection was back", d)
			}
		})
	}
}

// TestSwitchSettingsOnTheirWay: an install pass that stopped after it wrote the
// policies leaves settings there that are not noted as applied yet. The look
// neither closes an open pool for them nor takes them back.
func TestSwitchSettingsOnTheirWay(t *testing.T) {
	t.Parallel()
	g := openRig(t)
	g.setVariable(userPolicy, "protectedDeviceClasses", `["vendor"]`)
	if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil {
		t.Fatal(err)
	}
	if !g.open("a") {
		t.Errorf("closed: %q", g.says("a"))
	}
	if names, _ := policyNames(g.objs[vap+"/"+userPolicy], "protectedDeviceClasses"); !slices.Equal(names, []string{"vendor"}) {
		t.Errorf("the policy protects %q", names)
	}
}

// TestSwitchTypes: a policy that Kubernetes has not checked, or found a fault
// in, holds a pool that is not open, and no other.
func TestSwitchTypes(t *testing.T) {
	t.Parallel()
	for what, status := range map[string]map[string]any{
		"not checked":  {},
		"an old check": {"observedGeneration": int64(0), "typeChecking": map[string]any{}},
		"a warning":    {"observedGeneration": int64(-1), "typeChecking": map[string]any{"expressionWarnings": []any{map[string]any{"fieldRef": "x", "warning": "y"}}}},
	} {
		for policy := range deviceClassPolicies() {
			g := openRig(t)
			g.kube.types = map[string]map[string]any{policy: status}
			look := func() {
				t.Helper()
				if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil {
					t.Fatal(err)
				}
				g.later(classLook)
			}
			look()
			g.wantVerdict(what+": "+policy, "a", true, ReasonPoolAccepted)
			delete(g.objs, "DeviceClass/a")
			for range 12 {
				look()
			}
			if g.deviceClass("a") != nil {
				t.Errorf("%s: %s: the DeviceClass was made", what, policy)
			}
			g.wantText(what, g.says("a"), "the API server has not checked "+policy)
		}
	}
}

// TestSwitchSettingsPolicy: the settings of a managed pool must be protected
// before it gets its DeviceClass; an open pool does not close for it.
func TestSwitchSettingsPolicy(t *testing.T) {
	t.Parallel()
	for what, change := range map[string]func(*switchRig){
		"no binding": func(g *switchRig) { delete(g.objs, vapBinding+"/"+settingsPolicy) },
		"no policy":  func(g *switchRig) { delete(g.objs, vap+"/"+settingsPolicy) },
		"no name":    func(g *switchRig) { g.setVariable(settingsPolicy, managedPoolsList, "[]") },
		"only warns": func(g *switchRig) { g.changeSpec(vapBinding+"/"+settingsPolicy, warnOnly) },
	} {
		g := openRig(t)
		change(g)
		looks := func() {
			for range 12 {
				if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil {
					t.Fatal(err)
				}
				g.later(classLook)
			}
		}
		looks()
		g.wantVerdict(what, "a", true, ReasonPoolAccepted)
		delete(g.objs, "DeviceClass/a")
		looks()
		if g.deviceClass("a") != nil {
			t.Errorf("%s: the DeviceClass was made", what)
		}
	}
}

// TestSwitchSecondPool: nothing that a second pool needs closes the first or
// writes its DeviceClass, whatever fails for the second.
func TestSwitchSecondPool(t *testing.T) {
	t.Parallel()
	for _, trouble := range []string{"", "create DeviceClass/b", "patch GPUPoolClass/b", "status GPUPoolClass/b", "patch " + fenceKey} {
		g := openRig(t)
		if trouble != "" {
			g.failOn(trouble)
		}
		g.kube.rolled = false
		g.add("b", cardB)
		first := func() bool { return g.open("a") && !slices.Contains(g.classWrites(), "delete DeviceClass/a") }
		g.stays("the roll-out is stopped half-way", first)
		g.kube.rolled = true
		g.stays("rolled out, "+trouble, first)
		g.before = nil
		g.stays("nothing fails any more", first)
		if !g.open("b") {
			t.Errorf("%s: the second pool says %q", trouble, g.says("b"))
		}
		if w := g.classWrites(); !slices.Equal(w, []string{"create DeviceClass/b"}) {
			t.Errorf("%s: written %q", trouble, w)
		}
	}

	// Its entry in the fence is wrong, and cannot be put back.
	g := openRig(t)
	g.add("b", cardB)
	g.until("both", func() bool { return g.open("b") })
	class := g.wanted("a").Spec.Selectors[0].CEL.Expression
	entry := fmt.Sprintf(`"a": {"uid": %s, "selector": %s}`, celString(string(g.class("a").UID)), celString(class))
	g.setVariable(DeviceClassProtectionPolicy, poolClassesVariable, "{"+entry+`, "b": {"uid": "x"}}`)
	g.failOn("patch " + fenceKey)
	_, _ = g.r.ReconcilePoolClasses(g.ctx)
	if !g.open("a") || g.open("b") {
		t.Errorf("a is open: %v, b is open: %v", g.open("a"), g.open("b"))
	}
}

// TestSwitchTwoNewPools: two pools of one file share the wait.
func TestSwitchTwoNewPools(t *testing.T) {
	t.Parallel()
	g := newSwitchRig(t)
	g.add("a", cardA)
	g.add("b", cardB)
	if d := g.until("both", func() bool { return g.open("a") && g.open("b") }); d > classProtected+3*classLook {
		t.Errorf("both open after %s", d)
	}
}

// TestSwitchRemoved: a pool deleted at any time on its way ends without its
// class and without a DeviceClass, and none is made after the delete.
func TestSwitchRemoved(t *testing.T) {
	t.Parallel()
	for n := range 14 {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			g := newSwitchRig(t)
			g.add("a", cardA)
			for range n {
				_ = g.round()
			}
			g.writes = nil
			if g.held("a") {
				g.change("a", func(c *v1alpha1.GPUPoolClass) { g.deleted(c) })
			} else {
				delete(g.objs, "GPUPoolClass/a")
			}
			g.until("gone", func() bool { return !g.there("a") && g.deviceClass("a") == nil })
			if slices.Contains(g.writes, "create DeviceClass/a") {
				t.Error("made after the delete")
			}
		})
	}
}

// TestSwitchUninstall: while OpenGPUaaS is being deleted, or gone, no
// DeviceClass is made.
func TestSwitchUninstall(t *testing.T) {
	t.Parallel()
	for what, end := range map[string]func(*switchRig){
		"being deleted": func(g *switchRig) {
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.DeletionTimestamp = ptr(metav1.NewTime(g.now)) })
		},
		"gone": func(g *switchRig) { delete(g.objs, "OpenGPUaaS/"+v1alpha1.OpenGPUaaSName) },
	} {
		g := openRig(t)
		end(g)
		looks := func(n int) {
			for range n {
				if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil {
					t.Fatal(err)
				}
				g.later(classLook)
			}
		}
		looks(3)
		if g.open("a") != (what == "being deleted") {
			t.Errorf("%s: open is %v", what, g.open("a"))
		}
		delete(g.objs, "DeviceClass/a")
		looks(12)
		if g.deviceClass("a") != nil || g.open("a") {
			t.Errorf("%s: the DeviceClass is %v, open is %v", what, g.deviceClass("a"), g.open("a"))
		}
	}
}

// TestSwitchLostNames: a DeviceClass of the operator whose pool class is gone
// is known after the list of the used names was lost and confirmed. Its removal
// then ends, and until then it holds the uninstall.
func TestSwitchLostNames(t *testing.T) {
	t.Parallel()
	orphan := func(t *testing.T, lose func(*switchRig)) *switchRig {
		t.Helper()
		g := openRig(t)
		delete(g.objs, "GPUPoolClass/a")
		lose(g)
		return g
	}
	loss := map[string]func(*switchRig){
		"the lists are taken off": func(g *switchRig) {
			g.annotate(vap, AnnotationUsedPoolNames, nil)
			g.annotate(vapBinding, AnnotationUsedPoolNames, nil)
		},
		"the lists are garbled": func(g *switchRig) {
			g.annotate(vap, AnnotationUsedPoolNames, ptr("{"))
			g.annotate(vapBinding, AnnotationUsedPoolNames, ptr("{"))
		},
		"the policy and its binding are gone": func(g *switchRig) { g.lose() },
	}
	for what, lose := range loss {
		g := orphan(t, lose)
		_ = g.round()
		_ = g.round()
		g.stays(what+", not confirmed", func() bool {
			return g.deviceClass("a") != nil && !strings.Contains(strings.Join(annotationsOf(g), " "), `"name"`)
		})
		if _, err := g.r.poolsLeft(g.ctx, g.cr()); !errors.Is(err, errPoolNamesLost) {
			t.Errorf("%s: before the confirmation the uninstall says %v", what, err)
		}

		// The DeviceClasses cannot be read: the confirmation is not used up.
		g.annotate(vap, usedPoolNamesConfirmed, ptr("2026-12-26"))
		g.failOn("list DeviceClass")
		_, _ = g.r.ReconcilePoolClasses(g.ctx)
		g.before = nil
		if text, _ := g.annotation(vap, usedPoolNamesConfirmed); text == "" {
			t.Fatalf("%s: the confirmation went without the DeviceClasses", what)
		}

		res, err := g.r.ReconcilePoolClasses(g.ctx)
		if err != nil {
			t.Fatal(err)
		}
		// The removals were looked at before the new list, so the next look begins this one.
		if res.RequeueAfter <= 0 || res.RequeueAfter > time.Second {
			t.Errorf("%s: the next look, which begins the removal, comes after %v", what, res.RequeueAfter)
		}
		for i, text := range annotationsOf(g) {
			if !strings.Contains(text, `"name":"a","uid":`) {
				t.Errorf("%s: after the confirmation list %d is %s", what, i, text)
			}
		}
		if text, _ := g.annotation(vap, usedPoolNamesConfirmed); text != "" {
			t.Errorf("%s: the confirmation stays", what)
		}
		if left, err := g.r.poolsLeft(g.ctx, g.cr()); err != nil || !strings.Contains(left, "1 managed pool is still being removed") {
			t.Errorf("%s: the uninstall says %q, %v", what, left, err)
		}
		g.until(what+", removed", func() bool { return g.deviceClass("a") == nil })
		if left, err := g.r.poolsLeft(g.ctx, g.cr()); err != nil || left != "" {
			t.Errorf("%s: at the end the uninstall says %q, %v", what, left, err)
		}
	}

	// Without a UID, or with the name of a pool made by hand, it is nobody's.
	g := newSwitchRig(t)
	loss["the lists are taken off"](g)
	g.put(labelledClass("x", "true", map[string]string{ManagedByLabel: ManagedByValue}))
	mine := g.deviceClass("mine")
	mine.Labels, mine.Annotations = map[string]string{ManagedByLabel: ManagedByValue}, map[string]string{AnnotationPoolClassUID: "uid-old"}
	g.put(mine)
	_ = g.round()
	g.wantNames("not ours", "mine")
	if g.deviceClass("x") == nil || g.deviceClass("mine") == nil {
		t.Error("a DeviceClass of somebody else is gone")
	}
}

func annotationsOf(g *switchRig) []string {
	policy, _ := g.annotation(vap, AnnotationUsedPoolNames)
	binding, _ := g.annotation(vapBinding, AnnotationUsedPoolNames)
	return []string{policy, binding}
}

// lookWithoutPools is what a look at a site without a GPUPoolClass asks, as
// recorded before the operator made any DeviceClass, and at its end the reads
// of keepClaimBindings and KeepPoolEditorGuard, which need no pool.
var lookWithoutPools = []string{
	"get ValidatingAdmissionPolicy/gpupoolclass-write-protection",
	"get ValidatingAdmissionPolicyBinding/gpupoolclass-write-protection",
	"list GPUPoolClass",
	"get OpenGPUaaS/cluster",
	"list DeviceClass",
	"get OpenGPUaaS/cluster",
	"get ValidatingAdmissionPolicy/gpupoolclass-write-protection",
	"get ValidatingAdmissionPolicyBinding/gpupoolclass-write-protection",
	"patch ValidatingAdmissionPolicy/gpupoolclass-write-protection",
	"apply ValidatingAdmissionPolicy/gpupoolclass-write-protection",
	"patch ValidatingAdmissionPolicyBinding/gpupoolclass-write-protection",
	"apply ValidatingAdmissionPolicyBinding/gpupoolclass-write-protection",
	"get ValidatingAdmissionPolicy/gpupoolclass-write-protection",
	"get ValidatingAdmissionPolicyBinding/gpupoolclass-write-protection",
	"list GPUPoolClass",
	"get OpenGPUaaS/cluster",
	"get ValidatingAdmissionPolicy/opengpuaas-write-protection",
	"get ValidatingAdmissionPolicyBinding/opengpuaas-write-protection",
	"list DeviceClass",
	"get ValidatingAdmissionPolicy/gpupoolclass-write-protection",
	"get ValidatingAdmissionPolicyBinding/gpupoolclass-write-protection",
	"get ValidatingAdmissionPolicy/controller-restrictions-claims",
	"get ValidatingAdmissionPolicy/gpu-claim-template-write-protection",
	"get ValidatingAdmissionPolicy/gpu-claim-write-protection",
	"get ValidatingAdmissionPolicy/gpu-extended-resource-protection",
	"get ValidatingAdmissionPolicy/gpureservation-static-policy",
	"get ValidatingAdmissionPolicy/gpupoolclass-write-protection",
	"get ValidatingAdmissionPolicyBinding/gpupoolclass-write-protection",
	"list GPUPoolClass",
	"get OpenGPUaaS/cluster",
	"get OpenGPUaaS/cluster",
	"get ValidatingAdmissionPolicyBinding/gpu-claim-template-write-protection",
	"get ValidatingAdmissionPolicyBinding/gpu-claim-write-protection",
	"get ValidatingAdmissionPolicyBinding/gpu-extended-resource-protection",
	"get ValidatingAdmissionPolicy/pool-editor-binding-guard",
	"get ValidatingAdmissionPolicyBinding/pool-editor-binding-guard",
	"get ValidatingAdmissionPolicy/pool-editor-binding-guard",
	"get ValidatingAdmissionPolicyBinding/pool-editor-binding-guard",
}

// TestSwitchWithoutPools: a site without a GPUPoolClass asks the API server the
// same as before there were DeviceClasses to make, and writes nothing.
func TestSwitchWithoutPools(t *testing.T) {
	t.Parallel()
	for _, deleting := range []bool{false, true} {
		g := newSwitchRig(t)
		want := lookWithoutPools
		if deleting {
			g.add("a", cardA)
			g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Finalizers = []string{"example.com/x"}; g.deleted(c) })
			_ = g.round()
			want = nil
		}
		var asked []string
		g.writes = nil
		g.before = func(r string) error { asked = append(asked, r); return nil }
		if res, err := g.r.ReconcilePoolClasses(g.ctx); err != nil || res.RequeueAfter != resyncPeriod {
			t.Errorf("%+v, %v", res, err)
		}
		if want != nil && !slices.Equal(asked, want) {
			t.Errorf("asked\n%s\nwant\n%s", strings.Join(asked, "\n"), strings.Join(want, "\n"))
		}
		if slices.Contains(asked, "list ResourceClaim") || slices.Contains(asked, "list GPUReservation") {
			t.Errorf("deleting %v: the claims are read for nothing", deleting)
		}
		g.wantNoWrite("without a pool")
	}
}

// TestSwitchClaimBindings: a look puts back a binding that keeps users' own
// claims off the pools, also without an open pool, and writes nothing else for
// it. What the install pass or the uninstall decides stays theirs.
func TestSwitchClaimBindings(t *testing.T) {
	t.Parallel()
	waiting := func(g *switchRig) {
		g.add("a", cardA)
		g.until("the wait", func() bool { return strings.HasSuffix(g.says("a"), "3 minutes of waiting.") })
	}
	for what, c := range map[string]struct {
		pools  func(*switchRig)
		change func(*switchRig, string)
		stays  bool // the look leaves it to the install pass, or to nobody
	}{
		"no pool":           {},
		"a pool that waits": {pools: waiting},
		"a pool that was just closed": {pools: func(g *switchRig) {
			waiting(g)
			g.until("open", func() bool { return g.open("a") })
			delete(g.objs, "DeviceClass/a")
			g.until("closed", func() bool { return !g.open("a") })
		}},
		"it only warns": {change: func(g *switchRig, policy string) {
			g.changeSpec(vapBinding+"/"+policy, warnOnly)
		}},
		"its policy is gone too": {change: func(g *switchRig, policy string) { delete(g.objs, vap+"/"+policy) }, stays: true},
		"its policy has a type error": {change: func(g *switchRig, policy string) {
			g.kube.types = map[string]map[string]any{policy: {"observedGeneration": int64(-1), "typeChecking": map[string]any{
				"expressionWarnings": []any{map[string]any{"fieldRef": "x", "warning": "y"}}}}}
		}, stays: true},
		"being uninstalled": {change: func(g *switchRig, _ string) {
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.DeletionTimestamp = ptr(metav1.NewTime(g.now)) })
		}, stays: true},
		"never applied": {change: func(g *switchRig, _ string) {
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Status.AppliedSpec = nil })
		}, stays: true},
	} {
		for policy, list := range namePolicies {
			if list != managedNamesList {
				continue
			}
			g := newSwitchRig(t)
			if c.pools != nil {
				c.pools(g)
			}
			key := vapBinding + "/" + policy
			was := g.objs[key].DeepCopy()
			if what != "it only warns" {
				delete(g.objs, key)
			}
			if c.change != nil {
				c.change(g, policy)
			}
			g.writes = nil
			if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil {
				t.Fatalf("%s, %s: %v", what, policy, err)
			}
			live := g.objs[key]
			if c.stays {
				if live != nil {
					t.Errorf("%s: the binding of %s was made", what, policy)
				}
				continue
			}
			if live == nil || !equality.Semantic.DeepEqual(live.Object["spec"], was.Object["spec"]) {
				t.Errorf("%s: the binding of %s is %+v", what, policy, live)
			}
			// Once it is there, a pool that waits costs no write.
			g.writes = nil
			if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(g.writes, "apply "+key) {
				t.Errorf("%s: %s was right and was written", what, key)
			}
		}
	}
	g := newSwitchRig(t)
	key := vapBinding + "/" + userPolicy
	delete(g.objs, key)
	for _, answer := range []error{errors.New("the API server fails"), apierrors.NewNotFound(schema.GroupResource{Resource: "x"}, userPolicy)} {
		g.before = func(request string) error {
			if request == "apply "+key {
				return answer
			}
			return nil
		}
		if _, err := g.r.ReconcilePoolClasses(g.ctx); err == nil {
			t.Errorf("a binding that cannot be put back (%v): no error, so no soon look", answer)
		}
	}
}

// TestSwitchDriverLater: a pool that was reviewed while nobody published its
// cards, with nodes that a stranger had written, was noted without its driver.
// It opens all the same once the cards are back.
func TestSwitchDriverLater(t *testing.T) {
	t.Parallel()
	g := newSwitchRig(t)
	g.cards(cardB)
	delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy)
	g.add("a", cardA)
	g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Status.Accepted = &v1alpha1.PoolClassNodes{Nodes: []string{"n9"}} })
	for range 3 {
		_ = g.round()
		g.later(time.Minute)
	}
	g.wantVerdict("before the review", "a", false, ReasonPoolUnprotectedWrite)
	g.review("a")
	noted := func() string {
		text, _ := g.annotation(vap, AnnotationUsedPoolNames)
		list, _ := pools.ParseUsedPoolNames(text)
		return pools.NotedPool(list, "a", g.class("a").UID).Driver
	}
	g.stays("no cards", func() bool { return !g.open("a") && noted() == "" && g.deviceClass("a") == nil })
	g.cards(cardA, cardB)
	g.until("the cards are back", func() bool { return g.open("a") })
	if d := noted(); d != "gpu.example.com" {
		t.Errorf("noted with the driver %q", d)
	}
}

// TestSwitchCreateRefused: an API server that does not know the operator's
// right to this name yet refuses the create. That is no verdict.
func TestSwitchCreateRefused(t *testing.T) {
	t.Parallel()
	g := newSwitchRig(t)
	g.add("a", cardA)
	times := 0
	g.before = func(r string) error {
		if r == "create DeviceClass/a" {
			if times++; times < 3 {
				return apierrors.NewForbidden(resourcev1.Resource("deviceclasses"), "a", errors.New("injected"))
			}
		}
		return nil
	}
	g.until("made at last", func() bool { return g.deviceClass("a") != nil })
	g.wantText("refused twice", g.says("a"), "Next: card class.")
	g.before = nil
	g.until("open", func() bool { return g.open("a") })
}
