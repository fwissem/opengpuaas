package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Decision 46: the controller prunes the stale pod entries of its claims'
// status.reservedFor itself. The resourceclaim controller of Kubernetes 1.35
// refuses to sync a claim that carries a non-pod entry ("unsupported
// ReservedFor entry"), so with the GPUReservation's entry in place it never
// drops the entries of deleted pods, and a release would wait for them for
// ever. An entry is stale when no pod has its name and UID (the pod is gone,
// or another pod took its name), or when its pod is done as Kubernetes'
// resourceclaim controller reads it (podDone, decision 54): a finalizer on a
// finished pod must not hold the GPU. A pod still terminating on its node
// keeps the device until the kubelet ends it.

// eventStaleConsumerPruned is the Normal event of each prune this controller
// makes (decision 47), next to opengpuaas_claim_stale_consumers_pruned_total:
// the trail of its own, legitimate prunes (the allocation pod's entry once
// per reservation, then each finished pod). A stolen token writes the claim
// directly and produces neither; that is found in the API server's audit
// log, by a pod-entry removal with no matching event.
const eventStaleConsumerPruned = "StaleConsumerPruned"

// maxPodReads bounds the reads of one check: a claim with more pod entries
// is checked with one metadata list of the namespace's pods, and only the
// entries the list does not show live are read (security review M4: a
// pod-churning user must not cost one read per entry on every reconcile).
const maxPodReads = 16

// podDone tells whether a pod no longer uses its claims, as the
// resourceclaim controller of Kubernetes reads it (isPodDone): it ended
// (Succeeded or Failed: the kubelet marks a deleted pod so once its
// containers stopped), or it is deleted before it reached a node.
func podDone(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed ||
		(!pod.DeletionTimestamp.IsZero() && pod.Spec.NodeName == "")
}

// livePodsSelector lists the pods that are surely not done: on a node and
// not ended. The others are read one by one and judged by podDone.
var livePodsSelector = fields.AndSelectors(
	fields.OneTermNotEqualSelector("spec.nodeName", ""),
	fields.OneTermNotEqualSelector("status.phase", string(corev1.PodSucceeded)),
	fields.OneTermNotEqualSelector("status.phase", string(corev1.PodFailed)),
)

// notEndedSelector is livePodsSelector with the pods that have no node yet.
var notEndedSelector = fields.AndSelectors(
	fields.OneTermNotEqualSelector("status.phase", string(corev1.PodSucceeded)),
	fields.OneTermNotEqualSelector("status.phase", string(corev1.PodFailed)),
)

// listPods returns the metadata of the namespace's pods that selector picks,
// by name, from the API server.
func (r *GPUReservationReconciler) listPods(ctx context.Context, namespace string, selector fields.Selector) (map[string]metav1.PartialObjectMetadata, error) {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PodList"))
	if err := r.apiReader.List(ctx, list, client.InNamespace(namespace), client.MatchingFieldsSelector{Selector: selector}); err != nil {
		return nil, fmt.Errorf("list the pods of namespace %s: %w", namespace, err)
	}
	pods := make(map[string]metav1.PartialObjectMetadata, len(list.Items))
	for _, p := range list.Items {
		pods[p.Name] = p
	}
	return pods, nil
}

