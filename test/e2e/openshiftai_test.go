//go:build e2e && !dynamic

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
	"github.com/fwissem/opengpuaas/internal/openshiftai"
	"github.com/fwissem/opengpuaas/internal/operator"
)

var vendorCRDs = []string{"notebooks.kubeflow.org", "inferenceservices.serving.kserve.io", "llminferenceservices.serving.kserve.io", "hardwareprofiles.infrastructure.opendatahub.io"}

// controllerRight names the ClusterRole, and its binding, of the controller
// on the hardware profiles.
const controllerRight = "opengpuaas-controller-openshift-ai"

func crdObject(name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("apiextensions.k8s.io/v1")
	u.SetKind("CustomResourceDefinition")
	u.SetName(name)
	return u
}

// openShiftAIOption is the option as the operator renders it for this
// cluster: its namespace, its team label and the image it runs.
func openShiftAIOption(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	var dep appsv1.Deployment
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: policyNamespace, Name: controllerDeployment}, &dep); err != nil {
		t.Fatalf("read the controller Deployment: %v", err)
	}
	pod := dep.Spec.Template.Spec
	spec := v1alpha1.OpenGPUaaSSpec{Namespace: policyNamespace, TeamLabel: teamKey(t), Pools: []string{firstPool()}}
	spec.OpenShiftAI.Enabled = true
	spec.Images.Application = pod.Containers[0].Image
	for _, c := range pod.Containers {
		for _, a := range c.Args {
			if keys, ok := strings.CutPrefix(a, "--allocation-pod-tolerations="); ok && keys != "" {
				spec.AllocationPod.TolerationKeys = strings.Split(keys, ",")
			}
		}
	}
	spec.NodePlacement = v1alpha1.OpenGPUaaSNodePlacement{NodeSelector: pod.NodeSelector, Tolerations: pod.Tolerations}
	r, err := operator.Render(operator.FromSpec(spec, operator.Images{}))
	if err != nil {
		t.Fatal(err)
	}
	objs := r[operator.PartOpenShiftAI]
	for _, u := range objs {
		labels := u.GetLabels()
		// Not the operator's: it would remove them, the option being off.
		delete(labels, operator.ManagedByLabel)
		labels[fixtureLabel] = "true"
		u.SetLabels(labels)
		if u.GetKind() == "Deployment" && len(pod.ImagePullSecrets) > 0 {
			var secrets []any
			for _, s := range pod.ImagePullSecrets {
				secrets = append(secrets, map[string]any{"name": s.Name})
			}
			if err := unstructured.SetNestedSlice(u.Object, secrets, "spec", "template", "spec", "imagePullSecrets"); err != nil {
				t.Fatal(err)
			}
		}
	}
	return objs
}

// liveFixture reads the live object of u: whether it exists, and fails the
// test when it exists without the fixture's label, before anything is made. On a
// real card it fails the test also with the label: another run may be using it.
func liveFixture(t *testing.T, u *unstructured.Unstructured) bool {
	t.Helper()
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(u.GroupVersionKind())
	err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(u), live)
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return false
	case err != nil:
		t.Fatalf("read %s %s: %v", u.GetKind(), u.GetName(), err)
	case card.real || live.GetLabels()[fixtureLabel] != "true":
		t.Fatalf("this cluster has its own %s %s: the scenario brings stand-ins of OpenShift AI's kinds and its own copy of the option, and does not run where the real ones are (nothing was changed)",
			u.GetKind(), u.GetName())
	}
	return true
}

// removeFixtures deletes objs that carry the fixture's label (on a real card the
// run's mark), in the order given, and waits until they are gone. It never fails the
// run early: it is the clean-up.
func removeFixtures(t *testing.T, objs []*unstructured.Unstructured) {
	t.Helper()
	ours := made
	if !card.real {
		ours = func(live metav1.Object) bool { return live.GetLabels()[fixtureLabel] == "true" }
	}
	for _, u := range objs {
		if err := deleteIf(k8sClient, u, ours, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil {
			t.Errorf("COULD NOT DELETE the fixture: %v", err)
		}
	}
	if err := waitUntil(2*time.Minute, "the scenario's cluster-wide objects gone", func(ctx context.Context) (bool, string) {
		var left []string
		for _, u := range objs {
			live := &unstructured.Unstructured{}
			live.SetGroupVersionKind(u.GroupVersionKind())
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(u), live); !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
				left = append(left, u.GetKind()+"/"+u.GetName())
			}
		}
		return len(left) == 0, fmt.Sprint(left)
	}); err != nil {
		t.Error(err)
	}
}

