package operator

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

const (
	userPolicy        = "gpu-claim-write-protection"     // managedNames
	reservationPolicy = "gpureservation-static-policy"   // closedNames
	claimPolicy       = "controller-restrictions-claims" // closedNames
)

// namesRig is a poolRig with these used names, each with the UID "uid-<name>",
// noted on both objects.
func namesRig(t *testing.T, used ...string) *poolRig {
	t.Helper()
	g := newPoolRig(t)
	g.note(used...)
	g.writes = nil
	return g
}

func (g *poolRig) note(used ...string) {
	g.t.Helper()
	var list []UsedPoolName
	for _, name := range used {
		list = append(list, UsedPoolName{Name: name, UID: types.UID("uid-" + name), Model: cardA})
	}
	text, err := pools.UsedPoolNamesText(list)
	if err != nil {
		g.t.Fatal(err)
	}
	g.annotate(vap, AnnotationUsedPoolNames, &text)
	g.annotate(vapBinding, AnnotationUsedPoolNames, &text)
}

// alive adds the class that the used name belongs to.
func (g *poolRig) alive(name string, change ...func(*v1alpha1.GPUPoolClass)) {
	c := &v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), Generation: 1}}
	c.Spec.Model, c.Spec.AllNodes = cardA, true
	c.Status.ObservedGeneration = 1
	for _, f := range change {
		f(c)
	}
	g.put(c)
}

func (g *poolRig) names(policy string) []string {
	g.t.Helper()
	live := g.objs[vap+"/"+policy]
	if live == nil {
		g.t.Fatalf("no policy %s", policy)
	}
	names, ok := policyNames(live, namePolicies[policy])
	if !ok {
		g.t.Fatalf("%s: the list cannot be understood", policy)
	}
	return names
}

func (g *poolRig) wantIn(when, policy string, names ...string) {
	g.t.Helper()
	if got := g.names(policy); !slices.Equal(got, names) {
		g.t.Errorf("%s: %s has %q, want %q", when, policy, got, names)
	}
}

// with puts the policy there as an earlier install pass left it.
func (g *poolRig) with(policy string, names ...string) {
	g.t.Helper()
	g.store(vap+"/"+policy, embeddedPolicy(g.t, policy, map[string][]string{namePolicies[policy]: names}))
}

func (g *poolRig) variable(policy, name string) string {
	list, _, _ := unstructured.NestedSlice(g.objs[vap+"/"+policy].Object, "spec", "variables")
	for _, v := range list {
		if m := v.(map[string]any); m["name"] == name {
			return m["expression"].(string)
		}
	}
	return ""
}

func (g *poolRig) setVariable(policy, name, expression string) {
	u := g.objs[vap+"/"+policy].DeepCopy()
	list, _, _ := unstructured.NestedSlice(u.Object, "spec", "variables")
	list = slices.DeleteFunc(list, func(v any) bool { return expression == "" && v.(map[string]any)["name"] == name })
	for _, v := range list {
		if m := v.(map[string]any); m["name"] == name {
			m["expression"] = expression
		}
	}
	if err := unstructured.SetNestedSlice(u.Object, list, "spec", "variables"); err != nil {
		g.t.Fatal(err)
	}
	g.store(vap+"/"+policy, u)
}

// once runs f before the first request of that text.
func (g *poolRig) once(request string, f func() error) {
	done := false
	g.before = func(r string) error {
		if r != request || done {
			return nil
		}
		done = true
		return f()
	}
}

// Every policy with a list is one the application installs, and has that list
// as a literal of its own.
func TestNamePolicies(t *testing.T) {
	t.Parallel()
	if len(namePolicies) != 5 {
		t.Errorf("%d policies", len(namePolicies))
	}
	for name, list := range namePolicies {
		if names, ok := policyNames(embeddedPolicy(t, name, map[string][]string{list: {"x"}}), list); !ok || !slices.Equal(names, []string{"x"}) {
			t.Errorf("%s: %q, %v", name, names, ok)
		}
	}
}

