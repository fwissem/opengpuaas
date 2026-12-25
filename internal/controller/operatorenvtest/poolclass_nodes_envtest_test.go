package operatorenvtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/operator"
)

// installObjects creates the objects until the test ends.
func installObjects(t *testing.T, objs ...client.Object) {
	t.Helper()
	for _, obj := range objs {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
		}
		t.Cleanup(func() { _ = admin.Delete(context.Background(), obj) })
	}
}

// refusedWith returns nil when err is a refusal that says text.
func refusedWith(err error, text string) error {
	if apierrors.IsForbidden(err) && strings.Contains(err.Error(), text) {
		return nil
	}
	return fmt.Errorf("not refused with %q: %v", text, err)
}

// TestChosenNodeClaimsEnforced: the API server refuses the allocation of a
// claim made for chosen nodes on any other node, takes the list from the stored
// claim whatever the write says, and keeps the list when the status is written.
func TestChosenNodeClaimsEnforced(t *testing.T) {
	text, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "base", "policies", "chosen-node-claims.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range strings.Split(string(text), "\n---\n") {
		u := &unstructured.Unstructured{}
		if err := yaml.Unmarshal([]byte(doc), &u.Object); err != nil {
			t.Fatal(err)
		}
		installObjects(t, u)
	}
	names := make([]string, 256)
	for i := range names {
		names[i] = fmt.Sprintf("n%03d%s", i, strings.Repeat("."+strings.Repeat("x", 48), 5))
	}
	newClaim := func(name, list string) *resourcev1.ResourceClaim {
		claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceDefault, Name: name, Labels: map[string]string{controller.LabelPartOf: controller.PartOfValue}},
			Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{Name: "gpu", Exactly: &resourcev1.ExactDeviceRequest{
				DeviceClassName: "chosen.example.com", AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1}}}}}}
		if list != "" {
			claim.Annotations = map[string]string{controller.AnnotationNodes: list}
		}
		installObjects(t, claim)
		return claim
	}
	const denial = "not one of the nodes chosen for the pool"
	// allocate writes the allocation on the node, "" for none, as the API
	// server's administrator, whom nothing else holds back.
	allocate := func(claim *resourcev1.ResourceClaim, node string, change func(*resourcev1.ResourceClaim), opts ...client.SubResourceUpdateOption) error {
		c := claim.DeepCopy()
		c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{
			{Request: "gpu", Driver: "chosen.example.com", Pool: "p", Device: "d"}}}}
		if node != "" {
			c.Status.Allocation.NodeSelector = &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
				{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node}}}}}}
		}
		if change != nil {
			change(c)
		}
		return admin.Status().Update(ctx, c, opts...)
	}
	listed, plain, long := newClaim("chosen-listed", "n1,n2"), newClaim("chosen-plain", ""), newClaim("chosen-long", strings.Join(names, ","))
	eventually(t, "the policy is enforced", func() error { return refusedWith(allocate(listed, "n3", nil, client.DryRunAll), denial) })
	// term is another allocation than on one node by name.
	term := func(change func(*corev1.NodeSelector)) func(*resourcev1.ResourceClaim) {
		return func(c *resourcev1.ResourceClaim) { change(c.Status.Allocation.NodeSelector) }
	}
	zone := []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpExists}}
	if err := allocate(listed, "n1", term(func(s *corev1.NodeSelector) { s.NodeSelectorTerms[0].MatchFields[0].Values = []string{"n1", "n3"} }), client.DryRunAll); err == nil {
		t.Error("allocated on two names in one term, one of them not listed")
	}
	for what, err := range map[string]error{
		"on a second term not listed": allocate(listed, "n1", term(func(s *corev1.NodeSelector) {
			s.NodeSelectorTerms = append(s.NodeSelectorTerms, *s.NodeSelectorTerms[0].DeepCopy())
			s.NodeSelectorTerms[1].MatchFields[0].Values[0] = "n3"
		}), client.DryRunAll),
		"anywhere but on a listed node": allocate(listed, "n1", term(func(s *corev1.NodeSelector) {
			s.NodeSelectorTerms[0].MatchFields[0].Operator = corev1.NodeSelectorOpNotIn
		}), client.DryRunAll),
		"by label too":             allocate(listed, "n1", term(func(s *corev1.NodeSelector) { s.NodeSelectorTerms[0].MatchExpressions = zone }), client.DryRunAll),
		"without a node":           allocate(listed, "", nil, client.DryRunAll),
		"on a part of a name":      allocate(listed, "n", nil, client.DryRunAll),
		"on a node only the write": allocate(listed, "n3", func(c *resourcev1.ResourceClaim) { c.Annotations[controller.AnnotationNodes] = "n3" }, client.DryRunAll),
		"without the list":         allocate(listed, "n3", func(c *resourcev1.ResourceClaim) { c.Annotations = nil }, client.DryRunAll),
		"256 names, another":       allocate(long, "n3", nil, client.DryRunAll),
	} {
		if err := refusedWith(err, denial); err != nil {
			t.Errorf("allocated %s: %v", what, err)
		}
	}
	for what, err := range map[string]error{
		"on the other listed node":   allocate(listed, "n2", nil, client.DryRunAll),
		"on any node without a list": allocate(plain, "n3", nil, client.DryRunAll),
		"without a node and list":    allocate(plain, "", nil, client.DryRunAll),
		"on the last of 256 names":   allocate(long, names[255], nil, client.DryRunAll),
		"on a listed node, for good": allocate(listed, "n1", func(c *resourcev1.ResourceClaim) { c.Annotations[controller.AnnotationNodes] = "n3" }),
		"without a list, for good":   allocate(plain, "n4", nil),
	} {
		if err != nil {
			t.Errorf("not allocated %s: %v", what, err)
		}
	}
	var stored resourcev1.ResourceClaim
	if err := admin.Get(ctx, client.ObjectKeyFromObject(listed), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Annotations[controller.AnnotationNodes] != "n1,n2" || stored.Status.Allocation == nil {
		t.Errorf("a write of the status left the list %q (allocated %t), want it as it was made", stored.Annotations[controller.AnnotationNodes], stored.Status.Allocation != nil)
	}
	stored.Status.Allocation = nil
	if err := admin.Status().Update(ctx, &stored); err != nil {
		t.Errorf("the release: %v", err)
	}
}

