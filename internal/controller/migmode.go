package controller

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// The MIG mode setting and the detection (decision 26, design section 3).
// Capacity always follows the detection (Pool.Mode, from the driver's slices,
// Rule 2): the setting only adds waits, so a wrong or forged setting can
// close pools to new reservations but never open capacity.

// migGate returns why a new placement on a pool whose driver publishes
// detected must wait under the setting, "" when it may proceed. None (whole
// GPUs only) fits both settings, and Unknown (nothing readable) is never
// gated: such a pool cannot place anyway.
func migGate(setting, detected inventory.Mode) string {
	setting = cmp.Or(setting, inventory.ModeStatic) // no setting read: the default
	switch detected {
	case inventory.ModeMixed:
		return fmt.Sprintf("the cluster is set to %s MIG but the driver publishes "+
			"static and dynamic MIG devices at once", setting)
	case inventory.ModeStatic, inventory.ModeDynamic:
		if detected != setting {
			return fmt.Sprintf("the cluster is set to %s MIG but the driver publishes %s MIG devices",
				setting, strings.ToLower(string(detected)))
		}
	}
	return ""
}

// migMismatchMessage is the message of a reservation held by migGate.
func migMismatchMessage(pool, why string) string {
	return fmt.Sprintf("pool %s: %s; no new reservation on this pool "+
		"until an administrator aligns the setting or the driver. "+
		"Reservations already running are not affected.", pool, why)
}

// migMismatchReason is the reason of the GPUPool condition MIGModeMismatch.
func migMismatchReason(setting, detected inventory.Mode) string {
	switch {
	case migGate(setting, detected) == "":
		return v1alpha1.MIGReasonAligned
	case detected == inventory.ModeMixed:
		return v1alpha1.MIGReasonMixed
	case setting == inventory.ModeDynamic:
		return v1alpha1.MIGReasonSettingDynamic
	}
	return v1alpha1.MIGReasonSettingStatic
}

// devicePublished reports whether the driver still publishes the allocated
// device res in the newest generation of its resource pool and, when memory
// is not zero, with that memory. known is false while nothing can be said:
// the resource pool has no slice, or its newest generation is not complete
// (a driver restarting republishes it); the caller then keeps what it had.
// Unlike findDevice, an older generation does not count: a device a new
// layout dropped is gone even though an old slice still lists it.
func devicePublished(
	all []resourcev1.ResourceSlice,
	res resourcev1.DeviceRequestAllocationResult,
	memory resource.Quantity,
) (published, known bool) {
	var newest []*resourcev1.ResourceSlice
	for i := range all {
		s := &all[i]
		if s.Spec.Driver != res.Driver || s.Spec.Pool.Name != res.Pool {
			continue
		}
		switch {
		case len(newest) == 0 || s.Spec.Pool.Generation > newest[0].Spec.Pool.Generation:
			newest = []*resourcev1.ResourceSlice{s}
		case s.Spec.Pool.Generation == newest[0].Spec.Pool.Generation:
			newest = append(newest, s)
		}
	}
	if len(newest) == 0 || newest[0].Spec.Pool.ResourceSliceCount != int64(len(newest)) {
		return false, false
	}
	for _, s := range newest {
		for _, d := range s.Spec.Devices {
			if d.Name != res.Device {
				continue
			}
			if memory.IsZero() {
				return true, true
			}
			c, ok := d.Capacity[inventory.MemoryCapacity]
			if !ok {
				c, ok = d.Capacity[resourcev1.QualifiedName(res.Driver+"/"+inventory.MemoryCapacity)]
			}
			return ok && c.Value.Cmp(memory) == 0, true
		}
	}
	return false, true
}

// devicePublishedMessage is the message of DevicePublished False.
func devicePublishedMessage(name string) string {
	return fmt.Sprintf("the slice %s is no longer published by the driver "+
		"(a re-cut or a card fault); the reservation is kept and counted "+
		"until you delete it; reserve again for a new slice", name)
}

