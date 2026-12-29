package operator

import (
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/internal/pools"
)

// condition is Accepted of a class.
func (g *poolRig) condition(name string) metav1.Condition {
	if c := meta.FindStatusCondition(g.class(name).Status.Conditions, ConditionPoolAccepted); c != nil {
		return *c
	}
	return metav1.Condition{}
}

// TestPoolClassesHalfPublished: the look over a node whose cards are still
// being published, a restart of the operator in the middle.
func TestPoolClassesHalfPublished(t *testing.T) {
	g := newPoolRig(t)
	g.add("a", cardA)
	g.look()
	before := g.condition("a")
	g.put(publishing("n1", 2, cardA))
	g.add("b", cardB)
	for _, look := range []string{"half published", "again, after a restart"} {
		g.look()
		if c := g.condition("b"); c.Status != metav1.ConditionUnknown || c.Reason != "CardsBeingPublished" ||
			!strings.Contains(c.Message, "gpu.example.com") || !strings.Contains(c.Message, "node n1") {
			t.Errorf("%s: %+v", look, c)
		}
		if c := g.condition("a"); c != before {
			t.Errorf("%s: a pool in use changed from %+v to %+v", look, before, c)
		}
		g.wantNames(look, "a")
		g.r = &Reconciler{Client: g.poolAPI, Kube: poolKube{g.poolAPI}, OperatorNamespace: g.r.OperatorNamespace, OperatorUID: g.r.OperatorUID, Now: g.r.Now}
	}
	g.writes = nil
	g.look()
	g.wantNoWrite("nothing new")
	g.put(publishing("n1", 1, cardA, cardB))
	g.look()
	g.want("published", "b", true, ReasonPoolAccepted)

	t.Run("while there is no list of names", func(t *testing.T) {
		g := bareRig(t)
		g.put(publishing("n1", 2, cardA))
		g.add("a", cardA)
		g.fails("no list, half published")
		if c := g.class("a"); pools.EverJudged(*c) {
			t.Errorf("a first verdict without a list would look like a lost list: %+v", c.Status)
		}
	})
}

// TestPoolClassesTriedSelector: the look tries the selector of a new pool on
// what its driver publishes.
func TestPoolClassesTriedSelector(t *testing.T) {
	g := newPoolRig(t)
	s := publishing("n2", 1, "42")
	s.Spec.Devices = append(s.Spec.Devices, resourcev1.Device{Name: "no-model"})
	s.Spec.Devices[0].Attributes["model"] = resourcev1.DeviceAttribute{IntValue: ptr(int64(42))}
	g.put(s)
	g.add("number", "42")
	g.add("beside-one-without-a-name", cardA)
	g.look()
	g.want("a number for a name", "number", false, "ModelNotSelectable")
	g.want("a device without the attribute", "beside-one-without-a-name", true, ReasonPoolAccepted)
	g.add("quote", `a"b`)
	q := publishing("n4", 1, `a"b`)
	g.put(q)
	g.look()
	g.want("a name that cannot stand in a selector", "quote", false, "ModelNotSelectable")
	g.put(publishing("n2", 1, "42"))
	g.look()
	g.want("the driver was corrected", "number", true, ReasonPoolAccepted)
}

// TestPoolClassesListedClass: what the look hands over of the DeviceClasses
// and of the lists of the install.
func TestPoolClassesListedClass(t *testing.T) {
	g := newPoolRig(t)
	cr, err := g.r.installObject(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cr.Spec.ProtectedDeviceClasses = []string{"wanted"}
	cr.Status.AppliedSpec.AcknowledgedDeviceClasses = []string{"applied"}
	g.put(cr)
	g.add("a", cardA)
	g.look()
	own, err := g.poolA().DeviceClass()
	if err != nil {
		t.Fatal(err)
	}
	g.put(own)
	g.add("wanted", cardB)
	g.add("applied", cardB)
	g.look()
	g.want("our own DeviceClass", "a", true, ReasonPoolAccepted)
	g.want("a protected class", "wanted", false, ReasonPoolNameTaken)
	g.want("an acknowledged class", "applied", false, ReasonPoolNameTaken)
	own.Annotations[AnnotationPoolClassUID] = "uid-other"
	g.put(own)
	g.later(time.Second)
	g.look()
	g.want("its UID was changed", "a", false, ReasonPoolNameTaken)
	if names := []string{g.condition("a").Message}; !slices.ContainsFunc(names, func(m string) bool { return strings.Contains(m, "New requests in this pool wait") }) {
		t.Errorf("messages %q", names)
	}
}
