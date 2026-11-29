// Package operatorenvtest runs the operator against a local kube-apiserver
// (envtest). It lives under internal/controller so that make test-envtest
// runs it and make test-unit, which needs no API server, leaves it out.
//
// The operator runs with exactly the rights of its ClusterServiceVersion
// (operator.OperatorRules), impersonating its ServiceAccount, so the API
// server's RBAC escalation prevention checks that those rights suffice to
// create every role of the application. Route, OAuthClient and
// ServiceMonitor are served by minimal CRDs (testdata), since envtest has no
// OpenShift API server; there is no kube-controller-manager either, so the
// tests mark the Deployments rolled out and finalize the namespace.
package operatorenvtest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/operator"
)

const (
	appNS        = operator.DefaultNamespace
	operatorNS   = "dra-gpu-portal-operator"
	operatorUser = "system:serviceaccount:" + operatorNS + ":dra-gpu-portal-operator"
	clientSecret = "envtest-client-secret-value"
	routeHost    = "gpu-portal.apps.example.com"
	poolA        = "gpu-a.example.com"
	poolB        = "gpu-b.example.com"
	poolC        = "gpu-c.example.com"
	digestApp    = "registry.example.com/dra-gpu-portal@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	digestProxy  = "registry.example.com/ose-oauth-proxy-rhel9@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	digestAlloc  = "registry.example.com/ubi9/ubi-micro@sha256:3333333333333333333333333333333333333333333333333333333333333333"
)

var (
	admin     client.Client
	opClient  client.Client
	clientset *kubernetes.Clientset
	rec       *operator.Reconciler
	ctx       = context.Background()
	crKey     = types.NamespacedName{Name: v1alpha1.DRAGPUPortalName}
)

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	env := &envtest.Environment{
		BinaryAssetsDirectory: os.Getenv("KUBEBUILDER_ASSETS"),
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "deploy", "base", "crd"),
			"testdata",
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start envtest (is KUBEBUILDER_ASSETS set?): %v\n", err)
		return 1
	}
	defer func() {
		if err := env.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "stop envtest: %v\n", err)
		}
	}()
	if err := setup(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "setup: %v\n", err)
		return 1
	}
	return m.Run()
}

func setup(cfg *rest.Config) error {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, resourcev1.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			return err
		}
	}
	var err error
	if admin, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	if clientset, err = kubernetes.NewForConfig(cfg); err != nil {
		return err
	}
	// The operator's rights, as OLM grants them from the CSV.
	rules, err := operator.OperatorRules()
	if err != nil {
		return err
	}
	for _, obj := range []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: operatorNS}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: operator.OperatorClusterRoleName}, Rules: rules},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: operator.OperatorClusterRoleName},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: operator.OperatorClusterRoleName},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: operatorUser}},
		},
		&resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: poolA}},
		&resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: poolB}},
	} {
		if err := admin.Create(ctx, obj); err != nil {
			return fmt.Errorf("create %T %s: %w", obj, obj.GetName(), err)
		}
	}
	opCfg := rest.CopyConfig(cfg)
	opCfg.Impersonate = rest.ImpersonationConfig{
		UserName: operatorUser,
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + operatorNS, "system:authenticated"},
	}
	if opClient, err = client.New(opCfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	ctrl.SetLogger(logr.Discard())
	rec = &operator.Reconciler{
		Client:            opClient,
		Kube:              operator.NewKube(opClient, opClient),
		Images:            operator.Images{Application: digestApp, OAuthProxy: digestProxy, AllocationPod: digestAlloc},
		OperatorNamespace: operatorNS,
	}
	return nil
}

func reconcile(t *testing.T) ctrl.Result {
	t.Helper()
	res, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: crKey})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return res
}

func getCR(t *testing.T) *v1alpha1.DRAGPUPortal {
	t.Helper()
	var cr v1alpha1.DRAGPUPortal
	if err := admin.Get(ctx, crKey, &cr); err != nil {
		t.Fatal(err)
	}
	return &cr
}

func condition(t *testing.T, typ string) *metav1.Condition {
	t.Helper()
	return meta.FindStatusCondition(getCR(t).Status.Conditions, typ)
}

// markRolledOut does what the Deployment controller would.
func markRolledOut(t *testing.T) {
	t.Helper()
	for _, name := range []string{operator.ControllerDeployment, operator.PortalDeployment, operator.ProxyDeployment} {
		var d appsv1.Deployment
		if err := admin.Get(ctx, client.ObjectKey{Namespace: appNS, Name: name}, &d); err != nil {
			t.Fatal(err)
		}
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		if err := admin.Status().Update(ctx, &d); err != nil {
			t.Fatal(err)
		}
	}
}

