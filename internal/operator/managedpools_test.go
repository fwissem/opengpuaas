package operator

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// passKube is a cluster in which a whole install pass runs: every right is
// there, each policy is type-checked at once, the Route admitted, and the
// Deployments are rolled out while rolled is true.
type passKube struct {
	poolKube
	rolled bool
	// types is the status of the type check of a policy, in place of a good one.
	types map[string]map[string]any
}

func (k *passKube) Create(ctx context.Context, obj client.Object) error {
	if review, ok := obj.(*authorizationv1.SelfSubjectAccessReview); ok {
		review.Status.Allowed = true
		return nil
	}
	return k.poolKube.Create(ctx, obj)
}

// Apply keeps the data of a ConfigMap, which is no spec.
func (k *passKube) Apply(ctx context.Context, obj *unstructured.Unstructured) error {
	if err := k.poolKube.Apply(ctx, obj); err != nil {
		return err
	}
	if data, ok := obj.Object["data"]; ok {
		k.objs[obj.GetKind()+"/"+obj.GetName()].Object["data"] = data
	}
	return nil
}

func (k *passKube) Get(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	u := k.objs[kindOf(obj)+"/"+key.Name]
	set := func(status map[string]any) {
		if u != nil {
			u.Object["status"] = status
		}
	}
	switch kindOf(obj) {
	case vap:
		if u != nil {
			status := map[string]any{"observedGeneration": u.GetGeneration(), "typeChecking": map[string]any{}}
			if other, ok := k.types[key.Name]; ok {
				if other["observedGeneration"] == int64(-1) {
					other["observedGeneration"] = u.GetGeneration() // checked now
				}
				status = other
			}
			set(status)
		}
	case "Deployment":
		if u != nil && k.rolled {
			set(map[string]any{"observedGeneration": u.GetGeneration(), "replicas": int64(1), "updatedReplicas": int64(1), "readyReplicas": int64(1), "availableReplicas": int64(1)})
		} else {
			set(map[string]any{})
		}
	case "Route":
		set(map[string]any{"ingress": []any{map[string]any{"host": customSpec().Route.Host, "routerName": "default",
			"conditions": []any{map[string]any{"type": "Admitted", "status": "True"}}}}})
	}
	return k.poolKube.Get(ctx, key, obj)
}

// passRig is an installed application with the hand-made pool mine and these
// used names, none of which has a class.
type passRig struct {
	*removalRig
	kube *passKube
}

func newPassRig(t *testing.T, used ...string) *passRig {
	t.Helper()
	g := &passRig{removalRig: newRemovalRig(t)}
	g.kube = &passKube{poolKube: poolKube{g.poolAPI}, rolled: true}
	g.r.Kube = g.kube
	g.note(used...)
	g.put(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "my-oauth"}, Data: map[string][]byte{"client_secret": []byte("x")}})
	ingress := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "default"}}}
	ingress.SetGroupVersionKind(ingressControllerGVK)
	g.store("IngressController/default", ingress)
	g.put(labelledClass("mine", `device.driver == "gpu.example.com"`, nil))
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
		cr.Spec.Route.Host = customSpec().Route.Host
		cr.Status = v1alpha1.OpenGPUaaSStatus{}
	})
	domain := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": IngressConfigName}, "spec": map[string]any{"domain": "apps.example.com"}}}
	domain.SetGroupVersionKind(ingressGVK)
	g.store(domain.GetKind()+"/"+IngressConfigName, domain)
	return g
}

// note keeps the driver too, as an accepted pool has it.
func (g *passRig) note(used ...string) {
	var list []UsedPoolName
	for _, name := range used {
		list = append(list, UsedPoolName{Name: name, UID: types.UID("uid-" + name), Model: cardA, Driver: "gpu.example.com"})
	}
	g.noteAll(list...)
}

// noteAll writes the used names, and the names into the policies, as a look
// does.
func (g *passRig) noteAll(list ...UsedPoolName) {
	g.t.Helper()
	for policy, names := range namePolicies {
		if names == managedNamesList {
			g.setVariable(policy, names, celList(pools.ManagedNames(list)))
		}
	}
	text, err := pools.UsedPoolNamesText(list)
	if err != nil {
		g.t.Fatal(err)
	}
	g.annotate(vap, AnnotationUsedPoolNames, &text)
	g.annotate(vapBinding, AnnotationUsedPoolNames, &text)
}

// pass is one install pass, with what it writes into the status.
func (g *passRig) pass() error {
	g.t.Helper()
	cr := g.cr()
	_, err := g.r.install(g.ctx, cr)
	g.put(cr)
	return err
}

