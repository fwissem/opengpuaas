//go:build e2e

package e2e

import (
	"context"
	"errors"
	"testing"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type recoveryClient struct {
	client.Client
	live        corev1.Namespace
	cr          bool
	deleted     bool
	roleDeleted bool
	uncertain   bool
}

func (c *recoveryClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch x := obj.(type) {
	case *corev1.Namespace:
		if !c.deleted {
			c.live.DeepCopyInto(x)
			return nil
		}
	case *rbacv1.RoleBinding:
		if c.uncertain {
			return nil
		}
	case *rbacv1.Role:
	case *v1alpha1.OpenGPUaaS:
		if c.cr {
			return nil
		}
	default:
		return errors.New("unexpected lookup")
	}
	return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
}
func (c *recoveryClient) Delete(_ context.Context, obj client.Object, opts ...client.DeleteOption) error {
	p := new(client.DeleteOptions).ApplyOptions(opts).Preconditions
	if _, ok := obj.(*rbacv1.Role); ok {
		if p == nil || p.UID == nil || *p.UID != "role" || p.ResourceVersion == nil || *p.ResourceVersion != "2" {
			return errors.New("unconditional role delete")
		}
		c.roleDeleted = true
		return nil
	}
	if obj.GetName() != c.live.Name || p == nil || p.UID == nil || *p.UID != c.live.UID || p.ResourceVersion == nil || *p.ResourceVersion != c.live.ResourceVersion {
		return errors.New("unconditional delete")
	}
	c.deleted = true
	return nil
}

func TestOLMFallback(t *testing.T) {
	for _, tc := range []struct {
		name                                                         string
		attempted, uncertain, foreign, replaced, cr, remove, partial bool
	}{
		{name: "role refused", remove: true},
		{name: "binding refused after owned role removed", partial: true, remove: true},
		{name: "unconfirmed grant", uncertain: true},
		{name: "unknown child", foreign: true},
		{name: "replacement", replaced: true},
		{name: "ambiguous create", attempted: true},
		{name: "existing application", cr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &recoveryClient{cr: tc.cr, uncertain: tc.uncertain}
			role := &rbacv1.Role{}
			if tc.partial {
				role.UID = "role"
				role.ResourceVersion = "2"
			}
			c.live.Name = "app"
			c.live.UID = "ours"
			c.live.ResourceVersion = "3"
			original := c.live.DeepCopy()
			if tc.replaced {
				c.live.UID = "other"
			}
			err := recoverOLMNamespace(t.Context(), c, original, tc.attempted, role, &rbacv1.RoleBinding{}, func() error {
				if tc.foreign {
					return errors.New("foreign")
				}
				return nil
			})
			if c.roleDeleted != tc.partial || c.deleted != tc.remove || (err == nil) != tc.remove {
				t.Fatalf("deleted=%t err=%v", c.deleted, err)
			}
		})
	}
}