func deploymentArgs(t *testing.T, name string) map[string]string {
	t.Helper()
	var d appsv1.Deployment
	if err := admin.Get(ctx, client.ObjectKey{Namespace: appNS, Name: name}, &d); err != nil {
		t.Fatal(err)
	}
	m := map[string]string{"image": d.Spec.Template.Spec.Containers[0].Image}
	for _, a := range d.Spec.Template.Spec.Containers[0].Args {
		k, v, _ := strings.Cut(a, "=")
		m[k] = v
	}
	return m
}

func params(t *testing.T) map[string]string {
	t.Helper()
	var cm corev1.ConfigMap
	if err := admin.Get(ctx, client.ObjectKey{Namespace: appNS, Name: operator.PolicyParamsConfigMap}, &cm); err != nil {
		t.Fatal(err)
	}
	return cm.Data
}

// policyLiteral returns the expression of a variable of a policy.
func policyLiteral(t *testing.T, policy, variable string) string {
	t.Helper()
	var vap admissionregistrationv1.ValidatingAdmissionPolicy
	if err := admin.Get(ctx, client.ObjectKey{Name: policy}, &vap); err != nil {
		t.Fatal(err)
	}
	for _, v := range vap.Spec.Variables {
		if v.Name == variable {
			return v.Expression
		}
	}
	t.Fatalf("policy %s has no variable %s", policy, variable)
	return ""
}

