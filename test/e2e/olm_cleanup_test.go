package e2e

// Shared with olm_cleanup_unit_test.go so the cleanup runs in offline tests.
import (
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// removeOLMNamespace removes only a fresh, exclusive namespace created by this
// test, after the CR is confirmed absent. The operator normally removes it.
// Platform-owned children, including copied CSVs, go with the namespace.
func removeOLMNamespace(ctx context.Context, c client.Client, created *corev1.Namespace, uncertain bool) error {
	if uncertain || created.UID == "" {
		return errors.New("uncertain application creation or removal")
	}
	if err := applicationAbsent(ctx, c); err != nil {
		return err
	}
	key := client.ObjectKeyFromObject(created)
	var live corev1.Namespace
	if err := c.Get(ctx, key, &live); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	if live.UID != created.UID || live.ResourceVersion == "" || !live.DeletionTimestamp.IsZero() || live.Annotations["opengpuaas.io/installed-by"] != "" {
		return errors.New("namespace replaced, terminating or adopted")
	}
	if err := c.Delete(ctx, &live, client.Preconditions{UID: &live.UID, ResourceVersion: &live.ResourceVersion}); err != nil {
		return err
	}
	return wait.PollUntilContextTimeout(ctx, time.Second, 10*time.Minute, true, func(ctx context.Context) (bool, error) {
		var current corev1.Namespace
		err := c.Get(ctx, key, &current)
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if err == nil && current.UID != created.UID {
			return false, errors.New("namespace replaced during cleanup")
		}
		return false, err
	})
}

// applicationAbsent requires an authoritative negative lookup of the singleton.
func applicationAbsent(ctx context.Context, c client.Client) error {
	if err := c.Get(ctx, client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, &v1alpha1.OpenGPUaaS{}); !apierrors.IsNotFound(err) {
		return errors.New("cannot confirm application absence")
	}
	return nil
}