// removalOrder puts the webhook configuration first, then the bindings of the
// rights, those of the policies, then the rest, as the operator and the
// scripts remove the option.
func removalOrder(objs []*unstructured.Unstructured) []*unstructured.Unstructured {
	rank := func(u *unstructured.Unstructured) int {
		switch u.GetKind() {
		case "MutatingWebhookConfiguration":
			return 0
		case "ClusterRoleBinding":
			return 1
		case "ValidatingAdmissionPolicyBinding":
			return 2
		}
		return 3
	}
	out := slices.Clone(objs)
	slices.SortStableFunc(out, func(a, b *unstructured.Unstructured) int { return rank(a) - rank(b) })
	return out
}

// workbench is a Notebook as OpenShift AI's dashboard makes one, around the
// container of consumerPod.
func workbench(t *testing.T, ns, name, profile, profileNamespace string) *unstructured.Unstructured {
	t.Helper()
	pod := consumerPod(ns, name, "")
	pod.Spec.ResourceClaims = nil
	pod.Spec.Containers[0].Name = name
	pod.Spec.Containers[0].Resources.Claims = nil
	spec, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&pod.Spec)
	if err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubeflow.org/v1", "kind": "Notebook",
		"spec": map[string]any{"template": map[string]any{"spec": spec}},
	}}
	u.SetNamespace(ns)
	u.SetName(name)
	annotations := map[string]string{}
	if profile != "" {
		annotations[openshiftai.ProfileNameAnnotation] = profile
	}
	if profileNamespace != "" {
		annotations[openshiftai.ProfileNamespaceAnnotation] = profileNamespace
	}
	u.SetAnnotations(annotations)
	return u
}

// claimOf returns the claim a workbench's container uses, "" for none.
func claimOf(t *testing.T, wb *unstructured.Unstructured) string {
	t.Helper()
	raw, _, _ := unstructured.NestedMap(wb.Object, "spec", "template", "spec")
	var spec corev1.PodSpec
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &spec); err != nil {
		t.Fatal(err)
	}
	for _, c := range spec.ResourceClaims {
		if c.ResourceClaimName != nil && slices.ContainsFunc(spec.Containers[0].Resources.Claims, func(u corev1.ResourceClaim) bool { return u.Name == c.Name }) {
			return *c.ResourceClaimName
		}
	}
	return ""
}

// patchPool merge-patches the GPUPool of the scenario, without setPoolSpec's
// restore.
func patchPool(pool, body string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return k8sClient.Patch(ctx, &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool}}, client.RawPatch(types.MergePatchType, []byte(body)))
}

// closePoolOfInterruptedRun turns off what an interrupted run left on: the
// pool open to OpenShift AI and the switch of the profiles. The label on the
// pool, set before both and taken off after both, says that it was the
// scenario. A pool that somebody else opened is not touched, and on a real card
// neither is one that an interrupted run opened.
func closePoolOfInterruptedRun(t *testing.T, pool string) {
	t.Helper()
	var gp v1alpha1.GPUPool
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: pool}, &gp); err != nil {
		t.Fatalf("read the pool %s: %v", pool, err)
	}
	if card.real && gp.Labels[fixtureLabel] != "" {
		t.Fatalf("an interrupted run left the label %s on the pool %s: close it first (nothing was changed)", fixtureLabel, pool)
	}
	if gp.Labels[fixtureLabel] != "true" {
		if gp.Spec.OpenShiftAI {
			t.Fatalf("the pool %s is open to OpenShift AI already, and not by this scenario: close it first (nothing was changed)", pool)
		}
		return
	}
	t.Log("an interrupted run left the pool open: closing it first")
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: policyNamespace, Name: policyParams}}
	if err := k8sClient.Patch(opContext(t), cm, client.RawPatch(types.MergePatchType, []byte(`{"data":{"`+hwprofile.ParamProfiles+`":"false"}}`))); err != nil {
		t.Fatalf("switch the profiles off: %v", err)
	}
	if err := patchPool(pool, `{"metadata":{"labels":{"`+fixtureLabel+`":null}},"spec":{"openshiftAI":null}}`); err != nil {
		t.Fatalf("close the pool %s: %v", pool, err)
	}
}

