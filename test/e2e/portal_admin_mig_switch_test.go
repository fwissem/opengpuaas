//go:build e2e && !dynamic

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
)

// The objects TestPortalSwitchesMIGMode brings, and the tool that switches
// the simulated drivers.
const (
	migE2ELabel   = "opengpuaas.io/e2e"
	migE2EValue   = "mig-switch"
	migSwitchPath = "/admin/settings/mig"
	migSwitcher   = "e2e-mig-switcher"
	makeEnv       = "E2E_MAKE"
	openGPUaaSCRD = "opengpuaas.opengpuaas.io"
)

var openGPUaaSResource = schema.GroupVersionResource{Group: v1alpha1.GroupVersion.Group, Version: v1alpha1.GroupVersion.Version, Resource: "opengpuaas"}

// TestPortalSwitchesMIGMode (decision 35) switches the MIG mode through the
// portal, to Dynamic and back, with the real proxy tokens, which carry the
// portal's role scope:
//   - alice gets 404 on the switch's routes;
//   - gpu-admin, a portal administrator but no cluster administrator, sees
//     the read-only card and gets 403; the install object is unchanged;
//   - bound for the scenario to patch on the OpenGPUaaS and escalate on
//     ClusterRoles, gpu-admin sees the switch, is refused Dynamic without
//     the tick, and switches with it: spec.mig changes and nothing else, by
//     his own token through the real write protection, with the trail entry
//     and the event;
//   - the test plays the operator's half (the parameters) and the driver's
//     half (make sim-mode), and back to Static the same way.
//
// The development cluster is a Kustomize install without an install object,
// so the test brings the CRD, the operator's rendered write protection and
// the OpenGPUaaS cluster, all labelled opengpuaas.io/e2e=mig-switch. It runs
// only in the Static suite, starts and must end in Static: its cleanup,
// registered first, runs make sim-mode MODE=static whatever happened, then
// deletes what it created. A run killed before its cleanup leaves them: the
// next run sweeps them at its start (make sim-mode MODE=static restores the
// mode by hand).
func TestPortalSwitchesMIGMode(t *testing.T) {
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	dyn := adminDynamic(t)

	// Read only, before any cleanup is registered: on an operator install
	// the test stops here, and nothing (make sim-mode included) touches the
	// operator's parameters.
	requireKustomizeInstall(t)
	t.Cleanup(func() {
		if out, err := simMode(t, "static"); err != nil {
			t.Errorf("make sim-mode MODE=static: %v\n%s", err, out)
		}
		sweepMIGSwitch(t, dyn)
	})
	sweepMIGSwitch(t, dyn)
	allPoolsAligned(t, v1alpha1.MIGModeStatic)

	// The install object, as the operator's install would leave it.
	installMIGSwitchFixture(t, dyn)
	before := getInstall(t, dyn)

	noLabelerBinding(t)
	alice := portalLogin(t, host, tr, oauth, testUser, password)
	if code, _, _, err := portalDo(alice, http.MethodGet, host, migSwitchPath+"?mode=Dynamic", nil); err != nil || code != http.StatusNotFound {
		t.Errorf("GET %s as %s: %d (%v), want 404", migSwitchPath, testUser, code, err)
	}
	if code, _, _, err := portalPost(alice, host, migSwitchPath, url.Values{"mode": {"Dynamic"}}); err != nil || code != http.StatusNotFound {
		t.Errorf("POST %s as %s: %d (%v), want 404", migSwitchPath, testUser, code, err)
	}

	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)
	settings := func() string {
		t.Helper()
		code, _, body, err := portalDo(admin, http.MethodGet, host, "/admin/settings", nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("GET /admin/settings as %s: %d (%v)", adminTestUser, code, err)
		}
		return migCardOf(t, string(body))
	}
	if card := settings(); strings.Contains(card, migSwitchPath+"?mode=") || !strings.Contains(card, "Read-only") {
		t.Errorf("a portal administrator who is no cluster administrator sees the switch:\n%s", card)
	}
	if code, _, _, err := portalDo(admin, http.MethodGet, host, migSwitchPath+"?mode=Dynamic", nil); err != nil || code != http.StatusForbidden {
		t.Errorf("GET the confirmation without the right: %d (%v), want 403", code, err)
	}
	form := url.Values{csrfField: {csrfOf(t, admin, host)}, "mode": {"Dynamic"}, "from": {"Static"},
		"resourceVersion": {before.GetResourceVersion()}, "acknowledge": {"yes"}}
	if code, _, body, err := portalPost(admin, host, migSwitchPath, form); err != nil || code != http.StatusForbidden || !strings.Contains(body, "Nothing was changed") {
		t.Errorf("POST without the right: %d (%v) %.300s, want 403", code, err, body)
	}
	if got := getInstall(t, dyn); got.GetResourceVersion() != before.GetResourceVersion() {
		t.Fatalf("the install object changed after a refused switch")
	}

	// A cluster administrator, for the scenario only.
	bindMIGSwitcher(t)
	noLabelerBinding(t)
	poll(t, time.Minute, "the switch on the card once gpu-admin may patch the OpenGPUaaS", func(context.Context) (bool, string) {
		card := settings()
		return strings.Contains(card, migSwitchPath+"?mode=Dynamic"), card
	})
	switchTo := func(mode string, acknowledge bool) (int, string) {
		t.Helper()
		code, _, body, err := portalDo(admin, http.MethodGet, host, migSwitchPath+"?mode="+mode, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("GET the confirmation of %s: %d (%v) %.300s", mode, code, err, body)
		}
		page := string(body)
		// The version refusal fails on its own line, so the 4.22 labs' known-failure entry can match exactly this cause.
		if i := strings.Index(page, "Dynamic MIG needs OpenShift 5.0 or Kubernetes 1.36 or later"); i >= 0 {
			if t.Failed() { // an earlier failure must stay red: the known-failure entry matches the refusal line alone
				t.Fatalf("the confirmation of %s is refused after the failures above", mode)
			}
			t.Fatalf("the portal refuses %s on this cluster: %.200s", mode, page[i:])
		}
		for _, want := range []string{"This setting is half of the switch", `href="/admin/guide#change-the-mig-mode"`, `id="mig-pools"`} {
			if !strings.Contains(page, want) {
				t.Errorf("the confirmation of %s lacks %q", mode, want)
			}
		}
		f := pageForm(t, page, migSwitchPath)
		if acknowledge {
			f.fields.Set("acknowledge", "yes")
		}
		code, _, resp, err := portalPost(admin, host, migSwitchPath, f.fields)
		if err != nil {
			t.Fatalf("POST the switch to %s: %v", mode, err)
		}
		return code, resp
	}
	if code, body := switchTo(v1alpha1.MIGModeDynamic, false); code != http.StatusUnprocessableEntity {
		t.Fatalf("Dynamic without the tick: %d %.300s, want 422", code, body)
	}
	if code, body := switchTo(v1alpha1.MIGModeDynamic, true); code != http.StatusSeeOther {
		t.Fatalf("Dynamic with the tick: %d %.300s, want 303", code, body)
	}
	after := getInstall(t, dyn)
	if mig, _, _ := unstructured.NestedMap(after.Object, "spec", "mig"); !reflect.DeepEqual(mig, map[string]any{"mode": "Dynamic", "technologyPreviewAcknowledged": true}) {
		t.Errorf("spec.mig %v, want Dynamic with the acknowledgment", mig)
	}
	sameSpecBesideMIG(t, before, after)
	wantMIGTrail(t, after, 1)
	if n := migEvents(t, after.GetUID()); n != 1 {
		t.Errorf("%d AdminMIGModeChanged events, want 1", n)
	}

	// The operator's half: the parameters, as the operator renders them;
	// every MIG pool then holds new reservations.
	setMIGParams(t, v1alpha1.MIGModeDynamic)
	waitMIGHeld(t, v1alpha1.MIGModeStatic, v1alpha1.MIGReasonSettingDynamic)
	// The driver's half.
	if out, err := simMode(t, "dynamic"); err != nil {
		t.Fatalf("make sim-mode MODE=dynamic: %v\n%s", err, out)
	}
	allPoolsAligned(t, v1alpha1.MIGModeDynamic)

	// Back to Static: no tick, and the acknowledgment goes.
	if code, body := switchTo(v1alpha1.MIGModeStatic, false); code != http.StatusSeeOther {
		t.Fatalf("back to Static: %d %.300s, want 303", code, body)
	}
	back := getInstall(t, dyn)
	if mig, _, _ := unstructured.NestedMap(back.Object, "spec", "mig"); !reflect.DeepEqual(mig, map[string]any{"mode": "Static"}) {
		t.Errorf("spec.mig %v, want Static without the acknowledgment", mig)
	}
	sameSpecBesideMIG(t, before, back)
	wantMIGTrail(t, back, 2)
	setMIGParams(t, v1alpha1.MIGModeStatic)
	waitMIGHeld(t, v1alpha1.MIGModeDynamic, v1alpha1.MIGReasonSettingStatic)
	if out, err := simMode(t, "static"); err != nil {
		t.Fatalf("make sim-mode MODE=static: %v\n%s", err, out)
	}
	allPoolsAligned(t, v1alpha1.MIGModeStatic)
	if card := settings(); strings.Contains(card, "Set and detected differ") || strings.Contains(card, "alert-danger") {
		t.Errorf("the card still warns once aligned:\n%s", card)
	}
}