// nodeGoneMessage is the message of DevicePublished False when the node of
// the device is gone with its slices (decision 49).
func nodeGoneMessage(node, name string) string {
	return fmt.Sprintf("the node %s of the slice %s no longer exists (deleted or replaced, "+
		"for example after a preemption); the reservation is kept and counted "+
		"until you delete it; reserve again for a new slice", node, name)
}

// nodeRecheck is used while no slice of a reserved device's resource pool
// is published and its node still exists: a driver restarting republishes
// them, but a node deleted after its slices went sends no slice event
// (decision 49). A variable only so that the envtest can shorten it, before
// its manager starts.
var nodeRecheck = 30 * time.Second

// nodeForbiddenWarned records that a Node read was refused once: the
// warning is logged once per process, not on every recheck.
var nodeForbiddenWarned atomic.Bool

// poolUnpublished reports whether no slice of the resource pool of any of
// the allocated devices is published.
func poolUnpublished(all []resourcev1.ResourceSlice, results []resourcev1.DeviceRequestAllocationResult) bool {
	for i := range all {
		for _, res := range results {
			if all[i].Spec.Driver == res.Driver && all[i].Spec.Pool.Name == res.Pool {
				return false
			}
		}
	}
	return len(results) > 0
}

// nodeGone reports whether the reservation's device went with its node: no
// slice of its resource pool is published and the API server no longer
// knows the Node named in status.node (a preemption replaced it). recheck
// is true while the pool is unpublished but the node exists or cannot be
// read: the caller looks again after nodeRecheck. One read by name,
// uncached, and only while the pool is unpublished. Without status.node
// (no node-local slice and no one-node selector ever seen) nothing can be
// told: never gone, no recheck. A refused read (a ClusterRole without get
// on nodes) never flags, and is warned about once.
func (r *GPUReservationReconciler) nodeGone(
	ctx context.Context,
	ga *v1alpha1.GPUReservation,
	claim *resourcev1.ResourceClaim,
	all []resourcev1.ResourceSlice,
) (gone, recheck bool) {
	if ga.Status.Node == "" || !poolUnpublished(all, claim.Status.Allocation.Devices.Results) {
		return false, false
	}
	node := &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}}
	err := r.apiReader.Get(ctx, client.ObjectKey{Name: ga.Status.Node}, node)
	if apierrors.IsNotFound(err) {
		return true, false
	}
	switch {
	case apierrors.IsForbidden(err):
		if nodeForbiddenWarned.CompareAndSwap(false, true) {
			logf.FromContext(ctx).Info("warning: the controller may not get nodes, so a reservation whose node is gone "+
				"is not flagged (decision 49); grant get on nodes to its ClusterRole", "node", ga.Status.Node, "error", err.Error())
		}
	case err != nil:
		logf.FromContext(ctx).Error(err, "read the node of a reservation", "node", ga.Status.Node)
	}
	return false, true
}

// applyDevicePublished sets DevicePublished on a reserved reservation from
// the slices just listed: False when one of its devices is no longer
// published (or with another memory), or when nodeGone (its node gone with
// its slices, decision 49), True again once all are, and left as it is when
// nothing is known or when it was never False (absent: always published).
// Nothing is deleted or placed again.
func (r *GPUReservationReconciler) applyDevicePublished(
	ga *v1alpha1.GPUReservation,
	claim *resourcev1.ResourceClaim,
	all []resourcev1.ResourceSlice,
	nodeGone bool,
) {
	results := claim.Status.Allocation.Devices.Results
	memory := ga.Spec.SliceSize()
	if _, whole := ga.Spec.WholeCards(); whole {
		memory = recordedCardMemory(claim)
	}
	nodeGone = nodeGone && poolUnpublished(all, results)
	gone := nodeGone
	for _, res := range results {
		published, known := devicePublished(all, res, memory)
		if !known && !nodeGone {
			return
		}
		gone = gone || !published
	}
	// Read before setCondition, which updates the stored condition in place.
	present := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionDevicePublished) != nil
	wasFalse := devicePublishedFalse(ga)
	switch {
	case gone:
		msg := devicePublishedMessage(cmp.Or(ga.Status.ReadableDevice, ga.Status.Device))
		if nodeGone {
			msg = nodeGoneMessage(ga.Status.Node, cmp.Or(ga.Status.ReadableDevice, ga.Status.Device))
		}
		setCondition(ga, v1alpha1.ConditionDevicePublished, metav1.ConditionFalse, v1alpha1.ReasonDeviceNotPublished, msg)
		if !wasFalse {
			r.recorder.Event(ga, corev1.EventTypeWarning, v1alpha1.ReasonDeviceNotPublished, msg)
		}
	case present:
		setCondition(ga, v1alpha1.ConditionDevicePublished, metav1.ConditionTrue, v1alpha1.ReasonDevicePublished,
			"the driver publishes the reserved device again")
	}
}

