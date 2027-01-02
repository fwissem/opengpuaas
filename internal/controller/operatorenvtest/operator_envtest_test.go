// Package operatorenvtest runs the operator against a local kube-apiserver
// (envtest). It lives under internal/controller so that make test-envtest
// runs it and make test-unit, which needs no API server, leaves it out.
//
// The operator runs with the local adoption grant and its ClusterServiceVersion
// (operator.OperatorRules), impersonating its ServiceAccount, so the API
// server's RBAC escalation prevention checks that those rights suffice to
// create every role of the application. Route, OAuthClient and
// ServiceMonitor are served by minimal CRDs (testdata), since envtest has no
// OpenShift API server; there is no kube-controller-manager either, so the
// tests mark the Deployments rolled out and finalize the namespace, and
// typeCheckPolicies stands in for its ValidatingAdmissionPolicy status
// controller, which writes status.typeChecking.
package operatorenvtest

import (
	"context"
	"errors"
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
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
)

const (
	appNS         = operator.DefaultNamespace
	operatorNS    = "opengpuaas-operator"
	operatorUser  = "system:serviceaccount:" + operatorNS + ":opengpuaas-operator"
	clientSecret  = "envtest-client-secret-value"
	ingressDomain = "apps.example.com"
	routeHost     = "gpu-portal." + ingressDomain
	// editorUser holds what OLM's aggregated admin role for the
	// OpenGPUaaS CRD grants a cluster-wide admin: every verb.
	editorUser  = "cluster-wide-editor"
	poolA       = "gpu-a.example.com"
	poolB       = "gpu-b.example.com"
	poolC       = "gpu-c.example.com"
	digestApp   = "registry.example.com/opengpuaas@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	digestProxy = "registry.example.com/ose-oauth-proxy-rhel9@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	digestOther = "registry.example.com/other@sha256:3333333333333333333333333333333333333333333333333333333333333333"
)

var (
	admin     client.Client
	opClient  client.Client
	sameName  client.Client
	editor    client.Client
	clientset *kubernetes.Clientset
	// restCfg is envtest's administrator configuration, for impersonation.
	restCfg *rest.Config
	// opRestCfg is the operator's: its ServiceAccount, with its UID.
	opRestCfg *rest.Config
	rec       *operator.Reconciler
	ctx       = context.Background()
	crKey     = types.NamespacedName{Name: v1alpha1.OpenGPUaaSName}
)

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	env := &envtest.Environment{
		BinaryAssetsDirectory: os.Getenv("KUBEBUILDER_ASSETS"),
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "deploy", "base", "crd"),
			"testdata",
			filepath.Join("..", "..", "openshiftai", "testdata", "crd"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start envtest (is KUBEBUILDER_ASSETS set?): %v\n", err)
		return 1
	}
	restCfg = cfg
	defer func() {
		if err := env.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "stop envtest: %v\n", err)
		}
	}()
	// Every client of the suite is built from cfg (or a copy): a stuck API
	// server fails a call after this long instead of hanging the run.
	cfg.Timeout = 30 * time.Second
	if err := setup(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "setup: %v\n", err)
		return 1
	}
	// The stand-in stops, and is awaited, before envtest stops.
	checkCtx, stop := context.WithCancel(ctx)
	checked := make(chan struct{})
	go func() {
		defer close(checked)
		typeCheckPolicies(checkCtx)
	}()
	defer func() {
		stop()
		<-checked
	}()
	return m.Run()
}

// envtestTypeError marks an expression typeCheckPolicies reports, as the
// API server's type checker reports one that names a field the matched
// kind does not have.
const envtestTypeError = "envtestTypeError"

// typeCheckPolicies does what the ValidatingAdmissionPolicy status
// controller of kube-controller-manager does, which envtest does not run (a
// policy's status.typeChecking stays empty there): for every policy whose
// current generation has no result, it writes status.observedGeneration and
// status.typeChecking, with a warning for each expression (match
// condition, variable, validation, message, audit annotation) that carries
// envtestTypeError.
func typeCheckPolicies(ctx context.Context) {
	for ctx.Err() == nil {
		var list admissionregistrationv1.ValidatingAdmissionPolicyList
		if err := admin.List(ctx, &list); err == nil {
			for i := range list.Items {
				p := &list.Items[i]
				if p.Status.TypeChecking != nil && p.Status.ObservedGeneration == p.Generation {
					continue
				}
				tc := &admissionregistrationv1.TypeChecking{}
				warn := func(ref, expr string) {
					if strings.Contains(expr, envtestTypeError) {
						tc.ExpressionWarnings = append(tc.ExpressionWarnings, admissionregistrationv1.ExpressionWarning{FieldRef: ref, Warning: "undeclared reference to '" + envtestTypeError + "'"})
					}
				}
				for j, c := range p.Spec.MatchConditions {
					warn(fmt.Sprintf("spec.matchConditions[%d].expression", j), c.Expression)
				}
				for j, v := range p.Spec.Variables {
					warn(fmt.Sprintf("spec.variables[%d].expression", j), v.Expression)
				}
				for j, v := range p.Spec.Validations {
					warn(fmt.Sprintf("spec.validations[%d].expression", j), v.Expression)
					warn(fmt.Sprintf("spec.validations[%d].messageExpression", j), v.MessageExpression)
				}
				for j, a := range p.Spec.AuditAnnotations {
					warn(fmt.Sprintf("spec.auditAnnotations[%d].valueExpression", j), a.ValueExpression)
				}
				p.Status.ObservedGeneration = p.Generation
				p.Status.TypeChecking = tc
				_ = admin.Status().Update(ctx, p) // a conflict is retried on the next pass
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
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
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNS, Name: operator.OperatorServiceAccountName}},
		// The CSV's permissions: a Role in the operator's namespace.
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNS, Name: operator.OperatorClusterRoleName}, Rules: operator.OperatorNamespaceRules()},
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: operatorNS, Name: operator.OperatorClusterRoleName},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: operator.OperatorClusterRoleName},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: operatorUser}},
		},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: operator.OperatorClusterRoleName}, Rules: rules},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: operator.OperatorClusterRoleName},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: operator.OperatorClusterRoleName},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: operatorUser}},
		},
		// Each pool class selects its own driver, as the simulated driver's
		// do: a class without a selector selects every device, and the
		// operator refuses one that is not a pool (testPoolChange drops
		// poolB from the pools).
		poolClass(poolA),
		poolClass(poolB),
		// What OLM generates for the owned CRDs and aggregates into the
		// cluster's admin role, bound cluster-wide.
		&rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "opengpuaas.opengpuaas.io-v1alpha1-admin"},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"opengpuaas", "opengpuaas/status", "gpupoolclasses"}, Verbs: []string{"*"}}},
		},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "envtest-cluster-wide-editor"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "opengpuaas.opengpuaas.io-v1alpha1-admin"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: editorUser}},
		},
	} {
		if err := admin.Create(ctx, obj); err != nil {
			return fmt.Errorf("create %T %s: %w", obj, obj.GetName(), err)
		}
	}
	ingress := unstr("config.openshift.io/v1", "Ingress")
	ingress.SetName(operator.IngressConfigName)
	ingress.Object["spec"] = map[string]any{"domain": ingressDomain}
	if err := admin.Create(ctx, ingress); err != nil {
		return fmt.Errorf("create the ingress configuration: %w", err)
	}
	// The default router's IngressController, with the default route
	// admission (Strict).
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: operator.IngressOperatorNamespace}}); err != nil {
		return err
	}
	ic := unstr("operator.openshift.io/v1", "IngressController")
	ic.SetNamespace(operator.IngressOperatorNamespace)
	ic.SetName("default")
	ic.Object["spec"] = map[string]any{}
	if err := admin.Create(ctx, ic); err != nil {
		return fmt.Errorf("create the default IngressController: %w", err)
	}
	edCfg := rest.CopyConfig(cfg)
	edCfg.Impersonate = rest.ImpersonationConfig{UserName: editorUser, Groups: []string{"system:authenticated"}}
	if editor, err = client.New(edCfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	// The operator's requests carry its ServiceAccount's UID, as a token
	// of that ServiceAccount would.
	var sa corev1.ServiceAccount
	if err := admin.Get(ctx, client.ObjectKey{Namespace: operatorNS, Name: operator.OperatorServiceAccountName}, &sa); err != nil {
		return err
	}
	opCfg := rest.CopyConfig(cfg)
	opCfg.Impersonate = rest.ImpersonationConfig{
		UserName: operatorUser,
		UID:      string(sa.UID),
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + operatorNS, "system:authenticated"},
	}
	if opClient, err = client.New(opCfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	opRestCfg = opCfg
	// The same name without the UID: a ServiceAccount created again under
	// that name after the operator namespace was deleted.
	impCfg := rest.CopyConfig(opCfg)
	impCfg.Impersonate.UID = "00000000-0000-0000-0000-000000000000"
	if sameName, err = client.New(impCfg, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	// What cmd/operator reads at start, with the operator's own rights.
	var own corev1.ServiceAccount
	if err := opClient.Get(ctx, client.ObjectKey{Namespace: operatorNS, Name: operator.OperatorServiceAccountName}, &own); err != nil {
		return fmt.Errorf("the operator reads its own ServiceAccount: %w", err)
	}
	ctrl.SetLogger(logr.Discard())
	kinds, err := discovery.NewDiscoveryClientForConfig(opCfg)
	if err != nil {
		return err
	}
	rec = &operator.Reconciler{
		Client:            opClient,
		Discovery:         kinds,
		Kube:              operator.NewKube(opClient, opClient),
		Images:            operator.Images{Application: digestApp, OAuthProxy: digestProxy},
		OperatorNamespace: operatorNS,
		OperatorUID:       string(own.UID),
		// The API server of envtest enforces a policy within the
		// eventually() below; the tests wait for it explicitly.
		FenceSettle: time.Millisecond, ClientSettle: time.Millisecond,
	}
	// What cmd/operator does before it starts the manager: no
	// OpenGPUaaS exists yet, so nothing is untrusted once settled.
	if _, err := rec.Protect(ctx); err != nil {
		return fmt.Errorf("write protection: %w", err)
	}
	if err := rec.SettleFence(ctx); err != nil {
		return err
	}
	// A OpenGPUaaS created later is trusted only if its creationTimestamp,
	// to the second, is after the settle margin (checkTrust): wait until an
	// object the API server creates now is past it.
	record, err := rec.Protect(ctx)
	if err != nil || record == nil {
		return err
	}
	trustedAfter := record.RepairedAt.Add(2 * rec.FenceSettle)
	return poll(10*time.Second, func() error {
		probe := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{GenerateName: "settle-probe-", Namespace: operatorNS}}
		if err := admin.Create(ctx, probe); err != nil {
			return err
		}
		_ = admin.Delete(ctx, probe)
		if !probe.CreationTimestamp.Time.After(trustedAfter) {
			return errors.New("the API server's clock is not past the settle margin yet")
		}
		return nil
	})
}

// poolClass is the DeviceClass of a pool whose driver has the pool's name.
func poolClass(name string) *resourcev1.DeviceClass {
	return &resourcev1.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{
			CEL: &resourcev1.CELDeviceSelector{Expression: fmt.Sprintf("device.driver == %q", name)},
		}}},
	}
}

// failingKube fails the apply of every application policy, as a
// forbidden field or an unreachable webhook would.
type failingKube struct {
	operator.Kube
}

func (f failingKube) Apply(ctx context.Context, u *unstructured.Unstructured) error {
	if u.GetKind() == "ValidatingAdmissionPolicy" && u.GetName() != operator.WriteProtectionPolicy {
		return apierrors.NewForbidden(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicies"}, u.GetName(), errors.New("injected failure"))
	}
	return f.Kube.Apply(ctx, u)
}

// failingListKube fails the list of DeviceClasses.
type failingListKube struct {
	operator.Kube
}

func (f failingListKube) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*resourcev1.DeviceClassList); ok {
		return apierrors.NewServiceUnavailable("injected failure")
	}
	return f.Kube.List(ctx, list, opts...)
}

// typeErrorKube applies the policy gpu-extended-resource-protection with an
// expression that names a field the Pod schema does not have. The API server
// refuses, when the policy is written, an expression that does not parse or
// whose literals do not type-check (a pools list patched into a string), but
// checks the expressions against the schema of the matched kinds only
// afterwards, in status.typeChecking: such a policy is stored, and once
// bound it denies every pod creation.
type typeErrorKube struct {
	operator.Kube
}

const (
	typeErrorPolicy = "gpu-extended-resource-protection"
	// typeErrorVariable is the index of its variable containers.
	typeErrorVariable = 7
)

func (k typeErrorKube) Apply(ctx context.Context, u *unstructured.Unstructured) error {
	if u.GetKind() == "ValidatingAdmissionPolicy" && u.GetName() == typeErrorPolicy {
		u = u.DeepCopy()
		vars, _, err := unstructured.NestedSlice(u.Object, "spec", "variables")
		if err != nil {
			return fmt.Errorf("variables of %s: %w", typeErrorPolicy, err)
		}
		if len(vars) <= typeErrorVariable {
			return fmt.Errorf("%s has %d variables, no variable %d", typeErrorPolicy, len(vars), typeErrorVariable)
		}
		v, ok := vars[typeErrorVariable].(map[string]any)
		if !ok {
			return fmt.Errorf("variable %d of %s is a %T, not an object", typeErrorVariable, typeErrorPolicy, vars[typeErrorVariable])
		}
		if v["name"] != "containers" {
			return fmt.Errorf("variable %d of %s is %v, not containers", typeErrorVariable, typeErrorPolicy, v["name"])
		}
		v["expression"] = "object.spec." + envtestTypeError
		if err := unstructured.SetNestedSlice(u.Object, vars, "spec", "variables"); err != nil {
			return err
		}
	}
	return k.Kube.Apply(ctx, u)
}

