package operator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
)

// optionObjects is how many objects the option has.
const optionObjects = 19

// optionOn is spec with the OpenShift AI option on.
func optionOn(spec v1alpha1.OpenGPUaaSSpec) v1alpha1.OpenGPUaaSSpec {
	spec.OpenShiftAI.Enabled = true
	return spec
}

func mustRender(t *testing.T, spec v1alpha1.OpenGPUaaSSpec) Rendered {
	t.Helper()
	r, err := Render(FromSpec(spec, Images{}))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestEmbeddedOpenShiftAIIsCurrent: as TestEmbeddedBaseIsCurrent, for the
// option's component.
func TestEmbeddedOpenShiftAIIsCurrent(t *testing.T) {
	tool := "kubectl"
	if _, err := exec.LookPath(tool); err != nil {
		tool = "oc"
	}
	out, err := exec.Command(tool, "kustomize", filepath.Join("..", "..", "deploy", "components", "openshift-ai")).Output()
	if err != nil {
		t.Fatalf("%s kustomize deploy/components/openshift-ai (neither kubectl nor oc on PATH?): %v", tool, err)
	}
	norm := func(b []byte) string { return strings.ReplaceAll(string(b), "\r\n", "\n") }
	if norm(out) != norm(openShiftAIYAML) {
		t.Fatal("internal/operator/manifests/openshift-ai.yaml is stale: run make operator-manifests")
	}
}

// TestRenderOpenShiftAIOff: the option adds its own part and changes
// nothing else; off, no object of it is rendered.
func TestRenderOpenShiftAIOff(t *testing.T) {
	for name, spec := range map[string]v1alpha1.OpenGPUaaSSpec{"base": baseSpec(), "custom": customSpec()} {
		off, on := mustRender(t, spec), mustRender(t, optionOn(spec))
		if n := len(off[PartOpenShiftAI]); n > 0 {
			t.Errorf("%s: %d objects of the option rendered while it is off", name, n)
		}
		if n := len(on[PartOpenShiftAI]); n != optionObjects {
			t.Errorf("%s: %d objects of the option, want %d", name, n, optionObjects)
		}
		delete(on, PartOpenShiftAI)
		delete(off, PartOpenShiftAI)
		if !reflect.DeepEqual(on, off) {
			t.Errorf("%s: the option changes objects outside its part", name)
		}
	}
}

// TestRenderOpenShiftAISettings: the namespace, the team label, the image,
// the node placement and the monitoring mode reach every object that
// carries them.
func TestRenderOpenShiftAISettings(t *testing.T) {
	spec := optionOn(customSpec())
	r := mustRender(t, spec)
	for _, u := range r[PartOpenShiftAI] {
		if !IsManaged(u.GetLabels()) {
			t.Errorf("%s %s lacks the operator's label", u.GetKind(), u.GetName())
		}
		if ns := u.GetNamespace(); (clusterScoped[u.GetKind()] && ns != "") || (!clusterScoped[u.GetKind()] && ns != "gpu-apps") {
			t.Errorf("%s %s has the namespace %q", u.GetKind(), u.GetName(), ns)
		}
	}
	team := func(what string, sel *metav1.LabelSelector) {
		t.Helper()
		if sel == nil || len(sel.MatchExpressions) != 2 || len(sel.MatchLabels) > 0 {
			t.Fatalf("%s: selector %+v", what, sel)
		}
		for _, e := range sel.MatchExpressions {
			if e.Key != "example.com/squad" {
				t.Errorf("%s selects by %s, want the team label of the spec", what, e.Key)
			}
		}
	}
	mwc := decode[admissionregistrationv1.MutatingWebhookConfiguration](t, r.Find("MutatingWebhookConfiguration", OpenShiftAIName))
	team("the webhook", mwc.Webhooks[0].NamespaceSelector)
	if svc := mwc.Webhooks[0].ClientConfig.Service; svc == nil || svc.Namespace != "gpu-apps" {
		t.Errorf("webhook service %+v", svc)
	}
	bindings := 0
	for _, u := range r[PartOpenShiftAI] {
		// The fence of the controller's writes has no selector: it judges
		// the controller in every namespace.
		if u.GetKind() == "ValidatingAdmissionPolicyBinding" && u.GetName() != profileFence {
			bindings++
			team(u.GetName(), decode[admissionregistrationv1.ValidatingAdmissionPolicyBinding](t, u).Spec.MatchResources.NamespaceSelector)
		}
	}
	if bindings != 3 {
		t.Errorf("%d bindings, want 3", bindings)
	}
	settings := map[string]string{
		"controllerServiceAccount":    `"system:serviceaccount:gpu-apps:opengpuaas-controller"`,
		"teamLabel":                   `"example.com/squad"`,
		"allocationPodTolerationKeys": celList(FromSpec(spec, Images{}).AllocationPodTolerationKeys),
	}
	for _, v := range decode[admissionregistrationv1.ValidatingAdmissionPolicy](t, r.Find("ValidatingAdmissionPolicy", profileFence)).Spec.Variables[:3] {
		if want := settings[v.Name]; v.Expression != want || want == "" {
			t.Errorf("the fence's variable %s is %s, want %s", v.Name, v.Expression, want)
		}
	}
	if s := decode[rbacv1.ClusterRoleBinding](t, r.Find("ClusterRoleBinding", profileRole)).Subjects; len(s) != 1 || s[0].Namespace != "gpu-apps" || s[0].Name != ControllerSA {
		t.Errorf("the right on the profiles is bound to %+v", s)
	}
	d := decode[appsv1.Deployment](t, r.Find("Deployment", OpenShiftAIName))
	if pod := d.Spec.Template.Spec; pod.Containers[0].Image != digestA || len(pod.Tolerations) != 1 || len(pod.NodeSelector) != 1 {
		t.Errorf("helper image %s, tolerations %v, node selector %v", pod.Containers[0].Image, pod.Tolerations, pod.NodeSelector)
	}
	name := func(r Rendered) string {
		eps, _, _ := unstructured.NestedSlice(r.Find("ServiceMonitor", OpenShiftAIName).Object, "spec", "endpoints")
		s, _, _ := unstructured.NestedString(eps[0].(map[string]any), "tlsConfig", "serverName")
		return s
	}
	if got := name(r); got != OpenShiftAIName+".gpu-apps.svc" {
		t.Errorf("serverName %s", got)
	}
	spec.Monitoring.Mode = v1alpha1.MonitoringUserWorkload
	r = mustRender(t, spec)
	eps, _, _ := unstructured.NestedSlice(r.Find("ServiceMonitor", OpenShiftAIName).Object, "spec", "endpoints")
	if _, ok := eps[0].(map[string]any)["authorization"]; !ok {
		t.Error("the ServiceMonitor sends no token in the user workload mode")
	}
}

// aiKube is a memKube that deletes, records the order of the writes,
// type-checks what it holds, and lists what the test gives.
type aiKube struct {
	memKube
	order    []string
	checked  []string // the policy texts type-checked as an unbound copy
	unsafe   []string // the policies written while bound with a text that was not
	warn     string   // the policy whose type check has a warning
	pending  string   // the policy not type-checked yet
	applyErr map[string]error
	dsc      []string // status.release.version of each DataScienceCluster
	listErr  error
	applied  func() // after each apply of the Deployment
	noReady  bool   // the helper's Deployment does not roll out
	noCA     bool   // the service CA has not written the caBundle
	named    int    // the reservations whose status names a profile
	noCount  error  // the answer to a list of the reservations
}

// profilesOn is what the controller reads in the parameter ConfigMap.
func (k *aiKube) profilesOn() bool {
	u := k.objs["ConfigMap/"+PolicyParamsConfigMap]
	if u == nil {
		return false
	}
	v, _, _ := unstructured.NestedString(u.Object, "data", hwprofile.ParamProfiles)
	return v == "true"
}

func newAIKube() *aiKube {
	return &aiKube{memKube: memKube{objs: map[string]*unstructured.Unstructured{}}, dsc: []string{"3.6.0"}}
}

func (k *aiKube) Apply(ctx context.Context, u *unstructured.Unstructured) error {
	key := u.GetKind() + "/" + u.GetName()
	if err := k.applyErr[key]; err != nil {
		return err
	}
	policy, isCopy := strings.CutSuffix(u.GetName(), "-typecheck")
	if u.GetKind() == "ValidatingAdmissionPolicy" && u.GetName() != WebhookRestrictionPolicy {
		spec := fmt.Sprint(u.Object["spec"])
		old := k.objs[key]
		switch {
		case isCopy && policy != k.warn && policy != k.pending:
			k.checked = append(k.checked, spec)
		case !isCopy && k.objs["ValidatingAdmissionPolicyBinding/"+policy] != nil && !slices.Contains(k.checked, spec) &&
			(old == nil || !reflect.DeepEqual(old.Object["spec"], u.Object["spec"])):
			k.unsafe = append(k.unsafe, policy)
		}
	}
	if err := k.memKube.Apply(ctx, u); err != nil {
		return err
	}
	k.order = append(k.order, "+"+key)
	live := k.objs[key]
	switch u.GetKind() {
	case "ValidatingAdmissionPolicy":
		tc := map[string]any{}
		if policy == k.warn {
			tc["expressionWarnings"] = []any{map[string]any{"fieldRef": "spec.validations[0].expression", "warning": "undefined field 'claims'"}}
		}
		observed := live.GetGeneration()
		if policy == k.pending {
			observed--
		}
		live.Object["status"] = map[string]any{"observedGeneration": observed, "typeChecking": tc}
	case "Deployment":
		if k.applied != nil {
			k.applied()
		}
		if !k.noReady {
			live.Object["status"] = map[string]any{"observedGeneration": live.GetGeneration(), "replicas": int64(2), "updatedReplicas": int64(2), "availableReplicas": int64(2)}
		}
	case "MutatingWebhookConfiguration":
		if !k.noCA {
			hooks, _, _ := unstructured.NestedSlice(live.Object, "webhooks")
			_ = unstructured.SetNestedField(hooks[0].(map[string]any), "Y2E=", "clientConfig", "caBundle")
			_ = unstructured.SetNestedSlice(live.Object, hooks, "webhooks")
		}
	}
	return nil
}

func (k *aiKube) Get(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	kind := ""
	switch obj.(type) {
	case *appsv1.Deployment:
		kind = "Deployment"
	case *corev1.ConfigMap:
		kind = "ConfigMap"
	default:
		return k.memKube.Get(ctx, key, obj)
	}
	live, ok := k.objs[kind+"/"+key.Name]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
	}
	return runtime.DefaultUnstructuredConverter.FromUnstructured(live.Object, obj)
}

