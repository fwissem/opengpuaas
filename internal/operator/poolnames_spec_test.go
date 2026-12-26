package operator

import (
	"errors"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The name of a managed pool, of now or ever, is not taken for a pool made by
// hand: the whole new spec is refused, and the last applied one stays.
func TestUsedNameInSpecPools(t *testing.T) {
	t.Parallel()
	// spec is a valid one with these pools, applied as another one.
	spec := func(applied []string, pools ...string) *v1alpha1.OpenGPUaaS {
		cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName, UID: "uid-cr", Generation: 2}, Spec: customSpec()}
		cr.Spec.Route.Host = "" // it needs the ingress domain
		if applied != nil {
			cr.Status.AppliedSpec = cr.Spec.DeepCopy()
			cr.Status.AppliedSpec.Pools = applied
		}
		cr.Spec.Pools = pools
		return cr
	}
	install := func(g *poolRig, cr *v1alpha1.OpenGPUaaS) error {
		_, err := g.r.install(t.Context(), cr)
		return err
	}
	valid := func(cr *v1alpha1.OpenGPUaaS) metav1.Condition {
		c := meta.FindStatusCondition(cr.Status.Conditions, ConditionSpecValid)
		if c == nil {
			return metav1.Condition{}
		}
		return *c
	}
	applied := func(cr *v1alpha1.OpenGPUaaS) []string {
		if cr.Status.AppliedSpec == nil {
			return nil
		}
		return cr.Status.AppliedSpec.Pools
	}

	t.Run("a used name: the whole spec is refused, the last one stays", func(t *testing.T) {
		g := namesRig(t, "gone")
		cr := spec([]string{"mine"}, "mine", "new", "gone")
		_ = install(g, cr) // the rest of the install has no cluster here
		const want = "The name gone belonged to a managed pool and cannot be used again. Choose another name."
		if c := valid(cr); c.Status != metav1.ConditionFalse || c.Reason != ReasonInvalidSpec || c.Message != want {
			t.Errorf("SpecValid is %s, %s: %s", c.Status, c.Reason, c.Message)
		}
		if !slices.Equal(applied(cr), []string{"mine"}) {
			t.Errorf("applied %q", applied(cr))
		}
	})

	t.Run("a managed name among the protected or acknowledged classes", func(t *testing.T) {
		for field, set := range map[string]func(*v1alpha1.OpenGPUaaSSpec, ...string){
			"protected":    func(s *v1alpha1.OpenGPUaaSSpec, names ...string) { s.ProtectedDeviceClasses = names },
			"acknowledged": func(s *v1alpha1.OpenGPUaaSSpec, names ...string) { s.AcknowledgedDeviceClasses = names },
		} {
			g := namesRig(t, "gone")
			cr := spec([]string{"mine"}, "mine", "new")
			set(&cr.Spec, "vendor", "gone")
			_ = install(g, cr)
			const want = "The name gone belongs or belonged to a managed pool. Take it off the protected and the acknowledged DeviceClasses."
			if c := valid(cr); c.Status != metav1.ConditionFalse || c.Reason != ReasonInvalidSpec || c.Message != want {
				t.Errorf("%s: SpecValid is %s, %s: %s", field, c.Status, c.Reason, c.Message)
			}
			if !slices.Equal(applied(cr), []string{"mine"}) {
				t.Errorf("%s: applied %q", field, applied(cr))
			}
			// It was there before the pool.
			g = namesRig(t, "gone")
			cr = spec([]string{"mine"}, "mine")
			set(&cr.Spec, "gone")
			set(cr.Status.AppliedSpec, "gone")
			_ = install(g, cr)
			if c := valid(cr); c.Status != metav1.ConditionTrue {
				t.Errorf("%s before: SpecValid is %s: %s", field, c.Status, c.Message)
			}
			g = namesRig(t, "gone")
			g.failOn("list GPUPoolClass")
			cr = spec([]string{"mine"}, "mine")
			set(&cr.Spec, "vendor")
			if err := install(g, cr); !errors.Is(err, errPoolNames) || valid(cr).Reason != ReasonPoolNamesUnknown {
				t.Errorf("%s, names unknown: %v, %+v", field, err, valid(cr))
			}
		}
	})

	t.Run("a used name in a first spec: nothing is applied", func(t *testing.T) {
		g := namesRig(t, "gone")
		cr := spec(nil, "gone")
		if err := install(g, cr); err != nil {
			t.Fatal(err)
		}
		if c := valid(cr); c.Status != metav1.ConditionFalse || cr.Status.AppliedSpec != nil {
			t.Errorf("SpecValid is %s, applied %q", c.Status, applied(cr))
		}
		if meta.IsStatusConditionTrue(cr.Status.Conditions, ConditionReady) || len(g.writes) > 0 {
			t.Errorf("written %q", g.writes)
		}
	})

	t.Run("taken: another name, one made by hand before, one in force", func(t *testing.T) {
		for _, tc := range []struct {
			applied []string
			pool    string
		}{{[]string{"mine"}, "new"}, {[]string{"mine"}, "byhand"}, {[]string{"gone"}, "gone"}, {nil, "new"}} {
			g := namesRig(t, "gone")
			text, err := usedPoolNamesText([]UsedPoolName{{Name: "gone", UID: "uid-gone"}, {Name: "byhand"}})
			if err != nil {
				t.Fatal(err)
			}
			g.annotate(vap, AnnotationUsedPoolNames, &text)
			g.annotate(vapBinding, AnnotationUsedPoolNames, &text)
			cr := spec(tc.applied, tc.pool)
			_ = install(g, cr)
			if c := valid(cr); c.Status != metav1.ConditionTrue || !slices.Equal(applied(cr), []string{tc.pool}) {
				t.Errorf("%s after %q: SpecValid is %s (%s), applied %q", tc.pool, tc.applied, c.Status, c.Message, applied(cr))
			}
		}
	})

	t.Run("no list and no class ever judged: there was no managed pool", func(t *testing.T) {
		g := bareRig(t)
		g.add("asked", cardA)
		cr := spec(nil, "new")
		_ = install(g, cr)
		if c := valid(cr); c.Status != metav1.ConditionTrue || cr.Status.AppliedSpec == nil {
			t.Errorf("SpecValid is %s: %s", c.Status, c.Message)
		}
	})

	t.Run("names that cannot be told: the last spec stays, and it is tried again", func(t *testing.T) {
		garble := func(g *poolRig) {
			g.annotate(vap, AnnotationUsedPoolNames, ptr("{"))
			g.annotate(vapBinding, AnnotationUsedPoolNames, nil)
		}
		lose := func(g *poolRig) {
			g.alive("lives")
			g.annotate(vap, AnnotationUsedPoolNames, nil)
			g.annotate(vapBinding, AnnotationUsedPoolNames, nil)
		}
		for name, change := range map[string]func(*poolRig){
			"the policy":  func(g *poolRig) { g.failOn("get " + vap + "/" + PoolClassProtectionPolicy) },
			"the binding": func(g *poolRig) { g.failOn("get " + vapBinding + "/" + PoolClassProtectionPolicy) },
			"the classes": func(g *poolRig) { g.failOn("list GPUPoolClass") },
			"garbled":     garble,
			"lost":        lose,
		} {
			for _, last := range [][]string{{"mine"}, nil} {
				g := namesRig(t, "gone")
				change(g)
				cr := spec(last, "new")
				if err := install(g, cr); !errors.Is(err, errPoolNames) {
					t.Errorf("%s: not tried again", name)
				}
				if c := valid(cr); c.Status != metav1.ConditionFalse || c.Reason != ReasonPoolNamesUnknown || !slices.Equal(applied(cr), last) {
					t.Errorf("%s: SpecValid is %s, %s (%s), applied %q", name, c.Status, c.Reason, c.Message, applied(cr))
				}
			}
		}
	})

	t.Run("no new name: nothing more is read", func(t *testing.T) {
		g := namesRig(t, "gone")
		for policy, list := range namePolicies {
			if list == managedNamesList {
				g.with(policy) // and none has a managed name
			}
		}
		g.before = func(request string) error {
			if strings.Contains(request, PoolClassProtectionPolicy) || request == "list GPUPoolClass" {
				t.Errorf("read: %s", request)
				return apierrors.NewForbidden(schema.GroupResource{}, "", nil)
			}
			return nil
		}
		cr := spec([]string{"mine", "other"}, "mine")
		_ = install(g, cr)
		if c := valid(cr); c.Status != metav1.ConditionTrue {
			t.Errorf("SpecValid is %s: %s", c.Status, c.Message)
		}
	})
}