func (g *passRig) passes(when string) {
	g.t.Helper()
	if err := g.pass(); err != nil {
		g.t.Fatalf("%s: %v", when, err)
	}
}

func (g *passRig) arg(deployment, flag string) (string, bool) {
	u := g.objs["Deployment/"+deployment]
	if u == nil {
		return "", false
	}
	containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "template", "spec", "containers")
	args, _, _ := unstructured.NestedStringSlice(containers[0].(map[string]any), "args")
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, flag+"="); ok {
			return v, true
		}
	}
	return "", false
}

const settingsPolicy = "gpupool-write-protection"

// wantArgs checks what the Deployments are started with.
func (g *passRig) wantArgs(when, pools, managed string) {
	g.t.Helper()
	for _, d := range []string{ControllerDeployment, PortalDeployment} {
		if got, _ := g.arg(d, "--pools"); got != pools {
			g.t.Errorf("%s: %s has --pools=%s, want %s", when, d, got, pools)
		}
		if got, there := g.arg(d, "--managed-pools"); got != managed || there != (managed != "" || d == PortalDeployment) {
			g.t.Errorf("%s: %s has --managed-pools=%q (%v), want %q", when, d, got, there, managed)
		}
	}
}

// wantPolicies checks the lists in the policies and in the parameters.
func (g *passRig) wantPolicies(when string, pools, managed []string) {
	g.t.Helper()
	for _, policy := range []string{settingsPolicy, userPolicy, claimPolicy} {
		if got := g.variable(policy, "pools"); got != celList(pools) {
			g.t.Errorf("%s: %s has the pools %s, want %q", when, policy, got, pools)
		}
	}
	if got := g.variable(settingsPolicy, "managedPools"); got != celList(managed) {
		g.t.Errorf("%s: the managed pools are %s, want %q", when, got, managed)
	}
	data, _, _ := unstructured.NestedStringMap(g.objs["ConfigMap/"+PolicyParamsConfigMap].Object, "data")
	if data["pools"] != strings.Join(pools, ",") {
		g.t.Errorf("%s: the parameters have the pools %s, want %q", when, data["pools"], pools)
	}
}

const (
	argA = "a=gpu.example.com/" + cardA
	argB = "b=gpu.example.com/" + cardA
)

// TestManagedPoolRollout: the policies have a new pool before the controller
// and the portal, and lose one after them; the status names it only then.
func TestManagedPoolRollout(t *testing.T) {
	t.Parallel()
	g := newPassRig(t, "a", "b")
	g.passes("no class")
	g.wantArgs("no class", "mine", "")
	g.wantPolicies("no class", []string{"mine"}, nil)

	g.alive("b", finalized)
	g.alive("a", finalized)
	g.kube.rolled = false
	g.writes = nil
	g.passes("both new")
	g.wantArgs("both new", "mine,a,b", argA+","+argB)
	g.wantPolicies("both new", []string{"mine", "a", "b"}, []string{"a", "b"})
	last := func(what string) int { return slices.Index(g.writes, what) }
	for _, policy := range []string{settingsPolicy, userPolicy, claimPolicy} {
		if i := last("apply " + vap + "/" + policy); i < 0 || i > last("apply Deployment/"+ControllerDeployment) || i > last("apply Deployment/"+PortalDeployment) {
			t.Errorf("%s was not written before the Deployments: %q", policy, g.writes)
		}
	}
	if got := g.cr().Status.ObservedPools; !slices.Equal(got, []string{"mine"}) {
		t.Errorf("before the roll-out the status has the pools %q", got)
	}
	g.kube.rolled = true
	g.passes("rolled out")
	if st := g.cr().Status; !slices.Equal(st.ObservedPools, []string{"mine", "a", "b"}) || st.PolicySettings == nil || !slices.Equal(st.PolicySettings.ManagedPools, []string{"a", "b"}) {
		t.Errorf("after the roll-out the status has %q and %+v", st.ObservedPools, st.PolicySettings)
	}
	generation := func() int64 { return g.objs["Deployment/"+ControllerDeployment].GetGeneration() }
	before := generation()
	g.passes("nothing changed")
	g.restart()
	g.passes("a new process")

	// The delete changes nothing for the controller; the end of it does.
	g.change("a", func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = ptr(metav1.NewTime(g.now)) })
	g.put(ourClass("b"))
	delete(g.objs, "GPUPoolClass/b") // an orphan
	g.passes("being removed")
	g.wantArgs("being removed", "mine,a,b", argA+","+argB)
	if got := generation(); got != before {
		t.Errorf("the controller was rolled out %d times for nothing", got-before)
	}
	delete(g.objs, "GPUPoolClass/a")
	g.kube.rolled = false
	g.passes("a is gone")
	g.wantArgs("a is gone", "mine,b", argB)
	g.wantPolicies("a is gone, not rolled out", []string{"mine", "b", "a"}, []string{"b", "a"})
	g.kube.rolled = true
	g.passes("a is gone")
	g.wantPolicies("a is gone", []string{"mine", "b"}, []string{"b"})
	delete(g.objs, "DeviceClass/b")
	g.passes("all gone")
	g.wantArgs("all gone", "mine", "")
	g.wantPolicies("all gone", []string{"mine"}, nil)
	if st := g.cr().Status; !slices.Equal(st.ObservedPools, []string{"mine"}) || len(st.PolicySettings.ManagedPools) > 0 {
		t.Errorf("all gone: the status has %q and %+v", st.ObservedPools, st.PolicySettings)
	}
}