func (k *aiKube) Delete(_ context.Context, obj client.Object, _ ...client.DeleteOption) error {
	key := obj.GetObjectKind().GroupVersionKind().Kind + "/" + obj.GetName()
	delete(k.objs, key)
	k.order = append(k.order, "-"+key)
	return nil
}

func (k *aiKube) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	if l, ok := list.(*v1alpha1.GPUReservationList); ok {
		l.Items = make([]v1alpha1.GPUReservation, k.named+1)
		for i := range k.named {
			l.Items[i].Status.OpenShiftAIProfile = "gpur-x"
		}
		return k.noCount
	}
	if k.listErr != nil {
		return k.listErr
	}
	l := list.(*unstructured.UnstructuredList)
	for _, v := range k.dsc {
		u := unstructured.Unstructured{Object: map[string]any{}}
		_ = unstructured.SetNestedField(u.Object, v, "status", "release", "version")
		l.Items = append(l.Items, u)
	}
	return nil
}

// optional are the option's objects the kube holds, but for the operator's
// own fence and the parameters.
func (k *aiKube) optional() []string {
	var out []string
	for key := range k.objs {
		if !strings.HasSuffix(key, "/"+WebhookRestrictionPolicy) && !strings.HasPrefix(key, "ConfigMap/") {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// servedKinds is the discovery of a cluster that serves these kinds.
type servedKinds []schema.GroupVersionKind

func kindsServed(kinds ...schema.GroupVersionKind) Discovery { return servedKinds(kinds) }

func (s servedKinds) ServerGroups() (*metav1.APIGroupList, error) {
	list := &metav1.APIGroupList{}
	for _, k := range s {
		v := metav1.GroupVersionForDiscovery{GroupVersion: k.GroupVersion().String(), Version: k.Version}
		list.Groups = append(list.Groups, metav1.APIGroup{Name: k.Group, Versions: []metav1.GroupVersionForDiscovery{v}, PreferredVersion: v})
	}
	return list, nil
}

func (s servedKinds) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	for _, k := range s {
		if k.GroupVersion().String() == gv {
			return &metav1.APIResourceList{APIResources: []metav1.APIResource{{Name: "x/status", Kind: k.Kind}, {Name: "x", Kind: k.Kind}}}, nil
		}
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{}, gv)
}

type brokenDiscovery struct{}

func (brokenDiscovery) ServerGroups() (*metav1.APIGroupList, error) {
	return nil, errors.New("the discovery failed")
}

func (brokenDiscovery) ServerResourcesForGroupVersion(string) (*metav1.APIResourceList, error) {
	return nil, errors.New("the discovery failed")
}

var (
	notebookGVK = schema.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "Notebook"}
	isvcGVK     = schema.GroupVersionKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"}
	profileGVK  = hwprofile.GroupVersionKind
	dscGVK      = schema.GroupVersionKind{Group: "datasciencecluster.opendatahub.io", Version: "v2", Kind: "DataScienceCluster"}
)

func aiReconciler(k *aiKube, discovery Discovery) *Reconciler {
	return &Reconciler{Discovery: discovery, Kube: k, OperatorNamespace: "opengpuaas-operator", OperatorUID: testID.UID, TypeCheckWait: time.Millisecond}
}

func readyCR() *v1alpha1.OpenGPUaaS {
	cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName, UID: testCRUID, Generation: 1}}
	setCondition(cr, ConditionReady, true, "Ready", "")
	return cr
}

