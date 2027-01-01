//go:build e2e

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The OLM install test installs the operator from a catalog image and the
// application through the OpenGPUaaS, then removes both. It needs a fresh
// environment and is skipped unless E2E_OLM=1:
//
//	E2E_OLM=1                       run it
//	E2E_OLM_CATALOG_IMAGE=<ref>     catalog image, by digest (required)
//	E2E_OLM_POOLS=<a,b>             DeviceClasses to offer (required, must exist)
//	E2E_OLM_PROTECTED=<a,b>         protected DeviceClasses (decision 48); on the
//	                                simulated driver vendor.gpu-c.example.com and
//	                                vendor.gpu-d.example.com, or the install is held
//	E2E_OLM_CHANNEL=<channel>       subscription channel (default stable)
//
// Fresh means: no namespace opengpuaas or opengpuaas-operator, no
// OpenGPUaaS, no other install of the application (the Kustomize one
// included) and no GPUReservation. Everything lives in the namespace
// opengpuaas-operator (CatalogSource, OperatorGroup, Subscription) and the
// application namespace; nothing is created in an openshift-* namespace.
const (
	olmOperatorNS = "opengpuaas-operator"
	olmAppNS      = "opengpuaas"
	olmPackage    = "opengpuaas"
	olmCatalog    = "opengpuaas-catalog"
)

var digestRef = regexp.MustCompile(`^[^@\s]+@sha256:[a-f0-9]{64}$`)

func olmObject(apiVersion, kind, ns, name string, fields map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: fields}
	if u.Object == nil {
		u.Object = map[string]any{}
	}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetNamespace(ns)
	u.SetName(name)
	return u
}

func randomSecret(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return strings.TrimRight(base64.RawURLEncoding.EncodeToString(b), "=")
}

func waitFor(t *testing.T, timeout time.Duration, what string, ok func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		done, err := ok()
		if err != nil {
			t.Fatalf("waiting for %s: %v", what, err)
		}
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(5 * time.Second)
	}
}