func TestApplyNamed(t *testing.T) {
	t.Parallel()
	rendered := func(t *testing.T, policy string) *unstructured.Unstructured { return embeddedPolicy(t, policy, nil) }

	t.Run("a policy that is missing gets the names of now", func(t *testing.T) {
		g := namesRig(t, "gone", "lives")
		g.alive("lives")
		for _, policy := range []string{userPolicy, reservationPolicy, claimPolicy} {
			if err := g.r.applyNamed(t.Context(), rendered(t, policy)); err != nil {
				t.Fatal(err)
			}
		}
		g.wantIn("made", userPolicy, "gone", "lives")
		g.wantIn("made", reservationPolicy, "gone")
		g.wantIn("made", claimPolicy, "gone")
		// What create made is applied at once: apply then owns it, and can take
		// out what a later render no longer has.
		if want := []string{"create " + vap + "/" + userPolicy, "apply " + vap + "/" + userPolicy}; !slices.Equal(g.writes[:2], want) {
			t.Errorf("written %q, want %q first", g.writes, want)
		}
	})

	t.Run("names stay that nothing asks for any more, and the rest is repaired", func(t *testing.T) {
		g := namesRig(t, "gone")
		g.with(reservationPolicy, "old")
		g.setVariable(reservationPolicy, "isCreate", "false")
		want := rendered(t, reservationPolicy)
		if err := g.r.applyNamed(t.Context(), want); err != nil {
			t.Fatal(err)
		}
		g.wantIn("applied", reservationPolicy, "gone", "old")
		if got := g.variable(reservationPolicy, "isCreate"); got != `request.operation == "CREATE"` {
			t.Errorf("isCreate is %s", got)
		}
		if names, _ := policyNames(want, closedNamesList); len(names) != 0 || want.GetResourceVersion() != "" {
			t.Error("the rendered policy was changed: an old render would carry these names to another pass")
		}
	})

	t.Run("a hand-made pool with a used name stays open, of the last applied spec too", func(t *testing.T) {
		g := namesRig(t)
		g.install("mine", "before")
		var cr v1alpha1.OpenGPUaaS
		if err := g.r.Kube.Get(t.Context(), client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, &cr); err != nil {
			t.Fatal(err)
		}
		cr.Spec.Pools = []string{"mine"}
		g.put(&cr)
		g.note("mine", "before")
		if err := g.r.applyNamed(t.Context(), rendered(t, reservationPolicy)); err != nil {
			t.Fatal(err)
		}
		g.wantIn("applied", reservationPolicy)
	})

	t.Run("a policy written between the read and the apply is read again", func(t *testing.T) {
		g := namesRig(t)
		g.with(userPolicy)
		g.once("apply "+vap+"/"+userPolicy, func() error { g.with(userPolicy, "meanwhile"); return nil })
		if err := g.r.applyNamed(t.Context(), rendered(t, userPolicy)); err != nil {
			t.Fatal(err)
		}
		g.wantIn("applied", userPolicy, "meanwhile")
	})

	t.Run("a policy made between the read and the create is read again", func(t *testing.T) {
		g := namesRig(t)
		g.once("create "+vap+"/"+userPolicy, func() error { g.with(userPolicy, "meanwhile"); return nil })
		if err := g.r.applyNamed(t.Context(), rendered(t, userPolicy)); err != nil {
			t.Fatal(err)
		}
		g.wantIn("applied", userPolicy, "meanwhile")
	})

	// A reads the names, B accepts another and writes the policy, the policy
	// disappears: A makes it from names it reads after that.
	t.Run("a policy deleted between the read and the apply gets the names of then", func(t *testing.T) {
		g := namesRig(t, "a")
		g.with(userPolicy, "a")
		g.once("apply "+vap+"/"+userPolicy, func() error {
			g.note("a", "b")
			delete(g.objs, vap+"/"+userPolicy)
			return nil
		})
		if err := g.r.applyNamed(t.Context(), rendered(t, userPolicy)); err != nil {
			t.Fatal(err)
		}
		g.wantIn("made again", userPolicy, "a", "b")
	})
	t.Run("the names are read after the policy was found missing", func(t *testing.T) {
		g := namesRig(t, "a")
		g.once("get "+vap+"/"+userPolicy, func() error { g.note("a", "b"); return nil })
		if err := g.r.applyNamed(t.Context(), rendered(t, userPolicy)); err != nil {
			t.Fatal(err)
		}
		g.wantIn("made", userPolicy, "a", "b")
	})

	t.Run("a conflict without end is an error that says so", func(t *testing.T) {
		g := namesRig(t)
		g.with(userPolicy)
		tries := 0
		g.before = func(request string) error {
			if request == "apply "+vap+"/"+userPolicy {
				tries++
				g.with(userPolicy)
			}
			return nil
		}
		if err := g.r.applyNamed(t.Context(), rendered(t, userPolicy)); !apierrors.IsConflict(err) || tries != nameTries {
			t.Errorf("%d tries, %v", tries, err)
		}
	})

	// Names that are not known for certain: never a shorter list in a policy
	// that is there, and its repair goes on. A missing one is made with those
	// that can be read, as without it the pools made by hand stand open.
	guard := PoolClassProtectionPolicy
	broken := map[string]struct {
		breakIt         func(*poolRig)
		managed, closed []string // in a policy made now
	}{
		"the policy with the names": {func(g *poolRig) { g.failOn("get " + vap + "/" + guard) }, []string{"gone", "going", "a"}, []string{"gone", "going"}},
		"the binding":               {func(g *poolRig) { g.failOn("get " + vapBinding + "/" + guard) }, []string{"gone", "going", "a"}, []string{"gone", "going"}},
		"the classes":               {func(g *poolRig) { g.failOn("list GPUPoolClass") }, []string{"gone", "going", "a"}, nil},
		"the install object":        {func(g *poolRig) { g.failOn("get OpenGPUaaS/cluster") }, []string{"gone", "going", "a"}, nil},
		"a garbled list": {func(g *poolRig) {
			g.annotate(vap, AnnotationUsedPoolNames, ptr("[{"))
			g.annotate(vapBinding, AnnotationUsedPoolNames, nil)
		}, []string{"going", "a"}, []string{"going"}},
		"a lost list": {func(g *poolRig) {
			g.annotate(vap, AnnotationUsedPoolNames, nil)
			g.annotate(vapBinding, AnnotationUsedPoolNames, nil)
		}, []string{"going", "a"}, []string{"going"}},
	}
	for name, tc := range broken {
		t.Run(name, func(t *testing.T) {
			g := namesRig(t, "gone", "going", "a")
			g.alive("a", accepted)
			g.alive("going", accepted, g.deleted)
			g.alive("refused")
			g.alive("mine", accepted) // forged: the name of a pool made by hand
			g.install("mine")
			tc.breakIt(g)
			for policy, want := range map[string][]string{userPolicy: tc.managed, reservationPolicy: tc.closed} {
				if err := g.r.applyNamed(t.Context(), rendered(t, policy)); !errors.Is(err, errPoolNames) {
					t.Errorf("missing policy: %v, want that the names are not known", err)
				}
				g.wantIn("made again", policy, sortedNames(want)...)
			}
			g.with(userPolicy, "kept")
			g.setVariable(userPolicy, "gpuClasses", "[]")
			if err := g.r.applyNamed(t.Context(), rendered(t, userPolicy)); err != nil {
				t.Fatal(err)
			}
			g.wantIn("repaired", userPolicy, "kept")
			if g.variable(userPolicy, "gpuClasses") == "[]" {
				t.Error("the policy was not repaired")
			}
			g.setVariable(userPolicy, managedNamesList, "[a")
			if err := g.r.applyNamed(t.Context(), rendered(t, userPolicy)); !errors.Is(err, errPoolNames) {
				t.Errorf("a garbled literal and no names: %v", err)
			}
		})
	}
	t.Run("a garbled literal is written again from the names", func(t *testing.T) {
		g := namesRig(t, "a")
		g.with(userPolicy)
		g.setVariable(userPolicy, managedNamesList, "variables.pools")
		if err := g.r.applyNamed(t.Context(), rendered(t, userPolicy)); err != nil {
			t.Fatal(err)
		}
		g.wantIn("applied", userPolicy, "a")
	})
	t.Run("no list and no class that was judged: nothing was ever managed", func(t *testing.T) {
		g := newPoolRig(t)
		g.annotate(vap, AnnotationUsedPoolNames, nil)
		g.annotate(vapBinding, AnnotationUsedPoolNames, nil)
		g.add("new", cardA)
		if err := g.r.applyNamed(t.Context(), rendered(t, userPolicy)); err != nil {
			t.Fatal(err)
		}
		g.wantIn("made", userPolicy)
	})

	t.Run("what create left is owned by apply before the next apply", func(t *testing.T) {
		g := namesRig(t)
		g.with(userPolicy)
		entry := func(manager string, op metav1.ManagedFieldsOperationType, sub string) metav1.ManagedFieldsEntry {
			return metav1.ManagedFieldsEntry{Manager: manager, Operation: op, Subresource: sub, APIVersion: "v1", FieldsType: "FieldsV1"}
		}
		u := g.objs[vap+"/"+userPolicy].DeepCopy()
		u.SetManagedFields([]metav1.ManagedFieldsEntry{
			entry("other", "Update", ""), entry(FieldManager, "Update", ""), entry(FieldManager, "Update", "status"),
		})
		g.store(vap+"/"+userPolicy, u)
		if err := g.r.applyNamed(t.Context(), rendered(t, userPolicy)); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range g.objs[vap+"/"+userPolicy].GetManagedFields() {
			got = append(got, e.Manager+" "+string(e.Operation)+" "+e.Subresource)
		}
		if want := []string{"other Update ", FieldManager + " Apply ", FieldManager + " Update status"}; !slices.Equal(got, want) {
			t.Errorf("owners %q, want %q", got, want)
		}
		g.writes = nil
		if err := g.r.applyNamed(t.Context(), rendered(t, userPolicy)); err != nil {
			t.Fatal(err)
		}
		if want := []string{"apply " + vap + "/" + userPolicy}; !slices.Equal(g.writes, want) {
			t.Errorf("written %q the next time, want %q", g.writes, want)
		}
	})
}