func runOption(t *testing.T, r *Reconciler, cr *v1alpha1.OpenGPUaaS, on bool) (ctrl.Result, *metav1.Condition) {
	t.Helper()
	spec := customSpec()
	spec.OpenShiftAI.Enabled = on
	was := r.Kube.(*aiKube).profilesOn()
	res := r.openShiftAI(context.Background(), cr, FromSpec(spec, Images{}), ctrl.Result{RequeueAfter: resyncPeriod})
	if was && !r.Kube.(*aiKube).profilesOn() {
		// The pass that switches the profiles off removes nothing yet
		// (TestOpenShiftAIProfilesGoFirst).
		res = r.openShiftAI(context.Background(), cr, FromSpec(spec, Images{}), ctrl.Result{RequeueAfter: resyncPeriod})
	}
	if c := meta.FindStatusCondition(cr.Status.Conditions, ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("the option changed Ready: %+v", c)
	}
	return res, meta.FindStatusCondition(cr.Status.Conditions, ConditionFor(PartOpenShiftAI))
}

// TestOpenShiftAIStageOnAndOff: on, the fence comes first and the webhook
// last, no binding before its policy; off, the webhook goes first and
// nothing of the option is left but the fence, and the condition goes.
func TestOpenShiftAIStageOnAndOff(t *testing.T) {
	k := newAIKube()
	r := aiReconciler(k, kindsServed(notebookGVK, isvcGVK, profileGVK, dscGVK))
	cr := readyCR()
	res, c := runOption(t, r, cr, true)
	if c == nil || c.Status != metav1.ConditionTrue || res.RequeueAfter != resyncPeriod {
		t.Fatalf("condition %+v, %+v", c, res)
	}
	if want := []string{"+ValidatingAdmissionPolicy/" + WebhookRestrictionPolicy, "+ValidatingAdmissionPolicyBinding/" + WebhookRestrictionPolicy}; !slices.Equal(k.order[:2], want) {
		t.Errorf("the first writes are %v, want the fence", k.order[:2])
	}
	// What makes a workload depend on the helper comes last: the webhook and
	// the four bindings; then what offers the profiles to users: the
	// controller's right and the switch.
	last := k.order[len(k.order)-8:]
	if last[0] != "+MutatingWebhookConfiguration/"+OpenShiftAIName ||
		slices.ContainsFunc(last[1:5], func(s string) bool { return !strings.HasPrefix(s, "+ValidatingAdmissionPolicyBinding/") }) ||
		!slices.Equal(last[5:], []string{"+ClusterRole/" + profileRole, "+ClusterRoleBinding/" + profileRole, "+ConfigMap/" + PolicyParamsConfigMap}) {
		t.Errorf("the last writes are %v, want the webhook, the bindings, the right, the switch", last)
	}
	if n := len(k.optional()); n != optionObjects || !k.profilesOn() {
		t.Errorf("%d objects, want %d, profiles on %v: %v", n, optionObjects, k.profilesOn(), k.optional())
	}
	k.order = nil
	if runOption(t, r, cr, true); slices.Contains(k.order, "+ConfigMap/"+PolicyParamsConfigMap) {
		t.Error("every pass writes the parameters again")
	}

	k.order = nil
	if _, c := runOption(t, r, cr, false); c != nil {
		t.Errorf("condition %+v once off", c)
	}
	if left := k.optional(); len(left) > 0 {
		t.Errorf("left after the option went off: %v", left)
	}
	gone := slices.DeleteFunc(slices.Clone(k.order), func(s string) bool { return strings.HasPrefix(s, "+") }) // but for the fence
	fenceGone := slices.IndexFunc(gone, func(s string) bool { return strings.HasPrefix(s, "-ValidatingAdmissionPolicyBinding/") })
	if gone[0] != "-MutatingWebhookConfiguration/"+OpenShiftAIName || fenceGone != 3 || !slices.Contains(gone[:3], "-ClusterRoleBinding/"+profileRole) {
		t.Errorf("order off %v, want the webhook, the controller's right, then the bindings", gone)
	}
	// Nothing to look for on the next pass.
	k.objs["MutatingWebhookConfiguration/"+OpenShiftAIName] = mustRender(t, optionOn(customSpec())).Find("MutatingWebhookConfiguration", OpenShiftAIName)
	runOption(t, r, cr, false)
	if len(k.optional()) != 1 {
		t.Error("the removal runs on every pass while the option is off")
	}
	// A new process looks once: the option may have gone off while the
	// operator was down.
	runOption(t, aiReconciler(k, kindsServed()), readyCR(), false)
	if left := k.optional(); len(left) > 0 {
		t.Errorf("left after a restart with the option off: %v", left)
	}
}

