package operatorenvtest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/operator"
)

// paramsGuardPolicy refuses the deletion of the parameter ConfigMap.
const paramsGuardPolicy = "policy-params-protection"

var paramsKey = client.ObjectKey{Namespace: appNS, Name: operator.PolicyParamsConfigMap}

func deleteParams(c client.Client, opts ...client.DeleteOption) error {
	return c.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: paramsKey.Namespace, Name: paramsKey.Name}}, opts...)
}

// paramsDeleteRefused returns nil when err is the refusal of a delete by
// paramsGuardPolicy.
func paramsDeleteRefused(err error) error {
	if err != nil && apierrors.IsForbidden(err) && strings.Contains(err.Error(), "policy parameters cannot be deleted") {
		return nil
	}
	return fmt.Errorf("not refused by %s: %v", paramsGuardPolicy, err)
}

// breakParamsGuard does what the break-glass of decision 67 says: a
// cluster administrator deletes the binding of paramsGuardPolicy, then the
// parameter ConfigMap, which the policy no longer refuses a moment later.
func breakParamsGuard(t *testing.T) {
	t.Helper()
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: paramsGuardPolicy}}
	if err := admin.Delete(ctx, binding); err != nil {
		t.Fatal(err)
	}
	eventually(t, "delete the parameter ConfigMap once its guard is unbound", func() error {
		return client.IgnoreNotFound(deleteParams(admin))
	})
}

// testParamsGuard (decision 67, audit R-2): the policy the operator renders
// refuses the deletion of the parameter ConfigMap to a cluster
// administrator (the operator has no delete right on it at all); after the
// break-glass the next reconcile restores the binding and the ConfigMap.
// The cache that wakes that reconcile on the deletion syncs with the
// operator's own rights and holds that ConfigMap only.
func testParamsGuard(t *testing.T) {
	eventually(t, "a cluster administrator's delete refused", func() error {
		return paramsDeleteRefused(deleteParams(admin, client.DryRunAll))
	})
	breakParamsGuard(t)
	if exists(t, &corev1.ConfigMap{}, paramsKey) {
		t.Fatal("the parameter ConfigMap is still there")
	}
	reconcile(t)
	if !exists(t, &corev1.ConfigMap{}, paramsKey) {
		t.Fatal("the reconcile did not re-create the parameter ConfigMap")
	}
	if !exists(t, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, client.ObjectKey{Name: paramsGuardPolicy}) {
		t.Fatal("the reconcile did not re-create the binding of " + paramsGuardPolicy)
	}
	eventually(t, "a cluster administrator's delete refused again", func() error {
		return paramsDeleteRefused(deleteParams(admin, client.DryRunAll))
	})

	opts := operator.CacheOptions()
	opts.Scheme = admin.Scheme()
	c, err := cache.New(opRestCfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	cctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- c.Start(cctx) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("cache: %v", err)
		}
	})
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := c.GetInformer(sctx, &corev1.ConfigMap{}); err != nil {
		t.Fatal(err)
	}
	if !c.WaitForCacheSync(sctx) {
		t.Fatal("the operator's ConfigMap cache does not sync with its rights")
	}
	var list corev1.ConfigMapList
	if err := c.List(sctx, &list); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, cm := range list.Items {
		names = append(names, cm.Namespace+"/"+cm.Name)
	}
	if len(names) != 1 || names[0] != paramsKey.String() {
		t.Errorf("cached ConfigMaps %v, want %s only", names, paramsKey)
	}
}
