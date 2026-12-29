//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
)

// Only the fresh, exclusive test namespace is eligible. A child write does
// not change a namespace revision, so exclusion must last through removal.
func recoverOLMNamespace(ctx context.Context, c client.Client, created *corev1.Namespace, attempted bool, role *rbacv1.Role, binding *rbacv1.RoleBinding, inspect func() error) error {
	if attempted || created.UID == "" {
		return errors.New("cannot establish pre-install ownership")
	}
	key := client.ObjectKeyFromObject(created)
	var live corev1.Namespace
	if err := c.Get(ctx, key, &live); err != nil {
		return err
	}
	if live.UID != created.UID || live.ResourceVersion == "" || !live.DeletionTimestamp.IsZero() || live.Annotations[operator.InstallMarkerAnnotation] != "" {
		return errors.New("namespace replaced, terminating or adopted")
	}
	if err := applicationAbsent(ctx, c); err != nil {
		return err
	}
	for _, obj := range []client.Object{binding, role} {
		uid, rv := obj.GetUID(), obj.GetResourceVersion()
		if uid != "" && rv != "" {
			if err := c.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("remove adoption grant: %w", err)
			}
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			return errors.New("adoption grant removal unconfirmed")
		}
	}
	if err := inspect(); err != nil {
		return err
	}
	if err := applicationAbsent(ctx, c); err != nil {
		return err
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

// Check all discoverable namespaced collections, including custom resources.
// Never read Secret data. Only the test's own Secret UIDs and known platform
// defaults are expected after the two grants are confirmed absent.
func inspectOLMNamespace(ctx context.Context, c client.Client, d discovery.DiscoveryInterface, ns string, secrets map[string]types.UID) error {
	groups, err := d.ServerPreferredNamespacedResources()
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		return errors.New("empty namespace discovery")
	}
	seen := map[string]bool{}
	for _, group := range groups {
		gv, err := schema.ParseGroupVersion(group.GroupVersion)
		if err != nil {
			return err
		}
		for _, res := range group.APIResources {
			if !res.Namespaced || strings.Contains(res.Name, "/") || !slices.Contains(res.Verbs, "list") {
				continue
			}
			objects := &metav1.PartialObjectMetadataList{}
			objects.SetGroupVersionKind(gv.WithKind(res.Kind + "List"))
			if err := c.List(ctx, objects, client.InNamespace(ns)); err != nil {
				return fmt.Errorf("inspect %s: %w", res.Name, err)
			}
			if objects.GetContinue() != "" {
				return errors.New("incomplete namespace inventory")
			}
			resource := gv.WithResource(res.Name).GroupResource().String()
			seen[resource] = true
			for _, item := range objects.Items {
				if item.Namespace != ns || item.UID == "" || !item.DeletionTimestamp.IsZero() {
					return fmt.Errorf("unverified %s", resource)
				}
				switch resource {
				case "secrets":
					if secrets[item.Name] == item.UID {
						continue
					}
				case "serviceaccounts":
					if item.Name == "default" || item.Name == "builder" || item.Name == "deployer" {
						continue
					}
				case "configmaps":
					if item.Name == "kube-root-ca.crt" || item.Name == "openshift-service-ca.crt" {
						continue
					}
				case "rolebindings.rbac.authorization.k8s.io":
					var binding rbacv1.RoleBinding
					if err := c.Get(ctx, client.ObjectKeyFromObject(&item), &binding); err != nil {
						return err
					}
					if binding.UID == item.UID && operator.IsOpenShiftDefaultRoleBinding(binding) {
						continue
					}
				}
				return fmt.Errorf("unexpected %s in application namespace", resource)
			}
		}
	}
	for _, resource := range []string{"secrets", "pods", "serviceaccounts", "configmaps", "roles.rbac.authorization.k8s.io", "rolebindings.rbac.authorization.k8s.io", "deployments.apps", "jobs.batch"} {
		if !seen[resource] {
			return fmt.Errorf("incomplete discovery for %s", resource)
		}
	}
	return nil
}

func applicationAbsent(ctx context.Context, c client.Client) error {
	if err := c.Get(ctx, client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, &v1alpha1.OpenGPUaaS{}); !apierrors.IsNotFound(err) {
		return errors.New("cannot confirm application absence")
	}
	return nil
}