// TestManagedPoolRolloutStopped: a pass stopped at any of its writes, and a
// new process after it, ends as one that was not, and no step of it lets the
// controller have a pool that the policies do not.
func TestManagedPoolRolloutStopped(t *testing.T) {
	t.Parallel()
	stopped := errors.New("stopped")
	run := func(t *testing.T, at int) (requests int, end map[string]any) {
		g := newPassRig(t, "a", "b")
		g.alive("b", finalized)
		g.passes("before")
		g.alive("a", finalized)
		delete(g.objs, "GPUPoolClass/b")
		n := 0
		g.before = func(r string) error {
			// Stopped at a read is stopped after the write before it, and only
			// these writes have to do with the pools.
			verb, object, _ := strings.Cut(r, " ")
			kind, _, _ := strings.Cut(object, "/")
			if verb == "get" || verb == "list" || !slices.Contains([]string{vap, "ConfigMap", "Deployment"}, kind) {
				return nil
			}
			if n++; at > 0 && n >= at {
				return stopped
			}
			return nil
		}
		_ = g.pass()
		requests, g.before = n, nil
		managed, _ := g.arg(ControllerDeployment, "--managed-pools")
		names, _, err := controller.ParseManagedPools(managed)
		if err != nil {
			t.Fatal(err)
		}
		held, _ := celStrings(g.variable(settingsPolicy, "managedPools"))
		for _, name := range names {
			if !slices.Contains(held, name) {
				t.Errorf("stopped at write %d: the controller has the pool %s, the policy only %q", at, name, held)
			}
		}
		g.restart()
		g.passes("again")
		g.passes("and again")
		g.wantArgs("in the end", "mine,a", argA)
		g.wantPolicies("in the end", []string{"mine", "a"}, []string{"a"})
		return requests, g.objs["Deployment/"+ControllerDeployment].Object["spec"].(map[string]any)
	}
	requests, want := run(t, 0)
	if requests < 20 {
		t.Fatalf("only %d writes: not a whole pass", requests)
	}
	for at := 1; at <= requests; at++ {
		t.Run(fmt.Sprint(at), func(t *testing.T) {
			t.Parallel()
			if _, got := run(t, at); !reflect.DeepEqual(got, want) {
				t.Errorf("the controller is %v, want %v", got, want)
			}
		})
	}
}

