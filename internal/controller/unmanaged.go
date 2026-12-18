package controller

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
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

// gpuPodsOn returns the pods on node that request a device-plugin GPU
// (inventory.ReadGPUPods); none when the node is gone (E14, review C3): its
// pods only wait for the pod GC, and a node made again with that name starts
// afresh.
func gpuPodsOn(ctx context.Context, reader client.Reader, node string) ([]string, error) {
	if err := reader.Get(ctx, client.ObjectKey{Name: node}, unmanagedNodeMetadata()); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read node %s: %w", node, err)
	}
	return inventory.ReadGPUPods(ctx, reader, node)
}

// gpuClaimNodes returns the allocated claims with a device of one of
// drivers, by namespace/name, with the node of that device (nodeOf); a claim
// whose node is unknown is left out. claims are the controller's cached
// claims, which keep the status of the pools' classes only: part 3 reads the
// live claims again before switching a node.
func gpuClaimNodes(claims []resourcev1.ResourceClaim, slices []resourcev1.ResourceSlice, drivers map[string]bool) map[string]string {
	out := map[string]string{}
	for i := range claims {
		alloc := claims[i].Status.Allocation
		if alloc == nil {
			continue
		}
		for _, res := range alloc.Devices.Results {
			if node := nodeOf(slices, res, alloc); drivers[res.Driver] && node != "" {
				out[claims[i].Namespace+"/"+claims[i].Name] = node
				break
			}
		}
	}
	return out
}

var (
	// unmanagedForbiddenWarned makes the warning about a refused list of
	// nodes appear once per process.
	unmanagedForbiddenWarned atomic.Bool
	// unmanagedValueWarned holds the "node=value" pairs of a label value
	// other than true or false already warned of, once each per process.
	unmanagedValueWarned sync.Map
)

// unmanagedNodes returns the nodes outside OpenGPUaaS (feature F13), for
// inventory.Options.UnmanagedNodes, read through reader: the API reader,
// uncached, so that placement sees a label change at once (the publisher's
// node watch only triggers a publication). A
// failed list is counted (metricUnmanagedNodesReadFailures) and returned:
// unreadable is not "no node outside" (E13), so the caller places nothing
// on a guess. A list the ClusterRole refuses is a setting to fix, not an
// outage: it returns none, with a warning once per process; every node then
// stays in its pools and unmanaged-node-claims still refuses an allocation
// on a node outside OpenGPUaaS. With no reader it returns none. A label
// value other than true or false leaves the node managed, with a warning
// once per node and value. A read that succeeds is never nil.
func unmanagedNodes(ctx context.Context, reader client.Reader) (map[string]bool, error) {
	if reader == nil {
		return nil, nil
	}
	nodes, other, err := inventory.ReadUnmanagedNodes(ctx, reader)
	if err != nil {
		unmanagedNodesReadFailures.Inc()
	}
	switch {
	case apierrors.IsForbidden(err):
		if unmanagedForbiddenWarned.CompareAndSwap(false, true) {
			logf.FromContext(ctx).Info("warning: the controller may not list nodes, so nodes labelled opengpuaas.io/managed=false "+
				"stay in their pools (the admission policy unmanaged-node-claims still refuses an allocation there); "+
				"grant list on nodes to its ClusterRole", "error", err.Error())
		}
		return nil, nil
	case err != nil:
		return nil, err
	}
	for node, value := range other {
		if _, seen := unmanagedValueWarned.LoadOrStore(node+"="+value, true); !seen {
			logf.FromContext(ctx).Info("warning: the node's label opengpuaas.io/managed is neither true nor false, so the node stays managed; "+
				"set it to false to take the node out of OpenGPUaaS, or remove it", "node", node, "value", value)
		}
	}
	return nodes, nil
}