// refreshDevicePublished judges DevicePublished and CardHealthy before an extension that is
// not settled yet is applied, so that one arriving in the same reconcile as
// the slice change that removed the device is refused too. Only then: in the
// other reconciles reserve() judges it. A failed read leaves the condition
// as it is; reserve() reads the same objects again and reports the error.
func (r *GPUReservationReconciler) refreshDevicePublished(ctx context.Context, ga *v1alpha1.GPUReservation) {
	if ga.Status.Phase != v1alpha1.PhaseReserved || ga.Status.ClaimName == "" || durationSettledAt(ga) == ga.Generation {
		return
	}
	var claim resourcev1.ResourceClaim
	key := client.ObjectKey{Namespace: ga.Namespace, Name: ga.Status.ClaimName}
	if err := r.client.Get(ctx, key, &claim); err != nil || claim.Status.Allocation == nil {
		return
	}
	var sl resourcev1.ResourceSliceList
	if err := r.client.List(ctx, &sl); err != nil {
		return
	}
	gone, _ := r.nodeGone(ctx, ga, &claim, sl.Items)
	r.applyDevicePublished(ga, &claim, sl.Items, gone)
	r.applyHealth(ctx, ga, &claim, sl.Items, gone)
}

// devicePublishedFalse reports whether the reservation's device is flagged
// as no longer published: its renewal is refused (O4).
func devicePublishedFalse(ga *v1alpha1.GPUReservation) bool {
	return meta.IsStatusConditionFalse(ga.Status.Conditions, v1alpha1.ConditionDevicePublished)
}

// migStatusChangedPredicate passes a GPUPool update whose detected MIG mode
// or MIGModeMismatch condition changed.
func migStatusChangedPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ook := e.ObjectOld.(*v1alpha1.GPUPool)
			n, nok := e.ObjectNew.(*v1alpha1.GPUPool)
			if !ook || !nok {
				return false
			}
			oc := meta.FindStatusCondition(o.Status.Conditions, v1alpha1.ConditionMIGModeMismatch)
			nc := meta.FindStatusCondition(n.Status.Conditions, v1alpha1.ConditionMIGModeMismatch)
			return o.Status.MIGMode != n.Status.MIGMode || (oc == nil) != (nc == nil) ||
				(oc != nil && (oc.Status != nc.Status || oc.Reason != nc.Reason))
		},
	}
}

// migModeMismatch holds a new reservation whose pool is gated: Pending with
// MIGModeMismatch, one Warning event and one count when it starts to wait.
// The GPUPool watch (status.migMode or the condition changing), the slice
// watch and a change of the setting requeue it.
func (r *GPUReservationReconciler) migModeMismatch(ga *v1alpha1.GPUReservation, why string) {
	msg := migMismatchMessage(ga.Spec.Pool, why)
	if reservedReason(ga) != v1alpha1.ReasonMIGModeMismatch {
		r.recorder.Event(ga, corev1.EventTypeWarning, v1alpha1.ReasonMIGModeMismatch, msg)
		r.count(func() { countRejection(ga.Spec.Pool, v1alpha1.ReasonMIGModeMismatch) })
	}
	r.setPending(ga, v1alpha1.ReasonMIGModeMismatch, msg)
}