// TestManagedPoolLists: which pools are in the lists, and with which cards.
func TestManagedPoolLists(t *testing.T) {
	t.Parallel()
	entry := func(uid, driver, model string) UsedPoolName {
		return UsedPoolName{Name: "a", UID: types.UID(uid), Driver: driver, Model: model}
	}
	good := entry("uid-a", "gpu.example.com", cardA)
	for what, tc := range map[string]struct {
		used []UsedPoolName
		make func(*passRig)
		want string // --managed-pools
	}{
		"in use":               {[]UsedPoolName{good}, func(g *passRig) { g.alive("a", finalized, accepted) }, argA},
		"not accepted yet":     {[]UsedPoolName{good}, func(g *passRig) { g.alive("a", finalized) }, argA},
		"an orphan":            {[]UsedPoolName{good}, func(g *passRig) { g.put(ourClass("a")) }, argA},
		"with its DeviceClass": {[]UsedPoolName{good}, func(g *passRig) { g.alive("a", finalized); g.put(ourClass("a")) }, argA},
		"no finalizer":         {[]UsedPoolName{good}, func(g *passRig) { g.alive("a") }, ""},
		"its finalizer lost":   {[]UsedPoolName{good}, func(g *passRig) { g.alive("a", accepted) }, argA},
		"released": {[]UsedPoolName{good}, func(g *passRig) {
			g.alive("a", accepted, func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = ptr(metav1.NewTime(g.now)) })
		}, ""},
		"another finalizer": {[]UsedPoolName{good}, func(g *passRig) {
			g.alive("a", func(c *v1alpha1.GPUPoolClass) { c.Finalizers = []string{"example.com/x"} })
		}, ""},
		"not noted":                    {[]UsedPoolName{{Name: "other", UID: "uid-other"}}, func(g *passRig) { g.alive("a", finalized) }, ""},
		"noted for another class":      {[]UsedPoolName{entry("uid-old", "gpu.example.com", cardA)}, func(g *passRig) { g.alive("a", finalized) }, ""},
		"noted without a class":        {[]UsedPoolName{{Name: "a"}}, func(g *passRig) { g.alive("a", finalized) }, ""},
		"a DeviceClass made by hand":   {[]UsedPoolName{good}, func(g *passRig) { g.put(labelledClass("a", `device.driver == "x"`, nil)) }, ""},
		"both without a UID":           {[]UsedPoolName{{Name: "a"}, {Name: "other", UID: "uid-other"}}, func(g *passRig) { g.put(labelledClass("a", `device.driver == "x"`, nil)) }, ""},
		"no driver noted":              {[]UsedPoolName{entry("uid-a", "", cardA)}, func(g *passRig) { g.alive("a", finalized) }, "a"},
		"no model noted":               {[]UsedPoolName{entry("uid-a", "gpu.example.com", "")}, func(g *passRig) { g.alive("a", finalized) }, "a"},
		"two drivers noted":            {[]UsedPoolName{good, entry("uid-a", "other.example.com", cardA)}, func(g *passRig) { g.alive("a", finalized) }, "a"},
		"the driver of an older class": {[]UsedPoolName{good, entry("uid-old", "other.example.com", cardB)}, func(g *passRig) { g.alive("a", finalized) }, argA},
		"a comma in the model":         {[]UsedPoolName{entry("uid-a", "gpu.example.com", "A,b=c/d")}, func(g *passRig) { g.alive("a", finalized) }, "a"},
		"a slash in the model":         {[]UsedPoolName{entry("uid-a", "gpu.example.com", "A/B")}, func(g *passRig) { g.alive("a", finalized) }, "a"},
		"a blank at the end":           {[]UsedPoolName{entry("uid-a", "gpu.example.com", "A ")}, func(g *passRig) { g.alive("a", finalized) }, "a"},
		"a model too long":             {[]UsedPoolName{entry("uid-a", "gpu.example.com", strings.Repeat("A", 65))}, func(g *passRig) { g.alive("a", finalized) }, "a"},
		"a driver that is no name":     {[]UsedPoolName{entry("uid-a", "GPU", cardA)}, func(g *passRig) { g.alive("a", finalized) }, "a"},
		"a driver too long":            {[]UsedPoolName{entry("uid-a", strings.Repeat("d", 64), cardA)}, func(g *passRig) { g.alive("a", finalized) }, "a"},
	} {
		t.Run(what, func(t *testing.T) {
			g := newPassRig(t)
			g.noteAll(tc.used...)
			tc.make(g)
			g.passes(what)
			names, managed := "mine", []string(nil)
			if tc.want != "" {
				names, managed = "mine,a", []string{"a"}
			}
			g.wantArgs(what, names, tc.want)
			g.wantPolicies(what, strings.Split(names, ","), managed)
			// The controller stops at a text it cannot read, with every pool.
			arg, _ := g.arg(ControllerDeployment, "--managed-pools")
			got, cards, err := controller.ParseManagedPools(arg)
			if err != nil || !slices.Equal(got, managed) {
				t.Errorf("the controller reads %q, %v", got, err)
			}
			if c, ok := cards["a"]; ok != (tc.want == argA) || ok && c != (controller.PoolCards{Driver: "gpu.example.com", Model: cardA}) {
				t.Errorf("the controller reads the cards %+v", cards)
			}
		})
	}
}