// adminDynamic is a dynamic client with the suite's kubeconfig: the
// OpenGPUaaS CRD appears during the test, which the suite's client may not
// have discovered.
func adminDynamic(t *testing.T) dynamic.Interface {
	t.Helper()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	cfg.Timeout = 30 * time.Second
	dc, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return dc
}

// simMode runs make sim-mode MODE=mode from the repository's root, with the
// make of E2E_MAKE (default make) and the oc of E2E_OC.
func simMode(t *testing.T, mode string) (string, error) {
	t.Helper()
	mk := toolPath(t, makeEnv, "make", "the MIG switch scenario switches the simulated drivers with make sim-mode")
	oc := toolPath(t, ocEnv, "oc", "make sim-mode asks the cluster")
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, mk, "--no-print-directory", "sim-mode", "MODE="+mode, "OC="+oc)
	cmd.Dir = root
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// requireKustomizeInstall fails the test, reading only, when the OpenGPUaaS
// CRD or the write protection exists and is not the test's own: an operator
// install, where the scenario does not run.
func requireKustomizeInstall(t *testing.T) {
	t.Helper()
	for _, o := range []struct{ group, kind, name string }{
		{"apiextensions.k8s.io", "CustomResourceDefinition", openGPUaaSCRD},
		{"admissionregistration.k8s.io", "ValidatingAdmissionPolicy", operator.WriteProtectionPolicy},
		{"admissionregistration.k8s.io", "ValidatingAdmissionPolicyBinding", operator.WriteProtectionPolicy},
	} {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(schema.GroupVersionKind{Group: o.group, Version: "v1", Kind: o.kind})
		err := k8sClient.Get(opCtx(t), client.ObjectKey{Name: o.name}, u)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			t.Fatalf("read %s %s: %v", o.kind, o.name, err)
		case u.GetLabels()[migE2ELabel] != migE2EValue:
			t.Fatalf("%s %s exists and is not the test's: an operator install; the scenario needs the Kustomize development cluster", o.kind, o.name)
		}
	}
}