func celList(items ...string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

func exists(t *testing.T, obj client.Object, key client.ObjectKey) bool {
	t.Helper()
	err := admin.Get(ctx, key, obj)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func unstr(apiVersion, kind string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	return u
}

func rv(t *testing.T, obj client.Object) int {
	t.Helper()
	n, err := strconv.Atoi(obj.GetResourceVersion())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestOperatorLifecycle installs, reconfigures and removes the application
// through the DRAGPUPortal, in that order.
func TestOperatorLifecycle(t *testing.T) {
	steps := []struct {
		name string
		fn   func(*testing.T)
	}{
		{"install", testInstall},
		{"pool change applies arguments, ConfigMap and policies together", testPoolChange},
		{"deletion refused while a GPUAssignment exists", testDeleteRefused},
		{"deletion in order", testDeleteInOrder},
	}
	for _, s := range steps {
		start := time.Now()
		if !t.Run(s.name, s.fn) {
			t.Fatalf("step %q failed; later steps depend on it", s.name)
		}
		t.Logf("%s: %s", s.name, time.Since(start).Round(time.Millisecond))
	}
}

func testInstall(t *testing.T) {
	// What the administrator creates first: the namespace and the two Secrets.
	for _, obj := range []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: appNS}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: operator.DefaultSessionSecret}, StringData: map[string]string{"session_secret": "envtest-session"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: operator.DefaultOAuthClientSecret}, StringData: map[string]string{"client_secret": clientSecret}},
		&v1alpha1.DRAGPUPortal{
			ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.DRAGPUPortalName},
			Spec:       v1alpha1.DRAGPUPortalSpec{Pools: []string{poolA, poolB}, Route: v1alpha1.DRAGPUPortalRoute{Host: routeHost}},
		},
	} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("create %s: %v", obj.GetName(), err)
		}
	}
	// The CRD refuses a second instance.
	other := &v1alpha1.DRAGPUPortal{ObjectMeta: metav1.ObjectMeta{Name: "second"}, Spec: v1alpha1.DRAGPUPortalSpec{Pools: []string{poolA}}}
	if err := admin.Create(ctx, other); err == nil || !strings.Contains(err.Error(), "named cluster") {
		t.Fatalf("a DRAGPUPortal named second was accepted: %v", err)
	}
	cr := getCR(t)
	if cr.Spec.OptInLabel != operator.DefaultOptInLabel || cr.Spec.Namespace != appNS || cr.Spec.MaxDuration == nil {
		t.Fatalf("CRD defaults not applied: %+v", cr.Spec)
	}

	if res := reconcile(t); res.RequeueAfter == 0 {
		t.Fatalf("first reconcile did not wait for the rollout: %+v", res)
	}
	if c := condition(t, operator.ConditionFor(operator.PartDeployments)); c == nil || c.Reason != "RollingOut" {
		t.Fatalf("Deployments condition %+v", c)
	}
	// The policies and their bindings were written before the Deployments.
	var dep appsv1.Deployment
	var binding admissionregistrationv1.ValidatingAdmissionPolicyBinding
	if !exists(t, &dep, client.ObjectKey{Namespace: appNS, Name: operator.ControllerDeployment}) ||
		!exists(t, &binding, client.ObjectKey{Name: "controller-restrictions-pods"}) {
		t.Fatal("controller Deployment or policy binding missing")
	}
	if rv(t, &binding) > rv(t, &dep) {
		t.Errorf("the controller Deployment (resourceVersion %s) was written before its policy binding (%s)", dep.ResourceVersion, binding.ResourceVersion)
	}

	markRolledOut(t)
	if res := reconcile(t); res.RequeueAfter < time.Minute {
		t.Fatalf("second reconcile %+v, want the resync", res)
	}
	cr = getCR(t)
	if c := meta.FindStatusCondition(cr.Status.Conditions, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("not Ready: %+v", cr.Status.Conditions)
	}
	for _, p := range operator.InstallOrder {
		if c := meta.FindStatusCondition(cr.Status.Conditions, operator.ConditionFor(p)); c == nil || c.Status != metav1.ConditionTrue {
			t.Errorf("%s: %+v", p, c)
		}
	}
	if cr.Status.Namespace != appNS || cr.Status.RouteHost != routeHost || !slices.Equal(cr.Status.ObservedPools, []string{poolA, poolB}) {
		t.Errorf("status %+v", cr.Status)
	}
	if !slices.Contains(cr.Finalizers, operator.Finalizer) {
		t.Errorf("finalizers %v", cr.Finalizers)
	}
	if data, _ := yaml.Marshal(cr); strings.Contains(string(data), clientSecret) {
		t.Error("the client secret appears in the DRAGPUPortal")
	}

	var ns corev1.Namespace
	if !exists(t, &ns, client.ObjectKey{Name: appNS}) || ns.Labels["pod-security.kubernetes.io/enforce"] != "restricted" || ns.Labels["openshift.io/cluster-monitoring"] != "true" {
		t.Errorf("namespace labels %v", ns.Labels)
	}
	for _, name := range []string{"dra-gpu-portal-controller", "dra-gpu-portal-portal", "gaas-admin", "dra-gpu-portal-gpuassignments-edit", "dra-gpu-portal-gpuassignments-view", "dra-gpu-portal-metrics-reader"} {
		if !exists(t, &rbacv1.ClusterRole{}, client.ObjectKey{Name: name}) {
			t.Errorf("ClusterRole %s missing", name)
		}
	}
	var crb rbacv1.ClusterRoleBinding
	if !exists(t, &crb, client.ObjectKey{Name: "dra-gpu-portal-controller"}) || crb.Subjects[0].Namespace != appNS {
		t.Errorf("controller ClusterRoleBinding %+v", crb.Subjects)
	}
	var vaps admissionregistrationv1.ValidatingAdmissionPolicyList
	var bindings admissionregistrationv1.ValidatingAdmissionPolicyBindingList
	if err := admin.List(ctx, &vaps); err != nil {
		t.Fatal(err)
	}
	if err := admin.List(ctx, &bindings); err != nil {
		t.Fatal(err)
	}
	if len(vaps.Items) != 12 || len(bindings.Items) != 12 {
		t.Errorf("%d policies and %d bindings, want 12 of each", len(vaps.Items), len(bindings.Items))
	}
	c := deploymentArgs(t, operator.ControllerDeployment)
	if c["--pools"] != poolA+","+poolB || c["image"] != digestApp || c["--allocation-pod-image"] != digestAlloc {
		t.Errorf("controller args %v", c)
	}
	if p := deploymentArgs(t, operator.ProxyDeployment); p["image"] != digestProxy {
		t.Errorf("proxy image %s", p["image"])
	}
	if got := policyLiteral(t, "controller-restrictions-claims", "pools"); got != celList(poolA, poolB) {
		t.Errorf("controller-restrictions-claims pools %s", got)
	}
	if got := params(t)["pools"]; got != poolA+","+poolB {
		t.Errorf("parameter pools %s", got)
	}
	oc := unstr("oauth.openshift.io/v1", "OAuthClient")
	if !exists(t, oc, client.ObjectKey{Name: operator.OAuthClientName}) {
		t.Fatal("OAuthClient missing")
	}
	if oc.Object["secret"] != clientSecret {
		t.Error("the OAuthClient does not carry the client secret of the Secret")
	}
	if uris, _, _ := unstructured.NestedStringSlice(oc.Object, "redirectURIs"); !slices.Equal(uris, []string{"https://" + routeHost + "/oauth/callback"}) {
		t.Errorf("redirectURIs %v", uris)
	}
	route := unstr("route.openshift.io/v1", "Route")
	if !exists(t, route, client.ObjectKey{Namespace: appNS, Name: operator.RouteName}) {
		t.Fatal("Route missing")
	}
	var pub corev1.ConfigMap
	if !exists(t, &pub, client.ObjectKey{Namespace: appNS, Name: operator.PublicURLConfigMap}) || pub.Data["publicURL"] != "https://"+routeHost {
		t.Errorf("public URL %v", pub.Data)
	}
	sm := unstr("monitoring.coreos.com/v1", "ServiceMonitor")
	if !exists(t, sm, client.ObjectKey{Namespace: appNS, Name: "dra-gpu-portal-controller"}) {
		t.Error("ServiceMonitor missing")
	}
}