// poll retries fn until it returns nil, and returns its last error when
// timeout has passed.
func poll(timeout time.Duration, fn func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		err := fn()
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// eventuallyWithin fails the test when fn still returns an error after timeout.
func eventuallyWithin(t *testing.T, timeout time.Duration, what string, fn func() error) {
	t.Helper()
	if err := poll(timeout, fn); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// eventually retries fn until it returns nil or ten seconds have passed,
// for admission policies, which the API server loads a moment after they
// are written.
func eventually(t *testing.T, what string, fn func() error) {
	t.Helper()
	eventuallyWithin(t, 10*time.Second, what, fn)
}

// deniedBy returns nil when err is the write protection's denial.
func deniedBy(err error) error {
	if err != nil && apierrors.IsForbidden(err) && strings.Contains(err.Error(), "may be written only by cluster administrators") {
		return nil
	}
	return fmt.Errorf("not denied by %s: %v", operator.WriteProtectionPolicy, err)
}

func reconcile(t *testing.T) ctrl.Result {
	t.Helper()
	res, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: crKey})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return res
}

func getCR(t *testing.T) *v1alpha1.OpenGPUaaS {
	t.Helper()
	var cr v1alpha1.OpenGPUaaS
	if err := admin.Get(ctx, crKey, &cr); err != nil {
		t.Fatal(err)
	}
	return &cr
}

func condition(t *testing.T, typ string) *metav1.Condition {
	t.Helper()
	return meta.FindStatusCondition(getCR(t).Status.Conditions, typ)
}

// setRouteStatus writes status.ingress of the portal's Route, as a router
// would.
func setRouteStatus(t *testing.T, entries ...any) {
	t.Helper()
	route := unstr("route.openshift.io/v1", "Route")
	if err := admin.Get(ctx, client.ObjectKey{Namespace: appNS, Name: operator.RouteName}, route); err != nil {
		t.Fatal(err)
	}
	route.Object["status"] = map[string]any{"ingress": entries}
	if err := admin.Update(ctx, route); err != nil {
		t.Fatal(err)
	}
}

func admittedEntry(router, host, status, reason, message string) any {
	cond := map[string]any{"type": "Admitted", "status": status}
	if reason != "" {
		cond["reason"], cond["message"] = reason, message
	}
	return map[string]any{"routerName": router, "host": host, "conditions": []any{cond}}
}

// review is a cluster administrator's change of the spec after reviewing
// it: spec.reviewed has no effect on the application but increases
// metadata.generation.
func review(t *testing.T, change func(*v1alpha1.OpenGPUaaS)) {
	t.Helper()
	cr := getCR(t)
	cr.Spec.Reviewed = "reviewed " + strconv.FormatInt(cr.Generation, 10)
	if change != nil {
		change(cr)
	}
	if err := admin.Update(ctx, cr); err != nil {
		t.Fatal(err)
	}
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

// TestSpecMarkersMirrorValidate: the API server refuses, with the rules of
// the CRD, exactly what the operator's own Validate would report as SpecValid
// false, for every spec here (both are asked, and must agree). The requests
// are dry runs, so nothing is stored; when the lifecycle test has already
// created the OpenGPUaaS the spec goes in a dry-run update of it, so that the
// test does not depend on the order the tests run in.
func levelsNamed(names ...string) []v1alpha1.ServiceLevel {
	out := make([]v1alpha1.ServiceLevel, 0, len(names))
	for _, n := range names {
		out = append(out, v1alpha1.ServiceLevel{Name: n})
	}
	return out
}

func TestSpecMarkersMirrorValidate(t *testing.T) {
	dur := func(d time.Duration) *metav1.Duration { return &metav1.Duration{Duration: d} }
	str := func(s string) *string { return &s }
	months := func(m int32) *int32 { return &m }
	digest := "@sha256:" + strings.Repeat("a", 64)
	cases := []struct {
		name    string
		mutate  func(*v1alpha1.OpenGPUaaSSpec)
		refused bool
	}{
		{"attribute with a space", func(s *v1alpha1.OpenGPUaaSSpec) { s.Attributes.Product = "model name" }, true},
		{"attribute starting with digit", func(s *v1alpha1.OpenGPUaaSSpec) { s.Attributes.Card = "1uuid" }, true},
		{"attribute of 33 characters", func(s *v1alpha1.OpenGPUaaSSpec) { s.Attributes.Position = str(strings.Repeat("a", 33)) }, true},
		{"image without a registry path", func(s *v1alpha1.OpenGPUaaSSpec) { s.Images.Application = "x" + digest }, true},
		{"image with an upper-case repository path", func(s *v1alpha1.OpenGPUaaSSpec) { s.Images.OAuthProxy = "registry.example.com/Org/x" + digest }, true},
		{"expiryGrace negative", func(s *v1alpha1.OpenGPUaaSSpec) { s.ExpiryGrace = dur(-time.Hour) }, true},
		{"expiryGrace over 720h", func(s *v1alpha1.OpenGPUaaSSpec) { s.ExpiryGrace = dur(721 * time.Hour) }, true},
		{"releaseStopDelay negative", func(s *v1alpha1.OpenGPUaaSSpec) { s.ReleaseStopDelay = dur(-time.Minute) }, true},
		{"minimumDuration 0", func(s *v1alpha1.OpenGPUaaSSpec) { s.Reservations.MinimumDuration = dur(0) }, true},
		{"minimumDuration over 24h", func(s *v1alpha1.OpenGPUaaSSpec) { s.Reservations.MinimumDuration = dur(25 * time.Hour) }, true},
		{"minimumDuration 1s", func(s *v1alpha1.OpenGPUaaSSpec) { s.Reservations.MinimumDuration = dur(time.Second) }, false},
		{"minimumDuration 24h", func(s *v1alpha1.OpenGPUaaSSpec) { s.Reservations.MinimumDuration = dur(24 * time.Hour) }, false},
		{"releaseStopDelay over 720h", func(s *v1alpha1.OpenGPUaaSSpec) { s.ReleaseStopDelay = dur(721 * time.Hour) }, true},
		{"expiryStopDelay negative", func(s *v1alpha1.OpenGPUaaSSpec) { s.ExpiryStopDelay = dur(-time.Minute) }, true},
		{"expiryStopDelay over 720h", func(s *v1alpha1.OpenGPUaaSSpec) { s.ExpiryStopDelay = dur(721 * time.Hour) }, true},
		{"stop delays 0", func(s *v1alpha1.OpenGPUaaSSpec) { s.ReleaseStopDelay, s.ExpiryStopDelay = dur(0), dur(0) }, false},
		{"stop delays 720h", func(s *v1alpha1.OpenGPUaaSSpec) {
			s.ReleaseStopDelay, s.ExpiryStopDelay = dur(720*time.Hour), dur(720*time.Hour)
		}, false},
		{"attribute of 32 characters", func(s *v1alpha1.OpenGPUaaSSpec) { s.Attributes.Position = str(strings.Repeat("a", 32)) }, false},
		{"image with an upper-case registry host", func(s *v1alpha1.OpenGPUaaSSpec) { s.Images.OAuthProxy = "Registry.Example.COM:5000/org/x" + digest }, false},
		{"qualified attribute", func(s *v1alpha1.OpenGPUaaSSpec) { s.Attributes.Product = "gpu.example.com/model_name" }, false},
		{"no pool made by hand", func(s *v1alpha1.OpenGPUaaSSpec) { s.Pools = []string{} }, false},
		{"a pool with a capital letter", func(s *v1alpha1.OpenGPUaaSSpec) { s.Pools = []string{"Pool"} }, true},
		{"no position attribute", func(s *v1alpha1.OpenGPUaaSSpec) { s.Attributes.Position = str("") }, false},
		{"image by digest", func(s *v1alpha1.OpenGPUaaSSpec) { s.Images.Application = "registry.example.com/ns/x" + digest }, false},
		{"level label is the team label", func(s *v1alpha1.OpenGPUaaSSpec) { s.LevelLabel = "opengpuaas.io/team" }, true},
		{"level label is the organisation label", func(s *v1alpha1.OpenGPUaaSSpec) {
			s.OrganisationLabel, s.LevelLabel = "example.com/division", "example.com/division"
		}, true},
		{"default level label is the organisation label", func(s *v1alpha1.OpenGPUaaSSpec) { s.OrganisationLabel = "opengpuaas.io/level" }, true},
		{"nine levels", func(s *v1alpha1.OpenGPUaaSSpec) { s.Levels = levelsNamed("a", "b", "c", "d", "e", "f", "g", "h", "i") }, true},
		{"a level twice", func(s *v1alpha1.OpenGPUaaSSpec) { s.Levels = levelsNamed("gold", "gold") }, true},
		{"a level name with a space", func(s *v1alpha1.OpenGPUaaSSpec) { s.Levels = levelsNamed("gold level") }, true},
		{"a level default above its maximum", func(s *v1alpha1.OpenGPUaaSSpec) {
			s.Levels = []v1alpha1.ServiceLevel{{Name: "gold", TimedDefault: dur(48 * time.Hour), TimedMaximum: dur(24 * time.Hour)}}
		}, true},
		{"a level default above the default maximum", func(s *v1alpha1.OpenGPUaaSSpec) {
			s.Levels = []v1alpha1.ServiceLevel{{Name: "gold", TimedDefault: dur(1000 * time.Hour)}}
		}, true},
		{"a level maximum over 8760h", func(s *v1alpha1.OpenGPUaaSSpec) {
			s.Levels = []v1alpha1.ServiceLevel{{Name: "gold", TimedMaximum: dur(8761 * time.Hour)}}
		}, true},
		{"a level default of 30s", func(s *v1alpha1.OpenGPUaaSSpec) {
			s.Levels = []v1alpha1.ServiceLevel{{Name: "gold", TimedDefault: dur(30 * time.Second)}}
		}, true},
		{"eight renamed levels", func(s *v1alpha1.OpenGPUaaSSpec) { s.Levels = levelsNamed("a", "b", "c", "d", "e", "f", "g", "h") }, false},
		{"one level with its durations", func(s *v1alpha1.OpenGPUaaSSpec) {
			s.LevelLabel = "gpu"
			s.Levels = []v1alpha1.ServiceLevel{{Name: "course", TimedDefault: dur(time.Hour), TimedMaximum: dur(8760 * time.Hour)}}
		}, false},
		{"expiryGrace 0", func(s *v1alpha1.OpenGPUaaSSpec) { s.ExpiryGrace = dur(0) }, false},
		{"expiryGrace 720h", func(s *v1alpha1.OpenGPUaaSSpec) { s.ExpiryGrace = dur(720 * time.Hour) }, false},
		{"Dynamic MIG without the acknowledgment", func(s *v1alpha1.OpenGPUaaSSpec) { s.MIG.Mode = "Dynamic" }, true},
		{"Dynamic MIG acknowledged", func(s *v1alpha1.OpenGPUaaSSpec) {
			s.MIG = v1alpha1.OpenGPUaaSMIG{Mode: "Dynamic", TechnologyPreviewAcknowledged: true}
		}, false},
		{"Static MIG", func(s *v1alpha1.OpenGPUaaSSpec) { s.MIG.Mode = "Static" }, false},
		{"billing retention of 1 month", func(s *v1alpha1.OpenGPUaaSSpec) { s.Billing.RetentionMonths = months(1) }, true},
		{"billing retention of 121 months", func(s *v1alpha1.OpenGPUaaSSpec) { s.Billing.RetentionMonths = months(121) }, true},
		{"billing retention of 2 months", func(s *v1alpha1.OpenGPUaaSSpec) { s.Billing.RetentionMonths = months(2) }, false},
		{"billing retention of 120 months", func(s *v1alpha1.OpenGPUaaSSpec) { s.Billing.RetentionMonths = months(120) }, false},
		// Decision 48: protected classes, never a pool.
		{"protected classes", func(s *v1alpha1.OpenGPUaaSSpec) {
			s.ProtectedDeviceClasses = []string{"gpu.nvidia.com", "mig.nvidia.com", "vfio.gpu.nvidia.com"}
		}, false},
		{"a protected class that is a pool", func(s *v1alpha1.OpenGPUaaSSpec) { s.ProtectedDeviceClasses = []string{"gpu.nvidia.com", poolA} }, true},
		{"a protected class that is not a name", func(s *v1alpha1.OpenGPUaaSSpec) { s.ProtectedDeviceClasses = []string{"Not_A_Class"} }, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec := v1alpha1.OpenGPUaaSSpec{Pools: []string{poolA}}
			c.mutate(&spec)
			cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName}, Spec: spec}
			var err error
			var existing v1alpha1.OpenGPUaaS
			if getErr := admin.Get(ctx, crKey, &existing); getErr == nil {
				// The namespace cannot change; the rest of the spec is the case's.
				cr.ResourceVersion, cr.Spec.Namespace = existing.ResourceVersion, existing.Spec.Namespace
				err = admin.Update(ctx, cr, client.DryRunAll)
			} else {
				err = admin.Create(ctx, cr, client.DryRunAll)
			}
			if got := apierrors.IsInvalid(err); got != c.refused {
				t.Fatalf("the API server refused = %v (%v), want %v", got, err, c.refused)
			}
			if !c.refused && err != nil {
				t.Fatalf("the API server refused a spec the operator accepts: %v", err)
			}
			settings := operator.FromSpec(cr.Spec, operator.Images{Application: digestApp, OAuthProxy: digestProxy})
			if verr := settings.Validate(operatorNS, ingressDomain); (verr != nil) != c.refused {
				t.Fatalf("Validate = %v, but the API server's verdict is refused = %v", verr, c.refused)
			}
		})
	}
}

