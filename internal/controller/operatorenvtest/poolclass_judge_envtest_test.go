package operatorenvtest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
)

// confirmNames is the annotation with which an administrator lets the
// operator start a new list of used names, as the condition says it.
const confirmNames = "opengpuaas.io/used-pool-names-confirmed"

// forgedStatus is what whoever may write the status of pool classes writes
// while their protection is missing.
const forgedStatus = `{"status":{"observedGeneration":1,"accepted":{"allNodes":true},"conditions":[` +
	`{"type":"Ready","status":"True","reason":"Forged","message":"forged","lastTransitionTime":"2026-12-25T00:00:00Z"},` +
	`{"type":"Accepted","status":"True","reason":"Accepted","message":"forged","lastTransitionTime":"2026-12-25T00:00:00Z"}]}}`

const allocationController = "system:serviceaccount:" + appNS + ":" + operator.ControllerSA

// judgeRig starts from a cluster without the protection of the pool classes,
// and so without any list or record on it, and with a node that publishes
// realModel. The operator puts the protection in place and settles it. Its
// rights are OperatorRules and no more: only the editor and the application's
// controller get every verb on the pool classes, so that the policy, not RBAC,
// refuses them. The roles that OLM makes for the kind give an editor no right
// on the status; this test role does, as another role of a site could.
func judgeRig(t *testing.T) {
	t.Helper()
	loseProtection(t)
	publishCards(t)
	restartOperator()
	kube := rec.Kube
	rec.Kube = installedKube{Kube: kube}
	t.Cleanup(func() { rec.Kube = kube })
	const writers = "envtest-judge-writers"
	for _, obj := range []client.Object{
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: writers}, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpupoolclasses", "gpupoolclasses/status"}, Verbs: []string{"*"},
		}}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: writers},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: writers},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: editorUser},
				{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: allocationController},
			}},
	} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
		}
		t.Cleanup(func() { _ = admin.Delete(context.Background(), obj) })
	}
	settleJudge(t)
}

// publishCards is a node that publishes realModel.
func publishCards(t *testing.T) {
	t.Helper()
	node := "judge-node"
	model := realModel
	slice := &resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "judge-slice"}}
	slice.Spec = resourcev1.ResourceSliceSpec{Driver: "cards.example.com", NodeName: &node,
		Pool: resourcev1.ResourcePool{Name: node, Generation: 1, ResourceSliceCount: 1},
		Devices: []resourcev1.Device{{Name: "gpu-0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			operator.DefaultProductAttribute: {StringValue: &model},
		}}}}
	installObjects(t, slice)
}

func judgeObjects() (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	m := metav1.ObjectMeta{Name: operator.PoolClassProtectionPolicy}
	return &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: m}, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: m}
}

// loseProtection deletes the policy and its binding, with all they carry, and
// waits until the API server enforces them no more, which takes a moment.
func loseProtection(t *testing.T) {
	t.Helper()
	policy, binding := judgeObjects()
	for _, obj := range []client.Object{binding, policy} {
		if err := client.IgnoreNotFound(admin.Delete(ctx, obj)); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "the policy is enforced no more", func() error {
		// The policy refuses this finalizer to everybody but the operator.
		class := newPoolClass("not-enforced-any-more")
		class.Finalizers = []string{operator.PoolClassFinalizer}
		return admin.Create(ctx, class, client.DryRunAll)
	})
}

func judge(t *testing.T) {
	t.Helper()
	if _, err := rec.ReconcilePoolClasses(ctx); err != nil {
		t.Fatalf("the operator judges the pool classes with its own rights: %v", err)
	}
}

// settleJudge looks until the protection is enforced and its record settled:
// a class made after that is trusted.
func settleJudge(t *testing.T) {
	t.Helper()
	judge(t)
	eventually(t, "the policy is enforced", func() error {
		return refusedByPoolClassPolicy(editor.Create(ctx, newPoolClass("not-enforced-yet"), client.DryRunAll))
	})
	eventually(t, "the record is settled", func() error {
		judge(t)
		if record := onPolicy(t, operator.AnnotationPoolClassRecord); !strings.Contains(record, `"settled":true`) {
			return fmt.Errorf("record %q", record)
		}
		return nil
	})
}