// sweepMIGSwitch deletes what the scenario creates, all labelled: the
// write protection and its binding first (the policy guards deletes of the
// OpenGPUaaS), the OpenGPUaaS, the CRD, the switcher's role and binding. It
// refuses to touch an install object or a write protection it did not
// create: that is an operator install, where the scenario does not run.
func sweepMIGSwitch(t *testing.T, dyn dynamic.Interface) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	crdErr := k8sClient.Get(ctx, client.ObjectKey{Name: openGPUaaSCRD}, crd)
	switch {
	case apierrors.IsNotFound(crdErr):
	case crdErr != nil:
		t.Fatalf("read the CRD %s: %v", openGPUaaSCRD, crdErr)
	case crd.GetLabels()[migE2ELabel] != migE2EValue:
		t.Fatalf("the CRD %s exists and is not the test's: an operator install; the scenario needs the Kustomize development cluster", openGPUaaSCRD)
	}
	for _, kind := range []string{"ValidatingAdmissionPolicyBinding", "ValidatingAdmissionPolicy"} {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1", Kind: kind})
		err := k8sClient.Get(ctx, client.ObjectKey{Name: operator.WriteProtectionPolicy}, u)
		switch {
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			t.Fatalf("read %s %s: %v", kind, operator.WriteProtectionPolicy, err)
		case u.GetLabels()[migE2ELabel] != migE2EValue:
			t.Fatalf("%s %s exists and is not the test's: an operator install", kind, operator.WriteProtectionPolicy)
		}
		if err := k8sClient.Delete(ctx, u); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete %s %s: %v", kind, operator.WriteProtectionPolicy, err)
		}
	}
	if crdErr == nil {
		if err := dyn.Resource(openGPUaaSResource).Delete(ctx, v1alpha1.OpenGPUaaSName, metav1.DeleteOptions{}); err != nil &&
			!apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			t.Errorf("delete the OpenGPUaaS: %v", err)
		}
		if err := k8sClient.Delete(ctx, crd); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete the CRD %s: %v", openGPUaaSCRD, err)
		}
		poll(t, time.Minute, "the CRD "+openGPUaaSCRD+" gone", func(ctx context.Context) (bool, string) {
			err := k8sClient.Get(ctx, client.ObjectKey{Name: openGPUaaSCRD}, crd.DeepCopy())
			return apierrors.IsNotFound(err), fmt.Sprint(err)
		})
	}
	for _, obj := range []client.Object{&rbacv1.ClusterRoleBinding{}, &rbacv1.ClusterRole{}} {
		obj.SetName(migSwitcher)
		if err := k8sClient.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete %T %s: %v", obj, migSwitcher, err)
		}
	}
}