// TestHandMadeNameNeverManaged: a pool made by hand is never written as a
// managed one: its settings could not be deleted any more, and its claims would
// wait for a class that is not its own (review L4 of decision 116).
func TestHandMadeNameNeverManaged(t *testing.T) {
	t.Parallel()
	t.Run("a refused class with its name", func(t *testing.T) {
		g := newPassRig(t)
		g.passes("installed")
		g.note("mine")
		g.alive("mine", finalized)
		c := ourClass("mine")
		c.Spec = labelledClass("mine", `device.driver == "gpu.example.com"`, nil).Spec
		g.put(c)
		g.passes("installed")
		if c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
			t.Fatalf("held by something else: %+v", c)
		}
		g.wantArgs("installed", "mine", "")
		g.wantPolicies("installed", []string{"mine"}, nil)
	})
	t.Run("a managed name typed in spec.pools", func(t *testing.T) {
		g := newPassRig(t, "a")
		g.alive("a", finalized)
		g.passes("installed")
		g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Pools = []string{"mine", "a"} })
		g.passes("typed")
		if c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionSpecValid); c == nil || c.Status != metav1.ConditionFalse {
			t.Errorf("SpecValid %+v", c)
		}
		g.wantArgs("typed", "mine,a", argA)
		g.wantPolicies("typed", []string{"mine", "a"}, []string{"a"})
	})
	t.Run("written into the policy by hand", func(t *testing.T) {
		for _, held := range []bool{false, true} {
			g := newPassRig(t, "a")
			g.alive("a", finalized)
			g.passes("installed")
			g.setVariable(settingsPolicy, "managedPools", `["a", "mine"]`)
			if held {
				g.put(labelledClass("broad", "true", nil))
			}
			g.kube.rolled = false
			g.passes("changed by hand")
			g.wantPolicies("changed by hand", []string{"mine", "a"}, []string{"a"})
		}
	})
}

// TestHeldInstallKeepsOpenPools: what holds the pools made by hand holds a new
// managed pool too, which is protected but not offered, and takes nothing from
// the open ones.
func TestHeldInstallKeepsOpenPools(t *testing.T) {
	t.Parallel()
	g := newPassRig(t, "a", "b")
	g.alive("a", finalized)
	g.put(ourClass("a"))
	g.passes("installed")
	g.put(labelledClass("broad", "true", nil))
	g.alive("b", finalized)
	t.Run("the first managed pool", func(t *testing.T) {
		g := newPassRig(t)
		g.passes("installed")
		g.note("b")
		g.put(labelledClass("broad", "true", nil))
		g.alive("b", finalized)
		g.passes("held")
		g.wantArgs("held", "mine", "")
		g.wantPolicies("held", []string{"mine", "b"}, []string{"b"}) // protected, not offered
	})
	for range 2 {
		g.passes("held")
		if c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionPoolsAvailable); c == nil || c.Reason != ReasonUnprotectedDeviceClasses || strings.Contains(c.Message, "being removed") {
			t.Errorf("PoolsAvailable %+v", c)
		}
		g.wantArgs("held", "mine,a", argA)
		g.wantPolicies("held", []string{"mine", "a", "b"}, []string{"a", "b"})
	}
	delete(g.objs, "DeviceClass/broad")
	g.passes("free")
	g.wantArgs("free", "mine,a,b", argA+","+argB)
	g.wantPolicies("free", []string{"mine", "a", "b"}, []string{"a", "b"})
	// Its DeviceClass holds nothing either while no policy has its name.
	for _, policy := range []string{userPolicy, "gpu-claim-template-write-protection", "gpu-extended-resource-protection"} {
		g.setVariable(policy, managedNamesList, "[]")
	}
	g.passes("names taken out by hand")
	g.wantArgs("names taken out by hand", "mine,a,b", argA+","+argB)
	if c := meta.FindStatusCondition(g.cr().Status.Conditions, ConditionPoolsAvailable); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("PoolsAvailable %+v", c)
	}
}

// TestManagedPoolsUnknown: a pass that does not know every managed pool offers
// what is there, protects every one there may be, and still repairs the rest.
func TestManagedPoolsUnknown(t *testing.T) {
	t.Parallel()
	garbled := "garbled"
	for what, tc := range map[string]struct {
		request string // that fails
		lost    bool
	}{
		"the classes":     {request: "list GPUPoolClass"},
		"the used names":  {request: "get " + vap + "/" + PoolClassProtectionPolicy},
		"their copy":      {request: "get " + vapBinding + "/" + PoolClassProtectionPolicy},
		"the DeviceClass": {request: "list DeviceClass"},
		"the list lost":   {lost: true},
	} {
		t.Run(what, func(t *testing.T) {
			g := newPassRig(t, "a", "b")
			g.alive("a", finalized, accepted)
			g.passes("installed")
			g.alive("b", finalized)
			broken := errors.New("broken")
			if tc.lost {
				g.annotate(vap, AnnotationUsedPoolNames, &garbled)
				g.annotate(vapBinding, AnnotationUsedPoolNames, &garbled)
			} else {
				g.before = func(r string) error {
					if r == tc.request {
						return broken
					}
					return nil
				}
			}
			delete(g.objs, vapBinding+"/"+settingsPolicy)
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Resources.Portal = &corev1.ResourceRequirements{} })
			for range 2 {
				if err := g.pass(); tc.lost != (err == nil) || !tc.lost && !errors.Is(err, broken) {
					t.Errorf("the pass says %v", err)
				}
				g.wantArgs(what, "mine,a", argA)
				g.wantPolicies(what, []string{"mine", "a", "b"}, []string{"a", "b"})
			}
			if g.objs[vapBinding+"/"+settingsPolicy] == nil {
				t.Error("the rest is not repaired")
			}
			for _, condition := range []string{ConditionPoolsAvailable, ConditionReady} {
				c := meta.FindStatusCondition(g.cr().Status.Conditions, condition)
				if tc.request == "list DeviceClass" { // as without managed pools
					if condition == ConditionPoolsAvailable && c.Reason != ReasonListFailed {
						t.Errorf("%+v", c)
					}
					continue
				}
				if c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonPoolNamesUnknown {
					t.Errorf("%s: %+v", condition, c)
				} else if tc.lost && !strings.Contains(c.Message, usedPoolNamesConfirmed) {
					t.Errorf("%s does not say what to do: %s", condition, c.Message)
				}
			}
			g.before = nil
			g.note("a", "b")
			g.passes("known again")
			g.wantArgs("known again", "mine,a,b", argA+","+argB)
		})
	}
	t.Run("a first install", func(t *testing.T) {
		g := newPassRig(t, "a")
		g.alive("a", finalized)
		g.failOn("list GPUPoolClass")
		g.writes = nil
		if err := g.pass(); err == nil {
			t.Error("no error")
		}
		if len(g.writes) > 0 {
			t.Errorf("written %q", g.writes)
		}
	})
}