// TestOpenShiftAINotUsable: OpenShift AI missing or too old, or a policy that
// does not type-check, removes the option and says why; the application
// stays Ready.
func TestOpenShiftAINotUsable(t *testing.T) {
	all := kindsServed(notebookGVK, isvcGVK, profileGVK, dscGVK)
	for name, tc := range map[string]struct {
		mapper Discovery
		change func(*aiKube)
		reason string
	}{
		"no OpenShift AI":           {kindsServed(), nil, ReasonOpenShiftAINotFound},
		"the kinds of another kit":  {kindsServed(notebookGVK, isvcGVK), nil, ReasonOpenShiftAINotFound},
		"no DataScienceCluster":     {all, func(k *aiKube) { k.dsc = nil }, ReasonOpenShiftAINotFound},
		"neither kind is installed": {kindsServed(profileGVK, dscGVK), nil, ReasonOpenShiftAINotFound},
		"no hardware profiles":      {kindsServed(notebookGVK, isvcGVK, dscGVK), nil, ReasonOpenShiftAINotFound},
		"too old":                   {all, func(k *aiKube) { k.dsc = []string{"3.4.2"} }, ReasonOpenShiftAITooOld},
		"2.x with a high minor":     {all, func(k *aiKube) { k.dsc = []string{"2.25.0"} }, ReasonOpenShiftAITooOld},
		"a policy has a warning":    {all, func(k *aiKube) { k.warn = "openshift-ai-workbenches" }, ReasonExpressionError},
	} {
		t.Run(name, func(t *testing.T) {
			k := newAIKube()
			cr := readyCR()
			if _, c := runOption(t, aiReconciler(k, all), cr, true); c == nil || c.Status != metav1.ConditionTrue {
				t.Fatalf("not installed first: %+v", c)
			}
			if tc.change != nil {
				tc.change(k)
			}
			_, c := runOption(t, aiReconciler(k, tc.mapper), cr, true)
			if c == nil || c.Status != metav1.ConditionFalse || c.Reason != tc.reason {
				t.Errorf("condition %+v, want %s", c, tc.reason)
			}
			if left := k.optional(); len(left) > 0 {
				t.Errorf("left %v", left)
			}
		})
	}
}

// TestOpenShiftAIUnknownKeeps: an answer that cannot be read is no answer:
// what is installed stays (E13), and nothing is installed on it.
func TestOpenShiftAIUnknownKeeps(t *testing.T) {
	all := kindsServed(notebookGVK, isvcGVK, profileGVK, dscGVK)
	for name, tc := range map[string]struct {
		mapper Discovery
		change func(*aiKube)
	}{
		"discovery fails":           {brokenDiscovery{}, func(*aiKube) {}},
		"the list is refused":       {all, func(k *aiKube) { k.listErr = apierrors.NewForbidden(schema.GroupResource{}, "", nil) }},
		"the list answers notfound": {all, func(k *aiKube) { k.listErr = apierrors.NewNotFound(schema.GroupResource{}, "") }},
		"no version yet":            {all, func(k *aiKube) { k.dsc = []string{""} }},
		"a version that is none":    {all, func(k *aiKube) { k.dsc = []string{"latest"} }},
	} {
		for _, installed := range []bool{true, false} {
			k := newAIKube()
			cr := readyCR()
			want := 0
			if installed {
				want = optionObjects
				runOption(t, aiReconciler(k, all), cr, true)
			}
			tc.change(k)
			res, c := runOption(t, aiReconciler(k, tc.mapper), cr, true)
			if c == nil || c.Status != metav1.ConditionUnknown || res.RequeueAfter >= resyncPeriod {
				t.Errorf("%s (installed %v): condition %+v, %+v", name, installed, c, res)
			}
			if n := len(k.optional()); n != want || k.profilesOn() != installed {
				t.Errorf("%s (installed %v): %d objects, want %d; profiles on %v", name, installed, n, want, k.profilesOn())
			}
		}
	}
}