func (g *poolRig) failOn(requests ...string) {
	g.before = func(r string) error {
		if slices.Contains(requests, r) {
			return errors.New("the API server fails")
		}
		return nil
	}
}

// The look at the classes writes the names too, and nothing else.
func TestLookWritesPoolNames(t *testing.T) {
	t.Parallel()
	all := slices.Sorted(maps.Keys(namePolicies))
	rig := func(t *testing.T, used ...string) *poolRig {
		g := namesRig(t, used...)
		for _, policy := range all {
			g.with(policy)
		}
		g.writes = nil
		return g
	}

	t.Run("a class accepted, deleted, gone", func(t *testing.T) {
		g := rig(t)
		g.add("a", cardA)
		g.look()
		g.want("accepted", "a", true, ReasonPoolAccepted)
		for _, policy := range all {
			if namePolicies[policy] == managedNamesList {
				g.wantIn("accepted", policy, "a")
			} else {
				g.wantIn("accepted", policy)
			}
		}
		g.change("a", func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = ptr(metav1.NewTime(g.now)) })
		g.look()
		for _, policy := range all {
			g.wantIn("being deleted", policy, "a")
		}
		g.before = func(request string) error {
			if strings.HasPrefix(request, "patch "+vap+"/") && !strings.HasSuffix(request, "/"+PoolClassProtectionPolicy) {
				t.Errorf("nothing changed, and asked for: %s", request)
			}
			return nil
		}
		g.look()
		g.before = nil
		delete(g.objs, "GPUPoolClass/a")
		g.look()
		for _, policy := range all {
			g.wantIn("gone", policy, "a")
		}
	})

	t.Run("a name twice does not hide a missing one", func(t *testing.T) {
		g := rig(t, "a", "b")
		for _, policy := range all {
			g.setVariable(policy, namePolicies[policy], `["a", "a"]`)
		}
		g.look()
		for _, policy := range all {
			g.wantIn("the look", policy, "a", "b")
		}
	})

	t.Run("only that value changes", func(t *testing.T) {
		g := rig(t, "gone")
		g.setVariable(reservationPolicy, "isCreate", "false")
		before := g.objs[vap+"/"+reservationPolicy].DeepCopy()
		g.look()
		g.wantIn("looked", reservationPolicy, "gone")
		g.setVariable(reservationPolicy, closedNamesList, "[]")
		if after := g.objs[vap+"/"+reservationPolicy]; !fieldsMatch(before.Object["spec"], after.Object["spec"]) || !fieldsMatch(after.Object["spec"], before.Object["spec"]) {
			t.Error("something else of the policy changed")
		}
	})

	t.Run("a missing policy is not made, the others are written", func(t *testing.T) {
		g := rig(t, "gone")
		delete(g.objs, vap+"/"+claimPolicy)
		g.look()
		if g.objs[vap+"/"+claimPolicy] != nil {
			t.Error("the look made a policy")
		}
		g.wantIn("looked", reservationPolicy, "gone")
	})

	t.Run("a policy without the list, of an older operator, is left alone", func(t *testing.T) {
		g := rig(t, "gone")
		g.setVariable(claimPolicy, closedNamesList, "")
		g.look()
		if got := g.variable(claimPolicy, closedNamesList); got != "" {
			t.Errorf("the list is %s", got)
		}
		g.wantIn("looked", reservationPolicy, "gone")
	})

	t.Run("a conflict: read again", func(t *testing.T) {
		g := rig(t, "gone")
		g.once("patch "+vap+"/"+reservationPolicy, func() error { g.with(reservationPolicy, "meanwhile"); return nil })
		g.look()
		g.wantIn("looked", reservationPolicy, "gone", "meanwhile")
	})

	t.Run("one policy that cannot be read or written holds up no other", func(t *testing.T) {
		for _, request := range []string{"get " + vap + "/" + claimPolicy, "patch " + vap + "/" + claimPolicy} {
			g := rig(t, "gone")
			g.failOn(request)
			g.fails(request)
			for _, policy := range all {
				if policy != claimPolicy {
					g.wantIn(request, policy, "gone")
				}
			}
		}
	})

	t.Run("names that cannot be read: nothing is written", func(t *testing.T) {
		g := rig(t, "gone")
		g.failOn("get OpenGPUaaS/cluster")
		g.fails("the install object")
		for _, policy := range all {
			g.wantIn("not read", policy)
		}
	})

	t.Run("names that are lost: nothing is written, and nothing is tried again and again", func(t *testing.T) {
		g := rig(t, "gone")
		g.alive("a")
		g.annotate(vap, AnnotationUsedPoolNames, nil)
		g.annotate(vapBinding, AnnotationUsedPoolNames, nil)
		g.look()
		g.want("lost", "a", false, ReasonPoolNamesLost)
		for _, policy := range all {
			g.wantIn("lost", policy)
		}
	})

	t.Run("a class refused with the name of a hand-made pool closes nothing", func(t *testing.T) {
		g := rig(t)
		g.install("mine")
		for _, policy := range all {
			g.with(policy)
		}
		g.add("mine", cardA)
		g.look()
		g.change("mine", func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = ptr(metav1.NewTime(g.now)) })
		g.look()
		for _, policy := range all {
			g.wantIn("refused and deleted", policy)
		}
	})

	t.Run("the names are written when a class cannot be judged", func(t *testing.T) {
		g := rig(t, "gone")
		g.add("a", cardA)
		g.failOn("list ResourceSlice")
		g.fails("the cards")
		g.wantIn("looked", reservationPolicy, "gone")
	})
}