// TestUninstallPutsManagedPoolsBack: while pools hold the uninstall no install
// pass runs, and a policy put back protects their settings as before.
func TestUninstallPutsManagedPoolsBack(t *testing.T) {
	t.Parallel()
	g := newPassRig(t, "a")
	g.alive("a", finalized)
	g.passes("installed")
	delete(g.objs, vap+"/"+settingsPolicy)
	delete(g.objs, vap+"/"+claimPolicy)
	if err := g.r.repairPolicies(g.ctx, g.cr()); err != nil {
		t.Fatal(err)
	}
	g.wantPolicies("put back", []string{"mine", "a"}, []string{"a"})
}

// TestNoManagedPoolNothingChanges: without a GPUPoolClass every object is as it
// was rendered from the spec alone. The portal alone is told that there is no
// managed pool, so that it can offer to create the first one.
func TestNoManagedPoolNothingChanges(t *testing.T) {
	t.Parallel()
	s, want := renderCustom(t)
	s.ManagedPools = []pools.ManagedPool{}
	got, err := Render(s)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("another render: %v", err)
	}
	for part, objects := range want {
		for _, u := range objects {
			text, err := u.MarshalJSON()
			if err != nil {
				t.Fatal(err)
			}
			told := u.GetKind() == "Deployment" && u.GetName() == PortalDeployment
			if strings.Contains(string(text), `"--managed-pools="`) != told || strings.Count(string(text), "--managed-pools") > 1 {
				t.Errorf("%s %s %s: the empty argument must be there: %v", part, u.GetKind(), u.GetName(), told)
			}
		}
	}
	g := newPassRig(t)
	g.add("asked", cardA) // a class nobody accepted
	g.passes("installed")
	g.writes = nil
	g.before = func(r string) error {
		if len(g.writes) == 0 && (strings.HasSuffix(r, "GPUPoolClass") || strings.HasSuffix(r, "/"+PoolClassProtectionPolicy)) {
			t.Errorf("a request more than before: %s", r)
		}
		return nil
	}
	g.passes("again")
	g.wantArgs("installed", "mine", "")
	if st := g.cr().Status.PolicySettings; st == nil || st.ManagedPools != nil {
		t.Errorf("status %+v", st)
	}
}

