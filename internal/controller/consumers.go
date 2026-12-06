package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
// ever. An entry is stale when no pod has its name and UID: the pod is gone,
// or another pod took its name. A pod that exists, whatever its state, keeps
// its entry; a pod still terminating keeps the device until it is gone.

// stalePodUIDs returns the UIDs of the pod entries of reservedFor whose pod
// no longer exists with the entry's UID, read from the API server (pods
// other than allocation pods are not cached). One metadata-only list of the
// namespace's pods finds the candidates; each is then confirmed by its own
// read, so an entry is removed only on the API server's word that its pod
// is gone (a pod made between the list and the read is kept). A pod that
// cannot be read is kept. A UID is never reused, so a confirmed UID stays
// stale.
func (r *GPUReservationReconciler) stalePodUIDs(ctx context.Context, namespace string, reservedFor []resourcev1.ResourceClaimConsumerReference) (map[types.UID]string, error) {
	var refs []resourcev1.ResourceClaimConsumerReference
	for _, ref := range reservedFor {
		if ref.APIGroup == "" && ref.Resource == "pods" {
			refs = append(refs, ref)
		}
	}
	if len(refs) == 0 {
		return nil, nil
	}
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PodList"))
	if err := r.apiReader.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list the pods of namespace %s: %w", namespace, err)
	}
	live := make(map[string]types.UID, len(list.Items))
	for _, p := range list.Items {
		live[p.Name] = p.UID
	}
	stale := map[types.UID]string{}
	var errs []error
	for _, ref := range refs {
		if uid, ok := live[ref.Name]; ok && uid == ref.UID {
			continue
		}
		pod := &metav1.PartialObjectMetadata{}
		pod.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Pod"))
		err := r.apiReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, pod)
		switch {
		case apierrors.IsNotFound(err), err == nil && pod.UID != ref.UID:
			stale[ref.UID] = ref.Name
		case err != nil:
			errs = append(errs, fmt.Errorf("get pod %s: %w", ref.Name, err))
		}
	}
	if len(errs) > 0 {
		return stale, fmt.Errorf("check the pods of reservedFor: %v", errs)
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

// pruneStaleConsumers removes the stale pod entries (stalePodEntries) from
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
		log.Error(err, "could not prune the stale pod entries of the claim; trying again at the next reconcile",
			"claim", claim.Name, "namespace", claim.Namespace, "pods", names)
		return
	}
	log.Info("pruned the entries of pods that are gone from the claim's reservedFor", "claim", claim.Name, "namespace", claim.Namespace,
		"pods", names, "assignment", ga.Name)
	// Counted at once, not with the status write: the prune is done (L1).
	staleConsumersPruned.WithLabelValues(ga.Spec.Pool).Add(float64(len(names)))
	claim.ResourceVersion = fresh.ResourceVersion
	claim.Status.ReservedFor = fresh.Status.ReservedFor
}
