package controller

import (
	"context"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// unmanagedNodeMetadata is the Node metadata the publisher watches, which
// CacheOptions narrows to the nodes outside OpenGPUaaS.
func unmanagedNodeMetadata() *metav1.PartialObjectMetadata {
	m := &metav1.PartialObjectMetadata{}
	m.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Node"))
	return m
}

// unmanagedForbiddenWarned makes the warning about a refused list of nodes
// appear once per process.
var unmanagedForbiddenWarned atomic.Bool

// unmanagedNodes returns the nodes outside OpenGPUaaS (feature F13), for
// inventory.Options.UnmanagedNodes, read through reader: the API reader,
// uncached, so that placement sees a label change at once (the publisher's
// node watch only triggers a publication). With no reader, or when the list
// fails, it returns nil, logged: every node then stays in its pools, and
// unmanaged-node-claims still refuses an allocation on a node outside
// OpenGPUaaS. A read that succeeds is never nil, so nil also tells the
// publisher that the labels are unknown (status.unmanagedNodes is kept).
func unmanagedNodes(ctx context.Context, reader client.Reader) map[string]bool {
	if reader == nil {
		return nil
	}
	nodes, err := inventory.ReadUnmanagedNodes(ctx, reader)
	switch {
	case apierrors.IsForbidden(err):
		if unmanagedForbiddenWarned.CompareAndSwap(false, true) {
			logf.FromContext(ctx).Info("warning: the controller may not list nodes, so nodes labelled opengpuaas.io/managed=false "+
				"stay in their pools (the admission policy unmanaged-node-claims still refuses an allocation there); "+
				"grant list on nodes to its ClusterRole", "error", err.Error())
		}
		return nil
	case err != nil:
		logf.FromContext(ctx).Error(err, "read the nodes outside OpenGPUaaS; every node stays in its pools this time")
		return nil
	}
	return nodes
}
