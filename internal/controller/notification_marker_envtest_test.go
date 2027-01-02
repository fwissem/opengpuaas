package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Both direct API reads must finish before either claimant writes. The
// API server decides which create or resourceVersion update succeeds.
type markerBarrierReader struct {
	client.Reader
	peer chan struct{}
}

func (r markerBarrierReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Reader.Get(ctx, key, obj, opts...)
	if _, ok := obj.(*coordinationv1.Lease); ok {
		select {
		case r.peer <- struct{}{}:
		case <-r.peer:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func TestNotificationMarkerLeaseEnvtest(t *testing.T) {
	if os.Getenv("USE_EXISTING_CLUSTER") != "" || testCfg == nil {
		t.Fatal("requires the local envtest API server")
	}
	ctx := testCtx(t)
	cleanup := func(obj client.Object) {
		t.Cleanup(func() {
			clean, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := client.IgnoreNotFound(adminClient.Delete(clean, obj)); err != nil {
				t.Errorf("could not remove local %s fixture", obj.GetObjectKind().GroupVersionKind().Kind)
			}
		})
	}
	// The suite manager runs without election. Supply exactly the deployed
	// namespaced Lease permissions, which the suite does not install.
	for _, file := range []string{"role.yaml", "rolebinding.yaml"} {
		objects, err := decodeManifests(filepath.Join("..", "..", "deploy", "base", "controller", file))
		if err != nil || len(objects) != 1 {
			t.Fatal("expected one controller RBAC object")
		}
		obj := objects[0]
		obj.SetNamespace(policyParamsKey.Namespace)
		if err := adminClient.Create(ctx, obj); err != nil {
			t.Fatal("could not install controller Lease RBAC")
		}
		cleanup(obj)
	}
	worker := func() client.Client {
		c, err := impersonatingClient(controllerIdentity)
		if err != nil {
			t.Fatal("could not create controller client")
		}
		return c
	}
	first, second := worker(), worker()
	setReadSetting(t, "notificationEvents", "idle_warning", func(s Settings) bool {
		return len(s.NotificationEvents) == 1 && s.NotificationEvents[0] == "idle_warning" && s.notificationPolicyUID != ""
	}, true, false)
	var cm corev1.ConfigMap
	if err := first.Get(ctx, policyParamsKey, &cm); err != nil || cm.UID == "" {
		t.Fatal("controller cannot read the policy identity")
	}
	key := client.ObjectKey{Namespace: cm.Namespace, Name: "opengpuaas-notification-test-" + string(cm.UID)}
	var existing coordinationv1.Lease
	if err := adminClient.Get(ctx, key, &existing); !apierrors.IsNotFound(err) {
		t.Fatal("marker fixture name unavailable")
	}
	cleanup(&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
	holder := "other-controller"
	other := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{GenerateName: "unrelated-", Namespace: cm.Namespace}, Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder}}
	if err := adminClient.Create(ctx, other); err != nil {
		t.Fatal("cannot create unrelated Lease")
	}
	cleanup(other)
	eventually(t, 10*time.Second, "controller Lease access", func(ctx context.Context) (bool, string) {
		var lease coordinationv1.Lease
		return first.Get(ctx, client.ObjectKeyFromObject(other), &lease) == nil, "waiting for deployed RoleBinding"
	})

	policy := notificationPolicy{key: policyParamsKey, uid: string(cm.UID), events: []string{"idle_warning"}}
	if testReconciler.teamPublisher.Settings().notificationPolicyUID != policy.uid {
		t.Fatal("publisher did not pin the policy UID")
	}
	claim := func(c client.Client, tag string, want bool) {
		t.Helper()
		won, err := claimNotificationMarker(ctx, c, c, policy, tag)
		if err != nil || won != want {
			t.Fatal("unexpected durable claim result")
		}
	}
	for _, ch := range []string{"a", "b"} {
		tag := "v1:" + strings.Repeat(ch, 64)
		type result struct {
			won bool
			err error
		}
		results := make(chan result, 2)
		peer := make(chan struct{})
		for _, c := range []client.Client{first, second} {
			go func() {
				won, err := claimNotificationMarker(ctx, markerBarrierReader{Reader: c, peer: peer}, c, policy, tag)
				results <- result{won, err}
			}()
		}
		a, b := <-results, <-results
		if a.won == b.won || a.won != (a.err == nil) || b.won != (b.err == nil) {
			t.Fatal("expected exactly one successful writer and one rejected concurrent claim")
		}
		var saved coordinationv1.Lease
		if err := adminClient.Get(ctx, key, &saved); err != nil || saved.Annotations[testMarkerKey] != tag ||
			len(saved.OwnerReferences) != 1 || saved.OwnerReferences[0].UID != cm.UID {
			t.Fatal("API did not retain the winning marker and policy owner")
		}
		claim(worker(), tag, false)
	}
	setParamKey(t, "notificationEvents", nil)
	policy.events = nil
	claim(first, "", false)
	claim(second, "", false)
	setParamKey(t, "notificationEvents", "idle_warning")
	policy.events = []string{"idle_warning"}
	claim(worker(), "v1:"+strings.Repeat("b", 64), true)
	var after coordinationv1.Lease
	if err := adminClient.Get(ctx, client.ObjectKeyFromObject(other), &after); err != nil ||
		after.UID != other.UID || after.ResourceVersion != other.ResourceVersion {
		t.Fatal("unrelated Lease was touched")
	}
}