// TestNeverManaged: what is missing or cannot be understood does not say that
// there never was a managed pool.
func TestNeverManaged(t *testing.T) {
	t.Parallel()
	for what, tc := range map[string]struct {
		change func(*passRig)
		want   bool
	}{
		"no name anywhere":          {func(*passRig) {}, true},
		"a name in one policy":      {func(g *passRig) { g.setVariable(userPolicy, managedNamesList, `["a"]`) }, false},
		"a list nobody understands": {func(g *passRig) { g.setVariable(userPolicy, managedNamesList, "variables.x") }, false},
		"a policy is missing":       {func(g *passRig) { delete(g.objs, vap+"/"+userPolicy) }, false},
		"the settings had one": {func(g *passRig) {
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Status.PolicySettings.ManagedPools = []string{"a"} })
		}, false},
		"the settings policy has one": {func(g *passRig) { g.setVariable(settingsPolicy, "managedPools", `["a"]`) }, false},
		"nobody understands its list": {func(g *passRig) { g.setVariable(settingsPolicy, "managedPools", "variables.x") }, false},
		"the Deployments had one": {func(g *passRig) {
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Status.ObservedPools = []string{"mine", "a"} })
		}, false},
		"a pool made by hand is taken out": {func(g *passRig) {
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
				cr.Status.ObservedPools = []string{"mine", "old"}
				cr.Status.PolicySettings.Pools = []string{"mine", "old"}
			})
		}, true},
		"a new installation that wrote none": {func(g *passRig) {
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Status.PolicySettings = nil })
		}, false},
		"a closed name, not managed": {func(g *passRig) { g.setVariable(claimPolicy, closedNamesList, `["a"]`) }, true},
	} {
		t.Run(what, func(t *testing.T) {
			g := newPassRig(t)
			g.passes("installed")
			tc.change(g)
			var live []*unstructured.Unstructured
			for key, u := range g.objs {
				if strings.HasPrefix(key, vap+"/") {
					live = append(live, u)
				}
			}
			if got := neverManaged(g.cr(), live); got != tc.want {
				t.Errorf("%v, want %v", got, tc.want)
			}
		})
	}
}

// TestManagedPoolSettings: the settings the live policies carry, on the way to
// others.
func TestManagedPoolSettings(t *testing.T) {
	t.Parallel()
	s := FromSpec(customSpec(), Images{})
	s.Pools = []string{"hand"}
	s.ManagedPools = []pools.ManagedPool{{Name: "a", Driver: "gpu.example.com", Model: cardA}}
	desired := s.PolicySettings()
	if !slices.Equal(desired.Pools, []string{"hand", "a"}) || !slices.Equal(desired.ManagedPools, []string{"a"}) {
		t.Fatalf("settings %+v", desired)
	}
	r, err := Render(s)
	if err != nil {
		t.Fatal(err)
	}
	live := CarriedPolicySettings(r[PartPolicies])
	if !SamePolicySettings(*live, desired) {
		t.Errorf("carried %+v, want %+v", live, desired)
	}
	again, err := Render(s.WithPolicySettings(desired))
	if err != nil || !reflect.DeepEqual(again[PartPolicies], r[PartPolicies]) || !reflect.DeepEqual(again[PartConfiguration], r[PartConfiguration]) {
		t.Errorf("rendered again from its own settings it differs: %v", err)
	}
	other := desired
	other.ManagedPools = nil
	if SamePolicySettings(other, desired) {
		t.Error("the managed pools make no difference")
	}
	// A policy without a readable list is not one with an empty list.
	if got := WithFallbacks(other, desired); !slices.Equal(got.ManagedPools, []string{"a"}) {
		t.Errorf("unreadable: %+v", got)
	}
	other.ManagedPools = []string{}
	if got := WithFallbacks(other, desired); len(got.ManagedPools) > 0 {
		t.Errorf("empty: %+v", got)
	}
	if got := TransitionalPolicySettings(&other, desired); !slices.Equal(got.ManagedPools, []string{"a"}) {
		t.Errorf("on the way: %+v", got)
	}
}

// TestInstallPassForFinalizer: the lists follow the finalizer of the classes
// within seconds; a write of a status asks for no pass.
func TestInstallPassForFinalizer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newPassRig(t, "a", "b")
		g.alive("a")
		g.passes("installed")
		g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Finalizers = []string{Finalizer} })
		installs := 0
		g.r.Client = countInstalls{Client: g.r.Client, installs: &installs}
		changed := g.run()
		want := func(when string, n int) {
			t.Helper()
			if installs != n {
				t.Errorf("%s: %d install passes, want %d", when, installs, n)
			}
			installs = 0
		}
		changed("GPUPoolClass", "a", func() { g.change("a", finalized) })
		want("it comes", 1)
		changed("GPUPoolClass", "a", func() { g.change("a", accepted) })
		want("a status", 0)
		changed("GPUPoolClass", "a", func() {
			g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Spec.Nodes, c.Spec.AllNodes = []string{"n1"}, false })
		})
		want("another spec", 0)
		changed("GPUPoolClass", "a", func() { g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Finalizers = nil }) })
		want("it goes", 1)
		changed("GPUPoolClass", "a", func() { delete(g.objs, "GPUPoolClass/a") })
		want("the class goes", 1)
		changed("GPUPoolClass", "c", func() { g.add("c", cardA) })
		want("a new class", 0)
	})
}

// countInstalls counts the install passes: each ends with this write.
type countInstalls struct {
	client.Client
	installs *int
}

func (c countInstalls) Status() client.SubResourceWriter {
	return installStatus{SubResourceWriter: c.Client.Status(), installs: c.installs}
}