// stalePodUIDs returns the UIDs of the pod entries of reservedFor whose pod
// no longer exists with the entry's UID, or is done (podDone), from the API
// server (pods other than allocation pods are not cached): one read per pod
// entry, or, past maxPodReads entries, one metadata list of the namespace's
// pods that are on a node and not ended, and a read of each entry it does
// not show. An entry is removed only on its own read's word: its pod is not
// found, another pod has its name, or it is done (a pod made after the list
// is kept). A pod that cannot be read is kept, and a failed list prunes
// nothing. A UID is never reused and a done pod never runs again, so a UID
// found stale stays stale.
func (r *GPUReservationReconciler) stalePodUIDs(ctx context.Context, namespace string, reservedFor []resourcev1.ResourceClaimConsumerReference) (map[types.UID]string, error) {
	var refs []resourcev1.ResourceClaimConsumerReference
	for _, ref := range reservedFor {
		if ref.APIGroup == "" && ref.Resource == "pods" {
			refs = append(refs, ref)
		}
	}
	var live map[string]metav1.PartialObjectMetadata
	if len(refs) > maxPodReads {
		var err error
		if live, err = r.listPods(ctx, namespace, livePodsSelector); err != nil {
			return nil, err
		}
	}
	stale := map[types.UID]string{}
	var errs []error
	for _, ref := range refs {
		if p, ok := live[ref.Name]; ok && p.UID == ref.UID {
			continue
		}
		pod := &corev1.Pod{}
		err := r.apiReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, pod)
		switch {
		case apierrors.IsNotFound(err), err == nil && (pod.UID != ref.UID || podDone(pod)):
			stale[ref.UID] = ref.Name
		case err != nil:
			errs = append(errs, fmt.Errorf("get pod %s: %w", ref.Name, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return stale, fmt.Errorf("check the pods of reservedFor: %w", err)
	}
	return stale, nil
}

// prunePatch returns the JSON patch that removes the entries at the given
// indexes (ascending) of the claim's status.reservedFor, each guarded by its
// UID, the whole guarded by the claim's version. It never touches the
// allocation: a pruned claim still carries the reservation's own entry.
func prunePatch(claim *resourcev1.ResourceClaim, indexes []int) ([]byte, error) {
	ops := []jsonPatchOp{testVersion(claim)}
	for _, i := range slices.Backward(indexes) {
		path := fmt.Sprintf("/status/reservedFor/%d", i)
		ops = append(ops,
			jsonPatchOp{Op: "test", Path: path + "/uid", Value: string(claim.Status.ReservedFor[i].UID)},
			jsonPatchOp{Op: "remove", Path: path})
	}
	data, err := json.Marshal(ops)
	if err != nil {
		return nil, fmt.Errorf("encode prune patch: %w", err)
	}
	return data, nil
}

// pruneStaleConsumers removes the stale pod entries (stalePodUIDs) from
// the reservedFor of the claim that the assignment ga reserves, and updates
// claim's reservedFor with what remains. It acts only while the
// assignment's own entry is there: without it, the resourceclaim controller
// prunes the claim as usual. A failure is logged and leaves claim as read:
// the stale entries then count as consumers until a later reconcile.
func (r *GPUReservationReconciler) pruneStaleConsumers(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim) {
	if reservationIndex(claim.Status.ReservedFor, ga.UID) < 0 {
		return
	}
	log := logf.FromContext(ctx)
	staleUIDs, err := r.stalePodUIDs(ctx, claim.Namespace, claim.Status.ReservedFor)
	if err != nil {
		log.Error(err, "could not check every pod entry of the claim; keeping the unread ones", "claim", claim.Name, "namespace", claim.Namespace)
	}
	if len(staleUIDs) == 0 {
		return
	}
	// The claim may come from the cache: the patch is made against the API
	// server's copy, on the entries of the UIDs confirmed gone, so its
	// version test holds.
	var fresh resourcev1.ResourceClaim
	if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(claim), &fresh); err != nil {
		log.Error(err, "could not read the claim to prune its stale pod entries", "claim", claim.Name, "namespace", claim.Namespace)
		return
	}
	if fresh.UID != claim.UID || reservationIndex(fresh.Status.ReservedFor, ga.UID) < 0 {
		return
	}
	var stale []int
	var names []string
	for i, ref := range fresh.Status.ReservedFor {
		if _, gone := staleUIDs[ref.UID]; gone && ref.APIGroup == "" && ref.Resource == "pods" {
			stale = append(stale, i)
			names = append(names, ref.Name)
		}
	}
	if len(stale) == 0 {
		return
	}
	data, err := prunePatch(&fresh, stale)
	if err != nil {
		log.Error(err, "could not build the prune patch", "claim", claim.Name)
		return
	}
	if err := r.client.Status().Patch(ctx, &fresh, client.RawPatch(types.JSONPatchType, data)); err != nil {
		// A failed test op (the claim changed meanwhile: 422) or a conflict is
		// a normal race; the change that caused it requeues the reservation.
		if apierrors.IsInvalid(err) || apierrors.IsConflict(err) {
			log.Info("the claim changed while pruning its stale pod entries; trying again at the next reconcile",
				"claim", claim.Name, "namespace", claim.Namespace, "pods", names, "reason", err.Error())
			return
		}
		log.Error(err, "could not prune the stale pod entries of the claim; trying again at the next reconcile",
			"claim", claim.Name, "namespace", claim.Namespace, "pods", names)
		return
	}
	log.Info("pruned the entries of pods that are gone from the claim's reservedFor", "claim", claim.Name, "namespace", claim.Namespace,
		"pods", names, "assignment", ga.Name)
	// Counted at once, not with the status write: the prune is done (L1).
	staleConsumersPruned.WithLabelValues(ga.Spec.Pool).Add(float64(len(names)))
	// One event per prune, an action already taken: emitted even if the status
	// write fails (security review L1: one per entry would use up the
	// reservation's event budget).
	r.actionEvent(ga, corev1.EventTypeNormal, eventStaleConsumerPruned, "%s", pruneMessage(claim.Name, names))
	claim.ResourceVersion = fresh.ResourceVersion
	claim.Status.ReservedFor = fresh.Status.ReservedFor
}

// pruneMessage is the event of a prune: the claim and the pods, at most five
// named.
func pruneMessage(claim string, names []string) string {
	const shown = 5
	list := strings.Join(names[:min(len(names), shown)], ", ")
	if len(names) > shown {
		list += fmt.Sprintf(" and %d more", len(names)-shown)
	}
	return fmt.Sprintf("removed from claim %s the reservedFor entries of pods that are gone (%d): %s", claim, len(names), list)
}