// TestOpenShiftAIWaits: no binding before the type check, no webhook before
// the helper runs, not Ready before the service CA wrote the certificate; an
// application that is not ready yet is waited for, and an apply that fails is
// reported on the option alone.
func TestOpenShiftAIWaits(t *testing.T) {
	all := kindsServed(notebookGVK, isvcGVK, profileGVK, dscGVK)
	for name, tc := range map[string]struct {
		change  func(*aiKube)
		reason  string
		without string // a kind that must not be written
	}{
		"type check pending":    {func(k *aiKube) { k.pending = "openshift-ai-model-servers" }, ReasonTypeCheckPending, "Deployment"},
		"helper not rolled out": {func(k *aiKube) { k.noReady = true }, "RollingOut", "MutatingWebhookConfiguration"},
		"no certificate yet":    {func(k *aiKube) { k.noCA = true }, "WaitingForCertificate", ""},
		"the fence is refused": {func(k *aiKube) {
			k.applyErr = map[string]error{"ValidatingAdmissionPolicy/" + WebhookRestrictionPolicy: errors.New("no")}
		}, "ApplyFailed", "MutatingWebhookConfiguration"},
		"the webhook is refused": {func(k *aiKube) {
			k.applyErr = map[string]error{"MutatingWebhookConfiguration/" + OpenShiftAIName: errors.New("no")}
		}, "ApplyFailed", "MutatingWebhookConfiguration"},
	} {
		k := newAIKube()
		tc.change(k)
		res, c := runOption(t, aiReconciler(k, all), readyCR(), true)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != tc.reason || res.RequeueAfter >= resyncPeriod {
			t.Errorf("%s: condition %+v, %+v", name, c, res)
		}
		for _, w := range k.optional() {
			if strings.HasPrefix(w, "ValidatingAdmissionPolicyBinding/") || strings.HasSuffix(w, "/"+profileRole) || (tc.without != "" && strings.HasPrefix(w, tc.without+"/")) {
				t.Errorf("%s: %s written: no policy binds, and the controller has no right, before the helper serves", name, w)
			}
		}
		if k.profilesOn() {
			t.Errorf("%s: the profiles are offered before the helper serves", name)
		}
	}

	k := newAIKube()
	cr := readyCR()
	notReady(cr, "RollingOut", "")
	r := aiReconciler(k, all)
	r.openShiftAI(context.Background(), cr, FromSpec(optionOn(customSpec()), Images{}), ctrl.Result{})
	c := meta.FindStatusCondition(cr.Status.Conditions, ConditionFor(PartOpenShiftAI))
	if c == nil || c.Reason != "WaitingForApplication" || len(k.optional()) > 0 {
		t.Errorf("before the application is ready: %+v, %v", c, k.optional())
	}

	// A helper that never starts is looked at less often.
	k = newAIKube()
	k.noReady = true
	r, cr = aiReconciler(k, all), readyCR()
	runOption(t, r, cr, true)
	stuck := func() {
		_ = unstructured.SetNestedSlice(k.objs["Deployment/"+OpenShiftAIName].Object, []any{map[string]any{"type": "Progressing", "status": "False", "reason": "ProgressDeadlineExceeded"}}, "status", "conditions")
	}
	stuck()
	k.applied = stuck // what the API server keeps of the status
	if res, c := runOption(t, r, cr, true); c.Reason != "HelperNotRunning" || res.RequeueAfter != waitAssignment {
		t.Errorf("a rollout that does not progress: %+v, %+v", c, res)
	}
}

// TestOpenShiftAIFenceIsAlwaysThere: the operator holds the right to create
// webhook configurations also while the option is off or was never on, so its
// fence is applied on every pass, and put back when somebody deletes it.
func TestOpenShiftAIFenceIsAlwaysThere(t *testing.T) {
	k := newAIKube()
	r, cr := aiReconciler(k, kindsServed()), readyCR()
	has := func() bool {
		return k.objs["ValidatingAdmissionPolicy/"+WebhookRestrictionPolicy] != nil && k.objs["ValidatingAdmissionPolicyBinding/"+WebhookRestrictionPolicy] != nil
	}
	for range 2 {
		if _, c := runOption(t, r, cr, false); c != nil || !has() || len(k.optional()) > 0 {
			t.Errorf("off: %+v, fence %v, %v", c, has(), k.optional())
		}
		delete(k.objs, "ValidatingAdmissionPolicy/"+WebhookRestrictionPolicy)
		delete(k.objs, "ValidatingAdmissionPolicyBinding/"+WebhookRestrictionPolicy)
	}
	k.applyErr = map[string]error{"ValidatingAdmissionPolicy/" + WebhookRestrictionPolicy: errors.New("no")}
	if _, c := runOption(t, r, cr, false); c == nil || c.Reason != "ApplyFailed" {
		t.Errorf("off, the fence refused: %+v", c)
	}
	k.applyErr = nil
	if _, c := runOption(t, r, cr, false); c != nil || !has() {
		t.Errorf("off, the fence applied again: %+v", c)
	}
}

// service is the clientConfig of a webhook that calls a namespace.
func service(namespace string) map[string]any {
	return map[string]any{"service": map[string]any{"name": "s", "namespace": namespace}}
}

