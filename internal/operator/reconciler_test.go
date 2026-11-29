package operator

import (
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