// installMIGSwitchFixture brings what an operator install would: the
// OpenGPUaaS CRD, the operator's rendered write protection (the new branch
// included) and the OpenGPUaaS cluster, set to Static.
func installMIGSwitchFixture(t *testing.T, dyn dynamic.Interface) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "base", "crd", "opengpuaas.io_opengpuaas.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	crd := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(raw, &crd.Object); err != nil {
		t.Fatalf("parse the OpenGPUaaS CRD: %v", err)
	}
	label(crd)
	if err := k8sClient.Create(opCtx(t), crd); err != nil {
		t.Fatalf("create the OpenGPUaaS CRD: %v", err)
	}
	poll(t, time.Minute, "the OpenGPUaaS CRD Established", func(ctx context.Context) (bool, string) {
		got := crd.DeepCopy()
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: openGPUaaSCRD}, got); err != nil {
			return false, err.Error()
		}
		conds, _, _ := unstructured.NestedSlice(got.Object, "status", "conditions")
		for _, c := range conds {
			if m, ok := c.(map[string]any); ok && m["type"] == "Established" && m["status"] == "True" {
				return true, ""
			}
		}
		return false, fmt.Sprint(conds)
	})
	// The operator's identity: no operator runs, so no request matches it.
	id := operator.Identity{User: operator.OperatorUser("opengpuaas-operator"), UID: "00000000-0000-0000-0000-000000000000"}
	for _, u := range operator.WriteProtection(id, nil) {
		label(u)
		if err := k8sClient.Create(opCtx(t), u); err != nil {
			t.Fatalf("create %s %s: %v", u.GetKind(), u.GetName(), err)
		}
	}
	pools, _ := paramValue(t, "pools")
	var list []any
	for _, p := range strings.Split(pools, ",") {
		if p = strings.TrimSpace(p); p != "" {
			list = append(list, p)
		}
	}
	team, _ := paramValue(t, "teamLabel")
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(), "kind": "OpenGPUaaS",
		"metadata": map[string]any{"name": v1alpha1.OpenGPUaaSName, "labels": map[string]any{migE2ELabel: migE2EValue}},
		"spec":     map[string]any{"namespace": portalNamespace, "pools": list, "teamLabel": team, "mig": map[string]any{"mode": "Static"}},
	}}
	poll(t, time.Minute, "the OpenGPUaaS cluster created", func(ctx context.Context) (bool, string) {
		_, err := dyn.Resource(openGPUaaSResource).Create(ctx, obj, metav1.CreateOptions{})
		return err == nil, fmt.Sprint(err)
	})
}

