package controller

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// grantRights runs scripts/grant-rights.sh as cluster administrator with the
// kubectl that comes with the tests' API server; before, shell commands with
// $KUBECTL, runs ahead of each call whose arguments are $*.
func grantRights(t *testing.T, before string, args ...string) (out string, code int) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test the scripts: %v", err)
	}
	kubectl, err := filepath.Abs(filepath.Join(os.Getenv("KUBEBUILDER_ASSETS"), "kubectl"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	c := testCfg
	kubeconfig := filepath.Join(dir, "kubeconfig")
	if err := clientcmd.WriteToFile(clientcmdapi.Config{CurrentContext: "t",
		Contexts:  map[string]*clientcmdapi.Context{"t": {Cluster: "t", AuthInfo: "t"}},
		Clusters:  map[string]*clientcmdapi.Cluster{"t": {Server: c.Host, CertificateAuthorityData: c.CAData}},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{"t": {ClientCertificateData: c.CertData, ClientKeyData: c.KeyData}},
	}, kubeconfig); err != nil {
		t.Fatal(err)
	}
	oc := filepath.Join(dir, "oc")
	// The script waits a second between two questions; this API server answers at
	// once.
	if err := os.WriteFile(filepath.Join(dir, "sleep"), []byte("#!/usr/bin/env bash\nexec /bin/sleep 0.1\n"), 0o700); err != nil { //nolint:gosec // an executable stub of the test
		t.Fatal(err)
	}
	if err := os.WriteFile(oc, []byte("#!/usr/bin/env bash\n"+before+"\nexec \"$KUBECTL\" \"$@\"\n"), 0o700); err != nil { //nolint:gosec // an executable stub of the test
		t.Fatal(err)
	}
	script, _ := filepath.Abs(filepath.Join("..", "..", "scripts", "grant-rights.sh"))
	cmd := exec.CommandContext(t.Context(), bash, append([]string{filepath.ToSlash(script)}, args...)...) //nolint:gosec // the repository's script
	cmd.Env = append(os.Environ(), "OC="+filepath.ToSlash(oc), "KUBECTL="+filepath.ToSlash(kubectl), "KUBECONFIG="+kubeconfig, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	b, err := cmd.CombinedOutput()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatalf("grant-rights.sh did not run: %v", err)
	}
	return string(b), code
}

// installedForScript makes the suite's cluster one the script accepts: the
// controller's ServiceAccount, the type checks no controller-manager writes
// here, and no RoleBinding of the suite's own in the application namespace
// for the time of the test.
func installedForScript(t *testing.T) {
	t.Helper()
	ctx := testCtx(t)
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "opengpuaas", Name: "opengpuaas-controller"}}
	if err := adminClient.Create(ctx, sa); err == nil {
		t.Cleanup(func() { _ = adminClient.Delete(context.Background(), sa) })
	} else if !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	for _, name := range []string{"pods", "claims", "assignments", "quotas"} {
		var p admissionregistrationv1.ValidatingAdmissionPolicy
		if err := adminClient.Get(ctx, client.ObjectKey{Name: "controller-restrictions-" + name}, &p); err != nil {
			t.Fatal(err)
		}
		p.Status.ObservedGeneration, p.Status.TypeChecking = p.Generation, &admissionregistrationv1.TypeChecking{}
		if err := adminClient.Status().Update(ctx, &p); err != nil {
			t.Fatal(err)
		}
	}
	var bindings rbacv1.RoleBindingList
	if err := adminClient.List(ctx, &bindings, client.InNamespace("opengpuaas")); err != nil {
		t.Fatal(err)
	}
	for _, b := range bindings.Items {
		if slices.Contains([]string{"opengpuaas-controller-policy-params", "opengpuaas-controller-billing"}, b.Name) {
			continue
		}
		if err := adminClient.Delete(ctx, &b); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			b.ObjectMeta = metav1.ObjectMeta{Namespace: b.Namespace, Name: b.Name, Labels: b.Labels}
			if err := adminClient.Create(context.Background(), &b); err != nil {
				t.Errorf("put the RoleBinding %s back: %v", b.Name, err)
			}
		})
	}
}

