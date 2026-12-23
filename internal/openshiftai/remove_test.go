//go:build envtest

package openshiftai_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
	"github.com/fwissem/opengpuaas/internal/openshiftai"
)

// TestScriptsRemoveOnlyOurs runs what install.sh and uninstall.sh share to
// remove the option (scripts/openshift-ai.sh) with a real client against
// the API server, which knows no ServiceMonitor: the stubs of the scripts'
// own tests cannot show that the question asked of the cluster is answered
// as the script reads it.
func TestScriptsRemoveOnlyOurs(t *testing.T) {
	ctx := t.Context()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		t.Fatal(err)
	}
	user, err := testEnv.AddUser(envtest.User{Name: "script", Groups: []string{"system:masters"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	config, err := user.KubeConfig()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		"kubeconfig": string(config),
		// The first look that finds no reservation with a profile waits for
		// the late writer (below) before it is answered.
		"oc": `#!/bin/bash
d="$(dirname "$0")"
if [ "$1 $2" = "get gpureservations.opengpuaas.io" ] && [ ! -e "$d/wrote" ]; then
  out="$("$KUBECTL" "$@")" || exit 1
  if [ -z "$out" ]; then
    : > "$d/looked"
    until [ -e "$d/wrote" ]; do sleep 0.1; done
  fi
  printf '%s' "$out"
  exit 0
fi
exec "$KUBECTL" "$@"
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil { //nolint:gosec // the test's own client and its configuration
			t.Fatal(err)
		}
	}
	path, err := filepath.Abs(filepath.Join("..", "..", "scripts", "openshift-ai.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script := func(command string) (string, error) {
		cmd := exec.CommandContext(ctx, bash, "-c", `set -u; . "$1"; `+command, "remove", filepath.ToSlash(path)) //nolint:gosec // the test's own commands
		cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"KUBECTL="+filepath.ToSlash(kubectl), "KUBECONFIG="+filepath.Join(dir, "kubeconfig"))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	try := func(ns string) (string, error) { return script("oa_load && oa_remove " + ns) }
	remove := func(ns string) string {
		t.Helper()
		out, err := try(ns)
		if err != nil {
			t.Fatalf("remove: %v\n%s", err, out)
		}
		return out
	}

	if err := namespace(ctx, "opengpuaas", false); err != nil {
		t.Fatal(err)
	}
	var objs, policies []*unstructured.Unstructured
	for _, file := range []string{"policy-workbenches.yaml", "policy-model-servers.yaml", "policy-llm-services.yaml", "helper.yaml", "webhook.yaml", "controller-profiles.yaml"} {
		docs, err := documents(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range docs {
			switch {
			case strings.HasPrefix(file, "policy-"): // there since TestMain
				policies = append(policies, u)
			case u.GetKind() == "ServiceMonitor":
				continue
			default:
				if u.GetKind() == "Service" {
					u.SetLabels(map[string]string{"app": "somebody-elses"})
				}
				if err := kube.Create(ctx, u.DeepCopy()); err != nil {
					t.Fatalf("%s %s: %v", u.GetKind(), u.GetName(), err)
				}
			}
			objs = append(objs, u)
		}
	}
	t.Cleanup(func() {
		for _, u := range policies {
			if err := kube.Create(context.Background(), u); err != nil && !apierrors.IsAlreadyExists(err) {
				t.Errorf("put %s %s back: %v", u.GetKind(), u.GetName(), err)
			}
		}
	})
	left := func() []string {
		t.Helper()
		var out []string
		for _, u := range objs {
			live := &unstructured.Unstructured{}
			live.SetGroupVersionKind(u.GroupVersionKind())
			err := kube.Get(ctx, client.ObjectKeyFromObject(u), live)
			if err == nil && live.GetDeletionTimestamp() == nil {
				out = append(out, u.GetKind()+"/"+u.GetName())
			} else if err != nil && !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
		}
		return out
	}
	if n := len(left()); n != 18 {
		t.Fatalf("%d objects before, want 18", n)
	}

	if out := remove("gpu-x"); !strings.Contains(out, "serves the namespace opengpuaas") || len(left()) != 18 {
		t.Errorf("for another namespace: %d objects left\n%s", len(left()), out)
	}

	// A reservation whose profile is offered, and the controller's part: some
	// time after the switch is off, the profile is disabled and its name goes.
	params := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "opengpuaas", Name: "opengpuaas-policy-params"},
		Data: map[string]string{hwprofile.ParamProfiles: "true", "teamLabel": teamLabel}}
	if err := kube.Create(ctx, params); err != nil {
		t.Fatal(err)
	}
	size := resource.MustParse("20Gi")
	offered := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "opengpuaas", Name: "offered"},
		Spec:       v1alpha1.GPUReservationSpec{Pool: "gpu-a.example.com", Memory: &size, Duration: &metav1.Duration{Duration: time.Hour}, OpenShiftAI: true},
	}
	if err := kube.Create(ctx, offered); err != nil {
		t.Fatal(err)
	}
	offered.Status.OpenShiftAIProfile = "gpur-offered"
	if err := kube.Status().Update(ctx, offered); err != nil {
		t.Fatal(err)
	}
	// The late writer: a controller that has not read the switch yet makes a
	// profile right after the script found none.
	if err := namespace(ctx, "late-writer", true); err != nil {
		t.Fatal(err)
	}
	late := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "late-writer", Name: "late"}, Spec: *offered.Spec.DeepCopy()}
	if err := kube.Create(ctx, late); err != nil {
		t.Fatal(err)
	}
	late.Status.Phase, late.Status.ClaimName = v1alpha1.PhaseReserved, "gpur-late"
	if err := kube.Status().Update(ctx, late); err != nil {
		t.Fatal(err)
	}
	controller := as(t, controllerUser)
	keep := func(on bool) error { // one pass of the controller, its status stored
		_, err := hwprofile.Keep(ctx, controller, late, late.Status.OpenShiftAIProfile,
			hwprofile.Offer{On: on, PoolOpen: ptr.To(true), Kueue: ptr.To(false)}, nil)
		return errors.Join(err, kube.Status().Update(ctx, late))
	}
	hooked := func() error {
		return kube.Get(ctx, client.ObjectKey{Name: "opengpuaas-openshift-ai"}, &admissionregistrationv1.MutatingWebhookConfiguration{})
	}
	wrote := make(chan string, 1)
	go func() {
		for ctx.Err() == nil {
			time.Sleep(50 * time.Millisecond)
			if _, err := os.Stat(filepath.Join(dir, "looked")); err == nil {
				break
			}
		}
		named, made := keep(true), keep(true)
		_ = os.WriteFile(filepath.Join(dir, "wrote"), nil, 0o600)
		for hooked() == nil && ctx.Err() == nil {
			time.Sleep(50 * time.Millisecond)
		}
		// It has read the switch by now.
		wrote <- fmt.Sprintf("named %v, refused %v, taken back %v", named, made != nil && strings.Contains(made.Error(), hwprofile.OffRefusal), keep(false))
	}()
	during := make(chan string, 1)
	go func() {
		for ctx.Err() == nil {
			time.Sleep(100 * time.Millisecond)
			if err := kube.Get(ctx, client.ObjectKeyFromObject(params), params); err != nil || params.Data[hwprofile.ParamProfiles] != "false" {
				continue
			}
			time.Sleep(6 * time.Second) // one question of the script is answered with the profile
			live := objs[indexOf(objs, "MutatingWebhookConfiguration")].DeepCopy()
			err := kube.Get(ctx, client.ObjectKeyFromObject(live), live)
			offered.Status.OpenShiftAIProfile = ""
			during <- fmt.Sprintf("webhook %v, status %v", err, kube.Status().Update(ctx, offered))
			return
		}
		during <- "the switch never went off"
	}()

	// Every target of an object is asked for, as the cluster stores it. A
	// second one that is a URL, or a group, stops before anything goes, the
	// profiles too; a second one of this namespace changes nothing.
	hook, grant := &admissionregistrationv1.MutatingWebhookConfiguration{}, &rbacv1.ClusterRoleBinding{}
	for _, o := range []client.Object{hook, grant} {
		if err := kube.Get(ctx, client.ObjectKey{Name: "opengpuaas-openshift-ai"}, o); err != nil {
			t.Fatal(err)
		}
	}
	update := func(o client.Object) {
		t.Helper()
		if err := kube.Update(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	stops := func(what, says string) {
		t.Helper()
		if out, err := try("opengpuaas"); err == nil || !strings.Contains(out, says) || len(left()) != 18 {
			t.Errorf("%s: %v, %d objects left, want a stop with %q and all 18\n%s", what, err, len(left()), says, out)
		}
	}
	second := *hook.Webhooks[0].DeepCopy()
	second.Name = "second.example.com"
	second.ClientConfig = admissionregistrationv1.WebhookClientConfig{URL: ptr.To("https://second.example.com/")}
	hook.Webhooks = append(hook.Webhooks, second)
	update(hook)
	stops("a second webhook with a URL", "MutatingWebhookConfiguration/opengpuaas-openshift-ai (opengpuaas (url))")
	hook.Webhooks[1].ClientConfig = hook.Webhooks[0].ClientConfig
	update(hook)
	grant.Subjects = append(grant.Subjects, rbacv1.Subject{Kind: "Group", APIGroup: rbacv1.GroupName, Name: "somebody"})
	update(grant)
	stops("a binding for a group too", "ClusterRoleBinding/opengpuaas-openshift-ai (opengpuaas (Group))")
	grant.Subjects[1] = rbacv1.Subject{Kind: "ServiceAccount", Name: "second", Namespace: "opengpuaas"}
	update(grant)
	// A binding that binds another policy than its own, and one of ours whose
	// labels somebody took off: our policy would go from under it.
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := kube.Get(ctx, client.ObjectKey{Name: "openshift-ai-workbenches"}, binding); err != nil {
		t.Fatal(err)
	}
	labels := binding.Labels
	binding.Spec.PolicyName = "somebody-elses"
	update(binding)
	stops("a binding of another policy", "ValidatingAdmissionPolicyBinding/openshift-ai-workbenches (binds ValidatingAdmissionPolicy/somebody-elses)")
	binding.Labels = nil
	for _, policy := range []string{"openshift-ai-model-servers", binding.Name} {
		binding.Spec.PolicyName = policy
		update(binding)
		stops("a binding without our labels", "ValidatingAdmissionPolicyBinding/openshift-ai-workbenches binds ValidatingAdmissionPolicy/"+policy)
	}
	binding.Labels = labels
	update(binding)

	out := remove("opengpuaas")
	if got := <-during; got != "webhook <nil>, status <nil>" {
		t.Errorf("while a profile was offered: %s", got)
	}
	if got := <-wrote; got != "named <nil>, refused true, taken back <nil>" {
		t.Errorf("the late writer: %s", got)
	}
	profile := &unstructured.Unstructured{}
	profile.SetGroupVersionKind(hwprofile.GroupVersionKind)
	if err := kube.Get(ctx, client.ObjectKey{Namespace: "late-writer", Name: "gpur-late"}, profile); !apierrors.IsNotFound(err) {
		t.Errorf("OpenShift AI offers the late profile, and no helper attaches its GPU: %v, %v", err, profile.GetAnnotations())
	}
	if params.Data["teamLabel"] != teamLabel {
		t.Errorf("the other parameters changed: %v", params.Data)
	}
	if got := left(); len(got) != 1 || got[0] != "Service/opengpuaas-openshift-ai" {
		t.Errorf("left %v, want only the Service that is not ours\n%s", got, out)
	}
	if !strings.Contains(out, "Service/opengpuaas-openshift-ai has a name of the OpenShift AI option but not its labels") {
		t.Errorf("the Service that stays is not named:\n%s", out)
	}
	webhook, right, bindings := strings.Index(out, "delete MutatingWebhookConfiguration/"), strings.Index(out, "delete ClusterRoleBinding/opengpuaas-controller-openshift-ai"), strings.Index(out, "delete ValidatingAdmissionPolicyBinding/")
	if webhook < 0 || right < webhook || bindings < right {
		t.Errorf("want the webhook configuration, the controller's right, then the policies' bindings:\n%s", out)
	}
	if err := kube.Delete(ctx, objs[indexOf(objs, "Service")].DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if out := remove("opengpuaas"); !strings.Contains(out, "is not installed") {
		t.Errorf("with nothing left:\n%s", out)
	}

	// The look at the profiles: those of a reservation that are offered, by
	// their owner, also when somebody took the product's label off.
	for name, change := range map[string]func(u *unstructured.Unstructured){
		"gpur-mine": func(*unstructured.Unstructured) {},
		"gpur-disabled": func(u *unstructured.Unstructured) {
			u.SetAnnotations(map[string]string{hwprofile.DisabledAnnotation: "true"})
		},
		"by-hand": func(u *unstructured.Unstructured) { u.SetOwnerReferences(nil) },
		"of-a-pod": func(u *unstructured.Unstructured) {
			u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: "p", UID: "u", Controller: ptr.To(true)}})
		},
	} {
		u := hwprofile.Probe()
		u.SetNamespace("late-writer")
		u.SetName(name)
		u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation", Name: "late", UID: late.UID, Controller: ptr.To(true)}})
		change(u)
		if err := kube.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = kube.Delete(context.Background(), u) })
	}
	if got, err := script("oa_unnamed"); err != nil || strings.TrimSpace(got) != "late-writer/gpur-mine" {
		t.Errorf("the profiles that are offered: %v, %q", err, got)
	}

	// The option off, then another profile: nobody is left to take the claim
	// out, so the workbench keeps the GPU until its reservation ends, as
	// docs/install.md says; with the option on, the change frees it
	// (TestLifeOfAWorkbench).
	wb := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubeflow.org/v1", "kind": "Notebook",
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"resourceClaims": []any{map[string]any{"name": openshiftai.EntryName, "resourceClaimName": "gpur-x"}},
			"containers":     []any{map[string]any{"name": "wb", "resources": map[string]any{"claims": []any{map[string]any{"name": openshiftai.EntryName}}}}},
		}}},
	}}
	wb.SetNamespace("ready")
	wb.SetName("wb")
	wb.SetAnnotations(map[string]string{openshiftai.ProfileNameAnnotation: "gpur-x"})
	if err := kube.Create(ctx, wb); err != nil {
		t.Fatal(err)
	}
	wb.SetAnnotations(map[string]string{openshiftai.ProfileNameAnnotation: "default-profile"})
	// The API server goes on applying a deleted policy for a moment.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		err := kube.Update(ctx, wb)
		if err == nil {
			break
		}
		if !apierrors.IsForbidden(err) || time.Now().After(deadline) {
			t.Fatalf("another profile once the option is off: %v", err)
		}
	}
	claims, _, _ := unstructured.NestedSlice(wb.Object, "spec", "template", "spec", "resourceClaims")
	if len(claims) != 1 {
		t.Errorf("the workbench's claims %v, want its reservation's: if something frees it now, correct docs/install.md", claims)
	}
}

func indexOf(objs []*unstructured.Unstructured, kind string) int {
	for i, u := range objs {
		if u.GetKind() == kind {
			return i
		}
	}
	return -1
}