// A rendered policy made while the names are not known for certain: the
// install says so, does not call it a failed apply, and makes the others in
// the same pass. Nor is a conflict a failed apply.
func TestInstallWaitsForPoolNames(t *testing.T) {
	t.Parallel()
	g := namesRig(t, "a")
	apply := func() (*v1alpha1.OpenGPUaaS, error) {
		cr := &v1alpha1.OpenGPUaaS{}
		return cr, g.r.applyPart(t.Context(), cr, PartPolicies, []*unstructured.Unstructured{embeddedPolicy(t, userPolicy, nil), embeddedPolicy(t, reservationPolicy, nil)})
	}
	ready := func(cr *v1alpha1.OpenGPUaaS) metav1.Condition {
		for _, c := range cr.Status.Conditions {
			if c.Type == ConditionReady {
				return c
			}
		}
		return metav1.Condition{}
	}
	g.failOn("list GPUPoolClass")
	cr, err := apply()
	if err == nil {
		t.Fatal("nothing says that the names are not known")
	}
	if c := ready(cr); c.Reason != ReasonPoolNamesUnknown || !strings.Contains(c.Message, userPolicy) {
		t.Errorf("Ready is %s: %s", c.Reason, c.Message)
	}
	for _, name := range []string{userPolicy, reservationPolicy} {
		if g.objs[vap+"/"+name] == nil {
			t.Errorf("%s is still missing", name)
		}
	}
	delete(g.objs, vap+"/"+userPolicy)
	g.before = nil
	g.annotate(vap, AnnotationUsedPoolNames, ptr("[{"))
	g.annotate(vapBinding, AnnotationUsedPoolNames, ptr("[{"))
	cr, _ = apply()
	if c := ready(cr); c.Reason != ReasonPoolNamesUnknown || !strings.Contains(c.Message, usedPoolNamesConfirmed) {
		t.Errorf("a garbled list: Ready is %s: %s", c.Reason, c.Message)
	}
	g.note("a")
	delete(g.objs, vap+"/"+userPolicy)
	g.before = func(request string) error {
		if request == "create "+vap+"/"+userPolicy {
			return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("x").GroupResource(), "x", errors.New("changed"))
		}
		return nil
	}
	if cr, err = apply(); !apierrors.IsConflict(err) {
		t.Errorf("a conflict: %v", err)
	}
	if c := ready(cr); c.Reason != "" {
		t.Errorf("a conflict is reported as %s: %s", c.Reason, c.Message)
	}
	g.before = nil
	if _, err = apply(); err != nil {
		t.Fatal(err)
	}
	g.wantIn("applied", userPolicy, "a")
}