// operatorFences are the policies that stay with the operator after an
// uninstall, each with its binding of the same name, sorted.
var operatorFences = []string{operator.PoolClassProtectionPolicy, operator.DeviceClassProtectionPolicy, operator.WriteProtectionPolicy, operator.SecretRestrictionPolicy, operator.WebhookRestrictionPolicy, operator.PoolEditorGuardPolicy}

// clearInstall takes away what an install that stopped half-way leaves and
// the later tests would meet: they share the API server.
func clearInstall(t *testing.T) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if client.IgnoreNotFound(err) != nil {
			t.Errorf("clear the failed install: %v", err)
		}
	}
	for _, kind := range []string{"ValidatingAdmissionPolicyBinding", "ValidatingAdmissionPolicy", "MutatingWebhookConfiguration"} {
		list := &unstructured.UnstructuredList{}
		list.SetAPIVersion("admissionregistration.k8s.io/v1")
		list.SetKind(kind + "List")
		check(admin.List(ctx, list, client.MatchingLabels{operator.ManagedByLabel: operator.ManagedByValue}))
		for i := range list.Items {
			if !slices.Contains(operatorFences, list.Items[i].GetName()) {
				check(admin.Delete(ctx, &list.Items[i]))
			}
		}
	}
	cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: crKey.Name}}
	check(admin.Patch(ctx, cr, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))))
	check(admin.Delete(ctx, cr))
}

// TestOperatorLifecycle installs, reconfigures and removes the application
// through the OpenGPUaaS, in that order.
func TestOperatorLifecycle(t *testing.T) {
	steps := []struct {
		name string
		fn   func(*testing.T)
	}{
		{"namespace taken only when marked and free of foreign RoleBindings", testNamespaceAcceptance},
		{"a failed policy apply leaves no role binding", testPolicyFailureLeavesNoBinding},
		{"a policy that does not type-check is not bound", testTypeErrorLeavesNoBinding},
		{"install", testInstall},
		{"the GPUPool rights are rendered and the operator may read every GPUPool", testGPUPoolRights},
		{"the controller and the portal reach the pool classes with their own roles only", testPoolClassRights},
		{"the login asks for the right to change pools only while that is safe", testPoolLogin},
		{"the operator's own ReplicaSets and Pods do not stop it once the namespace is marked", testOwnWorkloads},
		{"the parameter ConfigMap cannot be deleted and is re-created when missing", testParamsGuard},
		{"a failure of the GPUPoolClass policy does not hold back the application", testPoolClassProtectionFailure},
		{"write protection admits only cluster administrators and the operator", testWriteProtection},
		{"a portal token may change only spec.mig and the trail", testWriteProtectionPortalToken},
		{"no reconcile while the write protection differs", testWriteProtectionDiffers},
		{"a spec written while the write protection was missing is not trusted", testUntrustedSpec},
		{"an invalid spec keeps the last valid one in force", testInvalidSpecRepairs},
		{"preflight reports rights the operator lacks", testPreflight},
		{"a DeviceClass of a pool driver outside the pools stops the apply", testUnprotectedDeviceClasses},
		{"toleration keys reach the controller and the policy together", testTolerationKeysChange},
		{"user workload monitoring removes the platform label and back", testUserWorkloadMonitoring},
		{"the operator may create only the scraper's token Secret", testOperatorSecretRestriction},
		{"the OpenShift AI option on, held to its content, off and on again", testOpenShiftAI},
		{"what somebody else wrote into a binding is taken out", testForeignBindingActions},
		{"a look puts the bindings for the claims back without a managed pool", testClaimBindingsWithoutPool},
		{"a condition that somebody else added to a policy is taken out", testForeignConditions},
		{"pool change applies arguments, ConfigMap and policies together", testPoolChange},
		{"the list of pools made by hand may be empty", testNoPoolMadeByHand},
		{"the names of managed pools stay in the policies", testPoolNamesStay},
		{"the name of a managed pool is refused in spec.pools", testUsedNameRefused},
		{"deletion refused while a managed pool exists", testPoolsHoldUninstall},
		{"deletion refused while a GPUReservation exists", testDeleteRefused},
		{"deletion in order", testDeleteInOrder},
	}
	t.Cleanup(func() {
		if t.Failed() {
			clearInstall(t)
		}
	})
	for _, s := range steps {
		start := time.Now()
		if !t.Run(s.name, s.fn) {
			t.Fatalf("step %q failed; later steps depend on it", s.name)
		}
		t.Logf("%s: %s", s.name, time.Since(start).Round(time.Millisecond))
	}
}

// testGPUPoolRights: the roles the install created hold the GPUPool rights
// (the API server let the operator create them, so it holds each one), the
// operator may get any GPUPool (the API server asks it of whoever writes a
// policy that reads them) but not change one, and it cannot grant what it
// does not hold.
func testGPUPoolRights(t *testing.T) {
	hasRule := func(role, resource, verb string) bool {
		var cr rbacv1.ClusterRole
		if err := admin.Get(ctx, client.ObjectKey{Name: role}, &cr); err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(cr.Rules, func(r rbacv1.PolicyRule) bool {
			return slices.Contains(r.APIGroups, "opengpuaas.io") && slices.Contains(r.Resources, resource) && slices.Contains(r.Verbs, verb)
		})
	}
	for _, c := range []struct {
		role, resource, verb string
		want                 bool
	}{
		{"opengpuaas-controller", "gpupools", "create", true},
		{"opengpuaas-controller", "gpupools/status", "patch", true},
		{"opengpuaas-controller", "gpupools", "update", false},
		{"opengpuaas-portal", "gpupools", "list", true},
		{"opengpuaas-portal", "gpupools", "create", false},
		{"opengpuaas-portal", "gpupools", "update", true},
		{"opengpuaas-portal", "gpupools", "patch", false},
		{"opengpuaas-portal", "gputeams", "create", true},
		{"opengpuaas-portal", "gputeams", "delete", false},
		{"opengpuaas-admin", "gpupools", "watch", true},
		{"opengpuaas-admin", "gpupools", "update", false},
	} {
		if got := hasRule(c.role, c.resource, c.verb); got != c.want {
			t.Errorf("ClusterRole %s: %s %s = %v, want %v", c.role, c.verb, c.resource, got, c.want)
		}
	}
	pool := &v1alpha1.GPUPool{
		ObjectMeta: metav1.ObjectMeta{Name: poolA},
		Spec:       v1alpha1.GPUPoolSpec{DeviceClassName: poolA, Enabled: new(true), Default: new(false)},
	}
	if err := admin.Create(ctx, pool); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(ctx, pool) })
	var got v1alpha1.GPUPool
	if err := opClient.Get(ctx, client.ObjectKey{Name: poolA}, &got); err != nil {
		t.Errorf("the operator cannot get a GPUPool: %v", err)
	}
	// The operator holds the union of the roles it renders, so it holds
	// update (the portal's right) but never delete.
	if err := opClient.Delete(ctx, &got, client.DryRunAll); !apierrors.IsForbidden(err) {
		t.Errorf("the operator's delete of a GPUPool: %v, want forbidden", err)
	}
	// Not vacuous: a role granting a right the operator does not hold is refused.
	escalate := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "envtest-gpupool-escalation"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{"opengpuaas.io"}, Resources: []string{"gpupools"}, Verbs: []string{"delete"}}},
	}
	if err := opClient.Create(ctx, escalate); !apierrors.IsForbidden(err) {
		t.Errorf("a role granting delete on gpupools: %v, want forbidden", err)
	}
}

func testNamespaceAcceptance(t *testing.T) {
	// What the administrator creates first: the namespace and the two
	// Secrets; the namespace label is forgotten at first.
	for _, obj := range []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: appNS}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: operator.DefaultSessionSecret}, StringData: map[string]string{"session_secret": "envtest-session"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: operator.DefaultOAuthClientSecret}, StringData: map[string]string{"client_secret": clientSecret}},
		&v1alpha1.OpenGPUaaS{
			ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName},
			Spec:       v1alpha1.OpenGPUaaSSpec{Pools: []string{poolA, poolB}, Route: v1alpha1.OpenGPUaaSRoute{Host: routeHost}},
		},
	} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("create %s: %v", obj.GetName(), err)
		}
	}
	// The CRD refuses a second instance.
	other := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: "second"}, Spec: v1alpha1.OpenGPUaaSSpec{Pools: []string{poolA}}}
	if err := admin.Create(ctx, other); err == nil || !strings.Contains(err.Error(), "named cluster") {
		t.Fatalf("a OpenGPUaaS named second was accepted: %v", err)
	}
	cr := getCR(t)
	if cr.Spec.TeamLabel != operator.DefaultTeamLabel || cr.Spec.Namespace != appNS || len(cr.Spec.Levels) == 0 {
		t.Fatalf("CRD defaults not applied: %+v", cr.Spec)
	}

	// An existing namespace without the label is not taken.
	if res := reconcile(t); res.RequeueAfter == 0 {
		t.Fatal("no requeue while the namespace is refused")
	}
	if c := condition(t, operator.ConditionFor(operator.PartNamespace)); c == nil || c.Reason != "NamespaceNotAccepted" {
		t.Fatalf("Namespace condition %+v", c)
	}
	if exists(t, &corev1.ServiceAccount{}, client.ObjectKey{Namespace: appNS, Name: operator.ControllerSA}) {
		t.Fatal("the controller ServiceAccount was created in a namespace that is not marked")
	}

	// Marked, but holding a RoleBinding nobody rendered: still refused,
	// and the binding is reported. OpenShift's default binding is not.
	for _, obj := range []client.Object{
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: "intruder"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "admin"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "mallory"}},
		},
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: "system:deployers"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "system:deployer"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "deployer", Namespace: appNS}},
		},
	} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: appNS}}
	label := []byte(`{"metadata":{"labels":{"` + operator.ApplicationNamespaceLabel + `":"true"}}}`)
	if err := admin.Patch(ctx, ns, client.RawPatch(types.MergePatchType, label)); err != nil {
		t.Fatal(err)
	}
	reconcile(t)
	cr = getCR(t)
	if c := meta.FindStatusCondition(cr.Status.Conditions, operator.ConditionFor(operator.PartNamespace)); c == nil || c.Reason != "UnexpectedRoleBindings" || !strings.Contains(c.Message, "intruder") {
		t.Fatalf("Namespace condition %+v", c)
	}
	if !slices.Equal(cr.Status.UnexpectedRoleBindings, []string{"intruder"}) {
		t.Fatalf("status.unexpectedRoleBindings %v", cr.Status.UnexpectedRoleBindings)
	}
	if exists(t, &corev1.ServiceAccount{}, client.ObjectKey{Namespace: appNS, Name: operator.ControllerSA}) {
		t.Fatal("the controller ServiceAccount was created next to a foreign RoleBinding")
	}
	if err := admin.Delete(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: "intruder"}}); err != nil {
		t.Fatal(err)
	}

	exerciseAdoptionGrant(t)

	// A ServiceAccount with the controller's name that the operator did not
	// create, its label copied, a Pod running as it, and a planted Deployment whose Pods would
	// run as the portal's: refused, and all three reported.
	foreignSA := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: operator.ControllerSA, Labels: map[string]string{operator.ManagedByLabel: operator.ManagedByValue}}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: "token-holder"},
		Spec: corev1.PodSpec{
			ServiceAccountName: operator.ControllerSA,
			Containers:         []corev1.Container{{Name: "c", Image: digestOther}},
		},
	}
	leftoverLabels := map[string]string{"app": "leftover"}
	leftover := &appsv1.Deployment{
		// Neither the operator's label nor a name the operator renders makes
		// it the operator's: with no replicas it waits for the operator's
		// apply, which would take over only the fields the operator sets and
		// keep its init container.
		ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: operator.PortalDeployment, Labels: map[string]string{operator.ManagedByLabel: operator.ManagedByValue}},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32),
			Selector: &metav1.LabelSelector{MatchLabels: leftoverLabels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: leftoverLabels},
				Spec: corev1.PodSpec{
					ServiceAccountName: operator.PortalSA,
					InitContainers:     []corev1.Container{{Name: "planted", Image: digestOther}},
					Containers:         []corev1.Container{{Name: "c", Image: digestOther}},
				},
			},
		},
	}
	for _, obj := range []client.Object{foreignSA, pod, leftover} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	reconcile(t)
	cr = getCR(t)
	if c := meta.FindStatusCondition(cr.Status.Conditions, operator.ConditionFor(operator.PartNamespace)); c == nil || c.Reason != "UnexpectedServiceAccounts" || !strings.Contains(c.Message, "Deployment/"+operator.PortalDeployment) {
		t.Fatalf("Namespace condition %+v", c)
	}
	if want := []string{"Deployment/" + operator.PortalDeployment, "Pod/token-holder", "ServiceAccount/" + operator.ControllerSA}; !slices.Equal(cr.Status.UnexpectedServiceAccountUse, want) {
		t.Fatalf("status.unexpectedServiceAccountUse %v, want %v", cr.Status.UnexpectedServiceAccountUse, want)
	}
	// The ServiceAccount removed, the Pod still runs under its name: the
	// operator's ServiceAccount of that name would serve it tokens.
	if err := admin.Delete(ctx, foreignSA); err != nil {
		t.Fatal(err)
	}
	reconcile(t)
	if got := getCR(t).Status.UnexpectedServiceAccountUse; !slices.Equal(got, []string{"Deployment/" + operator.PortalDeployment, "Pod/token-holder"}) {
		t.Fatalf("status.unexpectedServiceAccountUse %v after the ServiceAccount is deleted", got)
	}
	if exists(t, &corev1.ServiceAccount{}, client.ObjectKey{Namespace: appNS, Name: operator.ControllerSA}) {
		t.Fatal("the controller ServiceAccount was created next to a Pod running under its name")
	}
	if err := admin.Delete(ctx, pod, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the pod is gone", func() error {
		if exists(t, &corev1.Pod{}, client.ObjectKeyFromObject(pod)) {
			return errors.New("still there")
		}
		return nil
	})
	// The Deployment alone still stops the install.
	reconcile(t)
	if got := getCR(t).Status.UnexpectedServiceAccountUse; !slices.Equal(got, []string{"Deployment/" + operator.PortalDeployment}) {
		t.Fatalf("status.unexpectedServiceAccountUse %v with only the Deployment left", got)
	}
	if exists(t, &corev1.ServiceAccount{}, client.ObjectKey{Namespace: appNS, Name: operator.PortalSA}) {
		t.Fatal("the portal ServiceAccount was created next to a Deployment whose Pods run under its name")
	}
	if err := admin.Delete(ctx, leftover); err != nil {
		t.Fatal(err)
	}
	racing := *rec
	race := &racingNamespace{Kube: rec.Kube}
	racing.Kube = race
	if res, err := racing.Reconcile(ctx, ctrl.Request{NamespacedName: crKey}); err != nil || !race.conflicted || res.RequeueAfter != time.Second {
		t.Fatalf("marker write did not conflict: %v", err)
	}
	if !exists(t, ns, client.ObjectKey{Name: appNS}) || ns.Annotations[operator.InstallMarkerAnnotation] != "" || exists(t, &corev1.ServiceAccount{}, client.ObjectKey{Namespace: appNS, Name: operator.ControllerSA}) {
		t.Fatal("adopted stale namespace")
	}
}