// restartOperator is a new process of the operator: it remembers no removal
// that an earlier test began.
func restartOperator() {
	rec = &operator.Reconciler{Client: rec.Client, Discovery: rec.Discovery, Kube: rec.Kube, Images: rec.Images,
		OperatorNamespace: rec.OperatorNamespace, OperatorUID: rec.OperatorUID, FenceSettle: rec.FenceSettle, ClientSettle: rec.ClientSettle}
}

// letGo takes the operator's finalizer off a class being deleted, as the end
// of its removal does, minutes later.
func letGo(t *testing.T, name string) {
	t.Helper()
	if err := mergePatch(opClient, name, `{"metadata":{"finalizers":null}}`); err != nil {
		t.Fatal(err)
	}
	if exists(t, &v1alpha1.GPUPoolClass{}, client.ObjectKey{Name: name}) {
		t.Fatalf("%s is still there", name)
	}
}

func onPolicy(t *testing.T, annotation string) string {
	t.Helper()
	policy, _ := judgeObjects()
	if err := admin.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
		t.Fatal(err)
	}
	return policy.Annotations[annotation]
}

// usedNames are the lists on the policy and on its binding; "-": none.
func usedNames(t *testing.T) (onPolicy, onBinding string) {
	t.Helper()
	text := func(obj client.Object) string {
		if err := admin.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
		if v, ok := obj.GetAnnotations()[operator.AnnotationUsedPoolNames]; ok {
			return v
		}
		return "-"
	}
	policy, binding := judgeObjects()
	return text(policy), text(binding)
}

func wantUsedNames(t *testing.T, when string, names ...string) {
	t.Helper()
	p, b := usedNames(t)
	if p != b {
		t.Errorf("%s: the policy has the names %s, the binding %s", when, p, b)
	}
	if got := strings.Count(p, `"name":`); p == "-" || got != len(names) {
		t.Errorf("%s: names %s, want %q", when, p, names)
	}
	for _, n := range names {
		if !strings.Contains(p, fmt.Sprintf(`"name":%q`, n)) {
			t.Errorf("%s: names %s, want %s among them", when, p, n)
		}
	}
}

