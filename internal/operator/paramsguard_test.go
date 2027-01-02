package operator

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// installedClient reads the OpenGPUaaS installed in namespace ("" none).
type installedClient struct {
	client.Client
	namespace string
}

func (c installedClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	cr, ok := obj.(*v1alpha1.OpenGPUaaS)
	if !ok || c.namespace == "" || key.Name != v1alpha1.OpenGPUaaSName {
		return apierrors.NewNotFound(v1alpha1.GroupVersion.WithResource("opengpuaas").GroupResource(), key.Name)
	}
	cr.Status.Namespace = c.namespace
	return nil
}

// TestParamsWatch (decision 67, audit R-2): the deletion of the parameter
// ConfigMap of the installed application, and nothing else of it, of a
// ConfigMap of that name elsewhere or of another ConfigMap, wakes the
// reconcile of the OpenGPUaaS, which re-creates it; the manager caches that
// one name, which the operator may list and watch.
func TestParamsWatch(t *testing.T) {
	cm := func(ns, name string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	}
	params := cm("gpu-app", PolicyParamsConfigMap)
	deleted := (&Reconciler{Client: installedClient{namespace: "gpu-app"}}).paramsDeleted()
	if !deleted.Delete(event.DeleteEvent{Object: params}) {
		t.Error("the deletion of the parameter ConfigMap does not wake the reconcile")
	}
	for _, other := range []*corev1.ConfigMap{cm("gpu-app", PublicURLConfigMap), cm("elsewhere", PolicyParamsConfigMap)} {
		if deleted.Delete(event.DeleteEvent{Object: other}) {
			t.Errorf("the deletion of %s/%s wakes the reconcile", other.Namespace, other.Name)
		}
	}
	if deleted.Create(event.CreateEvent{Object: params}) || deleted.Update(event.UpdateEvent{ObjectOld: params, ObjectNew: params}) ||
		deleted.Generic(event.GenericEvent{Object: params}) {
		t.Error("an event other than the deletion wakes the reconcile")
	}
	notInstalled := (&Reconciler{Client: installedClient{}}).paramsDeleted()
	if notInstalled.Delete(event.DeleteEvent{Object: params}) {
		t.Error("a deletion wakes the reconcile while nothing is installed")
	}
	reqs := installRequest(context.Background(), params)
	if len(reqs) != 1 || reqs[0].Name != v1alpha1.OpenGPUaaSName || reqs[0].Namespace != "" {
		t.Errorf("requests %v, want the OpenGPUaaS %s", reqs, v1alpha1.OpenGPUaaSName)
	}

	byObject := CacheOptions().ByObject
	if len(byObject) != 1 {
		t.Fatalf("cache options for %d kinds, want the ConfigMap only", len(byObject))
	}
	for obj, o := range byObject {
		if _, ok := obj.(*corev1.ConfigMap); !ok {
			t.Errorf("cache options for %T", obj)
		}
		if want := fields.OneTermEqualSelector("metadata.name", PolicyParamsConfigMap); o.Field == nil || o.Field.String() != want.String() {
			t.Errorf("ConfigMap field selector %v, want %v", o.Field, want)
		}
	}
}
