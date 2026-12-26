package operator

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func routeWith(host string, ingress ...any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "route.openshift.io/v1",
		"kind":       "Route",
		"metadata":   map[string]any{"name": RouteName, "namespace": DefaultNamespace},
		"spec":       map[string]any{"host": host},
	}}
	if len(ingress) > 0 {
		u.Object["status"] = map[string]any{"ingress": ingress}
	}
	return u
}

func ingressEntry(router, host, status, reason string) any {
	cond := map[string]any{"type": "Admitted", "status": status}
	if reason != "" {
		cond["reason"] = reason
		cond["message"] = "route other/claimer already exposes " + host + " and is older"
	}
	return map[string]any{"routerName": router, "host": host, "conditions": []any{cond}}
}

// TestRouteAdmission: the redirect URI is written only for a host the
// routers admitted this Route for.
func TestRouteAdmission(t *testing.T) {
	const host = "gpu-portal.apps.example.com"
	for name, c := range map[string]struct {
		route  *unstructured.Unstructured
		host   string
		ok     bool
		reason string
	}{
		"admitted":                {routeWith(host, ingressEntry("default", host, "True", "")), host, true, "Admitted"},
		"no route":                {nil, host, false, ReasonRouteNotYetAdmitted},
		"no status yet":           {routeWith(host), host, false, ReasonRouteNotYetAdmitted},
		"entry without condition": {routeWith(host, map[string]any{"routerName": "default", "host": host}), host, false, ReasonRouteNotYetAdmitted},
		"host already claimed":    {routeWith(host, ingressEntry("default", host, "False", "HostAlreadyClaimed")), host, false, "HostAlreadyClaimed"},
		// A router that admitted an earlier host says nothing of this one.
		"admitted for another host": {routeWith(host, ingressEntry("default", "old.apps.example.com", "True", "")), host, false, ReasonRouteNotYetAdmitted},
		// One shard refuses: users routed through it reach the other Route.
		"one router refuses":     {routeWith(host, ingressEntry("default", host, "True", ""), ingressEntry("shard-b", host, "False", "HostAlreadyClaimed")), host, false, "HostAlreadyClaimed"},
		"reason not a condition": {routeWith(host, ingressEntry("default", host, "False", "bad reason!")), host, false, "NotAdmitted"},
		"status Unknown":         {routeWith(host, ingressEntry("default", host, "Unknown", "Pending")), host, false, "Pending"},
	} {
		t.Run(name, func(t *testing.T) {
			ok, reason, msg := RouteAdmission(c.route, c.host)
			if ok != c.ok || reason != c.reason {
				t.Fatalf("RouteAdmission = %v, %s (%s); want %v, %s", ok, reason, msg, c.ok, c.reason)
			}
			if c.reason == "HostAlreadyClaimed" && (!strings.Contains(msg, "choose a host nobody has claimed") || !strings.Contains(msg, "already exposes")) {
				t.Errorf("message %q does not carry the router's message and the remedy", msg)
			}
		})
	}
}

// TestRouterOwnership: the redirect URI is written only when every router
// that admitted the Route keeps a host to one namespace.
func TestRouterOwnership(t *testing.T) {
	const host = "gpu-portal.apps.example.com"
	ic := func(ownership string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "operator.openshift.io/v1", "kind": "IngressController", "spec": map[string]any{}}}
		if ownership != "" {
			u.Object["spec"] = map[string]any{"routeAdmission": map[string]any{"namespaceOwnership": ownership}}
		}
		return u
	}
	controllers := map[string]*unstructured.Unstructured{
		"default": ic(""), "strict": ic("Strict"), "shared": ic("InterNamespaceAllowed"),
	}
	get := func(name string) (*unstructured.Unstructured, error) {
		if u, ok := controllers[name]; ok {
			return u, nil
		}
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: "operator.openshift.io", Resource: "ingresscontrollers"}, name)
	}
	for name, c := range map[string]struct {
		route  *unstructured.Unstructured
		ok     bool
		reason string
	}{
		"default router, unset":       {routeWith(host, ingressEntry("default", host, "True", "")), true, "Admitted"},
		"Strict":                      {routeWith(host, ingressEntry("strict", host, "True", "")), true, "Admitted"},
		"InterNamespaceAllowed":       {routeWith(host, ingressEntry("shared", host, "True", "")), false, ReasonInterNamespaceAllowed},
		"one of two routers shares":   {routeWith(host, ingressEntry("default", host, "True", ""), ingressEntry("shared", host, "True", "")), false, ReasonInterNamespaceAllowed},
		"unknown router":              {routeWith(host, ingressEntry("third-party", host, "True", "")), false, ReasonRouterUnverified},
		"sharing router not admitted": {routeWith(host, ingressEntry("default", host, "True", ""), ingressEntry("shared", host, "False", "HostAlreadyClaimed")), true, "Admitted"},
		"sharing router, other host":  {routeWith(host, ingressEntry("default", host, "True", ""), ingressEntry("shared", "old.apps.example.com", "True", "")), true, "Admitted"},
	} {
		t.Run(name, func(t *testing.T) {
			ok, reason, msg := RouterOwnership(c.route, host, get)
			if ok != c.ok || reason != c.reason {
				t.Fatalf("RouterOwnership = %v, %s (%s); want %v, %s", ok, reason, msg, c.ok, c.reason)
			}
			if reason == ReasonInterNamespaceAllowed && !strings.Contains(msg, "openshift-ingress-operator/shared") {
				t.Errorf("message %q does not name the IngressController", msg)
			}
		})
	}
}

