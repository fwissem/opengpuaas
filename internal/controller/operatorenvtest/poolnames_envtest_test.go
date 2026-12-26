package operatorenvtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/operator"
)

// nameLists are the policies with a list of pool names, and its variable.
var nameLists = map[string]string{
	"gpu-claim-write-protection":          "managedNames",
	"gpu-claim-template-write-protection": "managedNames",
	"gpu-extended-resource-protection":    "managedNames",
	"controller-restrictions-claims":      "closedNames",
	"gpureservation-static-policy":        "closedNames",
}

const (
	refusedToUsers  = "managed by the GPU portal controller"
	refusedClaim    = "makes no claim for a pool that is being removed or was removed"
	refusedNew      = "the pool is being removed or was removed: choose another pool"
	refusedLonger   = "cannot be made longer"
	refusedLifetime = "cannot become a Lifetime"
)

// namesSpec is the application that installNamePolicies takes them from.
var namesSpec = v1alpha1.OpenGPUaaSSpec{Pools: []string{poolA}}

// installNamePolicies puts the five policies and their bindings in place, as
// the operator renders them, without the rest of the application. The claims of
// the controller may name the offered pools too: a policy tells only its first
// refusal, and that of a pool on no list would hide that of a closed name.
func installNamePolicies(t *testing.T, offered ...string) {
	t.Helper()
	rendered, err := operator.Render(operator.FromSpec(namesSpec, rec.Images))
	if err != nil {
		t.Fatal(err)
	}
	installed := 0
	for _, u := range rendered[operator.PartPolicies] {
		if nameLists[u.GetName()] != "" {
			if variables, found, _ := unstructured.NestedSlice(u.Object, "spec", "variables"); found && u.GetName() == "controller-restrictions-claims" {
				for _, v := range variables {
					if m := v.(map[string]any); m["name"] == "pools" {
						m["expression"] = celList(append(offered, poolA)...)
					}
				}
				if err := unstructured.SetNestedSlice(u.Object, variables, "spec", "variables"); err != nil {
					t.Fatal(err)
				}
			}
			installObjects(t, u)
			installed++
		}
	}
	if installed != 2*len(nameLists) {
		t.Fatalf("%d policies and bindings, want %d", installed, 2*len(nameLists))
	}
}

func nameList(t *testing.T, policy string) string {
	t.Helper()
	return policyLiteral(t, policy, nameLists[policy])
}

// claimRequests asks for one device of each of these classes: exactly, or with
// alternatives in one request.
func claimRequests(alternatives bool, classes ...string) []resourcev1.DeviceRequest {
	var requests []resourcev1.DeviceRequest
	var list []resourcev1.DeviceSubRequest
	for i, class := range classes {
		list = append(list, resourcev1.DeviceSubRequest{Name: fmt.Sprintf("s%d", i), DeviceClassName: class})
		requests = append(requests, resourcev1.DeviceRequest{Name: fmt.Sprintf("r%d", i), Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: class}})
	}
	if alternatives {
		return []resourcev1.DeviceRequest{{Name: "r", FirstAvailable: list}}
	}
	return requests
}

func claimFor(ns, name string, requests []resourcev1.DeviceRequest) *resourcev1.ResourceClaim {
	return &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: requests}}}
}

// controllerClaim is a claim as the controller makes it for a reservation: whole,
// or with the alternatives of a part of a card.
func controllerClaim(ns, pool string, alternatives bool) *resourcev1.ResourceClaim {
	selectors := []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}}}
	request := resourcev1.DeviceRequest{Name: "gpu", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: pool, Selectors: selectors}}
	if alternatives {
		request = resourcev1.DeviceRequest{Name: "gpu", FirstAvailable: []resourcev1.DeviceSubRequest{
			{Name: "preferred", DeviceClassName: pool, Selectors: selectors}, {Name: "any", DeviceClassName: pool, Selectors: selectors}}}
	}
	claim := claimFor(ns, "x", []resourcev1.DeviceRequest{request})
	claim.Labels = map[string]string{controller.LabelPartOf: controller.PartOfValue}
	claim.OwnerReferences = []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation", Name: "x", UID: "uid-x", Controller: new(true)}}
	return claim
}

func templateFor(ns, name string, requests []resourcev1.DeviceRequest) *resourcev1.ResourceClaimTemplate {
	return &resourcev1.ResourceClaimTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: resourcev1.ResourceClaimTemplateSpec{Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: requests}}}}
}