// secondWebhook gives the configuration a first webhook that calls another
// service: what calls ours may be any of them.
func secondWebhook(t *testing.T, u *unstructured.Unstructured) {
	t.Helper()
	hooks, _, _ := unstructured.NestedSlice(u.Object, "webhooks")
	other := runtime.DeepCopyJSONValue(hooks[0]).(map[string]any)
	if err := unstructured.SetNestedField(other, "elsewhere", "clientConfig", "service", "namespace"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedSlice(u.Object, []any{other, hooks[0]}, "webhooks"); err != nil {
		t.Fatal(err)
	}
}

// TestOpenShiftAIOffKeepsWhatAWebhookCalls: a webhook configuration that
// calls the helper without the operator's label is not the operator's to
// delete, and with the helper gone it could fail every write it asks for. So
// nothing is removed, whatever turns the option off, until it is gone.
func TestOpenShiftAIOffKeepsWhatAWebhookCalls(t *testing.T) {
	all := kindsServed(notebookGVK, isvcGVK, profileGVK, dscGVK)
	for name, tc := range map[string]struct {
		on       bool
		kinds    Discovery
		second   bool
		labelled bool
		reason   string // once it is deleted
	}{
		"off":                {false, all, false, false, ""},
		"off, a second hook": {false, all, true, false, ""},
		"no OpenShift AI":    {true, kindsServed(), false, false, ReasonOpenShiftAINotFound},
		// Ours, and somebody added a webhook of theirs: deleted, theirs goes
		// too; left, ours calls what is gone.
		"off, ours with a hook of another": {false, all, true, true, ""},
	} {
		k := newAIKube()
		r, cr := aiReconciler(k, all), readyCR()
		runOption(t, r, cr, true)
		hook := k.objs["MutatingWebhookConfiguration/"+OpenShiftAIName]
		if !tc.labelled {
			hook.SetLabels(nil)
		}
		if tc.second {
			secondWebhook(t, hook)
		}
		r.Discovery = tc.kinds
		for range 2 {
			if _, c := runOption(t, r, cr, tc.on); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonWebhookLeft || !strings.Contains(c.Message, OpenShiftAIName) {
				t.Errorf("%s: condition %+v", name, c)
			}
			if n := len(k.optional()); n != optionObjects || !k.profilesOn() {
				t.Errorf("%s: %d objects left, want all %d; profiles on %v", name, n, optionObjects, k.profilesOn())
			}
		}
		delete(k.objs, "MutatingWebhookConfiguration/"+OpenShiftAIName)
		_, c := runOption(t, r, cr, tc.on)
		reason := ""
		if c != nil {
			reason = c.Reason
		}
		if reason != tc.reason || len(k.optional()) > 0 {
			t.Errorf("%s: once it is deleted: %q, %v", name, reason, k.optional())
		}
	}

	// Every webhook counts, and one that names no namespace may call ours: a
	// URL can hold the helper's address.
	for name, tc := range map[string]struct {
		labelled bool
		client   []map[string]any // clientConfig of each webhook
		left     bool
	}{
		"ours, two of this namespace":         {true, []map[string]any{service("gpu-apps"), service("gpu-apps")}, false},
		"not ours, two of this namespace":     {false, []map[string]any{service("gpu-apps"), service("gpu-apps")}, true},
		"ours, and a URL":                     {true, []map[string]any{service("gpu-apps"), {"url": "https://x.example.com/"}}, true},
		"ours, a URL alone":                   {true, []map[string]any{{"url": "https://x.example.com/"}}, true},
		"not ours, a URL alone":               {false, []map[string]any{{"url": "https://x.example.com/"}}, true},
		"not ours, a service of no namespace": {false, []map[string]any{{"service": map[string]any{"name": "s"}}}, true},
	} {
		k := newAIKube()
		r, cr := aiReconciler(k, all), readyCR()
		runOption(t, r, cr, true)
		hook := k.objs["MutatingWebhookConfiguration/"+OpenShiftAIName]
		if !tc.labelled {
			hook.SetLabels(nil)
		}
		hooks, _, _ := unstructured.NestedSlice(hook.Object, "webhooks")
		var changed []any
		for _, c := range tc.client {
			h := runtime.DeepCopyJSONValue(hooks[0]).(map[string]any)
			h["clientConfig"] = c
			changed = append(changed, h)
		}
		if err := unstructured.SetNestedSlice(hook.Object, changed, "webhooks"); err != nil {
			t.Fatal(err)
		}
		_, c := runOption(t, r, cr, false)
		if left := c != nil && c.Reason == ReasonWebhookLeft; left != tc.left || (len(k.optional()) == optionObjects) != tc.left || k.profilesOn() != tc.left {
			t.Errorf("%s: condition %+v, %d objects; want everything kept: %v", name, c, len(k.optional()), tc.left)
		}
	}

	// One that calls another namespace is somebody else's business.
	k := newAIKube()
	r, cr := aiReconciler(k, all), readyCR()
	runOption(t, r, cr, true)
	hook := k.objs["MutatingWebhookConfiguration/"+OpenShiftAIName]
	hook.SetLabels(nil)
	hooks, _, _ := unstructured.NestedSlice(hook.Object, "webhooks")
	_ = unstructured.SetNestedField(hooks[0].(map[string]any), "elsewhere", "clientConfig", "service", "namespace")
	_ = unstructured.SetNestedSlice(hook.Object, hooks, "webhooks")
	if _, c := runOption(t, r, cr, false); c != nil || len(k.optional()) != 1 {
		t.Errorf("a webhook of another namespace: %+v, %v", c, k.optional())
	}
}

// TestUninstallKeepsWhatAWebhookCalls: the same before the uninstall, which
// takes the namespace of the service with it.
func TestUninstallKeepsWhatAWebhookCalls(t *testing.T) {
	objs := installed("gpu-apps")
	objs["MutatingWebhookConfiguration/"+OpenShiftAIName] = false // without the label
	kube := &fakeKube{objects: objs, webhookCalls: []string{"elsewhere", "gpu-apps"}}
	r, cr := &Reconciler{Client: &crClient{}, Kube: kube}, deletingCR()
	res, err := r.uninstall(context.Background(), cr)
	c := meta.FindStatusCondition(cr.Status.Conditions, ConditionDeleting)
	if err != nil || res.RequeueAfter == 0 || len(kube.deleted) > 0 || c == nil || c.Reason != ReasonWebhookLeft || !strings.Contains(c.Message, OpenShiftAIName) {
		t.Fatalf("%v, %+v, deleted %v, condition %+v", err, res, kube.deleted, c)
	}
	kube.webhookCalls = []string{"elsewhere"}
	if _, err := r.uninstall(context.Background(), deletingCR()); err != nil && !errors.Is(err, errFinalizerRemoved) || len(kube.deleted) == 0 {
		t.Errorf("a webhook of another namespace: %v, deleted %v", err, kube.deleted)
	}

	// The namespace gone, or going, before the question: nothing is left to
	// keep, so the uninstall ends and names it.
	for _, terminating := range []bool{false, true} {
		kube := &fakeKube{objects: map[string]bool{"MutatingWebhookConfiguration/" + OpenShiftAIName: false}, webhookCalls: []string{"gpu-apps"}}
		if terminating {
			kube.objects["Namespace/gpu-apps"], kube.terminating = true, map[string]bool{"gpu-apps": true}
		}
		var logged strings.Builder
		ctx := logr.NewContext(context.Background(), logr.FromSlogHandler(slog.NewTextHandler(&logged, nil)))
		cr := deletingCR()
		_, err := (&Reconciler{Client: &crClient{}, Kube: kube}).uninstall(ctx, cr)
		c := meta.FindStatusCondition(cr.Status.Conditions, ConditionDeleting)
		if ended := errors.Is(err, errFinalizerRemoved); ended == terminating || (err != nil && !ended) || (c != nil && c.Reason == ReasonWebhookLeft) {
			t.Errorf("terminating %v: it waits for the webhook: %v, condition %+v", terminating, err, c)
		}
		if !strings.Contains(logged.String(), "webhook configuration "+OpenShiftAIName+" calls the namespace gpu-apps") {
			t.Errorf("terminating %v: the webhook is not named:\n%s", terminating, logged.String())
		}
	}
}

// TestOpenShiftAIForeignCopies: an object with the name of a policy's copy
// that the operator did not make is no more taken over than the policy's.
func TestOpenShiftAIForeignCopies(t *testing.T) {
	const name = "openshift-ai-model-servers" + typeCheckSuffix
	k := newAIKube()
	foreign := &unstructured.Unstructured{Object: map[string]any{}}
	foreign.SetGroupVersionKind(vapGVK)
	foreign.SetName(name)
	k.objs["ValidatingAdmissionPolicy/"+name] = foreign
	_, c := runOption(t, aiReconciler(k, kindsServed(notebookGVK, isvcGVK, profileGVK, dscGVK)), readyCR(), true)
	if c == nil || c.Reason != "UnexpectedObjects" || !strings.Contains(c.Message, name) || len(k.optional()) != 1 {
		t.Errorf("condition %+v, %v", c, k.optional())
	}
}

// TestOpenShiftAIPoliciesChangeWithoutAGap: a new version of the operator
// changes the policies of an option that is on, or somebody deleted one and
// left its binding. A bound policy is in force as soon as it is written, and
// one that does not fit refuses every write of the workloads it matches, a
// stop included; without a binding, a workload the helper could not complete
// passes in silence. So the new text is type-checked as an unbound copy
// while the old one stays in force, and written only once it fits.
func TestOpenShiftAIPoliciesChangeWithoutAGap(t *testing.T) {
	const name = "openshift-ai-workbenches"
	shipped := openShiftAIYAML
	defer func() { openShiftAIYAML = shipped }()
	revised := bytes.ReplaceAll(shipped, []byte("variables.wasComplete"), []byte("(variables.wasComplete)"))
	for _, deleted := range []bool{false, true} {
		for answer, tc := range map[string]struct {
			change func(*aiKube)
			reason string
		}{
			"fits":    {func(*aiKube) {}, "Installed"},
			"pending": {func(k *aiKube) { k.pending = name }, ReasonTypeCheckPending},
			"warning": {func(k *aiKube) { k.warn = name }, ReasonExpressionError},
		} {
			what := fmt.Sprintf("%s (policy deleted: %v)", answer, deleted)
			openShiftAIYAML = shipped
			k := newAIKube()
			r, cr := aiReconciler(k, kindsServed(notebookGVK, isvcGVK, profileGVK, dscGVK)), readyCR()
			runOption(t, r, cr, true)
			k.checked, k.order = nil, nil
			before := k.optional()
			// The same policies again: no copy is made.
			if _, c := runOption(t, r, cr, true); c.Status != metav1.ConditionTrue || len(k.checked) > 0 {
				t.Fatalf("%s: unchanged, yet %+v, %d copies", what, c, len(k.checked))
			}
			old := fmt.Sprint(k.objs["ValidatingAdmissionPolicy/"+name].Object["spec"])
			if deleted {
				delete(k.objs, "ValidatingAdmissionPolicy/"+name)
				old = ""
			} else {
				openShiftAIYAML = revised
			}
			k.order = nil
			tc.change(k)
			for range 2 { // the answer does not wear off
				_, c := runOption(t, r, cr, true)
				if c.Reason != tc.reason {
					t.Errorf("%s: condition %+v, want %s", what, c, tc.reason)
				}
				live := ""
				if p := k.objs["ValidatingAdmissionPolicy/"+name]; p != nil {
					live = fmt.Sprint(p.Object["spec"])
				}
				if fits := answer == "fits"; fits == (live == old) {
					t.Errorf("%s: the live policy changed: %v, want %v", what, live != old, fits)
				}
			}
			if slices.ContainsFunc(k.order, func(s string) bool { return strings.HasPrefix(s, "-ValidatingAdmissionPolicyBinding/") }) {
				t.Errorf("%s: a binding went: %v", what, k.order)
			}
			if len(k.unsafe) > 0 {
				t.Errorf("%s: in force before the type check: %v", what, k.unsafe)
			}
			if answer == "fits" && !slices.Equal(k.optional(), before) {
				t.Errorf("%s: left %v, want %v", what, k.optional(), before)
			}
			// It fits later.
			k.pending, k.warn = "", ""
			if _, c := runOption(t, r, cr, true); c.Status != metav1.ConditionTrue || !slices.Equal(k.optional(), before) || len(k.unsafe) > 0 {
				t.Errorf("%s: once it fits: %+v, %v, unsafe %v", what, c, k.optional(), k.unsafe)
			}
		}
	}

	// Off while a copy waits, and removed with the application: no copy stays.
	openShiftAIYAML = shipped
	k := newAIKube()
	r, cr := aiReconciler(k, kindsServed(notebookGVK, isvcGVK, profileGVK, dscGVK)), readyCR()
	k.pending = name
	runOption(t, r, cr, true)
	if k.objs["ValidatingAdmissionPolicy/"+name+"-typecheck"] == nil {
		t.Fatal("no copy waits for its type check")
	}
	runOption(t, r, cr, false)
	if left := k.optional(); len(left) > 0 {
		t.Errorf("left once off: %v", left)
	}
	kube := &fakeKube{objects: map[string]bool{"ValidatingAdmissionPolicy/" + name + "-typecheck": true}}
	if _, err := (&Reconciler{Client: &crClient{}, Kube: kube}).uninstall(context.Background(), deletingCR()); !errors.Is(err, errFinalizerRemoved) || len(kube.objects) > 0 {
		t.Errorf("uninstall: %v, left %v", err, kube.objects)
	}
}

// TestOpenShiftAIForeignObjects: an object with a name of the option that the
// operator did not make is not taken over, server-side apply keeping
// whatever else it holds: the option waits, names it and writes nothing.
func TestOpenShiftAIForeignObjects(t *testing.T) {
	for _, kind := range []string{"ServiceAccount", "Deployment", "MutatingWebhookConfiguration"} {
		k := newAIKube()
		foreign := mustRender(t, optionOn(customSpec())).Find(kind, OpenShiftAIName)
		foreign.SetLabels(nil)
		k.objs[kind+"/"+OpenShiftAIName] = foreign
		_, c := runOption(t, aiReconciler(k, kindsServed(notebookGVK, isvcGVK, profileGVK, dscGVK)), readyCR(), true)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "UnexpectedObjects" || !strings.Contains(c.Message, kind+"/"+OpenShiftAIName) {
			t.Errorf("%s: condition %+v", kind, c)
		}
		if n := len(k.optional()); n != 1 {
			t.Errorf("%s: writes %v", kind, k.order)
		}
	}
	// The fence's name too.
	k := newAIKube()
	fence := &unstructured.Unstructured{Object: map[string]any{}}
	fence.SetGroupVersionKind(vapGVK)
	fence.SetName(WebhookRestrictionPolicy)
	k.objs["ValidatingAdmissionPolicy/"+WebhookRestrictionPolicy] = fence
	if _, c := runOption(t, aiReconciler(k, kindsServed(notebookGVK, isvcGVK, profileGVK, dscGVK)), readyCR(), true); c == nil || c.Reason != "UnexpectedObjects" || len(k.order) > 0 {
		t.Errorf("a foreign policy with the fence's name: %+v, writes %v", c, k.order)
	}
}

// TestUninstallFindsTheOption: uninstall removes the option's objects
// whatever the spec says now, the webhook before anything else, so that no
// configuration is left that points at a helper that is gone.
func TestUninstallFindsTheOption(t *testing.T) {
	objs := map[string]bool{}
	spec := optionOn(baseSpec())
	spec.Namespace = "gpu-apps"
	for _, part := range mustRender(t, spec) {
		for _, u := range part {
			if clusterScoped[u.GetKind()] {
				objs[u.GetKind()+"/"+u.GetName()] = true
			}
		}
	}
	kube := &fakeKube{objects: objs}
	r := &Reconciler{Client: &crClient{}, Kube: kube}
	if _, err := r.uninstall(context.Background(), deletingCR()); err != nil && !errors.Is(err, errFinalizerRemoved) {
		t.Fatal(err)
	}
	if _, err := r.uninstall(context.Background(), deletingCR()); !errors.Is(err, errFinalizerRemoved) {
		t.Fatal(err)
	}
	if len(kube.objects) > 0 {
		t.Errorf("left after the uninstall: %v", kube.objects)
	}
	if len(kube.deleted) == 0 || kube.deleted[0] != "MutatingWebhookConfiguration/"+OpenShiftAIName {
		t.Errorf("deleted %v, want the webhook configuration first", kube.deleted)
	}
}