func testPoolChange(t *testing.T) {
	// Keys other managers own: the controller's sizes, the administrators'
	// whole-card marking and move interval.
	patch := []byte(`{"data":{"sizes.gpu-a.example.com":"10Gi","fullCardOnly.gpu-b.example.com":"GPU-B-1","moveInterval":"10m"}}`)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: operator.PolicyParamsConfigMap}}
	if err := admin.Patch(ctx, cm, client.RawPatch(types.MergePatchType, patch), client.FieldOwner("administrator")); err != nil {
		t.Fatal(err)
	}

	cr := getCR(t)
	cr.Spec.Pools = []string{poolA, poolC}
	if err := admin.Update(ctx, cr); err != nil {
		t.Fatal(err)
	}
	if res := reconcile(t); res.RequeueAfter == 0 {
		t.Fatal("did not wait for the rollout")
	}
	// Loosened first: the policies and the parameters take every pool of
	// both lists; the Deployments take the new list.
	if got := deploymentArgs(t, operator.ControllerDeployment)["--pools"]; got != poolA+","+poolC {
		t.Errorf("controller --pools=%s", got)
	}
	if got := deploymentArgs(t, operator.PortalDeployment)["--pools"]; got != poolA+","+poolC {
		t.Errorf("portal --pools=%s", got)
	}
	for _, policy := range []string{"controller-restrictions-claims", "gpu-claim-write-protection", "gpu-claim-template-write-protection", "gpu-extended-resource-protection"} {
		if got := policyLiteral(t, policy, "pools"); got != celList(poolA, poolC, poolB) {
			t.Errorf("during the rollout %s pools = %s, want every pool of both lists", policy, got)
		}
	}
	if got := params(t)["pools"]; got != poolA+","+poolC+","+poolB {
		t.Errorf("during the rollout parameter pools = %s", got)
	}
	if c := condition(t, operator.ConditionFor(operator.PartPolicies)); c == nil || c.Reason != "Transitional" {
		t.Errorf("Policies condition %+v", c)
	}

	// Tightened last, once the Deployments run the new arguments.
	markRolledOut(t)
	reconcile(t)
	for _, policy := range []string{"controller-restrictions-claims", "gpu-claim-write-protection", "gpu-claim-template-write-protection", "gpu-extended-resource-protection"} {
		if got := policyLiteral(t, policy, "pools"); got != celList(poolA, poolC) {
			t.Errorf("%s pools = %s", policy, got)
		}
	}
	data := params(t)
	if data["pools"] != poolA+","+poolC {
		t.Errorf("parameter pools = %s", data["pools"])
	}
	for k, v := range map[string]string{"sizes.gpu-a.example.com": "10Gi", "fullCardOnly.gpu-b.example.com": "GPU-B-1", "moveInterval": "10m"} {
		if data[k] != v {
			t.Errorf("the operator changed %s: %q, want %q", k, data[k], v)
		}
	}
	st := getCR(t).Status
	if st.PolicySettings == nil || !slices.Equal(st.PolicySettings.Pools, []string{poolA, poolC}) {
		t.Errorf("status policy settings %+v", st.PolicySettings)
	}
	if !slices.Equal(st.MissingPools, []string{poolC}) {
		t.Errorf("missing pools %v, want %s (no DeviceClass)", st.MissingPools, poolC)
	}
}