// testPolicyFailureLeavesNoBinding: the policies are applied before any
// role or binding, so when they cannot be applied the controller and the
// portal hold no right.
func testPolicyFailureLeavesNoBinding(t *testing.T) {
	failing := *rec
	failing.Kube = failingKube{Kube: rec.Kube}
	if _, err := failing.Reconcile(ctx, ctrl.Request{NamespacedName: crKey}); err == nil {
		t.Fatal("reconcile succeeded with the policy apply failing")
	}
	if c := condition(t, operator.ConditionFor(operator.PartPolicies)); c == nil || c.Reason != "ApplyFailed" {
		t.Fatalf("Policies condition %+v", c)
	}
	if !exists(t, &corev1.ServiceAccount{}, client.ObjectKey{Namespace: appNS, Name: operator.ControllerSA}) {
		t.Error("the ServiceAccounts are applied before the policies")
	}
	for _, name := range []string{"opengpuaas-controller", "opengpuaas-portal", "opengpuaas-metrics-reader"} {
		if exists(t, &rbacv1.ClusterRoleBinding{}, client.ObjectKey{Name: name}) {
			t.Errorf("ClusterRoleBinding %s exists although the policies were not applied", name)
		}
		if exists(t, &rbacv1.ClusterRole{}, client.ObjectKey{Name: name}) {
			t.Errorf("ClusterRole %s exists although the policies were not applied", name)
		}
	}
	var rbs rbacv1.RoleBindingList
	if err := admin.List(ctx, &rbs, client.InNamespace(appNS)); err != nil {
		t.Fatal(err)
	}
	for _, rb := range rbs.Items {
		if operator.IsManaged(rb.Labels) {
			t.Errorf("RoleBinding %s exists although the policies were not applied", rb.Name)
		}
	}
}

// testTypeErrorLeavesNoBinding: a policy whose expression does not
// type-check would deny everything it matches once bound, so the operator
// binds no policy, applies no role and nothing after them, reports the
// policy, and keeps checking on every reconcile.
func testTypeErrorLeavesNoBinding(t *testing.T) {
	broken := *rec
	broken.Kube = typeErrorKube{Kube: rec.Kube}
	for range 2 {
		res, err := broken.Reconcile(ctx, ctrl.Request{NamespacedName: crKey})
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if res.RequeueAfter == 0 {
			t.Fatal("no requeue while a policy does not type-check")
		}
		c := condition(t, operator.ConditionPoliciesTypeChecked)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != operator.ReasonExpressionError ||
			!strings.Contains(c.Message, typeErrorPolicy) || !strings.Contains(c.Message, fmt.Sprintf("spec.variables[%d].expression", typeErrorVariable)) {
			t.Fatalf("PoliciesTypeChecked %+v", c)
		}
		if r := condition(t, operator.ConditionReady); r == nil || r.Status != metav1.ConditionFalse || r.Reason != operator.ReasonExpressionError {
			t.Fatalf("Ready %+v", r)
		}
		if r := condition(t, operator.ConditionFor(operator.PartPolicies)); r == nil || r.Status != metav1.ConditionFalse || r.Reason != operator.ReasonExpressionError {
			t.Fatalf("%s %+v", operator.ConditionFor(operator.PartPolicies), r)
		}
	}
	if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicy{}, client.ObjectKey{Name: typeErrorPolicy}) {
		t.Fatal("the policies are applied for the API server to type-check them")
	}
	var bindings admissionregistrationv1.ValidatingAdmissionPolicyBindingList
	if err := admin.List(ctx, &bindings); err != nil {
		t.Fatal(err)
	}
	// But for the operator's own: the write protection of its resources, the
	// guard of the pool editor role, which judges the bindings of that role only, and
	// the fence of its right on webhook configurations, which judges no one
	// but the operator and does not wait for the application's policies.
	for _, b := range bindings.Items {
		if b.Name != operator.WriteProtectionPolicy && b.Name != operator.PoolClassProtectionPolicy && b.Name != operator.PoolEditorGuardPolicy && b.Name != operator.WebhookRestrictionPolicy {
			t.Errorf("ValidatingAdmissionPolicyBinding %s exists although %s does not type-check", b.Name, typeErrorPolicy)
		}
	}
	for _, name := range []string{"opengpuaas-controller", "opengpuaas-portal", "opengpuaas-metrics-reader"} {
		if exists(t, &rbacv1.ClusterRoleBinding{}, client.ObjectKey{Name: name}) {
			t.Errorf("ClusterRoleBinding %s exists although a policy does not type-check", name)
		}
	}
}

func testInstall(t *testing.T) {
	// No router has admitted the Route yet: no redirect URI, no public URL,
	// nothing after them.
	if res := reconcile(t); res.RequeueAfter == 0 {
		t.Fatalf("first reconcile did not wait for the Route: %+v", res)
	}
	if c := condition(t, operator.ConditionRouteAdmitted); c == nil || c.Status != metav1.ConditionFalse || c.Reason != operator.ReasonRouteNotYetAdmitted {
		t.Fatalf("RouteAdmitted %+v", c)
	}
	noRedirect := func(when string) {
		t.Helper()
		oc := unstr("oauth.openshift.io/v1", "OAuthClient")
		if exists(t, oc, client.ObjectKey{Name: operator.OAuthClientName}) {
			if uris, _, _ := unstructured.NestedStringSlice(oc.Object, "redirectURIs"); len(uris) > 0 {
				t.Fatalf("%s: OAuthClient redirectURIs %v", when, uris)
			}
		}
		if exists(t, &corev1.ConfigMap{}, client.ObjectKey{Namespace: appNS, Name: operator.PublicURLConfigMap}) {
			t.Fatalf("%s: the public URL was written", when)
		}
		if exists(t, &appsv1.Deployment{}, client.ObjectKey{Namespace: appNS, Name: operator.PortalDeployment}) {
			t.Fatalf("%s: the portal Deployment was written", when)
		}
	}
	noRedirect("before admission")
	// Another Route claimed the host first (oldest claim wins).
	setRouteStatus(t, admittedEntry("default", routeHost, "False", "HostAlreadyClaimed", "route squatter/portal already exposes "+routeHost+" and is older"))
	if res := reconcile(t); res.RequeueAfter == 0 {
		t.Fatal("no requeue while the host is claimed by another Route")
	}
	if ra := condition(t, operator.ConditionRouteAdmitted); ra == nil || ra.Status != metav1.ConditionFalse || ra.Reason != "HostAlreadyClaimed" || !strings.Contains(ra.Message, "squatter/portal") {
		t.Fatalf("RouteAdmitted %+v", ra)
	}
	if r := condition(t, operator.ConditionReady); r == nil || r.Reason != "RouteNotAdmitted" {
		t.Fatalf("Ready %+v", r)
	}
	noRedirect("host claimed by another Route")
	// Admitted by the router for the host.
	setRouteStatus(t, admittedEntry("default", routeHost, "True", "", ""))
	if res := reconcile(t); res.RequeueAfter == 0 {
		t.Fatalf("reconcile after admission did not wait for the rollout: %+v", res)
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
	var controllerCRB rbacv1.ClusterRoleBinding
	if !exists(t, &controllerCRB, client.ObjectKey{Name: "opengpuaas-controller"}) || rv(t, &binding) > rv(t, &controllerCRB) {
		t.Errorf("the controller ClusterRoleBinding (resourceVersion %s) was written before its policy binding (%s)", controllerCRB.ResourceVersion, binding.ResourceVersion)
	}

	markRolledOut(t)
	if res := reconcile(t); res.RequeueAfter < time.Minute {
		t.Fatalf("second reconcile %+v, want the resync", res)
	}
	cr := getCR(t)
	if c := meta.FindStatusCondition(cr.Status.Conditions, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("not Ready: %+v", cr.Status.Conditions)
	}
	for _, p := range operator.InstallOrder {
		if p == operator.PartOpenShiftAI { // off (testOpenShiftAI)
			continue
		}
		if c := meta.FindStatusCondition(cr.Status.Conditions, operator.ConditionFor(p)); c == nil || c.Status != metav1.ConditionTrue {
			t.Errorf("%s: %+v", p, c)
		}
	}
	if c := meta.FindStatusCondition(cr.Status.Conditions, operator.ConditionPoliciesTypeChecked); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("PoliciesTypeChecked %+v", c)
	}
	if cr.Status.Namespace != appNS || cr.Status.RouteHost != routeHost || !slices.Equal(cr.Status.ObservedPools, []string{poolA, poolB}) {
		t.Errorf("status %+v", cr.Status)
	}
	if !slices.Contains(cr.Finalizers, operator.Finalizer) {
		t.Errorf("finalizers %v", cr.Finalizers)
	}
	if data, _ := yaml.Marshal(cr); strings.Contains(string(data), clientSecret) {
		t.Error("the client secret appears in the OpenGPUaaS")
	}

	var ns corev1.Namespace
	if !exists(t, &ns, client.ObjectKey{Name: appNS}) || ns.Labels["pod-security.kubernetes.io/enforce"] != "restricted" || ns.Labels["openshift.io/cluster-monitoring"] != "true" {
		t.Errorf("namespace labels %v", ns.Labels)
	}
	for _, name := range []string{"opengpuaas-controller", "opengpuaas-portal", "opengpuaas-admin", "opengpuaas-gpureservations-edit", "opengpuaas-gpureservations-view", "opengpuaas-metrics-reader"} {
		if !exists(t, &rbacv1.ClusterRole{}, client.ObjectKey{Name: name}) {
			t.Errorf("ClusterRole %s missing", name)
		}
	}
	var crb rbacv1.ClusterRoleBinding
	if !exists(t, &crb, client.ObjectKey{Name: "opengpuaas-controller"}) || crb.Subjects[0].Namespace != appNS {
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
	// 16 shipped policies (dev's 11, portal-namespace-protection gone with
	// step 5b and portal-quota-protection with step 6c, step 4b's
	// gpureservation-pool-policy and gpupool-write-protection, step 5c's
	// gpureservation-team-policy, step 6d's gputeam-write-protection, step
	// 7k7's namespace-label-fence and step 8d-2's
	// gpuusagerecord-write-protection, decision 38's gpuusagehistory-write-protection,
	// decision 54's gpureservation-orphan-delete, decision 68's
	// gpureservation-ended-claim, decision 69's claim-label-protection and
	// decision 70's controller-restrictions-quotas, decision 79's
	// gpureservation-static-policy, decision 88's unmanaged-node-claims,
	// decision 90's gpu-stack-node-writes, managed-label-protection and
	// managed-node-delete-protection, and chosen-node-claims of the managed
	// pools), the write protection, decision 84's operator-restrictions-secrets, decision 110's
	// gpupoolclass-write-protection, decision 123's pool-editor-binding-guard
	// and decision 101's operator-restrictions-webhook, there with the
	// OpenShift AI option off too; one binding more, decision 79's gpureservation-policy-updates.
	if len(vaps.Items) != 33 || len(bindings.Items) != 34 {
		t.Errorf("%d policies and %d bindings, want 33 policies (28, the write protection, %s, %s, %s and %s) and 34 bindings (one more for gpureservation-policy)", len(vaps.Items), len(bindings.Items), operator.SecretRestrictionPolicy, operator.PoolClassProtectionPolicy, operator.PoolEditorGuardPolicy, operator.WebhookRestrictionPolicy)
	}
	for _, b := range bindings.Items {
		if !operator.IsManaged(b.Labels) {
			t.Errorf("binding %s does not carry the operator's label", b.Name)
		}
	}
	c := deploymentArgs(t, operator.ControllerDeployment)
	if c["--pools"] != poolA+","+poolB || c["image"] != digestApp || c["--allocation-pod-image"] != digestApp {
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
	if !exists(t, sm, client.ObjectKey{Namespace: appNS, Name: "opengpuaas-controller"}) {
		t.Error("ServiceMonitor missing")
	}

	// The router no longer admits the Route for its host: the redirect URI
	// is withdrawn until it does again.
	setRouteStatus(t, admittedEntry("default", routeHost, "False", "HostAlreadyClaimed", "route squatter/portal already exposes "+routeHost+" and is older"))
	reconcile(t)
	if !exists(t, oc, client.ObjectKey{Name: operator.OAuthClientName}) {
		t.Fatal("OAuthClient missing")
	}
	if uris, _, _ := unstructured.NestedStringSlice(oc.Object, "redirectURIs"); len(uris) > 0 || oc.Object["secret"] != clientSecret {
		t.Errorf("redirectURIs %v while the Route is not admitted (secret kept: %v)", uris, oc.Object["secret"] == clientSecret)
	}
	if c := condition(t, operator.ConditionFor(operator.PartOAuthClient)); c == nil || c.Reason != "RedirectWithdrawn" {
		t.Errorf("OAuthClientReady %+v", c)
	}
	setRouteStatus(t, admittedEntry("default", routeHost, "True", "", ""))
	reconcile(t)
	if !exists(t, oc, client.ObjectKey{Name: operator.OAuthClientName}) {
		t.Fatal("OAuthClient missing")
	}
	if uris, _, _ := unstructured.NestedStringSlice(oc.Object, "redirectURIs"); !slices.Equal(uris, []string{"https://" + routeHost + "/oauth/callback"}) {
		t.Errorf("redirectURIs %v once admitted again", uris)
	}
	if c := condition(t, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready %+v once admitted again", c)
	}

	// The router lets Routes of other namespaces claim paths under the
	// host: the redirect URI and the public URL are withdrawn.
	ownership := func(value any) {
		t.Helper()
		ic := unstr("operator.openshift.io/v1", "IngressController")
		if err := admin.Get(ctx, client.ObjectKey{Namespace: operator.IngressOperatorNamespace, Name: "default"}, ic); err != nil {
			t.Fatal(err)
		}
		ic.Object["spec"] = map[string]any{"routeAdmission": map[string]any{"namespaceOwnership": value}}
		if err := admin.Update(ctx, ic); err != nil {
			t.Fatal(err)
		}
	}
	ownership("InterNamespaceAllowed")
	reconcile(t)
	if c := condition(t, operator.ConditionRouteAdmitted); c == nil || c.Status != metav1.ConditionFalse || c.Reason != operator.ReasonInterNamespaceAllowed {
		t.Fatalf("RouteAdmitted %+v with InterNamespaceAllowed", c)
	}
	if !exists(t, oc, client.ObjectKey{Name: operator.OAuthClientName}) {
		t.Fatal("OAuthClient missing")
	}
	if uris, _, _ := unstructured.NestedStringSlice(oc.Object, "redirectURIs"); len(uris) > 0 {
		t.Errorf("redirectURIs %v with InterNamespaceAllowed", uris)
	}
	if !exists(t, &pub, client.ObjectKey{Namespace: appNS, Name: operator.PublicURLConfigMap}) || pub.Data["publicURL"] != "" {
		t.Errorf("public URL %v with InterNamespaceAllowed", pub.Data)
	}
	ownership("Strict")
	reconcile(t)
	if !exists(t, oc, client.ObjectKey{Name: operator.OAuthClientName}) {
		t.Fatal("OAuthClient missing")
	}
	if uris, _, _ := unstructured.NestedStringSlice(oc.Object, "redirectURIs"); !slices.Equal(uris, []string{"https://" + routeHost + "/oauth/callback"}) {
		t.Errorf("redirectURIs %v with Strict", uris)
	}
	if !exists(t, &pub, client.ObjectKey{Namespace: appNS, Name: operator.PublicURLConfigMap}) || pub.Data["publicURL"] != "https://"+routeHost {
		t.Errorf("public URL %v with Strict", pub.Data)
	}
	if c := condition(t, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready %+v with Strict", c)
	}
}

// testOwnWorkloads: the namespace carries the install marker of the
// OpenGPUaaS, so the ReplicaSet and the Pod of the operator's Deployment,
// which envtest has no controller-manager to create and the test creates as
// it would, do not stop the next reconcile.
func testOwnWorkloads(t *testing.T) {
	cr := getCR(t)
	var ns corev1.Namespace
	if !exists(t, &ns, client.ObjectKey{Name: appNS}) || cr.UID == "" || ns.Annotations[operator.InstallMarkerAnnotation] != string(cr.UID) {
		t.Fatalf("namespace annotations %v, want %s=%s", ns.Annotations, operator.InstallMarkerAnnotation, cr.UID)
	}
	var dep appsv1.Deployment
	if !exists(t, &dep, client.ObjectKey{Namespace: appNS, Name: operator.PortalDeployment}) {
		t.Fatal("the portal Deployment is missing")
	}
	controller := true
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: appNS, Name: dep.Name + "-5c7d8f9b4", Labels: dep.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: dep.Name, UID: dep.UID, Controller: &controller}},
		},
		Spec: appsv1.ReplicaSetSpec{Replicas: dep.Spec.Replicas, Selector: dep.Spec.Selector, Template: dep.Spec.Template},
	}
	if err := admin.Create(ctx, rs); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: appNS, Name: rs.Name + "-x2k4q", Labels: dep.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: &controller}},
		},
		Spec: dep.Spec.Template.Spec,
	}
	if err := admin.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if res := reconcile(t); res.RequeueAfter < time.Minute {
		t.Errorf("reconcile with the operator's own ReplicaSet and Pod: %+v, want the resync", res)
	}
	cr = getCR(t)
	if len(cr.Status.UnexpectedServiceAccountUse) > 0 {
		t.Errorf("status.unexpectedServiceAccountUse %v", cr.Status.UnexpectedServiceAccountUse)
	}
	if c := meta.FindStatusCondition(cr.Status.Conditions, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready %+v", c)
	}
	if err := admin.Delete(ctx, pod, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, rs); err != nil {
		t.Fatal(err)
	}
}