// nsKube serves an existing application namespace with its ServiceAccounts
// absent, no RoleBinding, and the workloads it holds (metadata only),
// "Kind/name" with their labels.
type nsKube struct {
	ns        corev1.Namespace
	workloads map[string]map[string]string
}

func (k *nsKube) Get(_ context.Context, key client.ObjectKey, obj client.Object) error {
	if n, ok := obj.(*corev1.Namespace); ok && key.Name == k.ns.Name {
		k.ns.DeepCopyInto(n)
		return nil
	}
	return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
}

func (k *nsKube) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	l, ok := list.(*metav1.PartialObjectMetadataList)
	if !ok {
		return nil // RoleBindings: none
	}
	kind := strings.TrimSuffix(l.GroupVersionKind().Kind, "List")
	for key, labels := range k.workloads {
		if kd, name, _ := strings.Cut(key, "/"); kd == kind {
			l.Items = append(l.Items, metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}})
		}
	}
	return nil
}

func (k *nsKube) Apply(context.Context, *unstructured.Unstructured) error             { return nil }
func (k *nsKube) Create(context.Context, client.Object) error                         { return nil }
func (k *nsKube) TryCreate(context.Context, client.Object) error                      { return nil }
func (k *nsKube) Delete(context.Context, client.Object, ...client.DeleteOption) error { return nil }
func (k *nsKube) Patch(context.Context, client.Object, client.Patch) error            { return nil }

// TestInstallMarker: once the namespace carries the install marker of this
// OpenGPUaaS, the operator's own ReplicaSet and Pod do not stop the
// install; without it, or with the marker of another OpenGPUaaS, any
// workload does, a Deployment with the operator's label and a rendered name
// included.
func TestInstallMarker(t *testing.T) {
	ctx := context.Background()
	want, err := Render(FromSpec(baseSpec(), Images{}))
	if err != nil {
		t.Fatal(err)
	}
	managed := map[string]string{ManagedByLabel: ManagedByValue}
	ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: DefaultNamespace, Labels: map[string]string{ApplicationNamespaceLabel: "true"}}}
	cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName, UID: "cr-uid"}}
	accept := func(marker string, workloads map[string]map[string]string) (bool, []string) {
		t.Helper()
		n := *ns.DeepCopy()
		if marker != "" {
			n.Annotations = map[string]string{InstallMarkerAnnotation: marker}
		}
		r := &Reconciler{Kube: &nsKube{ns: n, workloads: workloads}}
		c := cr.DeepCopy()
		ok, _, err := r.acceptNamespace(ctx, c, DefaultNamespace, want)
		if err != nil {
			t.Fatal(err)
		}
		return ok, c.Status.UnexpectedServiceAccountUse
	}
	own := map[string]map[string]string{
		"Deployment/" + PortalDeployment:                managed,
		"ReplicaSet/" + PortalDeployment + "-7d9f8b6c5": managed,
		"Pod/" + PortalDeployment + "-7d9f8b6c5-x2k4q":  {"app": "opengpuaas-portal"},
	}
	if ok, use := accept("cr-uid", own); !ok || len(use) != 0 {
		t.Errorf("with the marker, the operator's own workloads stop the install: %v", use)
	}
	planted := map[string]map[string]string{"Deployment/" + PortalDeployment: managed}
	if ok, use := accept("", planted); ok || !slices.Equal(use, []string{"Deployment/" + PortalDeployment}) {
		t.Errorf("without the marker, a labelled Deployment with a rendered name: accepted %v, %v", ok, use)
	}
	if ok, use := accept("another-uid", planted); ok || !slices.Equal(use, []string{"Deployment/" + PortalDeployment}) {
		t.Errorf("with another OpenGPUaaS's marker: accepted %v, %v", ok, use)
	}
	rc := map[string]map[string]string{"ReplicationController/old": nil}
	if ok, use := accept("", rc); ok || !slices.Equal(use, []string{"ReplicationController/old"}) {
		t.Errorf("a ReplicationController: accepted %v, %v", ok, use)
	}
	if ok, _ := accept("", nil); !ok {
		t.Error("an empty marked namespace refused")
	}
}

// TestSettleFenceLogsAFailingProtectOnce: with no OpenGPUaaS no condition
// reports a write protection that cannot be applied, so the log must, once
// per distinct message and not once per retry.
func TestSettleFenceLogsAFailingProtectOnce(t *testing.T) {
	var buf bytes.Buffer
	ctx, cancel := context.WithTimeout(logr.NewContext(context.Background(), logr.FromSlogHandler(slog.NewTextHandler(&buf, nil))), 300*time.Millisecond)
	defer cancel()
	r := &Reconciler{Kube: &memKube{applyErr: errors.New("policy refused")}, SettleRetry: 10 * time.Millisecond}
	if err := r.SettleFence(ctx); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(buf.String(), "level=ERROR"); n != 1 {
		t.Fatalf("the error was logged %d times, want once: %s", n, buf.String())
	}
}