// TestLongerOnANodeThatLeftEnforced: with a list, the API server refuses to
// make a reservation longer on a node that is not in it; shorter, another
// change and the release pass, and so does everything in a pool not judged yet.
func TestLongerOnANodeThatLeftEnforced(t *testing.T) {
	loseProtection(t) // the test writes the verdicts itself
	const pool = "left.example.com"
	class := newPoolClass(pool)
	class.Spec.AllNodes, class.Spec.Nodes = false, []string{"n1"}
	installObjects(t, class)
	for _, u := range operator.PoolClosing() {
		installObjects(t, u)
	}
	reservationOn := func(name, node string) *v1alpha1.GPUReservation {
		ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceDefault, Name: name},
			Spec: v1alpha1.GPUReservationSpec{Pool: pool, Memory: new(resource.MustParse("20Gi")), Duration: &metav1.Duration{Duration: time.Hour}, Requester: "tester"}}
		eventually(t, "the policy has read the pool classes", func() error { return admin.Create(ctx, ga) })
		t.Cleanup(func() { _ = admin.Delete(context.Background(), ga) })
		ga.Status.Device, ga.Status.Node = "d", node
		if err := admin.Status().Update(ctx, ga); err != nil {
			t.Fatal(err)
		}
		return ga
	}
	setDuration := func(ga *v1alpha1.GPUReservation, d time.Duration, opts ...client.UpdateOption) error {
		c := ga.DeepCopy()
		c.Spec.Duration.Duration = d
		return admin.Update(ctx, c, opts...)
	}
	stays, left := reservationOn("stays", "n1"), reservationOn("left", "n2")
	if err := setDuration(left, 2*time.Hour, client.DryRunAll); err != nil {
		t.Errorf("longer in a pool that was never judged: %v; that is the controller's to hold", err)
	}
	class.Status.Accepted = &v1alpha1.PoolClassNodes{Nodes: []string{"n1"}}
	if err := admin.Status().Update(ctx, class); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the list is known to the policy", func() error {
		return refusedWith(setDuration(left, 2*time.Hour, client.DryRunAll), "its GPU is on a node that is not in the pool any more")
	})
	note := left.DeepCopy()
	note.Annotations = map[string]string{"example.com/note": "x"}
	if err := errors.Join(setDuration(stays, 2*time.Hour, client.DryRunAll), setDuration(left, time.Minute*30, client.DryRunAll), admin.Update(ctx, note, client.DryRunAll), admin.Delete(ctx, left)); err != nil {
		t.Errorf("longer on a listed node, shorter, another change, release: %v", err)
	}
}
