//go:build !e2e

package e2e

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

type recoveryClient struct {
	client.Client
	live      corev1.Namespace
	cr        bool
	deleted   bool
	uncertain bool
}

func (c *recoveryClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch x := obj.(type) {
	case *corev1.Namespace:
		if !c.deleted {
			c.live.DeepCopyInto(x)
			return nil
		}
	case *v1alpha1.OpenGPUaaS:
		if c.uncertain {
			return errors.New("unknown")
		}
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
	if obj.GetName() != c.live.Name || p == nil || p.UID == nil || *p.UID != c.live.UID || p.ResourceVersion == nil || *p.ResourceVersion != c.live.ResourceVersion {
		return errors.New("unconditional delete")
	}
	c.deleted = true
	return nil
}

func TestOLMFallback(t *testing.T) {
	for _, tc := range []struct {
		name                                                     string
		uncertain, replaced, cr, remove, ambiguous, marked, gone bool
	}{
		{name: "role refused", remove: true},
		{name: "application and namespace already gone", remove: true, gone: true},
		{name: "unknown CR state", uncertain: true},
		{name: "foreign marker", marked: true},
		{name: "namespace replacement", replaced: true},
		{name: "ambiguous create", ambiguous: true},
		{name: "existing application", cr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &recoveryClient{cr: tc.cr, uncertain: tc.uncertain, deleted: tc.gone}
			c.live.Name = "app"
			c.live.UID = "ours"
			c.live.ResourceVersion = "3"
			original := c.live.DeepCopy()
			if tc.replaced {
				c.live.UID = "other"
			}
			if tc.marked {
				c.live.Annotations = map[string]string{"opengpuaas.io/installed-by": "other"}
			}
			err := removeOLMNamespace(t.Context(), c, original, tc.ambiguous)
			if c.deleted != tc.remove || (err == nil) != tc.remove {
				t.Fatalf("deleted=%t err=%v", c.deleted, err)
			}
		})
	}
}