func TestOLMInstall(t *testing.T) {
	if os.Getenv("E2E_OLM") != "1" {
		t.Skip("set E2E_OLM=1 to install through OLM (needs a fresh environment, see olm_test.go)")
	}
	catalog := os.Getenv("E2E_OLM_CATALOG_IMAGE")
	if !digestRef.MatchString(catalog) {
		t.Fatal("E2E_OLM_CATALOG_IMAGE must be the catalog image by digest")
	}
	var pools []string
	for _, p := range strings.Split(os.Getenv("E2E_OLM_POOLS"), ",") {
		if p = strings.TrimSpace(p); p != "" {
			pools = append(pools, p)
		}
	}
	if len(pools) == 0 {
		t.Fatal("E2E_OLM_POOLS must list the DeviceClasses to offer")
	}
	channel := os.Getenv("E2E_OLM_CHANNEL")
	if channel == "" {
		channel = "stable"
	}
	ctx := context.Background()

	// Refuse anything but a fresh environment.
	for _, ns := range []string{olmOperatorNS, olmAppNS} {
		err := k8sClient.Get(ctx, client.ObjectKey{Name: ns}, &corev1.Namespace{})
		if err == nil {
			t.Fatalf("namespace %s exists: the OLM test needs a fresh environment", ns)
		} else if !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
	}

	// A clean cluster may not serve OpenGPUaaS yet. Distinguish an absent
	// CRD from discovery failure before installing an operator.
	crd := olmObject("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", "opengpuaas.opengpuaas.io", nil)
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(crd), crd); err == nil {
		if err := applicationAbsent(ctx, k8sClient); err != nil {
			t.Fatal(err)
		}
	} else if !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}

	create := func(obj client.Object) {
		t.Helper()
		if err := k8sClient.Create(ctx, obj); err != nil {
			t.Fatalf("create %s %s: %v", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName(), err)
		}
	}
	deleteAndWait := func(obj client.Object) bool {
		uid := obj.GetUID()
		var opts []client.DeleteOption
		if uid != "" {
			opts = append(opts, client.Preconditions{UID: &uid})
		}
		if err := k8sClient.Delete(ctx, obj, opts...); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete %s: %v", obj.GetName(), err)
			return false
		}
		deadline := time.Now().Add(10 * time.Minute)
		for time.Now().Before(deadline) {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); apierrors.IsNotFound(err) {
				return true
			}
			if uid != "" && obj.GetUID() != uid {
				t.Errorf("%s replaced during removal", obj.GetName())
				return false
			}
			time.Sleep(5 * time.Second)
		}
		t.Errorf("%s not removed", obj.GetName())
		return false
	}

	// 1. The operator: namespace, CatalogSource, OperatorGroup (all
	// namespaces), Subscription.
	operatorNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: olmOperatorNS}}
	create(operatorNamespace)
	if operatorNamespace.UID == "" {
		t.Fatal("missing operator namespace UID")
	}
	releaseOperator := true
	t.Cleanup(func() {
		if releaseOperator {
			deleteAndWait(operatorNamespace)
		}
	})
	create(olmObject("operators.coreos.com/v1alpha1", "CatalogSource", olmOperatorNS, olmCatalog, map[string]any{
		"spec": map[string]any{
			"sourceType":    "grpc",
			"image":         catalog,
			"displayName":   "OpenGPUaaS",
			"grpcPodConfig": map[string]any{"securityContextConfig": "restricted"},
		},
	}))
	create(olmObject("operators.coreos.com/v1", "OperatorGroup", olmOperatorNS, olmOperatorNS, map[string]any{"spec": map[string]any{}}))
	sub := olmObject("operators.coreos.com/v1alpha1", "Subscription", olmOperatorNS, olmPackage, map[string]any{
		"spec": map[string]any{
			"name":                olmPackage,
			"channel":             channel,
			"source":              olmCatalog,
			"sourceNamespace":     olmOperatorNS,
			"installPlanApproval": "Automatic",
		},
	})
	create(sub)

	var csvName string
	waitFor(t, 10*time.Minute, "the operator's CSV to succeed", func() (bool, error) {
		s := olmObject("operators.coreos.com/v1alpha1", "Subscription", olmOperatorNS, olmPackage, nil)
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(s), s); err != nil {
			return false, err
		}
		csvName, _, _ = unstructured.NestedString(s.Object, "status", "installedCSV")
		if csvName == "" {
			return false, nil
		}
		csv := olmObject("operators.coreos.com/v1alpha1", "ClusterServiceVersion", olmOperatorNS, csvName, nil)
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(csv), csv); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		phase, _, _ := unstructured.NestedString(csv.Object, "status", "phase")
		if phase == "Failed" {
			msg, _, _ := unstructured.NestedString(csv.Object, "status", "message")
			t.Fatalf("CSV %s failed: %s", csvName, msg)
		}
		return phase == "Succeeded", nil
	})
	t.Logf("operator installed: %s", csvName)

	// 2. The application: namespace and the two Secrets first, then the
	// OpenGPUaaS. The operator takes an existing namespace only when a
	// cluster administrator has marked it.
	appNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: olmAppNS,
		Labels: map[string]string{"opengpuaas.io/application-namespace": "true"}}}
	create(appNamespace)
	// Removal order on the way out: the OpenGPUaaS (the operator removes the
	// application), then the operator (registered first, so it runs last).
	t.Cleanup(func() {
		if !releaseOperator {
			return
		}
		var live corev1.Namespace
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(operatorNamespace), &live); err != nil || live.UID != operatorNamespace.UID {
			releaseOperator = false
			t.Error("operator namespace identity uncertain")
			return
		}
		deleteAndWait(olmObject("operators.coreos.com/v1alpha1", "Subscription", olmOperatorNS, olmPackage, nil))
		if csvName != "" {
			deleteAndWait(olmObject("operators.coreos.com/v1alpha1", "ClusterServiceVersion", olmOperatorNS, csvName, nil))
		}
		deleteAndWait(olmObject("operators.coreos.com/v1", "OperatorGroup", olmOperatorNS, olmOperatorNS, nil))
		deleteAndWait(olmObject("operators.coreos.com/v1alpha1", "CatalogSource", olmOperatorNS, olmCatalog, nil))
	})
	// Never release a reusable operator identity while the grant survives.
	const grant = "opengpuaas-operator-adoption"
	md := metav1.ObjectMeta{Name: grant, Namespace: olmAppNS}
	role := &rbacv1.Role{ObjectMeta: md, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{"apps"}, Resources: []string{"deployments", "replicasets", "statefulsets", "daemonsets"}, Verbs: []string{"list"}},
		{APIGroups: []string{"batch"}, Resources: []string{"jobs", "cronjobs"}, Verbs: []string{"list"}},
	}}
	binding := &rbacv1.RoleBinding{ObjectMeta: md, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: grant}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "opengpuaas-operator", Namespace: olmOperatorNS}}}
	releaseOperator = false
	uncertain := false
	t.Cleanup(func() {
		if err := removeOLMNamespace(ctx, k8sClient, appNamespace, uncertain); err != nil {
			t.Errorf("retaining operator: %v", err)
			return
		}
		releaseOperator = true
	})
	if err := applicationAbsent(ctx, k8sClient); err != nil {
		t.Fatal(err)
	}
	// Even a differently named binding would become effective on Role creation.
	var refs rbacv1.RoleBindingList
	if err := k8sClient.List(ctx, &refs, client.InNamespace(olmAppNS)); err != nil {
		t.Fatal(err)
	}
	for _, rb := range refs.Items {
		if rb.Name == grant || (rb.RoleRef.Kind == "Role" && rb.RoleRef.Name == grant) {
			uncertain = true
			t.Fatal("unexpected pre-existing adoption binding")
		}
	}
	expected := role.DeepCopy()
	create(role)
	if !reflect.DeepEqual(role.Rules, expected.Rules) || role.UID == "" || role.ResourceVersion == "" || !role.DeletionTimestamp.IsZero() {
		t.Fatal("unverified adoption Role")
	}
	expectedBinding := binding.DeepCopy()
	create(binding)
	if binding.RoleRef != expectedBinding.RoleRef || !reflect.DeepEqual(binding.Subjects, expectedBinding.Subjects) || binding.UID == "" || binding.ResourceVersion == "" || !binding.DeletionTimestamp.IsZero() {
		t.Fatal("unverified adoption RoleBinding")
	}

	for _, secret := range []*corev1.Secret{
		{ObjectMeta: metav1.ObjectMeta{Namespace: olmAppNS, Name: "opengpuaas-portal-session"},
			StringData: map[string]string{"session_secret": randomSecret(t, 24)}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: olmAppNS, Name: "opengpuaas-portal-oauth-client"},
			StringData: map[string]string{"client_secret": randomSecret(t, 32)}},
	} {
		create(secret)
	}
	// The protected classes (decision 48), as the development install has
	// them: the simulated driver ships a broad class over pool C's driver,
	// which holds the install unless it is protected.
	var protected []string
	for _, p := range strings.Split(os.Getenv("E2E_OLM_PROTECTED"), ",") {
		if p = strings.TrimSpace(p); p != "" {
			protected = append(protected, p)
		}
	}
	cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName},
		Spec: v1alpha1.OpenGPUaaSSpec{Pools: pools, ProtectedDeviceClasses: protected}}
	verifyOLMAdoptionScope(t, ctx)
	uncertain = true
	if err := k8sClient.Create(ctx, cr); err != nil {
		// Explicit rejections cannot have installed the CR. Timeouts or
		// collisions leave ownership uncertain, so retain the namespace.
		uncertain = !(apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err))
		t.Fatalf("create OpenGPUaaS: %v", err)
	}
	if cr.UID == "" {
		t.Fatal("missing application UID")
	}
	t.Cleanup(func() {
		var live corev1.Namespace
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(appNamespace), &live); err != nil || live.UID != appNamespace.UID {
			t.Error("application namespace identity uncertain, retaining application and operator")
			return
		}
		uncertain = !deleteAndWait(cr)
	})

	waitFor(t, 10*time.Minute, "the OpenGPUaaS to be Ready", func() (bool, error) {
		var got v1alpha1.OpenGPUaaS
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, &got); err != nil {
			return false, err
		}
		c := meta.FindStatusCondition(got.Status.Conditions, "Ready")
		if c != nil && c.Status == metav1.ConditionFalse && c.Reason == "InvalidSpec" {
			t.Fatalf("OpenGPUaaS refused: %s", c.Message)
		}
		return c != nil && c.Status == metav1.ConditionTrue, nil
	})
	for _, name := range []string{"opengpuaas-controller", "opengpuaas-portal", "opengpuaas-proxy"} {
		var d appsv1.Deployment
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: olmAppNS, Name: name}, &d); err != nil {
			t.Fatal(err)
		}
		if d.Status.AvailableReplicas < 1 {
			t.Errorf("Deployment %s has no available replica", name)
		}
	}
}