// annotateAs writes an annotation; value is JSON, and null takes it off.
func annotateAs(c client.Client, obj client.Object, annotation, value string) error {
	return c.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:%s}}}`, annotation, value))))
}

func judged(t *testing.T, name string) *v1alpha1.GPUPoolClass {
	t.Helper()
	var c v1alpha1.GPUPoolClass
	if err := admin.Get(ctx, client.ObjectKey{Name: name}, &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

// verdictIs returns nil when the class has this verdict on its present
// generation. Accepted means here that nothing but the DeviceClass is missing:
// these tests have no whole installation, so no pool gets one
// (testManagedPoolOpens is about that).
func verdictIs(c *v1alpha1.GPUPoolClass, status metav1.ConditionStatus, reason string) error {
	if status == metav1.ConditionTrue {
		status, reason = metav1.ConditionFalse, operator.ReasonPoolPreparing
	}
	return conditionIs(c, status, reason)
}

func conditionIs(c *v1alpha1.GPUPoolClass, status metav1.ConditionStatus, reason string) error {
	cond := meta.FindStatusCondition(c.Status.Conditions, operator.ConditionPoolAccepted)
	if cond == nil || cond.Status != status || cond.Reason != reason || cond.ObservedGeneration != c.Generation || c.Status.ObservedGeneration != c.Generation {
		return fmt.Errorf("%s at generation %d has the status %+v, want %s, %s", c.Name, c.Generation, c.Status, status, reason)
	}
	return nil
}

func wantVerdict(t *testing.T, when, name string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	if err := verdictIs(judged(t, name), status, reason); err != nil {
		t.Errorf("%s: %v", when, err)
	}
}

func reviewPool(t *testing.T, name, text string) {
	t.Helper()
	if err := mergePatch(admin, name, fmt.Sprintf(`{"spec":{"reviewed":%q}}`, text)); err != nil {
		t.Fatal(err)
	}
}

// TestPoolClassJudged is the ordinary life of a pool, with exactly the
// operator's rights: a list of used names before the first pool, the verdict,
// nothing more to write, and the list still there after the protection was
// applied again, also when the operator changes the policy.
func TestPoolClassJudged(t *testing.T) {
	judgeRig(t)
	if p, b := usedNames(t); p != "[]" || b != "[]" {
		t.Errorf("before the first pool the policy has the names %s, the binding %s, want an empty list on both", p, b)
	}
	const name = "judged.example.com"
	createdPoolClass(t, name)
	judge(t)
	wantVerdict(t, "first look", name, metav1.ConditionTrue, operator.ReasonPoolAccepted)
	if a := judged(t, name).Status.Accepted; a == nil || !a.AllNodes {
		t.Errorf("accepted %+v, want all nodes", a)
	}
	wantUsedNames(t, "first look", name)

	versions := func() string {
		policy, binding := judgeObjects()
		var out []string
		for _, obj := range []client.Object{policy, binding, newPoolClass(name)} {
			if err := admin.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
				t.Fatal(err)
			}
			out = append(out, obj.GetResourceVersion())
		}
		return strings.Join(out, " ")
	}
	eventually(t, "the type check of the policy is written, which changes its version too", func() error {
		policy, _ := judgeObjects()
		if err := admin.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
			return err
		}
		if policy.Status.ObservedGeneration != policy.Generation {
			return fmt.Errorf("checked generation %d of %d", policy.Status.ObservedGeneration, policy.Generation)
		}
		return nil
	})
	before := versions()
	judge(t)
	if after := versions(); after != before {
		t.Errorf("a look at nothing new wrote: versions %s, were %s", after, before)
	}

	// The application is installed: the policy names its controller now.
	generation := func() int64 {
		policy, _ := judgeObjects()
		if err := admin.Get(ctx, client.ObjectKeyFromObject(policy), policy); err != nil {
			t.Fatal(err)
		}
		return policy.Generation
	}
	old := generation()
	if err := rec.ProtectPoolClassesFor(ctx, allocationController); err != nil {
		t.Fatal(err)
	}
	if got := generation(); got != old+1 {
		t.Fatalf("the policy has the generation %d after %d, want one change", got, old)
	}
	wantUsedNames(t, "the operator applied the protection again", name)

	// The controller's part of the status stays.
	cfg := rest.CopyConfig(restCfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: allocationController, Groups: []string{"system:authenticated"}}
	controller, err := client.New(cfg, client.Options{Scheme: admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the controller writes its part of the status", func() error {
		return controller.Status().Patch(ctx, newPoolClass(name), client.RawPatch(types.MergePatchType, []byte(`{"status":{"allocation":{"controller":"envtest"}}}`)))
	})
	reviewPool(t, name, "2026-12-25")
	judge(t)
	wantVerdict(t, "after the operator's own change", name, metav1.ConditionTrue, operator.ReasonPoolAccepted)
	if a := judged(t, name).Status.Allocation; a == nil || a.Controller != "envtest" {
		t.Errorf("the controller's part of the status is %+v", a)
	}
	wantUsedNames(t, "after the operator's own change", name)

	// A name is given once.
	if err := admin.Delete(ctx, newPoolClass(name)); err != nil {
		t.Fatal(err)
	}
	judge(t)
	wantVerdict(t, "deleted", name, metav1.ConditionFalse, operator.ReasonPoolBeingRemoved)
	letGo(t, name)
	createdPoolClass(t, name)
	judge(t)
	wantVerdict(t, "made again", name, metav1.ConditionFalse, operator.ReasonPoolNameUsedBefore)
}

// TestPoolClassWrittenUnprotected: what was written while the protection was
// missing counts only after an administrator looked at it.
func TestPoolClassWrittenUnprotected(t *testing.T) {
	judgeRig(t)
	const inUse, forged = "in-use.example.com", "forged.example.com"
	createdPoolClass(t, inUse)
	judge(t)
	wantVerdict(t, "before", inUse, metav1.ConditionTrue, operator.ReasonPoolAccepted)

	_, binding := judgeObjects()
	if err := admin.Delete(ctx, binding); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), newPoolClass(forged)) })
	eventually(t, "an editor makes a pool while the binding is missing", func() error {
		return editor.Create(ctx, newPoolClass(forged))
	})
	settleJudge(t)
	for _, name := range []string{inUse, forged} {
		wantVerdict(t, "after the gap", name, metav1.ConditionFalse, operator.ReasonPoolUnprotectedWrite)
	}
	if a := judged(t, inUse).Status.Accepted; a == nil || !a.AllNodes {
		t.Errorf("the pool in use lost its nodes: %+v", a)
	}
	// The binding is new, the list is whole again from the policy.
	wantUsedNames(t, "after the gap", inUse)
	reviewPool(t, inUse, "2026-12-25")
	judge(t)
	wantVerdict(t, "confirmed", inUse, metav1.ConditionTrue, operator.ReasonPoolAccepted)
	wantVerdict(t, "not confirmed", forged, metav1.ConditionFalse, operator.ReasonPoolUnprotectedWrite)
}

// TestPoolClassDriverLater: a pool with nodes of a stranger, reviewed while
// nobody published its cards, is noted without its driver, and gets it in the
// same entry when the cards are back.
func TestPoolClassDriverLater(t *testing.T) {
	judgeRig(t)
	if err := admin.Delete(ctx, &resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "judge-slice"}}); err != nil {
		t.Fatal(err)
	}
	const name = "later.example.com"
	_, binding := judgeObjects()
	if err := admin.Delete(ctx, binding); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // an accepted pool has a finalizer
		_ = mergePatch(opClient, name, `{"metadata":{"finalizers":null}}`)
		_ = admin.Delete(context.Background(), newPoolClass(name))
	})
	eventually(t, "an editor makes a pool while the binding is missing", func() error {
		return editor.Create(ctx, newPoolClass(name))
	})
	eventually(t, "and writes its nodes", func() error {
		return editor.Status().Patch(ctx, newPoolClass(name), client.RawPatch(types.MergePatchType, []byte(`{"status":{"accepted":{"nodes":["another-node"]}}}`)))
	})
	settleJudge(t)
	wantVerdict(t, "after the gap", name, metav1.ConditionFalse, operator.ReasonPoolUnprotectedWrite)
	reviewPool(t, name, "2026-12-28")
	judge(t)
	entries := func(when string, driver bool) {
		t.Helper()
		onPolicy, onBinding := usedNames(t)
		for _, list := range []string{onPolicy, onBinding} {
			if n := strings.Count(list, `"name":"`+name+`"`); n != 1 || strings.Contains(list, `"driver":"cards.example.com"`) != driver {
				t.Errorf("%s: the list is %s; want one entry, with its driver: %v", when, list, driver)
			}
		}
	}
	entries("no cards", false)
	publishCards(t)
	judge(t)
	entries("the cards are back", true)
	wantVerdict(t, "the cards are back", name, metav1.ConditionTrue, operator.ReasonPoolAccepted)
}

// TestPoolClassForgedUnreadable: also while a driver has published only a part
// of its cards, a forged verdict does not stay, nor a condition the operator
// does not know.
func TestPoolClassForgedUnreadable(t *testing.T) {
	judgeRig(t)
	const name = "unreadable.example.com"
	createdPoolClass(t, name)
	judge(t)
	wantVerdict(t, "before", name, metav1.ConditionTrue, operator.ReasonPoolAccepted)

	_, binding := judgeObjects()
	if err := admin.Delete(ctx, binding); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the verdict is forged while the binding is missing", func() error {
		return editor.Status().Patch(ctx, newPoolClass(name), client.RawPatch(types.MergePatchType, []byte(forgedStatus)))
	})
	node, model := "unreadable-node", "a network card"
	half := &resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "judge-half-published"}}
	half.Spec = resourcev1.ResourceSliceSpec{Driver: "nic.example.org", NodeName: &node,
		Pool: resourcev1.ResourcePool{Name: node, Generation: 1, ResourceSliceCount: 2},
		Devices: []resourcev1.Device{{Name: "eth0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			operator.DefaultProductAttribute: {StringValue: &model},
		}}}}
	if err := admin.Create(ctx, half); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), half) })
	judge(t)
	wantVerdict(t, "half published", name, metav1.ConditionFalse, operator.ReasonPoolUnprotectedWrite)
	if s := judged(t, name).Status; len(s.Conditions) != 1 || s.Accepted == nil || !s.Accepted.AllNodes {
		t.Errorf("status %+v, want the one condition, and the nodes kept", s)
	}
	if err := admin.Delete(ctx, half); err != nil {
		t.Fatal(err)
	}
	settleJudge(t)
	reviewPool(t, name, "2026-12-25")
	judge(t)
	wantVerdict(t, "readable and checked", name, metav1.ConditionTrue, operator.ReasonPoolAccepted)
}

// TestPoolNamesLostForged: with both copies of the list gone, a forged
// verdict does not start a new list; only an administrator does, once.
func TestPoolNamesLostForged(t *testing.T) {
	judgeRig(t)
	const name = "lost.example.com"
	createdPoolClass(t, name)
	loseProtection(t)
	eventually(t, "an editor forges the verdict while the protection is missing", func() error {
		return editor.Status().Patch(ctx, newPoolClass(name), client.RawPatch(types.MergePatchType, []byte(forgedStatus)))
	})
	for _, look := range []string{"first look", "second look"} {
		judge(t)
		wantVerdict(t, look, name, metav1.ConditionFalse, operator.ReasonPoolNamesLost)
		if a := judged(t, name).Status.Accepted; a == nil || !a.AllNodes {
			t.Errorf("%s: accepted changed to %+v", look, a)
		}
		if p, b := usedNames(t); p != "-" || b != "-" {
			t.Errorf("%s: a new list was started: policy %s, binding %s", look, p, b)
		}
	}
	settleJudge(t)

	policy, binding := judgeObjects()
	for _, obj := range []client.Object{policy, binding} {
		if err := annotateAs(editor, obj, confirmNames, `"2026-12-25"`); !apierrors.IsForbidden(err) {
			t.Errorf("an editor of the pool classes confirms on the %T: %v, want forbidden", obj, err)
		}
	}
	if err := annotateAs(admin, policy, confirmNames, `"2026-12-25"`); err != nil {
		t.Fatal(err)
	}
	judge(t)
	wantUsedNames(t, "confirmed", name)
	if v := onPolicy(t, confirmNames); v != "" {
		t.Errorf("the confirmation %q is still there", v)
	}
	// The new list says nothing about what was written in the gap.
	wantVerdict(t, "confirmed", name, metav1.ConditionFalse, operator.ReasonPoolUnprotectedWrite)
	reviewPool(t, name, "2026-12-25")
	judge(t)
	wantVerdict(t, "checked", name, metav1.ConditionTrue, operator.ReasonPoolAccepted)

	loseProtection(t)
	judge(t)
	wantVerdict(t, "lost again", name, metav1.ConditionFalse, operator.ReasonPoolNamesLost)
	if p, b := usedNames(t); p != "-" || b != "-" {
		t.Errorf("lost again: a new list was started: policy %s, binding %s", p, b)
	}
}

// TestPoolNamesGarbled: a list nobody can read is proof that there was one,
// also without any pool. It is left as it is until an administrator lets the
// operator start a new one.
func TestPoolNamesGarbled(t *testing.T) {
	judgeRig(t)
	policy, binding := judgeObjects()
	garbage := map[client.Object]string{policy: `[{"name":"garbled.example.com"}`, binding: ""}
	for obj, text := range garbage {
		if err := annotateAs(admin, obj, operator.AnnotationUsedPoolNames, fmt.Sprintf("%q", text)); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		judge(t)
		if p, b := usedNames(t); p != garbage[policy] || b != garbage[binding] {
			t.Errorf("without any pool the lists changed: policy %q, binding %q", p, b)
		}
	}
	const name = "garbled.example.com"
	createdPoolClass(t, name)
	judge(t)
	wantVerdict(t, "a pool with an old name", name, metav1.ConditionFalse, operator.ReasonPoolNamesLost)
	if err := annotateAs(admin, policy, confirmNames, `"2026-12-25"`); err != nil {
		t.Fatal(err)
	}
	judge(t)
	wantUsedNames(t, "confirmed", name)
	if v := onPolicy(t, confirmNames); v != "" {
		t.Errorf("the confirmation %q is still there", v)
	}
	wantVerdict(t, "confirmed", name, metav1.ConditionTrue, operator.ReasonPoolAccepted)
}

// bindingPatchFails is an operator that stops between the two copies of the
// list: the patch that takes out what narrows the binding still works.
type bindingPatchFails struct{ operator.Kube }

var errStopped = errors.New("stopped here")

func (k bindingPatchFails) Patch(ctx context.Context, obj client.Object, patch client.Patch) error {
	data, err := patch.Data(obj)
	if err != nil {
		return err
	}
	if obj.GetObjectKind().GroupVersionKind().Kind == "ValidatingAdmissionPolicyBinding" && strings.Contains(string(data), operator.AnnotationUsedPoolNames) {
		return errStopped
	}
	return k.Kube.Patch(ctx, obj, patch)
}

// TestPoolNamesOneGoodCopy: one good copy is enough, whatever happened to the
// other one; also when the operator stopped between its two writes.
func TestPoolNamesOneGoodCopy(t *testing.T) {
	judgeRig(t)
	const first, second = "first.example.com", "second.example.com"
	createdPoolClass(t, first)
	judge(t)
	policy, binding := judgeObjects()
	for _, obj := range []client.Object{policy, binding} {
		for _, damage := range []string{`"garbled"`, `null`} {
			if err := annotateAs(admin, obj, operator.AnnotationUsedPoolNames, damage); err != nil {
				t.Fatal(err)
			}
			judge(t)
			when := fmt.Sprintf("%T %s", obj, damage)
			wantUsedNames(t, when, first)
			wantVerdict(t, when, first, metav1.ConditionTrue, operator.ReasonPoolAccepted)
		}
	}

	// Both want the same cards, so the name of the second is noted only when
	// the first is gone.
	if err := admin.Delete(ctx, newPoolClass(first)); err != nil {
		t.Fatal(err)
	}
	letGo(t, first)
	createdPoolClass(t, second)
	stopping := *rec
	stopping.Kube = bindingPatchFails{rec.Kube}
	if _, err := stopping.ReconcilePoolClasses(ctx); !errors.Is(err, errStopped) {
		t.Fatalf("the operator that stops between the two writes: %v", err)
	}
	if s := judged(t, second).Status; len(s.Conditions) > 0 || s.Accepted != nil {
		t.Errorf("a verdict was written before both lists: %+v", s)
	}
	if p, b := usedNames(t); !strings.Contains(p, second) || strings.Contains(b, second) {
		t.Errorf("the policy has the names %s, the binding %s: not stopped where the test needs it", p, b)
	}
	judge(t)
	wantUsedNames(t, "the next look", first, second)
	wantVerdict(t, "the next look", second, metav1.ConditionTrue, operator.ReasonPoolAccepted)
}

// TestPoolClassManager: the manager as cmd/operator builds it, with the
// operator's rights alone, settles the record of the first gap by itself, and
// judges when a class appears, and again when a DeviceClass or the published
// cards change. The list of the pools made by hand has a unit test
// (TestPoolClassesWatched): here an OpenGPUaaS would start an install.
func TestPoolClassManager(t *testing.T) {
	judgeRig(t)
	loseProtection(t)
	own := *rec
	own.FenceSettle = 5 * time.Second                   // not over before the manager runs
	if err := own.ProtectPoolClasses(ctx); err != nil { // as cmd/operator does before it starts the manager
		t.Fatal(err)
	}
	if record := onPolicy(t, operator.AnnotationPoolClassRecord); strings.Contains(record, `"settled":true`) {
		t.Fatalf("settled before the manager runs: %s", record)
	}
	mgr, err := ctrl.NewManager(opRestCfg, ctrl.Options{Scheme: admin.Scheme(), Cache: operator.CacheOptions(), Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}
	own.Client, own.Kube = mgr.GetClient(), installedKube{Kube: operator.NewKube(mgr.GetClient(), mgr.GetAPIReader())}
	if err := own.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	mctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(mctx) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})
	eventuallyWithin(t, time.Minute, "the operator settles the record", func() error {
		if record := onPolicy(t, operator.AnnotationPoolClassRecord); !strings.Contains(record, `"settled":true`) {
			return fmt.Errorf("record %q", record)
		}
		return nil
	})
	const name = "managed.example.com"
	taken := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := admin.Create(ctx, taken); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), taken) })
	createdPoolClass(t, name)
	wait := func(what string, status metav1.ConditionStatus, reason string) {
		t.Helper()
		eventuallyWithin(t, 30*time.Second, what, func() error {
			return verdictIs(judged(t, name), status, reason)
		})
	}
	wait("the new pool has the name of somebody's DeviceClass", metav1.ConditionFalse, operator.ReasonPoolNameTaken)
	if err := admin.Delete(ctx, taken); err != nil {
		t.Fatal(err)
	}
	wait("the name is free, the pool is accepted", metav1.ConditionTrue, operator.ReasonPoolAccepted)
	if err := admin.Delete(ctx, &resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "judge-slice"}}); err != nil {
		t.Fatal(err)
	}
	wait("the cards are gone, the pool stays accepted", metav1.ConditionTrue, operator.ReasonPoolModelNotPublished)
}
