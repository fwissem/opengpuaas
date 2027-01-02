//go:build e2e

package e2e

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestDRAAPIServed(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := discover.ServerResourcesForGroupVersion("resource.k8s.io/v1"); err != nil {
		t.Fatalf("resource.k8s.io/v1 is not served: %v", err)
	}

	var classes resourcev1.DeviceClassList
	if err := k8sClient.List(ctx, &classes, client.Limit(10)); err != nil {
		t.Fatalf("list DeviceClasses: %v", err)
	}
	t.Logf("found %d DeviceClass(es)", len(classes.Items))
}

// TestNamespaceHelper checks the namespace fixture the other scenarios build on.
func TestNamespaceHelper(t *testing.T) {
	t.Parallel()
	name := newTestNamespace(t, "smoke")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var ns corev1.Namespace
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &ns); err != nil {
		t.Fatalf("get namespace %s: %v", name, err)
	}
	if ns.Labels["opengpuaas/test"] != "true" {
		t.Fatalf("namespace %s is missing the test label: %v", name, ns.Labels)
	}
}