func label(u *unstructured.Unstructured) {
	l := u.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	l[migE2ELabel] = migE2EValue
	u.SetLabels(l)
}

func getInstall(t *testing.T, dyn dynamic.Interface) *unstructured.Unstructured {
	t.Helper()
	u, err := dyn.Resource(openGPUaaSResource).Get(opCtx(t), v1alpha1.OpenGPUaaSName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get the OpenGPUaaS: %v", err)
	}
	return u
}

// sameSpecBesideMIG fails when a field of the spec other than mig changed.
func sameSpecBesideMIG(t *testing.T, before, after *unstructured.Unstructured) {
	t.Helper()
	strip := func(u *unstructured.Unstructured) map[string]any {
		spec, _, _ := unstructured.NestedMap(u.Object, "spec")
		delete(spec, "mig")
		return spec
	}
	if b, a := strip(before), strip(after); !reflect.DeepEqual(b, a) {
		t.Errorf("the spec beside mig changed:\nbefore %v\nafter  %v", b, a)
	}
}

// wantMIGTrail checks the install object's trail: n entries, the last by
// gpu-admin and naming the switch.
func wantMIGTrail(t *testing.T, u *unstructured.Unstructured, n int) {
	t.Helper()
	if trail := trailOf(t, u); len(trail) != n || trail[n-1].By != adminTestUser || !strings.HasPrefix(trail[n-1].What, "MIG mode ") {
		t.Errorf("trail %+v, want %d entries, the last by %s", trail, n, adminTestUser)
	}
}

// migEvents counts the portal's AdminMIGModeChanged events on the
// OpenGPUaaS of uid (in default).
func migEvents(t *testing.T, uid types.UID) int {
	t.Helper()
	var list corev1.EventList
	if err := k8sClient.List(opCtx(t), &list, client.InNamespace(metav1.NamespaceDefault)); err != nil {
		t.Fatalf("list events in default: %v", err)
	}
	n := 0
	for _, e := range list.Items {
		if e.Reason == "AdminMIGModeChanged" && e.InvolvedObject.Kind == "OpenGPUaaS" && e.InvolvedObject.UID == uid {
			n++
		}
	}
	return n
}

// bindMIGSwitcher makes gpu-admin a cluster administrator for the switch
// until the test ends: patch on the OpenGPUaaS cluster, and escalate on
// ClusterRoles (inert without create or update on roles).
func bindMIGSwitcher(t *testing.T) {
	t.Helper()
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: migSwitcher, Labels: map[string]string{migE2ELabel: migE2EValue}},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"opengpuaas"}, ResourceNames: []string{v1alpha1.OpenGPUaaSName}, Verbs: []string{"get", "patch"}},
			{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterroles"}, Verbs: []string{"escalate"}},
		}}
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: migSwitcher, Labels: map[string]string{migE2ELabel: migE2EValue}},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: migSwitcher},
		Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: adminTestUser}}}
	for _, obj := range []client.Object{role, binding} {
		if err := k8sClient.Create(opCtx(t), obj); err != nil {
			t.Fatalf("create %s: %v", obj.GetName(), err)
		}
	}
}