// Ask the real authorizer after OLM has installed its CSV and the local
// grant has propagated. Check the ServiceAccount's groups as well as its name.
func verifyOLMAdoptionScope(t *testing.T, ctx context.Context) {
	t.Helper()
	var sa corev1.ServiceAccount
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: olmOperatorNS, Name: "opengpuaas-operator"}, &sa); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "the operator's six local workload lists", func() (bool, error) {
		for _, resource := range []string{"deployments", "replicasets", "statefulsets", "daemonsets", "jobs", "cronjobs"} {
			group := "apps"
			if resource == "jobs" || resource == "cronjobs" {
				group = "batch"
			}
			for _, ns := range []string{"", olmOperatorNS, "default", olmAppNS} {
				sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
					User: "system:serviceaccount:" + olmOperatorNS + ":" + sa.Name, UID: string(sa.UID),
					Groups:             []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + olmOperatorNS},
					ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: "list", Group: group, Version: "v1", Resource: resource, Namespace: ns},
				}}
				if err := k8sClient.Create(ctx, sar); err != nil {
					return false, err
				}
				if sar.Status.EvaluationError != "" {
					return false, fmt.Errorf("inconclusive access review for %s in %q", resource, ns)
				}
				if ns != olmAppNS && sar.Status.Allowed {
					return false, fmt.Errorf("unexpected list access to %s in %q", resource, ns)
				}
				if ns == olmAppNS && !sar.Status.Allowed {
					return false, nil
				}
			}
		}
		return true, nil
	})
}