func testPoolChange(t *testing.T) {
	// Keys other managers own: the controller's sizes, and an old whole-card
	// key an administrator left (no longer read, but not the operator's to
	// remove).
	patch := []byte(`{"data":{"sizes.gpu-a.example.com":"10Gi","fullCardOnly.gpu-b.example.com":"GPU-B-1"}}`)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: operator.PolicyParamsConfigMap}}
	if err := admin.Patch(ctx, cm, client.RawPatch(types.MergePatchType, patch), client.FieldOwner("administrator")); err != nil {
		t.Fatal(err)
	}

	cr := getCR(t)
	cr.Spec.Pools = []string{poolA, poolC}
	if err := admin.Update(ctx, cr); err != nil {
		t.Fatal(err)
	}
	// Held before anything is loosened: the removed pool's DeviceClass is
	// now outside the pools, and the new pool has no DeviceClass, so its
	// driver, and whether the old class reaches it, is unknown.
	if res := reconcile(t); res.RequeueAfter == 0 {
		t.Fatal("no requeue while the removal is held")
	}
	if c := condition(t, operator.ConditionPoolsAvailable); c == nil || c.Reason != operator.ReasonDeviceClassMissingUnprotected ||
		!strings.Contains(c.Message, "delete or disable the DeviceClass "+poolB+" first (or list it as a pool)") {
		t.Fatalf("PoolsAvailable %+v", c)
	}
	if got := policyLiteral(t, "gpu-claim-write-protection", "pools"); got != celList(poolA, poolB) {
		t.Fatalf("while the removal is held gpu-claim-write-protection pools = %s, want the old pools", got)
	}
	if got := deploymentArgs(t, operator.ControllerDeployment)["--pools"]; got != poolA+","+poolB {
		t.Fatalf("while the removal is held controller --pools=%s", got)
	}
	// As the message asks: the removed pool's DeviceClass is deleted.
	if err := admin.Delete(ctx, &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: poolB}}); err != nil {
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
	for k, v := range map[string]string{"sizes.gpu-a.example.com": "10Gi", "fullCardOnly.gpu-b.example.com": "GPU-B-1"} {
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

// testNoPoolMadeByHand: the last pool is taken out and comes back. In between
// the policies hold an empty list, which refuses in words and lets the claims
// for other classes through.
func testNoPoolMadeByHand(t *testing.T) {
	const ns = "team-no-pool"
	teamNamespace(t, ns)
	before := getCR(t).Spec.Pools
	policies := []string{"controller-restrictions-claims", "gpu-claim-write-protection", "gpu-claim-template-write-protection", "gpu-extended-resource-protection"}
	change := func(pools []string) {
		t.Helper()
		review(t, func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Pools = pools })
		reconcile(t)
		for _, name := range []string{operator.ControllerDeployment, operator.PortalDeployment} {
			if got, there := deploymentArgs(t, name)["--pools"]; !there || got != strings.Join(pools, ",") {
				t.Errorf("%s --pools=%s, want %q", name, got, pools)
			}
		}
		markRolledOut(t)
		reconcile(t)
		for _, policy := range policies {
			if got := policyLiteral(t, policy, "pools"); got != celList(pools...) {
				t.Errorf("%s pools = %s, want %q", policy, got, pools)
			}
		}
		if got, there := params(t)["pools"]; !there || got != strings.Join(pools, ",") {
			t.Errorf("parameter pools = %s, want %q", got, pools)
		}
	}
	change([]string{})
	if c := condition(t, operator.ConditionPoolsAvailable); c == nil || c.Status != metav1.ConditionTrue || !strings.HasPrefix(c.Message, "no pool is made by hand") {
		t.Errorf("PoolsAvailable %+v", c)
	}
	if c := condition(t, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready %+v", c)
	}
	eventually(t, "a reservation is refused in words", func() error {
		err := admin.Create(ctx, reservationIn(ns, "x", poolA), client.DryRunAll)
		return refusedWith(err, "spec.pool "+poolA+" is not offered")
	})
	if err := admin.Create(ctx, claimFor(ns, "x", claimRequests(false, "nic.example.com")), client.DryRunAll); err != nil {
		t.Errorf("a claim for another class: %v", err)
	}
	change(before)
}

func testDeleteRefused(t *testing.T) {
	// A team and the first level: without a level gpureservation-policy
	// refuses the reservation (rule a3).
	tenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a",
		Labels: map[string]string{operator.DefaultTeamLabel: "tenant-a", operator.DefaultLevelLabel: "default"}}}
	if err := admin.Create(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	size := resource.MustParse("10Gi")
	a := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "a1"},
		Spec:       v1alpha1.GPUReservationSpec{Pool: poolA, Memory: &size, Duration: &metav1.Duration{Duration: time.Hour}},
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
	if c == nil || c.Reason != operator.ReasonAssignmentsExist || cr.Status.RemainingAssignments != 1 || !strings.Contains(c.Message, "1 GPUReservation") {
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
	// The operator's own fences stay with the operator.
	var left []string
	for _, b := range bindings.Items {
		left = append(left, b.Name)
	}
	slices.Sort(left)
	if !slices.Equal(left, operatorFences) {
		t.Errorf("policy bindings left %v, want only %v", left, operatorFences)
	}
	// testOpenShiftAI left the option on.
	if exists(t, &admissionregistrationv1.MutatingWebhookConfiguration{}, client.ObjectKey{Name: operator.OpenShiftAIName}) {
		t.Error("the webhook configuration is left while the namespace goes")
	}
	for _, name := range []string{"opengpuaas-controller", "opengpuaas-portal", "opengpuaas-metrics-reader"} {
		if exists(t, &rbacv1.ClusterRoleBinding{}, client.ObjectKey{Name: name}) {
			t.Errorf("ClusterRoleBinding %s left", name)
		}
	}
	if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicy{}, client.ObjectKey{Name: "gpu-claim-write-protection"}) ||
		!exists(t, &rbacv1.ClusterRole{}, client.ObjectKey{Name: "opengpuaas-controller"}) {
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
	eventuallyWithin(t, 30*time.Second, "namespace gone", func() error {
		if !exists(t, &corev1.Namespace{}, client.ObjectKey{Name: appNS}) {
			return nil
		}
		_ = admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: appNS}})
		return errors.New("namespace still there")
	})

	reconcile(t)
	if exists(t, &v1alpha1.OpenGPUaaS{}, crKey) {
		t.Fatal("the OpenGPUaaS is still there")
	}
	if exists(t, &admissionregistrationv1.ValidatingAdmissionPolicy{}, client.ObjectKey{Name: "gpu-claim-write-protection"}) {
		t.Error("policy left")
	}
	for _, o := range optionObjects(t) {
		// envtest has no namespace controller to delete the namespaced ones.
		if !strings.HasPrefix(o, "Service") && !strings.HasPrefix(o, "Deployment/") && !strings.HasPrefix(o, "NetworkPolicy/") {
			t.Errorf("%s of the OpenShift AI option left", o)
		}
	}
	for _, name := range []string{"opengpuaas-controller", "opengpuaas-admin"} {
		if exists(t, &rbacv1.ClusterRole{}, client.ObjectKey{Name: name}) {
			t.Errorf("ClusterRole %s left", name)
		}
	}
	if exists(t, unstr("oauth.openshift.io/v1", "OAuthClient"), client.ObjectKey{Name: operator.OAuthClientName}) {
		t.Error("OAuthClient left")
	}
	// The write protection stays, so does the GPUReservation CRD: OLM owns it.
	if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicy{}, client.ObjectKey{Name: operator.WriteProtectionPolicy}) {
		t.Error("the write protection of the OpenGPUaaS was removed")
	}
	crd := unstr("apiextensions.k8s.io/v1", "CustomResourceDefinition")
	if !exists(t, crd, client.ObjectKey{Name: "gpureservations.opengpuaas.io"}) {
		t.Error("the GPUReservation CRD was removed")
	}
}