// TestGrantRightsScript runs the script on a real API server: what it finds,
// what it wants proven, what it creates and takes away, that its question to the API counts the
// groups of the controller's account, and that it deletes nothing but what it
// read.
func TestGrantRightsScript(t *testing.T) {
	installedForScript(t)
	// The scripts' runs together take longer than testCtx's 30 seconds.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	ns := newNamespaceWithoutPools(t, false)
	ds := stackDaemonSet("dra-gpu", "")
	labels := map[string]string{"app": "dra-gpu"}
	ds.Namespace, ds.Generation = ns, 0
	ds.Spec.Selector, ds.Spec.Template.Labels = &metav1.LabelSelector{MatchLabels: labels}, labels
	ds.Spec.Template.Spec.ServiceAccountName = "dra"
	ds.Spec.Template.Spec.Containers = []corev1.Container{{Name: "gpus", Image: testImage, SecurityContext: &corev1.SecurityContext{Privileged: new(true)}, Command: []string{"bash", "-c"}, Args: []string{"set -e\nexec gpu-kubelet-plugin -v 4"},
		VolumeMounts: []corev1.VolumeMount{{Name: "plugins", MountPath: "/plugins"}}}}
	ds.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "plugins", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/lib/kubelet/plugins"}}}}
	if err := adminClient.Create(ctx, ds); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{GenerateName: "dra-gpu-", Namespace: ns,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ds, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))}}, Spec: ds.Spec.Template.Spec}
	createPod(t, pod)
	pod.Status.Phase = corev1.PodRunning
	if err := adminClient.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: ns, Name: "opengpuaas-plugin-reader"}
	there := func() (role, binding bool) {
		t.Helper()
		errRole, errBinding := adminClient.Get(testCtx(t), key, &rbacv1.Role{}), adminClient.Get(testCtx(t), key, &rbacv1.RoleBinding{})
		if client.IgnoreNotFound(errRole) != nil || client.IgnoreNotFound(errBinding) != nil {
			t.Fatal(errRole, errBinding)
		}
		return errRole == nil, errBinding == nil
	}
	expect := func(what, before string, wantCode int, wantRole, wantBinding bool, args ...string) string {
		t.Helper()
		out, code := grantRights(t, before, args...)
		if role, binding := there(); code != wantCode || role != wantRole || binding != wantBinding {
			t.Fatalf("%s: exit %d, Role %v, RoleBinding %v; want %d, %v, %v\n%s", what, code, role, binding, wantCode, wantRole, wantBinding, out)
		}
		return out
	}

	// Found by its pod, but not proven: the command names it.
	out := expect("no policy for its account", "", 3, false, false, "opengpuaas")
	named := regexp.MustCompile(`scripts/grant-rights\.sh (--daemonset ` + ns + `/dra-gpu@\S+ opengpuaas)`).FindStringSubmatch(out)
	if named == nil || !strings.Contains(out, "no admission policy on ResourceSlices") {
		t.Fatalf("no command for the plugin, or not the reason:\n%s", out)
	}
	create := strings.Fields(named[1])
	account := "system:serviceaccount:" + ns + ":dra"
	admin := func(o client.Object) {
		t.Helper()
		if err := adminClient.Create(testCtx(t), o); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.IgnoreNotFound(adminClient.Delete(context.Background(), o)) })
	}
	fail := admissionregistrationv1.Fail
	admin(&admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: ns}, Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
		FailurePolicy: &fail,
		MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Operations: []admissionregistrationv1.OperationType{"CREATE", "UPDATE", "DELETE"},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{"resource.k8s.io"}, APIVersions: []string{"v1", "v1beta1", "v1beta2"}, Resources: []string{"resourceslices"}}}}}},
		MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "isRestrictedUser", Expression: `request.userInfo.username == "` + account + `"`}},
		Validations:     []admissionregistrationv1.Validation{{Expression: "true"}}}})
	admin(&admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: ns},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: ns, ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}}})
	// Nobody has this right by default.
	if out := expect("no right on ResourceSlices", "", 3, false, false, "opengpuaas"); !strings.Contains(out, "may not create ResourceSlices") {
		t.Fatalf("an account without a right:\n%s", out)
	}
	admin(&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: ns}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{"resource.k8s.io"}, Resources: []string{"resourceslices"}, Verbs: []string{"create"}}}})
	// Through a group of the account: the API counts it.
	admin(&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: ns}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: ns},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:serviceaccounts:" + ns}}})
	expect("print", "", 0, false, false, "--print", "opengpuaas")
	// The groups the script asks for, those of an account nobody made and those
	// of an OpenShift login, count in the API's answer.
	admin(&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "pods-of-all"}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"create"}}}})
	for _, group := range []string{"system:serviceaccounts:" + ns, "system:authenticated:oauth"} {
		editors := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "editors"}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "pods-of-all"},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: group}}}
		if err := adminClient.Create(testCtx(t), editors); err != nil {
			t.Fatal(err)
		}
		if out := expect("a namespace open to "+group, "", 3, false, false, "opengpuaas"); !strings.Contains(out, "may create pods in "+ns) {
			t.Errorf("not the reason:\n%s", out)
		}
		if err := adminClient.Delete(testCtx(t), editors); err != nil {
			t.Fatal(err)
		}
	}
	expect("create", "", 0, true, true, "opengpuaas")
	// As the controller itself, not as the script asks.
	if err := clientAs(t, controllerIdentity).Get(ctx, client.ObjectKeyFromObject(ds), &appsv1.DaemonSet{}); err != nil {
		t.Errorf("the controller with the right: %v", err)
	}
	expect("again", "", 0, true, true, create...)
	expect("remove", "", 0, false, false, "--remove", "opengpuaas")
	if err := clientAs(t, controllerIdentity).Get(ctx, client.ObjectKeyFromObject(ds), &appsv1.DaemonSet{}); !apierrors.IsForbidden(err) {
		t.Errorf("the controller after --remove: %v, want forbidden", err)
	}

	// Another grant through a group of the account: the API counts it in its
	// answer, so the Role stays until it is gone.
	wide := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "wide"},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{"apps"}, Resources: []string{"daemonsets"}, Verbs: []string{"get"}}}}
	if err := adminClient.Create(ctx, wide); err != nil {
		t.Fatal(err)
	}
	const group = "system:serviceaccounts:opengpuaas" // the tests with the fake cluster have the others
	expect("create", "", 0, true, true, create...)
	b := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "wide"}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "wide"},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: group}}}
	if err := adminClient.Create(testCtx(t), b); err != nil {
		t.Fatal(err)
	}
	if out := expect("remove with a grant to "+group, "", 1, true, false, "--remove", "opengpuaas"); !strings.Contains(out, "last answer: yes") {
		t.Errorf("the API's answer does not count the group %s:\n%s", group, out)
	}
	if err := adminClient.Delete(testCtx(t), b); err != nil {
		t.Fatal(err)
	}
	expect("a Role left over", "", 1, true, false, create...)
	expect("remove", "", 0, false, false, "--remove", "opengpuaas")

	// The API server honours the UID and the version in the deletion.
	const deletes = `case "$*" in *"/roles/opengpuaas-plugin-reader"*) `
	expect("create", "", 0, true, true, create...)
	if out := expect("a changed Role", deletes+`"$KUBECTL" annotate role opengpuaas-plugin-reader -n `+ns+` changed=1 >&2 ;; esac`, 1, true, false,
		"--remove", "opengpuaas"); !strings.Contains(out, "Conflict") {
		t.Errorf("not refused as a conflict:\n%s", out)
	}
	if out := expect("a Role made again", deletes+`"$KUBECTL" delete role opengpuaas-plugin-reader -n `+ns+` >&2; "$KUBECTL" create role opengpuaas-plugin-reader -n `+ns+
		` --verb=get --resource=daemonsets.apps --resource-name=dra-gpu >&2 ;; esac`, 1, true, false, "--remove", "opengpuaas"); !strings.Contains(out, "Conflict") {
		t.Errorf("not refused as a conflict:\n%s", out)
	}
}