func testDeleteRefused(t *testing.T) {
	tenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a", Labels: map[string]string{operator.DefaultOptInLabel: "true"}}}
	if err := admin.Create(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	a := &v1alpha1.GPUAssignment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "a1"},
		Spec:       v1alpha1.GPUAssignmentSpec{Pool: poolA, Memory: resource.MustParse("10Gi"), Duration: metav1.Duration{Duration: time.Hour}},
	}
	if err := admin.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, getCR(t)); err != nil {
		t.Fatal(err)
	}
	if res := reconcile(t); res.RequeueAfter == 0 {
		t.Fatal("did not wait for the assignment")
	}
	cr := getCR(t)
	c := meta.FindStatusCondition(cr.Status.Conditions, operator.ConditionDeleting)
	if c == nil || c.Reason != operator.ReasonAssignmentsExist || cr.Status.RemainingAssignments != 1 || !strings.Contains(c.Message, "1 GPUAssignment") {
		t.Fatalf("Deleting condition %+v, remaining %d", c, cr.Status.RemainingAssignments)
	}
	if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, client.ObjectKey{Name: "gpu-claim-write-protection"}) {
		t.Error("a policy binding was removed while an assignment exists")
	}
	if err := admin.Delete(ctx, a); err != nil {
		t.Fatal(err)
	}
}

func testDeleteInOrder(t *testing.T) {
	if res := reconcile(t); res.RequeueAfter == 0 {
		t.Fatal("did not wait for the namespace")
	}
	if c := condition(t, operator.ConditionDeleting); c == nil || c.Reason != operator.ReasonNamespaceTerminating {
		t.Fatalf("Deleting condition %+v", c)
	}
	// Bindings first; the policies and roles stay until the namespace is gone.
	var bindings admissionregistrationv1.ValidatingAdmissionPolicyBindingList
	if err := admin.List(ctx, &bindings); err != nil {
		t.Fatal(err)
	}
	if len(bindings.Items) != 0 {
		t.Errorf("%d policy bindings left", len(bindings.Items))
	}
	for _, name := range []string{"dra-gpu-portal-controller", "dra-gpu-portal-portal", "dra-gpu-portal-metrics-reader"} {
		if exists(t, &rbacv1.ClusterRoleBinding{}, client.ObjectKey{Name: name}) {
			t.Errorf("ClusterRoleBinding %s left", name)
		}
	}
	if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicy{}, client.ObjectKey{Name: "gpu-claim-write-protection"}) ||
		!exists(t, &rbacv1.ClusterRole{}, client.ObjectKey{Name: "dra-gpu-portal-controller"}) {
		t.Error("policies or ClusterRoles removed before the namespace")
	}
	var ns corev1.Namespace
	if !exists(t, &ns, client.ObjectKey{Name: appNS}) || ns.DeletionTimestamp.IsZero() {
		t.Fatal("namespace not being deleted")
	}

	// What the namespace controller would do.
	ns.Spec.Finalizers = nil
	if _, err := clientset.CoreV1().Namespaces().Finalize(ctx, &ns, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for exists(t, &corev1.Namespace{}, client.ObjectKey{Name: appNS}) {
		if time.Now().After(deadline) {
			t.Fatal("namespace still there")
		}
		_ = admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: appNS}})
		time.Sleep(200 * time.Millisecond)
	}

	reconcile(t)
	if exists(t, &v1alpha1.DRAGPUPortal{}, crKey) {
		t.Fatal("the DRAGPUPortal is still there")
	}
	if exists(t, &admissionregistrationv1.ValidatingAdmissionPolicy{}, client.ObjectKey{Name: "gpu-claim-write-protection"}) {
		t.Error("policy left")
	}
	for _, name := range []string{"dra-gpu-portal-controller", "gaas-admin"} {
		if exists(t, &rbacv1.ClusterRole{}, client.ObjectKey{Name: name}) {
			t.Errorf("ClusterRole %s left", name)
		}
	}
	if exists(t, unstr("oauth.openshift.io/v1", "OAuthClient"), client.ObjectKey{Name: operator.OAuthClientName}) {
		t.Error("OAuthClient left")
	}
	// The GPUAssignment CRD stays: OLM owns it.
	crd := unstr("apiextensions.k8s.io/v1", "CustomResourceDefinition")
	if !exists(t, crd, client.ObjectKey{Name: "gpuassignments.gaas.dra-gpu-portal.io"}) {
		t.Error("the GPUAssignment CRD was removed")
	}
}
