package controller

import (
	"context"
	"sync/atomic"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// unmanagedForbiddenWarned makes the warning about a refused list of nodes
// appear once per process.
var unmanagedForbiddenWarned atomic.Bool

// unmanagedNodes returns the nodes outside OpenGPUaaS (feature F13), for
// inventory.Options.UnmanagedNodes, read through reader: the API reader,
// uncached, since the ClusterRole lists nodes and does not watch them. With
// no reader, or when the list fails, it returns none, logged: every node
// then stays in its pools, and unmanaged-node-claims still refuses an
// allocation on a node outside OpenGPUaaS.
//
// shortcut: the published pool figures (GPUPool status) follow a label
// change at the next publication (any slice, claim or reservation change, or
// the resync); placement reads the label on every placement. Watch the
// nodes when the GPU stack switch (F13, PR 2) needs it.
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