func podAsking(ns, name, resourceName string) *corev1.Pod {
	one := corev1.ResourceList{corev1.ResourceName(resourceName): resource.MustParse("1")}
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "c", Image: digestOther, Resources: corev1.ResourceRequirements{Requests: one, Limits: one}}}}}
}

// teamNamespace is a namespace where a team may have GPUs.
func teamNamespace(t *testing.T, name string) {
	t.Helper()
	installObjects(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name,
		Labels: map[string]string{operator.DefaultTeamLabel: name, operator.DefaultLevelLabel: "default"}}})
	// The admission of pods needs it, and envtest makes none.
	installObjects(t, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: "default"}})
}

func reservationIn(ns, name, pool string, change ...func(*v1alpha1.GPUReservation)) *v1alpha1.GPUReservation {
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: v1alpha1.GPUReservationSpec{Pool: pool, Memory: new(resource.MustParse("20Gi")), Duration: &metav1.Duration{Duration: 24 * time.Hour}}}
	for _, f := range change {
		f(ga)
	}
	return ga
}

// TestPoolNamesEnforced: the operator, with its own rights, writes the name of
// an accepted pool into the policies, and closes it when its class is deleted;
// the API server then refuses what the design says and nothing else.
func TestPoolNamesEnforced(t *testing.T) {
	judgeRig(t)
	const pool, ns = "names.example.com", "pool-names"
	installNamePolicies(t, pool)
	teamNamespace(t, ns)
	somebody, theController := asMaster(t, "somebody"), asMaster(t, controllerUser())

	before := map[string]map[string]any{}
	for policy := range nameLists {
		u := unstr("admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicy")
		if err := admin.Get(ctx, client.ObjectKey{Name: policy}, u); err != nil {
			t.Fatal(err)
		}
		before[policy] = u.Object["spec"].(map[string]any)
	}
	createdPoolClass(t, pool)
	judge(t)
	wantVerdict(t, "first look", pool, metav1.ConditionTrue, operator.ReasonPoolAccepted)
	for policy, list := range nameLists {
		want := celList()
		if list == "managedNames" {
			want = celList(pool)
		}
		if got := nameList(t, policy); got != want {
			t.Errorf("%s: %s is %s, want %s", policy, list, got, want)
		}
		u := unstr("admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicy")
		if err := admin.Get(ctx, client.ObjectKey{Name: policy}, u); err != nil {
			t.Fatal(err)
		}
		spec := u.Object["spec"].(map[string]any)
		variables, _, _ := unstructured.NestedSlice(u.Object, "spec", "variables")
		for _, v := range variables {
			if m := v.(map[string]any); m["name"] == list {
				m["expression"] = "[]"
			}
		}
		spec["variables"] = variables
		if got, want := asJSON(t, spec), asJSON(t, before[policy]); got != want {
			t.Errorf("%s: the look changed more than the list:\n%s\nwas\n%s", policy, got, want)
		}
	}

	exact, either := claimRequests(false, "other.example.com", pool), claimRequests(true, "other.example.com", pool)
	users := func(when string) {
		t.Helper()
		eventually(t, when+": the name is refused to users", func() error {
			return refusedWith(somebody.Create(ctx, claimFor(ns, "x", exact), client.DryRunAll), refusedToUsers)
		})
		for what, obj := range map[string]client.Object{
			"a claim with it as an alternative":    claimFor(ns, "x", either),
			"a template":                           templateFor(ns, "x", exact),
			"a template with it as an alternative": templateFor(ns, "x", either),
			"a pod by extended resource":           podAsking(ns, "x", "deviceclass.resource.kubernetes.io/"+pool),
		} {
			var err error
			eventually(t, when+": "+what, func() error {
				if err = somebody.Create(ctx, obj.DeepCopyObject().(client.Object), client.DryRunAll); err == nil {
					return errors.New("admitted")
				}
				return nil
			})
		}
		// What Kubernetes makes from a template older than the pool.
		for _, account := range []string{"resource-claim-controller", "generic-garbage-collector", "namespace-controller"} {
			own := asMaster(t, "system:serviceaccount:kube-system:"+account)
			for what, requests := range map[string][]resourcev1.DeviceRequest{"exact": exact, "an alternative": either} {
				if err := refusedWith(own.Create(ctx, claimFor(ns, "x", requests), client.DryRunAll), refusedToUsers); err != nil {
					t.Errorf("%s: a claim of the %s, %s: %v", when, account, what, err)
				}
			}
			if err := own.Create(ctx, claimFor(ns, "x", claimRequests(false, "other.example.com")), client.DryRunAll); err != nil {
				t.Errorf("%s: a claim of the %s for another class: %v", when, account, err)
			}
		}
		for what, obj := range map[string]client.Object{
			"a claim": claimFor(ns, "x", claimRequests(false, "other.example.com")), "a template": templateFor(ns, "x", claimRequests(true, "other.example.com")),
			"a pod": podAsking(ns, "x", "deviceclass.resource.kubernetes.io/other.example.com"),
		} {
			if err := somebody.Create(ctx, obj, client.DryRunAll); err != nil {
				t.Errorf("%s: %s for another class: %v", when, what, err)
			}
		}
	}
	users("the pool is alive")
	for _, alternatives := range []bool{false, true} {
		if err := theController.Create(ctx, controllerClaim(ns, pool, alternatives), client.DryRunAll); err != nil {
			t.Errorf("a claim of the controller for a pool that is alive, alternatives %t: %v", alternatives, err)
		}
	}

	// Two reservations of the pool from before, one of them failed.
	running := reservationIn(ns, "running", pool)
	lifetime := reservationIn(ns, "lifetime", pool, func(ga *v1alpha1.GPUReservation) { ga.Spec.Kind = v1alpha1.KindLifetime })
	failed := reservationIn(ns, "failed", pool)
	installObjects(t, running, lifetime, failed)
	failed.Status.Phase = v1alpha1.PhaseFailed
	if err := admin.Status().Update(ctx, failed); err != nil {
		t.Fatal(err)
	}

	// The delete: the operator's finalizer keeps the class.
	if err := admin.Delete(ctx, newPoolClass(pool)); err != nil {
		t.Fatal(err)
	}
	closed := func(when string) {
		t.Helper()
		judge(t)
		for policy, list := range nameLists {
			if got := nameList(t, policy); got != celList(pool) {
				t.Errorf("%s: %s: %s is %s", when, policy, list, got)
			}
		}
		for _, alternatives := range []bool{false, true} {
			eventually(t, fmt.Sprintf("%s: the controller's claim, alternatives %t", when, alternatives), func() error {
				return refusedWith(theController.Create(ctx, controllerClaim(ns, pool, alternatives), client.DryRunAll), refusedClaim)
			})
		}
		eventually(t, when+": a new reservation", func() error {
			return refusedWith(admin.Create(ctx, reservationIn(ns, "x", pool), client.DryRunAll), refusedNew)
		})
		for _, who := range []client.Client{somebody, theController} {
			if err := refusedWith(who.Create(ctx, reservationIn(ns, "x", pool), client.DryRunAll), refusedNew); err != nil {
				t.Errorf("%s: a new reservation: %v", when, err)
			}
		}
		if err := admin.Create(ctx, reservationIn(ns, "x", poolA), client.DryRunAll); err != nil {
			t.Errorf("%s: a new reservation of another pool: %v", when, err)
		}
		change := func(ga *v1alpha1.GPUReservation, f func(*v1alpha1.GPUReservation)) error {
			var c v1alpha1.GPUReservation
			if err := admin.Get(ctx, client.ObjectKeyFromObject(ga), &c); err != nil {
				t.Fatal(err)
			}
			f(&c)
			return admin.Update(ctx, &c, client.DryRunAll)
		}
		duration := func(d time.Duration) func(*v1alpha1.GPUReservation) {
			return func(ga *v1alpha1.GPUReservation) { ga.Spec.Duration = &metav1.Duration{Duration: d} }
		}
		toLifetime := func(ga *v1alpha1.GPUReservation) { ga.Spec.Kind = v1alpha1.KindLifetime }
		for _, ga := range []*v1alpha1.GPUReservation{running, failed} {
			if err := errors.Join(refusedWith(change(ga, duration(25*time.Hour)), refusedLonger), refusedWith(change(ga, toLifetime), refusedLifetime)); err != nil {
				t.Errorf("%s: %s: %v", when, ga.Name, err)
			}
			if err := errors.Join(
				change(ga, duration(time.Hour)),
				change(ga, func(ga *v1alpha1.GPUReservation) { ga.Annotations = map[string]string{"example.com/note": "x"} }),
				change(ga, func(ga *v1alpha1.GPUReservation) { ga.Finalizers = []string{"example.com/keep"} }),
				admin.Status().Patch(ctx, ga.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"status":{"message":"x"}}`)), client.DryRunAll),
				admin.Delete(ctx, ga.DeepCopy(), client.DryRunAll),
			); err != nil {
				t.Errorf("%s: %s: shorter, a note, a finalizer, the status, the delete: %v", when, ga.Name, err)
			}
		}
		withdrawn := func(ga *v1alpha1.GPUReservation) { ga.Spec.Kind = v1alpha1.KindTimed }
		if err := change(lifetime, withdrawn); err != nil {
			t.Errorf("%s: a Lifetime request withdrawn: %v", when, err)
		}
		users(when)
	}
	closed("being deleted")
	letGo(t, pool)
	closed("gone")
	// Its claim can still be deleted by the controller, and its reservations.
	claim := claimFor(ns, "old", claimRequests(false, pool))
	claim.Labels = map[string]string{controller.LabelPartOf: controller.PartOfValue}
	u := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "gpu-claim-write-protection"}}
	if err := admin.Delete(ctx, u); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a claim from before", func() error { return admin.Create(ctx, claim) })
	if err := theController.Delete(ctx, claim); err != nil {
		t.Errorf("the controller deletes a claim of a pool that is gone: %v", err)
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	text, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// TestPoolNamesFull: with both lists full of the longest names the API server
// still judges the largest claim, template, pod and reservation, and admits
// them by its cost limits.
func TestPoolNamesFull(t *testing.T) {
	judgeRig(t)
	const ns = "pool-names-full"
	teamNamespace(t, ns)
	long := func(i int) string {
		return strings.Repeat(strings.Repeat("a", 62)+".", 3) + strings.Repeat("a", 60) + fmt.Sprintf("%04d", i)
	}
	installNamePolicies(t, long(255))
	type entry struct {
		Name string `json:"name"`
		UID  string `json:"uid"`
	}
	var used []entry
	for i := range 256 {
		used = append(used, entry{long(i), fmt.Sprintf("uid-%d", i)})
	}
	text := asJSON(t, asJSON(t, used)) // the annotation is a string of JSON
	policy, binding := judgeObjects()
	for _, obj := range []client.Object{policy, binding} {
		if err := annotateAs(admin, obj, operator.AnnotationUsedPoolNames, text); err != nil {
			t.Fatal(err)
		}
	}
	judge(t)
	for name := range nameLists {
		if got := strings.Count(nameList(t, name), `"`) / 2; got != 256 {
			t.Fatalf("%s has %d names", name, got)
		}
	}
	somebody, theController := asMaster(t, "somebody"), asMaster(t, controllerUser())
	eventually(t, "the names are enforced", func() error {
		return errors.Join(
			refusedWith(somebody.Create(ctx, claimFor(ns, "x", claimRequests(false, long(255))), client.DryRunAll), refusedToUsers),
			refusedWith(theController.Create(ctx, controllerClaim(ns, long(255), true), client.DryRunAll), refusedClaim),
			refusedWith(somebody.Create(ctx, reservationIn(ns, "x", long(255)), client.DryRunAll), refusedNew))
	})
	var requests []resourcev1.DeviceRequest
	for i := range 32 {
		var list []resourcev1.DeviceSubRequest
		for j := range 8 {
			list = append(list, resourcev1.DeviceSubRequest{Name: fmt.Sprintf("s%d", j), DeviceClassName: long(256)})
		}
		requests = append(requests, resourcev1.DeviceRequest{Name: fmt.Sprintf("r%d", i), FirstAvailable: list})
	}
	pod := podAsking(ns, "x", "example.com/device")
	for i := range 99 {
		c := *pod.Spec.Containers[0].DeepCopy()
		c.Name = fmt.Sprintf("c%d", i)
		pod.Spec.Containers = append(pod.Spec.Containers, c)
	}
	for what, obj := range map[string]client.Object{
		"claim": claimFor(ns, "x", requests), "template": templateFor(ns, "x", requests), "pod": pod, "reservation": reservationIn(ns, "x", long(256)),
	} {
		if err := somebody.Create(ctx, obj, client.DryRunAll); err != nil {
			t.Errorf("the largest %s: %v", what, err)
		}
	}
	if err := theController.Create(ctx, claimFor(ns, "x", requests), client.DryRunAll); err != nil && strings.Contains(err.Error(), "cost") {
		t.Errorf("the largest claim of the controller: %v", err)
	}
}

// createWithMore makes each policy with one more variable, as an older
// operator would.
type createWithMore struct{ operator.Kube }

func (k createWithMore) Create(ctx context.Context, obj client.Object) error {
	if u, ok := obj.(*unstructured.Unstructured); ok && nameLists[u.GetName()] != "" {
		variables, _, _ := unstructured.NestedSlice(u.Object, "spec", "variables")
		variables = append(variables, map[string]any{"name": "dropped", "expression": "true"})
		if err := unstructured.SetNestedSlice(u.Object, variables, "spec", "variables"); err != nil {
			return err
		}
	}
	return k.Kube.Create(ctx, obj)
}

// testPoolNamesStay: the install pass keeps the names in the policies: after a
// change of the settings, when a policy was deleted, and when the lists were
// erased; and what create left does not outlive the next apply.
func testPoolNamesStay(t *testing.T) {
	const gone = "gone.example.com"
	settleJudge(t)
	policy, binding := judgeObjects()
	list := fmt.Sprintf(`[{"name":%q,"uid":"uid-1"},{"name":%q,"uid":"uid-2"}]`, gone, poolA)
	for _, obj := range []client.Object{policy, binding} {
		if err := annotateAs(admin, obj, operator.AnnotationUsedPoolNames, asJSON(t, list)); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when string) {
		t.Helper()
		for name, variable := range nameLists {
			names := celList(gone) // poolA is a hand-made pool
			if variable == "managedNames" {
				names = celList(gone, poolA)
			}
			if got := nameList(t, name); got != names {
				t.Errorf("%s: %s: %s is %s, want %s", when, name, variable, got, names)
			}
		}
	}
	reconcile(t)
	want("the install pass")

	for _, name := range slices.Sorted(maps.Keys(nameLists)) {
		if err := admin.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	judge(t)
	for name := range nameLists {
		if exists(t, &admissionregistrationv1.ValidatingAdmissionPolicy{}, client.ObjectKey{Name: name}) {
			t.Errorf("the look made the policy %s", name)
		}
	}
	more := *rec
	more.Kube = createWithMore{rec.Kube}
	if _, err := more.Reconcile(ctx, ctrl.Request{NamespacedName: crKey}); err != nil {
		t.Fatal(err)
	}
	want("made again")
	for name := range nameLists {
		var live admissionregistrationv1.ValidatingAdmissionPolicy
		if !exists(t, &live, client.ObjectKey{Name: name}) {
			t.Fatalf("no policy %s", name)
		}
		if slices.ContainsFunc(live.Spec.Variables, func(v admissionregistrationv1.Variable) bool { return v.Name == "dropped" }) {
			t.Errorf("%s keeps a variable that only its creation had", name)
		}
	}

	// An older operator knows neither the lists nor what they are for.
	for name, variable := range nameLists {
		eventually(t, "the lists are erased", func() error { // the status is written meanwhile
			var live admissionregistrationv1.ValidatingAdmissionPolicy
			if err := admin.Get(ctx, client.ObjectKey{Name: name}, &live); err != nil {
				return err
			}
			for i := range live.Spec.Variables {
				if live.Spec.Variables[i].Name == variable {
					live.Spec.Variables[i].Expression = "[]"
				}
			}
			return admin.Update(ctx, &live)
		})
	}
	judge(t)
	want("the look after an older operator")
	reconcile(t)
	want("the next install pass")
}

// testUsedNameRefused: a new pool with the name of a managed pool refuses the
// whole spec, and the install goes on with the last one. The names are those
// of testPoolNamesStay; poolA is on the list too and stays in force.
func testUsedNameRefused(t *testing.T) {
	before := getCR(t)
	if before.Status.AppliedSpec == nil {
		t.Fatal("no spec was applied")
	}
	last := before.Status.AppliedSpec.Pools
	setPools := func(pools []string) {
		t.Helper()
		review(t, func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Pools = pools })
	}
	setPools(append(slices.Clone(last), "gone.example.com"))
	if err := admin.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "controller-restrictions-pods"}}); err != nil {
		t.Fatal(err)
	}
	reconcile(t)
	c := condition(t, operator.ConditionSpecValid)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != operator.ReasonInvalidSpec || !strings.Contains(c.Message, "gone.example.com belonged to a managed pool") {
		t.Fatalf("SpecValid %+v", c)
	}
	if applied := getCR(t).Status.AppliedSpec; applied == nil || !slices.Equal(applied.Pools, last) {
		t.Errorf("applied %+v, want the pools %q", applied, last)
	}
	if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, client.ObjectKey{Name: "controller-restrictions-pods"}) {
		t.Error("nothing is repaired while the spec is refused")
	}
	setPools(last)
	reconcile(t)
	if c := condition(t, operator.ConditionSpecValid); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("SpecValid %+v after the name was taken out", c)
	}
}