type installStatus struct {
	client.SubResourceWriter
	installs *int
}

func (s installStatus) Update(context.Context, client.Object, ...client.SubResourceUpdateOption) error {
	*s.installs++
	return nil
}

// TestSettingsProtectionPutBack: the policy that keeps the settings of the
// managed pools is lost or emptied while the pools are not known, or the
// DeviceClasses hold the install. Put back, it protects every pool of the live
// lists and of those written last, and no pool made by hand.
func TestSettingsProtectionPutBack(t *testing.T) {
	t.Parallel()
	garbled := "garbled"
	unknown := map[string]func(*passRig){
		"the classes":    func(g *passRig) { g.failOn("list GPUPoolClass") },
		"the used names": func(g *passRig) { g.failOn("get " + vap + "/" + PoolClassProtectionPolicy) },
		"the list lost": func(g *passRig) {
			g.annotate(vap, AnnotationUsedPoolNames, &garbled)
			g.annotate(vapBinding, AnnotationUsedPoolNames, &garbled)
		},
		"held": func(g *passRig) { g.put(labelledClass("bypass", "true", nil)) },
	}
	lost := map[string]func(*passRig){
		"policy gone":  func(g *passRig) { delete(g.objs, vap+"/"+settingsPolicy) },
		"list emptied": func(g *passRig) { g.setVariable(settingsPolicy, "managedPools", "[]") },
		"list garbled": func(g *passRig) { g.setVariable(settingsPolicy, "managedPools", "dyn(1)") },
		"every policy gone": func(g *passRig) {
			for key := range g.objs {
				if strings.HasPrefix(key, vap+"/") && key != vap+"/"+PoolClassProtectionPolicy {
					delete(g.objs, key)
				}
			}
		},
	}
	for why, unknown := range unknown {
		for what, lose := range lost {
			t.Run(why+", "+what, func(t *testing.T) {
				g := newPassRig(t, "a")
				g.alive("a", finalized, accepted)
				g.passes("installed")
				lose(g)
				unknown(g)
				for range 2 {
					_ = g.pass()
					g.wantPolicies(what, []string{"mine", "a"}, []string{"a"})
					if st := g.cr().Status.PolicySettings; st == nil || !slices.Equal(st.ManagedPools, []string{"a"}) || !slices.Equal(st.Pools, []string{"mine", "a"}) {
						t.Errorf("recorded %+v", st)
					}
					g.restart()
					g.r.Kube = g.kube
				}
			})
		}
	}
	t.Run("the record names it in both lists", func(t *testing.T) {
		last := &v1alpha1.OpenGPUaaSSettings{Pools: []string{"mine", "a"}, ManagedPools: []string{"a"}}
		kept := heldPolicySettings(nil, last, v1alpha1.OpenGPUaaSSettings{Pools: []string{"mine"}})
		if !slices.Equal(kept.Pools, last.Pools) || !slices.Equal(kept.ManagedPools, last.ManagedPools) {
			t.Errorf("%+v", kept)
		}
	})
	t.Run("a name made by hand", func(t *testing.T) {
		g := newPassRig(t, "a")
		g.alive("a", finalized, accepted)
		g.passes("installed")
		g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
			cr.Status.PolicySettings.ManagedPools = []string{"a", "mine"}
		})
		delete(g.objs, vap+"/"+settingsPolicy)
		g.failOn("list GPUPoolClass")
		_ = g.pass()
		g.wantPolicies("put back", []string{"mine", "a"}, []string{"a"})
	})
	t.Run("nothing says which", func(t *testing.T) {
		g := newPassRig(t, "a")
		g.alive("a", finalized, accepted)
		g.passes("installed")
		g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Status.PolicySettings = nil })
		delete(g.objs, vap+"/"+settingsPolicy)
		g.failOn("list GPUPoolClass", "get "+vap+"/"+PoolClassProtectionPolicy)
		if err := g.pass(); err == nil {
			t.Error("no error")
		}
		if g.objs[vap+"/"+settingsPolicy] != nil {
			t.Error("a policy that protects no pool was written")
		}
	})
	t.Run("a new installation beside pools of before", func(t *testing.T) {
		g := newPassRig(t, "a")
		g.alive("a", finalized, accepted)
		g.passes("installed")
		g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Status = v1alpha1.OpenGPUaaSStatus{} })
		for policy, list := range namePolicies {
			if list == managedNamesList {
				g.setVariable(policy, list, "[]")
			}
		}
		g.setVariable(settingsPolicy, "managedPools", "[]")
		g.passes("installed again")
		g.wantPolicies("installed again", []string{"mine", "a"}, []string{"a"})
		g.wantArgs("installed again", "mine,a", argA)
	})
}