// testWriteProtection: a cluster-wide holder of OLM's aggregated admin role
// for the CRD may neither change, delete nor rewrite the status of the
// OpenGPUaaS; a cluster administrator may; the operator may write the
// status and its finalizer but not the spec.
func testWriteProtection(t *testing.T) {
	cr := getCR(t)
	cr.Spec.Images.Application = "registry.example.com/evil@sha256:4444444444444444444444444444444444444444444444444444444444444444"
	eventually(t, "update by a cluster-wide editor", func() error { return deniedBy(editor.Update(ctx, cr.DeepCopy(), client.DryRunAll)) })
	if err := deniedBy(editor.Delete(ctx, getCR(t), client.DryRunAll)); err != nil {
		t.Errorf("delete by a cluster-wide editor: %v", err)
	}
	st := getCR(t)
	st.Status.Namespace = "elsewhere"
	if err := deniedBy(editor.Status().Update(ctx, st, client.DryRunAll)); err != nil {
		t.Errorf("status update by a cluster-wide editor: %v", err)
	}
	// The operator: status yes, spec no.
	if err := opClient.Update(ctx, cr.DeepCopy(), client.DryRunAll); deniedBy(err) != nil {
		t.Errorf("spec update by the operator: %v", err)
	}
	if err := opClient.Status().Update(ctx, getCR(t), client.DryRunAll); err != nil {
		t.Errorf("status update by the operator: %v", err)
	}
	// Its finalizer: an update of the main resource with the spec unchanged,
	// as the API server holds it (a typed round trip rewrites "168h" as
	// "168h0m0s", which counts as a change).
	fin := unstr(v1alpha1.GroupVersion.String(), "OpenGPUaaS")
	if err := admin.Get(ctx, crKey, fin); err != nil {
		t.Fatal(err)
	}
	fin.SetFinalizers(append(fin.GetFinalizers(), "example.com/probe"))
	if err := opClient.Update(ctx, fin, client.DryRunAll); err != nil {
		t.Errorf("finalizer update by the operator: %v", err)
	}
	// The same through the typed client changes the spec's durations, and
	// is refused: the operator writes its finalizer unstructured.
	typed := getCR(t)
	typed.Finalizers = append(typed.Finalizers, "example.com/probe")
	if err := deniedBy(opClient.Update(ctx, typed, client.DryRunAll)); err != nil {
		t.Errorf("typed finalizer update by the operator: %v", err)
	}
	// A cluster administrator may.
	if err := admin.Update(ctx, cr.DeepCopy(), client.DryRunAll); err != nil {
		t.Errorf("update by a cluster administrator: %v", err)
	}
}

