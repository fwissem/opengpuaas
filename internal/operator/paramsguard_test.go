package operator

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestParamsWatch (decision 67, audit R-2): the deletion of the parameter
// ConfigMap, and nothing else of it or of another ConfigMap, wakes the
// reconcile of the OpenGPUaaS, which re-creates it; the manager caches that
// one name, which the operator may list and watch.
func TestParamsWatch(t *testing.T) {
	cm := func(name string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "any", Name: name}}
	}
	params, other := cm(PolicyParamsConfigMap), cm(PublicURLConfigMap)
	if !paramsDeleted.Delete(event.DeleteEvent{Object: params}) {
		t.Error("the deletion of the parameter ConfigMap does not wake the reconcile")
	}
	if paramsDeleted.Delete(event.DeleteEvent{Object: other}) {
		t.Error("the deletion of another ConfigMap wakes the reconcile")
	}
	if paramsDeleted.Create(event.CreateEvent{Object: params}) || paramsDeleted.Update(event.UpdateEvent{ObjectOld: params, ObjectNew: params}) ||
		paramsDeleted.Generic(event.GenericEvent{Object: params}) {
		t.Error("an event other than the deletion wakes the reconcile")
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
