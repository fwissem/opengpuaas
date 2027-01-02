package operator

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// CacheOptions are the options of the manager's cache: of ConfigMaps it
// holds only those named PolicyParamsConfigMap, the one name the operator
// may list and watch (GrantedRules), in whatever namespace the application
// is installed. Everything else the operator reads goes to the API server
// directly (Kube).
func CacheOptions() cache.Options {
	return cache.Options{ByObject: map[client.Object]cache.ByObject{
		&corev1.ConfigMap{}: {Field: fields.OneTermEqualSelector("metadata.name", PolicyParamsConfigMap)},
	}}
}

// paramsDeleted passes only the deletion of the parameter ConfigMap of the
// installed application (decision 67, audit R-2): without it
// gpureservation-policy refuses every GPUReservation, so the reconcile that
// re-creates it runs at once instead of at the next resync. A ConfigMap of
// that name in another namespace, which any namespace editor may create and
// delete, wakes nothing.
func (r *Reconciler) paramsDeleted() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false },
		UpdateFunc: func(event.UpdateEvent) bool { return false },
		DeleteFunc: func(e event.DeleteEvent) bool {
			if e.Object.GetName() != PolicyParamsConfigMap {
				return false
			}
			var cr v1alpha1.OpenGPUaaS
			err := r.Client.Get(context.Background(), types.NamespacedName{Name: v1alpha1.OpenGPUaaSName}, &cr)
			return err == nil && cr.Status.Namespace != "" && e.Object.GetNamespace() == cr.Status.Namespace
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// installRequest maps any event to the reconcile of the OpenGPUaaS.
func installRequest(context.Context, client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: v1alpha1.OpenGPUaaSName}}}
}

// paramsHandler enqueues the OpenGPUaaS for an event of the parameter
// ConfigMap.
var paramsHandler = handler.EnqueueRequestsFromMapFunc(installRequest)