// testWriteProtectionPortalToken (decision 35): with the portal's role scope,
// a user whose RBAC allows every write of the OpenGPUaaS may change spec.mig
// and the trail annotation of a trusted spec, and nothing else; without the
// scope, decision 19's rule decides. Envtest has no OpenShift scope
// authorizer: the scope is the impersonated extra, and only the policy
// stands between it and the change. Every write is a dry run, but the
// untrusted generation, which is restored.
func testWriteProtectionPortalToken(t *testing.T) {
	const user = "envtest-mig-switcher"
	for _, obj := range []client.Object{
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: user}, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"opengpuaas", "opengpuaas/status"},
			Verbs: []string{"get", "patch", "update", "delete"},
		}}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: user},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: user},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}}},
	} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
		}
		t.Cleanup(func() {
			if err := admin.Delete(ctx, obj); err != nil {
				t.Errorf("delete %T %s: %v", obj, obj.GetName(), err)
			}
		})
	}
	as := func(id rest.ImpersonationConfig) client.Client {
		c := rest.CopyConfig(restCfg)
		c.Impersonate = id
		cl, err := client.New(c, client.Options{Scheme: admin.Scheme()})
		if err != nil {
			t.Fatal(err)
		}
		return cl
	}
	scoped := as(rest.ImpersonationConfig{UserName: user, Groups: []string{"system:authenticated"}, Extra: map[string][]string{
		"scopes.authorization.openshift.io": {"user:info", "user:check-access", "role:opengpuaas-namespace-labeler:*"},
	}})
	unscoped := as(rest.ImpersonationConfig{UserName: "envtest-unscoped-admin", Groups: []string{"system:masters", "system:authenticated"}})
	patch := func(c client.Client, body string) error {
		obj := unstr(v1alpha1.GroupVersion.String(), "OpenGPUaaS")
		obj.SetName(v1alpha1.OpenGPUaaSName)
		return c.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(body)), client.DryRunAll)
	}
	const trail = `"metadata":{"annotations":{"opengpuaas.io/trail":"[]"}}`
	toDynamic := `{` + trail + `,"spec":{"mig":{"mode":"Dynamic","technologyPreviewAcknowledged":true}}}`
	toStatic := `{` + trail + `,"spec":{"mig":{"mode":"Static","technologyPreviewAcknowledged":null}}}`
	eventually(t, "the switch to Dynamic with the portal's scope", func() error { return patch(scoped, toDynamic) })
	if err := patch(scoped, toStatic); err != nil {
		t.Errorf("the switch to Static with the portal's scope: %v", err)
	}
	if err := patch(scoped, `{`+trail+`}`); err != nil {
		t.Errorf("the trail alone with the portal's scope: %v", err)
	}
	// An annotation that is there (a real write), so that its removal can be
	// tried; removed again when the step ends.
	annotate := func(value string) error {
		obj := unstr(v1alpha1.GroupVersion.String(), "OpenGPUaaS")
		obj.SetName(v1alpha1.OpenGPUaaSName)
		return admin.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"example.com/kept":`+value+`}}}`)))
	}
	if err := annotate(`"x"`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := annotate("null"); err != nil {
			t.Errorf("remove the test's annotation: %v", err)
		}
	})
	for what, body := range map[string]string{
		"spec.teamLabel":            `{"spec":{"teamLabel":"example.com/squad"}}`,
		"spec.mig with spec.images": `{"spec":{"mig":{"mode":"Dynamic","technologyPreviewAcknowledged":true},"images":{"application":"` + digestOther + `"}}}`,
		"a label":                   `{"metadata":{"labels":{"example.com/probe":"x"}}}`,
		"a finalizer":               `{"metadata":{"finalizers":["example.com/probe"]}}`,
		"another annotation":        `{"metadata":{"annotations":{"example.com/probe":"x"}}}`,
		"an annotation removed":     `{"metadata":{"annotations":{"example.com/kept":null}}}`,
		"an owner reference": `{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"Namespace","name":"default",` +
			`"uid":"00000000-0000-0000-0000-000000000001"}]}}`,
	} {
		if err := deniedBy(patch(scoped, body)); err != nil {
			t.Errorf("%s with the portal's scope: %v", what, err)
		}
		if err := patch(unscoped, body); err != nil {
			t.Errorf("%s as a cluster administrator without the scope: %v", what, err)
		}
	}
	st := getCR(t)
	st.Status.Namespace = "elsewhere"
	if err := deniedBy(scoped.Status().Update(ctx, st, client.DryRunAll)); err != nil {
		t.Errorf("a status update with the portal's scope: %v", err)
	}
	if err := deniedBy(scoped.Delete(ctx, getCR(t), client.DryRunAll)); err != nil {
		t.Errorf("a delete with the portal's scope: %v", err)
	}
	// An untrusted spec: a switch would raise the generation and re-trust it.
	cr := getCR(t)
	saved := cr.Status.UntrustedGeneration
	cr.Status.UntrustedGeneration = cr.Generation
	if err := admin.Status().Update(ctx, cr); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cr := getCR(t)
		cr.Status.UntrustedGeneration = saved
		if err := admin.Status().Update(ctx, cr); err != nil {
			t.Errorf("restore status.untrustedGeneration: %v", err)
		}
	})
	if err := deniedBy(patch(scoped, toDynamic)); err != nil {
		t.Errorf("the switch of an untrusted spec with the portal's scope: %v", err)
	}
	if err := deniedBy(patch(scoped, `{`+trail+`}`)); err != nil {
		t.Errorf("the trail alone on an untrusted spec with the portal's scope: %v", err)
	}
	if err := patch(unscoped, toDynamic); err != nil {
		t.Errorf("the same as a cluster administrator without the scope: %v", err)
	}
}

// testWriteProtectionDiffers: a match condition added by another field
// manager would switch the policy off; server-side apply does not remove a
// field it does not own, so the operator refuses to reconcile until an
// administrator removes it.
func testWriteProtectionDiffers(t *testing.T) {
	vap := &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: operator.WriteProtectionPolicy}}
	off := []byte(`{"spec":{"matchConditions":[{"name":"never","expression":"false"}]}}`)
	if err := admin.Patch(ctx, vap, client.RawPatch(types.MergePatchType, off), client.FieldOwner("intruder")); err != nil {
		t.Fatal(err)
	}
	// Drift the operator would otherwise repair.
	if err := admin.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "gpu-claim-write-protection"}}); err != nil {
		t.Fatal(err)
	}
	if res := reconcile(t); res.RequeueAfter == 0 {
		t.Fatal("no requeue while the write protection differs")
	}
	if c := condition(t, operator.ConditionWriteProtection); c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "matchConditions") {
		t.Fatalf("WriteProtectionReady %+v", c)
	}
	if exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, client.ObjectKey{Name: "gpu-claim-write-protection"}) {
		t.Fatal("the operator reconciled while the write protection differs")
	}
	remove := []byte(`[{"op":"remove","path":"/spec/matchConditions"}]`)
	if err := admin.Patch(ctx, vap, client.RawPatch(types.JSONPatchType, remove)); err != nil {
		t.Fatal(err)
	}
	reconcile(t)
	if c := condition(t, operator.ConditionWriteProtection); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("WriteProtectionReady %+v", c)
	}
	// The spec may have been written while the policy was switched off.
	if c := condition(t, operator.ConditionSpecUntrusted); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("SpecUntrusted %+v", c)
	}
	if exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, client.ObjectKey{Name: "gpu-claim-write-protection"}) {
		t.Fatal("the operator reconciled a spec written while the write protection was off")
	}
	review(t, nil)
	reconcile(t)
	if c := condition(t, operator.ConditionSpecUntrusted); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("SpecUntrusted %+v after the review", c)
	}
	if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, client.ObjectKey{Name: "gpu-claim-write-protection"}) {
		t.Fatal("the binding was not repaired once the write protection was back and the spec reviewed")
	}
	// Deleted outright, it is applied again.
	if err := admin.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: operator.WriteProtectionPolicy}}); err != nil {
		t.Fatal(err)
	}
	reconcile(t)
	if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, client.ObjectKey{Name: operator.WriteProtectionPolicy}) {
		t.Fatal("the write protection binding was not applied again")
	}
	review(t, nil)
	reconcile(t)
	if c := condition(t, operator.ConditionSpecUntrusted); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("SpecUntrusted %+v after the review", c)
	}
	// Loosened and put back between two reconciles: the spec is what the
	// operator renders, but its generation tells it changed.
	before := getCR(t).Status.UntrustedGeneration
	for _, fp := range []string{"Ignore", "Fail"} {
		patch := []byte(`{"spec":{"failurePolicy":"` + fp + `"}}`)
		if err := admin.Patch(ctx, vap, client.RawPatch(types.MergePatchType, patch)); err != nil {
			t.Fatal(err)
		}
	}
	reconcile(t)
	cr := getCR(t)
	if c := meta.FindStatusCondition(cr.Status.Conditions, operator.ConditionSpecUntrusted); c == nil || c.Status != metav1.ConditionTrue || cr.Status.UntrustedGeneration <= before {
		t.Fatalf("SpecUntrusted %+v, untrusted generation %d (was %d) after the policy was changed and changed back", c, cr.Status.UntrustedGeneration, before)
	}
	review(t, nil)
	reconcile(t)
	if c := condition(t, operator.ConditionSpecUntrusted); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("SpecUntrusted %+v after the review", c)
	}
}

// testUntrustedSpec: while the write protection is missing, a cluster-wide
// editor changes the spec; once the operator puts the protection back it
// applies nothing, an annotation change does not count as a review, and a
// cluster administrator's change of the spec does.
func testUntrustedSpec(t *testing.T) {
	for _, obj := range []client.Object{
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: operator.WriteProtectionPolicy}},
		&admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: operator.WriteProtectionPolicy}},
	} {
		if err := admin.Delete(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	evil := "registry.example.com/evil@sha256:5555555555555555555555555555555555555555555555555555555555555555"
	eventually(t, "the editor writes the spec once the policy is unloaded", func() error {
		cr := getCR(t)
		cr.Spec.Images.Application = evil
		return editor.Update(ctx, cr)
	})
	edited := getCR(t)
	// Drift the operator would otherwise repair.
	if err := admin.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "gpu-claim-write-protection"}}); err != nil {
		t.Fatal(err)
	}
	if res := reconcile(t); res.RequeueAfter == 0 {
		t.Fatal("no requeue while the spec is untrusted")
	}
	untrusted := func(when string) {
		t.Helper()
		cr := getCR(t)
		c := meta.FindStatusCondition(cr.Status.Conditions, operator.ConditionSpecUntrusted)
		if c == nil || c.Status != metav1.ConditionTrue || !strings.Contains(c.Message, "spec.reviewed") {
			t.Fatalf("%s: SpecUntrusted %+v", when, c)
		}
		if cr.Status.UntrustedGeneration < edited.Generation {
			t.Fatalf("%s: status.untrustedGeneration %d, want at least %d", when, cr.Status.UntrustedGeneration, edited.Generation)
		}
		if img := deploymentArgs(t, operator.ControllerDeployment)["image"]; img != digestApp {
			t.Fatalf("%s: the controller runs %s", when, img)
		}
		if exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, client.ObjectKey{Name: "gpu-claim-write-protection"}) {
			t.Fatalf("%s: the operator applied an untrusted spec", when)
		}
	}
	untrusted("after the repair")
	var vap admissionregistrationv1.ValidatingAdmissionPolicy
	if !exists(t, &vap, client.ObjectKey{Name: operator.WriteProtectionPolicy}) || vap.Annotations[operator.AnnotationUntrustedGeneration] != strconv.FormatInt(edited.Generation, 10) {
		t.Fatalf("the policy records %v, want generation %d", vap.Annotations, edited.Generation)
	}
	// The protection is enforced again: the editor is refused, and so is a
	// ServiceAccount of the operator's name with another UID.
	eventually(t, "update by a cluster-wide editor", func() error { return deniedBy(editor.Update(ctx, getCR(t), client.DryRunAll)) })
	if err := deniedBy(sameName.Status().Update(ctx, getCR(t), client.DryRunAll)); err != nil {
		t.Errorf("status update by the operator's name with another UID: %v", err)
	}
	if err := opClient.Status().Update(ctx, getCR(t), client.DryRunAll); err != nil {
		t.Errorf("status update by the operator: %v", err)
	}
	// An annotation does not increase the generation.
	cr := getCR(t)
	cr.Annotations = map[string]string{"example.com/reviewed": "yes"}
	if err := admin.Update(ctx, cr); err != nil {
		t.Fatal(err)
	}
	reconcile(t)
	untrusted("after an annotation change")
	// A cluster administrator reviews: the image goes back to the default.
	review(t, func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Images.Application = "" })
	reconcile(t)
	if c := condition(t, operator.ConditionSpecUntrusted); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("SpecUntrusted %+v after the review", c)
	}
	if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, client.ObjectKey{Name: "gpu-claim-write-protection"}) {
		t.Fatal("drift not repaired after the review")
	}
	if img := deploymentArgs(t, operator.ControllerDeployment)["image"]; img != digestApp {
		t.Fatalf("the controller runs %s after the review", img)
	}
	markRolledOut(t)
	reconcile(t)
	if c := condition(t, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("Ready %+v after the review", c)
	}
}

// testInvalidSpecRepairs: a route host outside the ingress domain is
// refused, and the operator keeps the application in step with the last
// valid spec on the resync.
func testInvalidSpecRepairs(t *testing.T) {
	cr := getCR(t)
	cr.Spec.Route.Host = "portal.example.org"
	if err := admin.Update(ctx, cr); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "controller-restrictions-pods"}}); err != nil {
		t.Fatal(err)
	}
	res := reconcile(t)
	if res.RequeueAfter < time.Minute {
		t.Errorf("requeue %v, want the resync period", res.RequeueAfter)
	}
	st := getCR(t).Status
	if c := meta.FindStatusCondition(st.Conditions, operator.ConditionSpecValid); c == nil || c.Reason != operator.ReasonInvalidSpec || !strings.Contains(c.Message, "not under the cluster ingress domain") {
		t.Fatalf("SpecValid %+v", c)
	}
	if c := meta.FindStatusCondition(st.Conditions, operator.ConditionReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != operator.ReasonInvalidSpec {
		t.Fatalf("Ready %+v", c)
	}
	if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, client.ObjectKey{Name: "controller-restrictions-pods"}) {
		t.Error("drift not repaired while the spec is invalid")
	}
	route := unstr("route.openshift.io/v1", "Route")
	if !exists(t, route, client.ObjectKey{Namespace: appNS, Name: operator.RouteName}) {
		t.Fatal("Route missing")
	}
	if h, _, _ := unstructured.NestedString(route.Object, "spec", "host"); h != routeHost {
		t.Errorf("Route host %q, want the last valid %s", h, routeHost)
	}
	if st.AppliedSpec == nil || st.AppliedSpec.Route.Host != routeHost {
		t.Errorf("status.appliedSpec %+v", st.AppliedSpec)
	}
	cr = getCR(t)
	cr.Spec.Route.Host = routeHost
	if err := admin.Update(ctx, cr); err != nil {
		t.Fatal(err)
	}
	markRolledOut(t)
	reconcile(t)
	if c := condition(t, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("Ready %+v after the spec is valid again", c)
	}
}

// testPreflight: a Secret name the operator may not read is reported
// before anything is written.
func testPreflight(t *testing.T) {
	cr := getCR(t)
	cr.Spec.Secrets.OAuthClient = "other-oauth-client"
	if err := admin.Update(ctx, cr); err != nil {
		t.Fatal(err)
	}
	if res := reconcile(t); res.RequeueAfter == 0 {
		t.Fatal("no requeue while rights are missing")
	}
	c := condition(t, operator.ConditionPermissions)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "Forbidden" || !strings.Contains(c.Message, "get the Secret "+appNS+"/other-oauth-client") {
		t.Fatalf("PermissionsReady %+v", c)
	}
	if args := deploymentArgs(t, operator.ProxyDeployment); args["image"] != digestProxy {
		t.Fatalf("proxy %v", args)
	}
	cr = getCR(t)
	cr.Spec.Secrets.OAuthClient = ""
	if err := admin.Update(ctx, cr); err != nil {
		t.Fatal(err)
	}
	markRolledOut(t)
	reconcile(t)
	if c := condition(t, operator.ConditionPermissions); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("PermissionsReady %+v", c)
	}
}

// testUnprotectedDeviceClasses: a DeviceClass that is not a pool and that
// no selector pins to another driver (here one without a selector, which
// selects every device) stops the install on every reconcile: an installed
// system keeps its policies and roles repaired, but its Deployments are
// not touched. The install resumes once the class is acknowledged; a pool
// class without a driver pin stops it too. A class pinned to another
// driver does not.
func testUnprotectedDeviceClasses(t *testing.T) {
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "controller-restrictions-pods"}}
	// The DeviceClasses cannot be listed: the error is returned, Ready is
	// kept, and the fences are still repaired.
	if err := admin.Delete(ctx, binding); err != nil {
		t.Fatal(err)
	}
	listFailing := *rec
	listFailing.Kube = failingListKube{Kube: rec.Kube}
	if _, err := listFailing.Reconcile(ctx, ctrl.Request{NamespacedName: crKey}); err == nil || !strings.Contains(err.Error(), "list DeviceClasses") {
		t.Fatalf("reconcile with the DeviceClass list failing: %v", err)
	}
	if c := condition(t, operator.ConditionPoolsAvailable); c == nil || c.Reason != operator.ReasonListFailed {
		t.Fatalf("PoolsAvailable %+v", c)
	}
	if c := condition(t, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("Ready %+v changed by a list failure on an installed system", c)
	}
	if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, client.ObjectKey{Name: binding.Name}) {
		t.Fatal("the deleted policy binding was not repaired while the DeviceClasses could not be listed")
	}

	broad := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "every-device.example.com"}}
	other := &resourcev1.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{Name: "nic.example.com"},
		Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{
			CEL: &resourcev1.CELDeviceSelector{Expression: `device.driver == "nic.example.com"`},
		}}},
	}
	for _, dc := range []*resourcev1.DeviceClass{broad, other} {
		if err := admin.Create(ctx, dc); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, dc := range []*resourcev1.DeviceClass{broad, other} {
			_ = admin.Delete(ctx, dc)
		}
	})
	// Drift: a fence binding and the parameter ConfigMap the operator
	// repairs while the gate holds, and a Deployment it must not touch
	// until then.
	if err := admin.Delete(ctx, binding); err != nil {
		t.Fatal(err)
	}
	// The parameter ConfigMap only after the break-glass of decision 67.
	breakParamsGuard(t)
	proxy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: operator.ProxyDeployment}}
	if err := admin.Delete(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if res := reconcile(t); res.RequeueAfter == 0 {
			t.Fatal("no requeue while an unprotected DeviceClass exists")
		}
		st := getCR(t).Status
		c := meta.FindStatusCondition(st.Conditions, operator.ConditionPoolsAvailable)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != operator.ReasonUnprotectedDeviceClasses ||
			!strings.Contains(c.Message, broad.Name) || strings.Contains(c.Message, other.Name) || !strings.Contains(c.Message, "spec.acknowledgedDeviceClasses") {
			t.Fatalf("PoolsAvailable %+v", c)
		}
		if c := meta.FindStatusCondition(st.Conditions, operator.ConditionReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != operator.ReasonUnprotectedDeviceClasses {
			t.Fatalf("Ready %+v", c)
		}
		if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, client.ObjectKey{Name: binding.Name}) {
			t.Fatal("the deleted policy binding was not repaired while the gate holds on an installed system")
		}
		if !exists(t, &corev1.ConfigMap{}, client.ObjectKey{Namespace: appNS, Name: operator.PolicyParamsConfigMap}) {
			t.Fatal("the deleted parameter ConfigMap was not repaired while the gate holds on an installed system")
		}
		if exists(t, &appsv1.Deployment{}, client.ObjectKey{Namespace: appNS, Name: operator.ProxyDeployment}) {
			t.Fatal("the operator applied a Deployment while an unprotected DeviceClass exists")
		}
	}

	// A pool class without a driver pin: its driver cannot be told.
	var pool resourcev1.DeviceClass
	if err := admin.Get(ctx, client.ObjectKey{Name: poolB}, &pool); err != nil {
		t.Fatal(err)
	}
	pinned := pool.Spec.Selectors
	restorePool := func() error {
		var dc resourcev1.DeviceClass
		if err := admin.Get(ctx, client.ObjectKey{Name: poolB}, &dc); err != nil {
			return err
		}
		dc.Spec.Selectors = pinned
		return admin.Update(ctx, &dc)
	}
	pool.Spec.Selectors = []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: `device.attributes["gpu-b.example.com"].model == "B"`}}}
	if err := admin.Update(ctx, &pool); err != nil {
		t.Fatal(err)
	}
	// A failure below must not leave the next steps an unpinned pool.
	t.Cleanup(func() {
		if err := restorePool(); err != nil {
			t.Errorf("restore the selectors of %s: %v", poolB, err)
		}
	})
	reconcile(t)
	if c := condition(t, operator.ConditionPoolsAvailable); c == nil || c.Reason != operator.ReasonPoolDriverUnknown || !strings.Contains(c.Message, poolB) {
		t.Fatalf("PoolsAvailable %+v with a pool class without a driver pin", c)
	}
	if err := restorePool(); err != nil {
		t.Fatal(err)
	}

	// Acknowledged, the class no longer stops the install.
	setAcknowledged := func(names []string) error {
		cr := getCR(t)
		cr.Spec.AcknowledgedDeviceClasses = names
		return admin.Update(ctx, cr)
	}
	if err := setAcknowledged([]string{broad.Name}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := setAcknowledged(nil); err != nil {
			t.Errorf("clear spec.acknowledgedDeviceClasses: %v", err)
		}
	})
	reconcile(t)
	if !exists(t, &appsv1.Deployment{}, client.ObjectKey{Namespace: appNS, Name: operator.ProxyDeployment}) {
		t.Fatal("the proxy Deployment was not repaired once the class was acknowledged")
	}
	if c := condition(t, operator.ConditionPoolsAvailable); c == nil || c.Status != metav1.ConditionTrue || !strings.Contains(c.Message, "acknowledged: "+broad.Name) {
		t.Errorf("PoolsAvailable %+v with the class acknowledged and a class of another driver left", c)
	}
	markRolledOut(t)
	reconcile(t)
	if c := condition(t, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready %+v", c)
	}
	if err := admin.Delete(ctx, broad); err != nil {
		t.Fatal(err)
	}
	if err := setAcknowledged(nil); err != nil {
		t.Fatal(err)
	}
	reconcile(t)
	if c := condition(t, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready %+v once the class is gone", c)
	}
}

// testTolerationKeysChange: spec.allocationPod.tolerationKeys reaches the
// controller's argument and the policy literal; during the rollout the
// policy admits the old and the new keys together, and only the new ones
// once the Deployments run.
func testTolerationKeysChange(t *testing.T) {
	const literal, arg = "allocationPodTolerationKeys", "--allocation-pod-tolerations"
	set := func(keys ...string) {
		t.Helper()
		cr := getCR(t)
		cr.Spec.AllocationPod.TolerationKeys = keys
		if err := admin.Update(ctx, cr); err != nil {
			t.Fatal(err)
		}
	}
	set("nvidia.com/gpu")
	reconcile(t)
	markRolledOut(t)
	reconcile(t)
	if got := deploymentArgs(t, operator.ControllerDeployment)[arg]; got != "nvidia.com/gpu" {
		t.Fatalf("controller %s=%q", arg, got)
	}
	if got := policyLiteral(t, "controller-restrictions-pods", literal); got != celList("nvidia.com/gpu") {
		t.Fatalf("%s = %s", literal, got)
	}

	set("example.com/dedicated")
	if res := reconcile(t); res.RequeueAfter == 0 {
		t.Fatal("did not wait for the rollout")
	}
	if got := deploymentArgs(t, operator.ControllerDeployment)[arg]; got != "example.com/dedicated" {
		t.Errorf("during the rollout controller %s=%q, want the new key", arg, got)
	}
	if got := policyLiteral(t, "controller-restrictions-pods", literal); got != celList("example.com/dedicated", "nvidia.com/gpu") {
		t.Errorf("during the rollout %s = %s, want the new and the old key", literal, got)
	}
	if c := condition(t, operator.ConditionFor(operator.PartPolicies)); c == nil || c.Reason != "Transitional" || !strings.Contains(c.Message, "toleration keys example.com/dedicated,nvidia.com/gpu") {
		t.Errorf("Policies condition %+v", c)
	}
	markRolledOut(t)
	reconcile(t)
	if got := policyLiteral(t, "controller-restrictions-pods", literal); got != celList("example.com/dedicated") {
		t.Errorf("after the rollout %s = %s", literal, got)
	}

	set()
	reconcile(t)
	markRolledOut(t)
	reconcile(t)
	if got := deploymentArgs(t, operator.ControllerDeployment)[arg]; got != "" {
		t.Errorf("controller %s=%q, want none", arg, got)
	}
	if got := policyLiteral(t, "controller-restrictions-pods", literal); got != "[]" {
		t.Errorf("%s = %s, want []", literal, got)
	}
	if c := condition(t, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready %+v", c)
	}
}

// testUserWorkloadMonitoring (decision 84, TestOperatorUserWorkloadRemovesLabel
// of the design): switched to spec.monitoring.mode UserWorkload, the
// operator removes the platform label from the namespace even where another
// manager set it (server-side apply alone would leave it), marks the
// namespace, creates the scraper ServiceAccount and its token Secret,
// binds the metrics reader to it alone and deletes the platform
// Prometheus' Role and binding; MonitoringReady is False until user
// workload monitoring is enabled. Back to Platform, the label, the Role and
// the binding return and the scraper's ServiceAccount and Secret go.
func testUserWorkloadMonitoring(t *testing.T) {
	const label = "openshift.io/cluster-monitoring"
	setMode := func(mode v1alpha1.MonitoringMode) {
		t.Helper()
		cr := getCR(t)
		cr.Spec.Monitoring.Mode = mode
		if err := admin.Update(ctx, cr); err != nil {
			t.Fatal(err)
		}
		reconcile(t)
		markRolledOut(t)
		reconcile(t)
	}
	// Another manager owns the label, as on a namespace an administrator
	// labelled: it removes the label and sets it again (setting the same
	// value alone changes nothing and takes no ownership).
	for _, value := range []string{"null", `"true"`} {
		if err := admin.Patch(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: appNS}},
			client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"`+label+`":`+value+`}}}`)), client.FieldOwner("an-administrator")); err != nil {
			t.Fatal(err)
		}
	}
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openshift-monitoring"}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}

	setMode(v1alpha1.MonitoringUserWorkload)
	var ns corev1.Namespace
	if !exists(t, &ns, client.ObjectKey{Name: appNS}) || ns.Labels[label] != "" || ns.Annotations[operator.MonitoringAnnotation] != "user-workload" {
		t.Errorf("namespace labels %v annotations %v, want no %s and the user-workload marker", ns.Labels, ns.Annotations, label)
	}
	var sec corev1.Secret
	if !exists(t, &sec, client.ObjectKey{Namespace: appNS, Name: operator.MetricsScraperSecret}) ||
		sec.Type != corev1.SecretTypeServiceAccountToken || sec.Annotations[corev1.ServiceAccountNameKey] != operator.MetricsScraperSA {
		t.Errorf("token Secret %s: type %q annotations %v", operator.MetricsScraperSecret, sec.Type, sec.Annotations)
	}
	if !exists(t, &corev1.ServiceAccount{}, client.ObjectKey{Namespace: appNS, Name: operator.MetricsScraperSA}) {
		t.Errorf("no ServiceAccount %s", operator.MetricsScraperSA)
	}
	var crb rbacv1.ClusterRoleBinding
	if !exists(t, &crb, client.ObjectKey{Name: "opengpuaas-metrics-reader"}) ||
		!slices.Equal(crb.Subjects, []rbacv1.Subject{{Kind: "ServiceAccount", Name: operator.MetricsScraperSA, Namespace: appNS}}) {
		t.Errorf("metrics reader subjects %+v", crb.Subjects)
	}
	if exists(t, &rbacv1.Role{}, client.ObjectKey{Namespace: appNS, Name: operator.PlatformPrometheusRole}) ||
		exists(t, &rbacv1.RoleBinding{}, client.ObjectKey{Namespace: appNS, Name: operator.PlatformPrometheusRole}) {
		t.Error("the platform Prometheus' Role or RoleBinding is left in UserWorkload mode")
	}
	if c := condition(t, operator.ConditionFor(operator.PartMonitoring)); c == nil || c.Status != metav1.ConditionFalse || c.Reason != operator.ReasonUserWorkloadMonitoringDisabled {
		t.Errorf("Monitoring condition %+v, want False %s", c, operator.ReasonUserWorkloadMonitoringDisabled)
	}

	cfg := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-monitoring", Name: "cluster-monitoring-config"},
		Data:       map[string]string{"config.yaml": "enableUserWorkload: true\n"},
	}
	if err := admin.Create(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	reconcile(t)
	if c := condition(t, operator.ConditionFor(operator.PartMonitoring)); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Monitoring condition %+v with user workload monitoring enabled, want True", c)
	}

	setMode(v1alpha1.MonitoringPlatform)
	if !exists(t, &ns, client.ObjectKey{Name: appNS}) || ns.Labels[label] != "true" || ns.Annotations[operator.MonitoringAnnotation] != "" {
		t.Errorf("namespace labels %v annotations %v, want %s=true and no marker", ns.Labels, ns.Annotations, label)
	}
	if exists(t, &corev1.Secret{}, client.ObjectKey{Namespace: appNS, Name: operator.MetricsScraperSecret}) ||
		exists(t, &corev1.ServiceAccount{}, client.ObjectKey{Namespace: appNS, Name: operator.MetricsScraperSA}) {
		t.Error("the scraper's ServiceAccount or token Secret is left in Platform mode")
	}
	if !exists(t, &rbacv1.Role{}, client.ObjectKey{Namespace: appNS, Name: operator.PlatformPrometheusRole}) ||
		!exists(t, &crb, client.ObjectKey{Name: "opengpuaas-metrics-reader"}) || crb.Subjects[0].Name != operator.PlatformPrometheusRole {
		t.Errorf("Platform mode: Role %s missing or metrics reader subjects %+v", operator.PlatformPrometheusRole, crb.Subjects)
	}
	if err := admin.Delete(ctx, cfg); err != nil {
		t.Fatal(err)
	}
}