// setMIGParams writes the mode into the policy parameters as the operator
// renders it (and as make sim-mode does).
func setMIGParams(t *testing.T, mode string) {
	t.Helper()
	cm := &corev1.ConfigMap{}
	cm.Namespace, cm.Name = policyNamespace, policyParams
	body, _ := json.Marshal(map[string]any{"data": map[string]string{"migMode": mode,
		"migTechnologyPreviewAcknowledged": fmt.Sprint(mode == v1alpha1.MIGModeDynamic)}})
	if err := k8sClient.Patch(opCtx(t), cm, client.RawPatch(types.MergePatchType, body)); err != nil {
		t.Fatalf("set migMode %s: %v", mode, err)
	}
}

// simPoolModes is the inventory the scenario runs on, by the mode the
// simulated drivers are switched to: the pools of the install pool list
// (deploy/base, --pools and the policy parameter pools) and the mode each
// pool's driver is then detected at (hack/sim-driver/deploy/overlays; seen
// on a cluster that serves partitionable devices). Pools A and B carry a
// static MIG layout and pool C's class selects whole cards; in Dynamic the
// three drivers publish counters.
var simPoolModes = map[string]map[string]string{
	v1alpha1.MIGModeStatic: {
		"gpu-a.example.com": v1alpha1.MIGModeStatic,
		secondPool:          v1alpha1.MIGModeStatic,
		thirdPool:           v1alpha1.MIGModeNone,
	},
	v1alpha1.MIGModeDynamic: {
		"gpu-a.example.com": v1alpha1.MIGModeDynamic,
		secondPool:          v1alpha1.MIGModeDynamic,
		thirdPool:           v1alpha1.MIGModeDynamic,
	},
}

// allPoolsAligned fails unless every simulated pool is detected at its mode
// of simPoolModes[mode] with MIGModeMismatch False Aligned, polling while
// the drivers settle.
func allPoolsAligned(t *testing.T, mode string) {
	t.Helper()
	poll(t, 2*time.Minute, "every simulated GPUPool at its "+mode+" mode with MIGModeMismatch False", func(ctx context.Context) (bool, string) {
		var gps v1alpha1.GPUPoolList
		if err := k8sClient.List(ctx, &gps); err != nil {
			return false, err.Error()
		}
		return simPoolsState(gps.Items, simPoolModes[mode], "", "")
	})
}

// waitMIGHeld waits until every simulated pool detected at detected (the
// drivers still switched to detected) holds new reservations with reason,
// and every other one (whole GPUs, which fit either setting) stays False
// Aligned: the controller read the new setting.
func waitMIGHeld(t *testing.T, detected, reason string) {
	t.Helper()
	poll(t, 2*time.Minute, "every simulated "+detected+" GPUPool held ("+reason+")", func(ctx context.Context) (bool, string) {
		var gps v1alpha1.GPUPoolList
		if err := k8sClient.List(ctx, &gps); err != nil {
			return false, err.Error()
		}
		return simPoolsState(gps.Items, simPoolModes[detected], detected, reason)
	})
}

var migCardRE = regexp.MustCompile(`(?s)<section[^>]* id="mig".*?</section>`)

// migCardOf is the MIG card of the Settings page.
func migCardOf(t *testing.T, body string) string {
	t.Helper()
	card := migCardRE.FindString(body)
	if card == "" {
		t.Fatalf("the Settings page has no MIG card")
	}
	return card
}

// csrfOf reads the CSRF token of the session from the sign-out page, the
// one page that always holds a form (the Settings page writes nothing, and
// the header's Sign out is a link).
func csrfOf(t *testing.T, c *http.Client, host string) string {
	t.Helper()
	code, _, body, err := portalDo(c, http.MethodGet, host, portalSignOut, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET %s: %d (%v)", portalSignOut, code, err)
	}
	return pageForm(t, string(body), portalSignOut).fields.Get(csrfField)
}