// TestOpenShiftAIOption runs the OpenShift AI option (decision 101) on a
// cluster without OpenShift AI, against stand-ins of its kinds: what only a
// real cluster shows, the API server's type check of the policies, the
// helper's image under its security context, the service CA's certificate,
// the network rule between the API server and the helper, and a pod made from
// a completed workbench that gets the GPU.
//
//   - the hardware profile of each marked reservation appears by itself, is
//     disabled when the mark goes and enabled when it is back;
//   - a pool takes no mark until it is opened; taken out, its profiles are
//     disabled, new work is refused and the running pod keeps its GPU;
//   - two teams: each workload that names its own reservation's profile gets
//     its claim; one that names the other team's is refused, in either form;
//   - the helper at zero replicas: a new workbench of a reservation is
//     refused, one that runs can still be stopped, and one without a
//     reservation is never held back;
//   - the option removed: nothing of it is left, nothing is refused any more,
//     and the running pod kept its GPU all along.
//
// It refuses to run on a cluster with the real OpenShift AI, or with the
// option installed (liveFixture). A run interrupted at any point leaves
// objects with fixtureLabel, which the next run deletes first, and, under the
// same label on the pool, the pool open and the profiles switched on, which it
// turns off first (closePoolOfInterruptedRun). The user namespaces are those of newTestNamespace. Five to eight minutes, the
// first scrape of the metrics included.
func TestOpenShiftAIOption(t *testing.T) {
	requireChange(t, hwprofile.ParamProfiles)
	requireAssignmentAPI(t)
	option := removalOrder(openShiftAIOption(t))
	var crds []*unstructured.Unstructured
	for _, name := range vendorCRDs {
		crds = append(crds, crdObject(name))
	}
	// See the type check below.
	var probes []*unstructured.Unstructured
	for _, u := range option {
		if u.GetKind() == "ValidatingAdmissionPolicy" {
			p := u.DeepCopy()
			p.SetName(u.GetName() + "-probe")
			unstructured.RemoveNestedField(p.Object, "spec", "variables")
			unstructured.RemoveNestedField(p.Object, "spec", "matchConditions")
			probes = append(probes, p)
		}
	}
	leftover := false
	for _, u := range slices.Concat(crds, option, probes, []*unstructured.Unstructured{crdObject("datascienceclusters.datasciencecluster.opendatahub.io")}) {
		leftover = liveFixture(t, u) || leftover
	}
	closePoolOfInterruptedRun(t, firstPool())
	all := slices.Concat(option, probes, crds) // the kinds go last, with every object of theirs
	if leftover {
		t.Log("an interrupted run left its objects: deleting them first")
		removeFixtures(t, all)
	}
	t.Cleanup(func() { removeFixtures(t, all) })

	kube := operator.NewKube(k8sClient, k8sClient)
	apply := func(u *unstructured.Unstructured) {
		t.Helper()
		if card.real {
			// Made, never taken over; removeFixtures is registered already. u gets the
			// uid: what is sent again is for this object only.
			obj := u.DeepCopy()
			if err := createOwned(opContext(t), k8sClient, func(func() error) {}, obj); err != nil {
				t.Fatal(err)
			}
			u.SetUID(obj.GetUID())
			u.SetLabels(obj.GetLabels())
			return
		}
		if err := kube.Apply(opContext(t), u); err != nil {
			t.Fatalf("apply %s %s: %v", u.GetKind(), u.GetName(), err)
		}
	}
	files, err := filepath.Glob(filepath.Join("..", "..", "internal", "openshiftai", "testdata", "crd", "*.yaml"))
	if err != nil || len(files) != len(vendorCRDs) {
		t.Fatalf("the stand-ins: %v, %v", files, err)
	}
	for _, f := range files {
		data, err := os.ReadFile(f) //nolint:gosec // G304: a file of this repository
		if err != nil {
			t.Fatal(err)
		}
		u := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(data, &u.Object); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(vendorCRDs, u.GetName()) || u.GetLabels()[fixtureLabel] != "true" {
			t.Fatalf("%s: %s is not one of the stand-ins, or lacks the label %s", f, u.GetName(), fixtureLabel)
		}
		apply(u)
	}
	for _, name := range vendorCRDs {
		poll(t, time.Minute, "the stand-in "+name+" served", func(ctx context.Context) (bool, string) {
			live := crdObject(name)
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(live), live); err != nil {
				return false, err.Error()
			}
			conds, _, _ := unstructured.NestedSlice(live.Object, "status", "conditions")
			return slices.ContainsFunc(conds, func(c any) bool {
				m := c.(map[string]any)
				return m["type"] == "Established" && m["status"] == "True"
			}), fmt.Sprint(conds)
		})
	}

	// The policies first, unbound, until the API server has type-checked
	// them, as the operator does; then the rest, the webhook last.
	step := func(kinds ...string) {
		t.Helper()
		for _, u := range option {
			if slices.Contains(kinds, u.GetKind()) && u.GetName() != controllerRight {
				apply(u)
			}
		}
	}
	// The API server skips a kind whose schema it cannot read yet, without a
	// word: a policy with a field no kind has, one for each kind, must first
	// get its warning. It is judged again only when it changes.
	for i, u := range probes {
		n := 0
		poll(t, 2*time.Minute, "the type check reads the schema behind "+u.GetName(), func(ctx context.Context) (bool, string) {
			live := &unstructured.Unstructured{}
			live.SetGroupVersionKind(u.GroupVersionKind())
			if n > 0 {
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(u), live); err != nil {
					return false, err.Error()
				}
				if card.real && !made(live) {
					t.Fatalf("the policy %s is not the one the scenario made", u.GetName())
				}
				if done, warnings := operator.TypeCheckResult(live); !done || len(warnings) > 0 {
					return done, fmt.Sprintf("checked %v, warnings %v", done, warnings)
				}
			}
			n++
			if err := unstructured.SetNestedSlice(probes[i].Object, []any{map[string]any{"expression": fmt.Sprintf(`object.noSuchField == "%d"`, n)}}, "spec", "validations"); err != nil {
				return false, err.Error()
			}
			if card.real && n == 1 {
				apply(probes[i])
				return false, "no warning; made"
			}
			return false, fmt.Sprintf("no warning; sent again (%d): %v", n, kube.Apply(ctx, probes[i]))
		})
	}
	removeFixtures(t, probes)
	step("ValidatingAdmissionPolicy")
	poll(t, 2*time.Minute, "the policies type-checked without a warning", func(ctx context.Context) (bool, string) {
		for _, u := range option {
			if u.GetKind() != "ValidatingAdmissionPolicy" {
				continue
			}
			live := &unstructured.Unstructured{}
			live.SetGroupVersionKind(u.GroupVersionKind())
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(u), live); err != nil {
				return false, err.Error()
			}
			done, warnings := operator.TypeCheckResult(live)
			if !done || len(warnings) > 0 {
				return false, fmt.Sprintf("%s: checked %v, warnings %v", u.GetName(), done, warnings)
			}
		}
		return true, ""
	})
	step("ServiceAccount", "ClusterRole", "ClusterRoleBinding", "Service", "NetworkPolicy", "ServiceMonitor", "Deployment")
	helper := client.ObjectKey{Namespace: policyNamespace, Name: operator.OpenShiftAIName}
	ready := func(replicas int32) {
		t.Helper()
		poll(t, 3*time.Minute, fmt.Sprintf("the helper at %d replicas", replicas), func(ctx context.Context) (bool, string) {
			var d appsv1.Deployment
			if err := k8sClient.Get(ctx, helper, &d); err != nil {
				return false, err.Error()
			}
			return *d.Spec.Replicas == replicas && operator.DeploymentRolledOut(&d), fmt.Sprintf("%+v", d.Status)
		})
	}
	ready(2)
	step("ValidatingAdmissionPolicyBinding", "MutatingWebhookConfiguration")
	poll(t, time.Minute, "the service CA's certificate in the webhook configuration", func(ctx context.Context) (bool, string) {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(option[0].GroupVersionKind())
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(option[0]), live); err != nil {
			return false, err.Error()
		}
		hooks, _, _ := unstructured.NestedSlice(live.Object, "webhooks")
		ca, _, _ := unstructured.NestedString(hooks[0].(map[string]any), "clientConfig", "caBundle")
		return ca != "", "no caBundle"
	})

	// Two teams, each with a reservation marked for OpenShift AI.
	// The claim, and so the profile, is named after the reservation alone: two
	// teams with the same reservation name would have the same profile name.
	// No pool is open to OpenShift AI by itself: the mark is refused until an
	// administrator opens it. The API server learns of a pool a moment later.
	const notOpen = "is not open to OpenShift AI: ask your administrator, or leave spec.openshiftAI out"
	markable := func(ga *v1alpha1.GPUReservation, want bool) {
		t.Helper()
		poll(t, time.Minute, fmt.Sprintf("a mark in pool %s admitted: %v (dry run)", ga.Spec.Pool, want), func(ctx context.Context) (bool, string) {
			err := k8sClient.Create(ctx, ga.DeepCopy(), client.DryRunAll)
			return want && err == nil || !want && err != nil && strings.Contains(err.Error(), "pool "+ga.Spec.Pool+" "+notOpen), fmt.Sprint(err)
		})
	}
	opened := false
	reserve := func(team string) (ns, profile string) {
		t.Helper()
		ns = newTestNamespace(t, "ai-"+team)
		joinTeam(t, ns)
		ga := newAssignment(ns, "gpu-of-"+team)
		ga.Spec.OpenShiftAI = true
		if !opened {
			markable(ga, false)
			pool := ga.Spec.Pool
			// Taken off after what setPoolSpec and setParam below change is back.
			change(t, &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool}},
				map[string]any{"metadata": map[string]any{"labels": map[string]any{fixtureLabel: "true"}}})
			setPoolSpec(t, ga.Spec.Pool, map[string]any{"openshiftAI": true})
			opened = true
		}
		markable(ga, true)
		createAssignment(t, ga)
		got := waitForAssignment(t, ga, 3*time.Minute, "reserved", func(g *v1alpha1.GPUReservation) bool {
			return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ClaimName != ""
		})
		return ns, got.Status.ClaimName
	}
	red, redProfile := reserve("red")
	blue, blueProfile := reserve("blue")
	if redProfile == blueProfile {
		t.Fatalf("both teams have the profile %s: the scenario would prove nothing", redProfile)
	}

	// The profiles by themselves (decision 102): the controller's right, then
	// the switch, as an install does it last.
	offered := func(ns, profile string) (is, there bool, seen string) {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(hwprofile.GroupVersionKind)
		err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: ns, Name: profile}, u)
		return err == nil && u.GetAnnotations()[hwprofile.DisabledAnnotation] == "false", err == nil, fmt.Sprintf("%v, annotations %v", err, u.GetAnnotations())
	}
	mark := func(on bool) {
		t.Helper()
		ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: blue, Name: "gpu-of-blue"}}
		if err := k8sClient.Patch(opContext(t), ga, client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"spec":{"openshiftAI":%v}}`, on))); err != nil {
			t.Fatalf("mark the reservation %v: %v", on, err)
		}
	}
	if _, there, seen := offered(red, redProfile); there {
		t.Fatalf("a profile before the controller has its right: %s", seen)
	}
	for _, kind := range []string{"ClusterRole", "ClusterRoleBinding"} {
		for _, u := range option {
			if u.GetKind() == kind && u.GetName() == controllerRight {
				apply(u)
			}
		}
	}
	setParam(t, hwprofile.ParamProfiles, "true")
	for ns, profile := range map[string]string{red: redProfile, blue: blueProfile} {
		poll(t, 2*time.Minute, "the profile of "+ns+" by itself", func(context.Context) (bool, string) {
			is, _, seen := offered(ns, profile)
			return is, seen
		})
	}
	mark(false)
	poll(t, time.Minute, "the profile disabled, and still there, once the reservation is no longer marked", func(context.Context) (bool, string) {
		is, there, seen := offered(blue, blueProfile)
		return !is && there, seen
	})
	mark(true)
	poll(t, time.Minute, "the profile enabled again", func(context.Context) (bool, string) {
		is, _, seen := offered(blue, blueProfile)
		return is, seen
	})

	create := func(u *unstructured.Unstructured) error {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return k8sClient.Create(ctx, u)
	}
	// The API server learns of a webhook and of a binding a moment later.
	poll(t, time.Minute, "a workbench completed by the helper (dry run)", func(ctx context.Context) (bool, string) {
		probe := workbench(t, red, "probe", redProfile, "")
		err := k8sClient.Create(ctx, probe, client.DryRunAll)
		if err != nil {
			return false, err.Error()
		}
		got := claimOf(t, probe)
		return got == redProfile, "claim " + got
	})
	wb := workbench(t, red, "wb", redProfile, red)
	if err := create(wb); err != nil {
		t.Fatalf("a workbench of the team's own reservation: %v", err)
	}
	if got := claimOf(t, wb); got != redProfile {
		t.Fatalf("the workbench uses the claim %q, want %s", got, redProfile)
	}
	server := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "serving.kserve.io/v1beta1", "kind": "InferenceService",
		"spec": map[string]any{"predictor": map[string]any{"model": map[string]any{"modelFormat": map[string]any{"name": "vllm"}}}},
	}}
	server.SetNamespace(blue)
	server.SetName("model")
	server.SetAnnotations(map[string]string{openshiftai.ProfileNameAnnotation: blueProfile})
	if err := create(server); err != nil {
		t.Fatalf("a model server of the team's own reservation: %v", err)
	}
	if raw, _ := json.Marshal(server.Object["spec"]); !strings.Contains(string(raw), `"resourceClaimName":"`+blueProfile+`"`) {
		t.Errorf("the model server has no claim: %s", raw)
	}

	// The other team's reservation, named as one's own and as theirs.
	refused := func(what string, u *unstructured.Unstructured, words string) {
		t.Helper()
		err := create(u)
		if !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v, want a refusal", what, err)
			return
		}
		if !strings.Contains(err.Error(), words) {
			t.Errorf("%s: refused with %v, want %q", what, err, words)
		}
		if strings.Contains(err.Error(), blue) {
			t.Errorf("%s: the refusal names the other team's namespace: %v", what, err)
		}
	}
	refused("the other team's profile name in one's own namespace", workbench(t, red, "theirs-as-ours", blueProfile, ""), "has no GPU reservation in this project")
	refused("the other team's profile", workbench(t, red, "theirs", blueProfile, blue), "belongs to another project")
	if err := create(workbench(t, red, "plain", "", "")); err != nil {
		t.Errorf("a workbench without a profile: %v", err)
	}

	// OpenShift AI's controller makes the pod from the workbench; here the
	// test does, and it gets the GPU.
	raw, _, _ := unstructured.NestedMap(wb.Object, "spec", "template", "spec")
	pod := consumerPod(red, "wb-0", redProfile)
	pod.Spec = corev1.PodSpec{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &pod.Spec); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Create(opContext(t), pod); err != nil {
		t.Fatalf("create the workbench's pod: %v", err)
	}
	poll(t, 3*time.Minute, "the workbench's pod Running", func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
			return false, err.Error()
		}
		return pod.Status.Phase == corev1.PodRunning, podSeen(pod)
	})
	var ofRed v1alpha1.GPUReservation
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: red, Name: "gpu-of-red"}, &ofRed); err != nil {
		t.Fatal(err)
	}
	cs, gpu := clientset(t), deviceMark(t, &ofRed)
	poll(t, time.Minute, "the workbench's log shows the GPU of its reservation", func(ctx context.Context) (bool, string) {
		out, err := podLog(ctx, cs, red, pod.Name, false)
		return err == nil && showsDevice(out, gpu), fmt.Sprintf("want %s: %v %s", gpu, err, out)
	})

	// A subtest: it skips where the platform monitoring is out of reach.
	t.Run("the helper's metrics are scraped", func(t *testing.T) {
		query := fmt.Sprintf(`up{namespace=%q,job=%q}`, policyNamespace, operator.OpenShiftAIName)
		ask := thanosQuery(t, query)
		poll(t, metricsWait, query+" = 1 for both replicas", func(context.Context) (bool, string) {
			r, err := ask()
			if err != nil {
				return false, err.Error()
			}
			up := 0
			for _, s := range r.Data.Result {
				if len(s.Value) == 2 && s.Value[1] == "1" {
					up++
				}
			}
			return up == 2, fmt.Sprintf("%d of %d targets up", up, len(r.Data.Result))
		})
	})

	// The pool taken out while the workbench runs: OpenShift AI no longer
	// offers its reservations, new work with them is refused, and the running
	// pod keeps its GPU. Opened again, everything is back.
	setPoolSpec(t, firstPool(), map[string]any{"openshiftAI": false})
	for ns, name := range map[string]string{red: "gpu-of-red", blue: "gpu-of-blue"} {
		poll(t, time.Minute, "no profile of "+ns+" offered in a pool taken out", func(ctx context.Context) (bool, string) {
			var ga v1alpha1.GPUReservation
			err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &ga)
			c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionOpenShiftAIReady)
			is, there, seen := offered(ns, ga.Status.ClaimName)
			return err == nil && ga.Status.Phase == v1alpha1.PhaseReserved && c != nil && c.Reason == v1alpha1.ReasonProfilePoolNotOpen && !is && there,
				fmt.Sprintf("%v, phase %s, condition %+v, %s", err, ga.Status.Phase, c, seen)
		})
	}
	refused("a new workbench in a pool taken out", workbench(t, red, "taken-out", redProfile, ""), "does not offer this GPU reservation now")
	if err := k8sClient.Patch(opContext(t), wb, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"example.com/edited":"yes"}}}`))); err != nil {
		t.Errorf("the running workbench cannot be edited in a pool taken out: %v", err)
	}
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(pod), pod); err != nil || pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
		t.Errorf("the running pod did not keep its GPU when the pool was taken out: %v, %s", err, podSeen(pod))
	}
	setPoolSpec(t, firstPool(), map[string]any{"openshiftAI": true})
	for ns, profile := range map[string]string{red: redProfile, blue: blueProfile} {
		poll(t, time.Minute, "the profile of "+ns+" offered in the pool opened again", func(context.Context) (bool, string) {
			is, _, seen := offered(ns, profile)
			return is, seen
		})
	}

	// The helper gone.
	scale := func(n int) {
		t.Helper()
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: helper.Namespace, Name: helper.Name}}
		if card.real {
			if live, name, err := metaOf(opContext(t), k8sClient, d); err != nil || live == nil || !made(live) {
				t.Fatalf("%s is not the one the scenario made: %v", name, err)
			}
		}
		if err := k8sClient.Patch(opContext(t), d, client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"spec":{"replicas":%d}}`, n))); err != nil {
			t.Fatalf("scale the helper to %d: %v", n, err)
		}
	}
	scale(0)
	poll(t, 2*time.Minute, "no helper pod left", func(ctx context.Context) (bool, string) {
		var pods corev1.PodList
		err := k8sClient.List(ctx, &pods, client.InNamespace(policyNamespace), client.MatchingLabels{"app.kubernetes.io/component": "openshift-ai"})
		return err == nil && len(pods.Items) == 0, fmt.Sprintf("%v, %d pods", err, len(pods.Items))
	})
	refused("a new workbench without the helper", workbench(t, red, "late", redProfile, ""), "could not be attached")
	if err := create(workbench(t, red, "plain-late", "", "")); err != nil {
		t.Errorf("a workbench without a profile, without the helper: %v", err)
	}
	if err := k8sClient.Patch(opContext(t), wb, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"kubeflow-resource-stopped":"now"}}}`))); err != nil {
		t.Errorf("a running workbench cannot be stopped without the helper: %v", err)
	}
	scale(2)
	ready(2)

	// The option off: the profiles first.
	setParam(t, hwprofile.ParamProfiles, "false")
	for ns, name := range map[string]string{red: "gpu-of-red", blue: "gpu-of-blue"} {
		poll(t, 2*time.Minute, "no profile of "+ns+" offered", func(ctx context.Context) (bool, string) {
			var ga v1alpha1.GPUReservation
			err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &ga)
			is, there, seen := offered(ns, ga.Status.ClaimName)
			return err == nil && ga.Status.OpenShiftAIProfile == "" && !is && there, fmt.Sprintf("%v, status %q, %s", err, ga.Status.OpenShiftAIProfile, seen)
		})
	}
	removeFixtures(t, option)
	poll(t, time.Minute, "a workbench of a reservation left alone once the option is off (dry run)", func(ctx context.Context) (bool, string) {
		probe := workbench(t, red, "probe", redProfile, "")
		err := k8sClient.Create(ctx, probe, client.DryRunAll)
		return err == nil && claimOf(t, probe) == "", fmt.Sprintf("%v, claim %q", err, claimOf(t, probe))
	})
	uid := pod.UID
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(pod), pod); err != nil || pod.UID != uid || pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
		t.Errorf("the running pod did not keep its GPU when the option went off: %v, %s", err, podSeen(pod))
	}
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(wb), wb); err != nil || claimOf(t, wb) != redProfile {
		t.Errorf("the workbench lost its claim when the option went off: %v", err)
	}
	if a := wb.GetAnnotations(); a["kubeflow-resource-stopped"] == "" {
		t.Errorf("the stop is not stored: %v", slices.Collect(maps.Keys(a)))
	}

	// Nothing of the option is left: no object of its kinds with its label, by
	// whatever name, no copy of a policy, no certificate of the helper, no
	// right of the controller. removeFixtures looked for them by name.
	for _, u := range option {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(u.GroupVersionKind().GroupVersion().WithKind(u.GetKind() + "List"))
		if err := k8sClient.List(opContext(t), list, client.MatchingLabels{"app.kubernetes.io/component": "openshift-ai"}); err != nil || len(list.Items) > 0 {
			t.Errorf("%s with the option's label: %d left, %v", u.GetKind(), len(list.Items), err)
		}
		if u.GetKind() == "ValidatingAdmissionPolicy" {
			c := &unstructured.Unstructured{}
			c.SetGroupVersionKind(u.GroupVersionKind())
			if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: u.GetName() + "-typecheck"}, c); !apierrors.IsNotFound(err) {
				t.Errorf("the copy of %s: %v, want none", u.GetName(), err)
			}
		}
	}
	poll(t, time.Minute, "the helper's certificate gone with its Service", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: operator.OpenShiftAIName + "-tls"}, &corev1.Secret{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	for _, verb := range []string{"create", "update"} {
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: controllerUser,
			ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: red, Verb: verb, Group: hwprofile.GroupVersionKind.Group, Resource: "hardwareprofiles"}}}
		if err := k8sClient.Create(opContext(t), sar); err != nil || sar.Status.Allowed {
			t.Errorf("the controller may still %s hardware profiles: %v, %+v", verb, err, sar.Status)
		}
	}
	// What the guide names as left: a mark says that the option is off, and the
	// disabled profile goes with its reservation.
	last := &v1alpha1.GPUReservation{}
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: blue, Name: "gpu-of-blue"}, last); err != nil {
		t.Fatal(err)
	}
	if c := meta.FindStatusCondition(last.Status.Conditions, v1alpha1.ConditionOpenShiftAIReady); c == nil || c.Reason != v1alpha1.ReasonOptionOff {
		t.Errorf("a marked reservation with the option off says %+v", c)
	}
	deleteAssignment(t, last)
	poll(t, 2*time.Minute, "the disabled profile gone with its reservation", func(context.Context) (bool, string) {
		_, there, seen := offered(blue, blueProfile)
		return !there, seen
	})
}