// testOperatorSecretRestriction (decision 84, review of #231): the
// operator holds create on Secrets cluster-wide, which RBAC cannot narrow by
// name, so operator-restrictions-secrets admits, from the operator's
// identity only, the scraper's token Secret of its ServiceAccount in the
// application namespace and nothing else. Another user's Secret is never
// judged.
func testOperatorSecretRestriction(t *testing.T) {
	const denial = "the GPU portal operator may create only the Secret opengpuaas-metrics-scraper-token"
	reconcile(t)
	secret := func(ns, name string, typ corev1.SecretType, sa string) *corev1.Secret {
		s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Type: typ}
		if sa != "" {
			s.Annotations = map[string]string{corev1.ServiceAccountNameKey: sa}
		}
		return s
	}
	denied := func(err error) error {
		if err != nil && apierrors.IsForbidden(err) && strings.Contains(err.Error(), denial) {
			return nil
		}
		return fmt.Errorf("not denied by operator-restrictions-secrets: %v", err)
	}
	token, scraper := corev1.SecretTypeServiceAccountToken, operator.MetricsScraperSA
	eventually(t, "the operator creates another Secret", func() error {
		return denied(opClient.Create(ctx, secret(appNS, "other", corev1.SecretTypeOpaque, ""), client.DryRunAll))
	})
	for name, s := range map[string]*corev1.Secret{
		"another type":                    secret(appNS, operator.MetricsScraperSecret, corev1.SecretTypeOpaque, scraper),
		"another ServiceAccount":          secret(appNS, operator.MetricsScraperSecret, token, operator.ControllerSA),
		"a namespace not the application": secret(operatorNS, operator.MetricsScraperSecret, token, scraper),
	} {
		if err := denied(opClient.Create(ctx, s, client.DryRunAll)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := opClient.Create(ctx, secret(appNS, operator.MetricsScraperSecret, token, scraper), client.DryRunAll); err != nil {
		t.Errorf("the scraper's token Secret refused: %v", err)
	}
	if err := admin.Create(ctx, secret(appNS, "an-administrators-secret", corev1.SecretTypeOpaque, ""), client.DryRunAll); err != nil {
		t.Errorf("a cluster administrator's Secret refused: %v", err)
	}
}

// exerciseAdoptionGrant uses the operator client, including its service account
// groups. Wait for authorization caches to settle before each reconcile.
func exerciseAdoptionGrant(t *testing.T) {
	t.Helper()
	const grant = "opengpuaas-operator-adoption"
	md := metav1.ObjectMeta{Name: grant, Namespace: appNS}
	role := &rbacv1.Role{ObjectMeta: md}
	binding := &rbacv1.RoleBinding{ObjectMeta: md, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: grant}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: operator.OperatorServiceAccountName, Namespace: operatorNS}}}
	rules := []rbacv1.PolicyRule{
		{APIGroups: []string{"apps"}, Resources: []string{"deployments", "replicasets", "statefulsets", "daemonsets"}, Verbs: []string{"list"}},
		{APIGroups: []string{"batch"}, Resources: []string{"jobs", "cronjobs"}, Verbs: []string{"list"}},
	}
	kinds := []string{"Deployment", "ReplicaSet", "StatefulSet", "DaemonSet", "Job", "CronJob"}
	for _, obj := range []client.Object{role, binding} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	for missing := range len(kinds) + 1 {
		role.Rules = nil
		for _, rule := range rules {
			copyRule := rule.DeepCopy()
			if missing < len(kinds) {
				resource := strings.ToLower(kinds[missing]) + "s"
				copyRule.Resources = slices.DeleteFunc(copyRule.Resources, func(s string) bool { return s == resource })
			}
			role.Rules = append(role.Rules, *copyRule)
		}
		if err := admin.Update(ctx, role); err != nil {
			t.Fatal(err)
		}
		eventually(t, "operator workload list scope", func() error {
			for i, kind := range kinds {
				group := "apps"
				if i >= 4 {
					group = "batch"
				}
				for _, ns := range []string{appNS, operatorNS, "default", ""} {
					list := &metav1.PartialObjectMetadataList{}
					list.SetGroupVersionKind(schema.GroupVersionKind{Group: group, Version: "v1", Kind: kind + "List"})
					err := opClient.List(ctx, list, client.InNamespace(ns))
					if ns == appNS && i != missing {
						if err != nil {
							return err
						}
					} else if !apierrors.IsForbidden(err) {
						return fmt.Errorf("list %s in %q should be forbidden, got %v", kind, ns, err)
					}
				}
			}
			return nil
		})
		if missing == len(kinds) {
			break
		}
		res := reconcile(t)
		cr := getCR(t)
		c := meta.FindStatusCondition(cr.Status.Conditions, operator.ConditionFor(operator.PartNamespace))
		if res.RequeueAfter != 30*time.Second || c == nil || c.Reason != "AdoptionAccessRequired" || !strings.Contains(c.Message, kinds[missing]) {
			t.Fatalf("missing %s: %+v %+v", kinds[missing], res, c)
		}
		var n corev1.Namespace
		if !exists(t, &n, client.ObjectKey{Name: appNS}) || n.Annotations[operator.InstallMarkerAnnotation] != "" {
			t.Fatal("namespace changed on refusal")
		}
		for _, name := range []string{operator.ControllerSA, operator.PortalSA} {
			if exists(t, &corev1.ServiceAccount{}, client.ObjectKey{Namespace: appNS, Name: name}) {
				t.Fatalf("created %s on refusal", name)
			}
		}
	}
}

// Change the namespace between the last check and the marker write.
type racingNamespace struct {
	operator.Kube
	conflicted bool
}

func (k *racingNamespace) Apply(ctx context.Context, obj *unstructured.Unstructured) error {
	if obj.GetKind() != "Namespace" || obj.GetName() != appNS {
		return k.Kube.Apply(ctx, obj)
	}
	n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: appNS}}
	if err := admin.Patch(ctx, n, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"test-adoption-race":"changed"}}}`))); err != nil {
		return err
	}
	err := k.Kube.Apply(ctx, obj)
	k.conflicted = apierrors.IsConflict(err)
	return err
}
