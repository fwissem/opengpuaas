package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// The claim and the allocation pod of a managed pool of chosen nodes
// (docs/architecture.md section 5, "Chosen nodes"). A claim carries the list it
// was made for, and everything after it (the pod's affinity, the comparison,
// the policy chosen-node-claims) takes the list from the claim. A pool of every
// node has no list, and its claims and pods are those of a pool without a
// GPUPoolClass.

const (
	// inProcessText is how the scheduler sets a pod aside whose claim it is
	// allocating for another pod (its DynamicResources plugin).
	inProcessText = "in the process of being allocated"
	// setAsideRetry is the least time between two allocation pods of a request
	// that was set aside so.
	setAsideRetry = 30 * time.Second
)

// nodeSet is the list as inventory.Options takes it: nil for every node.
func nodeSet(names []string) map[string]bool {
	if names == nil {
		return nil
	}
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return set
}

// nodesHash identifies a list of nodes whatever its order: "" for no list. The
// cache keeps it in place of the names (trimClaim), and it is all that is ever
// compared.
func nodesHash(names []string) string {
	if len(names) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(nodesText(names)))
	return hex.EncodeToString(sum[:])
}

// nodesText is AnnotationNodes for these names: sorted, each once, with a
// comma between them, which no node name has.
func nodesText(names []string) string {
	names = slices.Clone(names)
	slices.Sort(names)
	return strings.Join(slices.Compact(names), ",")
}

// storedNodes is the list a claim read from the API server carries, nil for
// none.
func storedNodes(claim *resourcev1.ResourceClaim) []string {
	text := claim.Annotations[AnnotationNodes]
	if text == "" {
		return nil
	}
	return strings.Split(text, ",")
}

// claimNodesHash is nodesHash of the list the claim was made for, for a claim
// of the cache and for one read from the API server alike.
func claimNodesHash(claim *resourcev1.ResourceClaim) string {
	if names := storedNodes(claim); names != nil {
		return nodesHash(names)
	}
	return claim.Annotations[annotationNodesHash]
}

// chooseNodes gives the claim about to be created its list, and rules out the
// cards of the other nodes (excludeUnlisted), so that the scheduler itself
// refuses another pod that waits for the claim on one of them. Without a list
// it changes nothing.
func chooseNodes(claim *resourcev1.ResourceClaim, names []string, pool *inventory.Pool, size resource.Quantity, driver, attribute string) {
	if len(names) == 0 {
		return
	}
	metav1.SetMetaDataAnnotation(&claim.ObjectMeta, AnnotationNodes, nodesText(names))
	excludeUnlisted(claim, pool, size, driver, attribute)
}

// excludeUnlisted adds the pool's cards on nodes that are not chosen to the
// cards the claim rules out. It is a help, not a rule: the affinity and the
// policy chosen-node-claims hold the claim on its nodes. So these cards are
// added all or none, only when the selector stays within maxSelectorBytes with
// them, and nothing ever compares them (unsafeUnderMarking asks for the
// required ones only).
func excludeUnlisted(claim *resourcev1.ResourceClaim, pool *inventory.Pool, size resource.Quantity, driver, attribute string) {
	required := exclusionFor(pool, size, attribute)
	var cards []cardValue
	if required != nil {
		cards = slices.Clone(required.Cards)
	}
	n := len(cards)
	for i := range pool.Unlisted {
		c := &pool.Unlisted[i]
		chosen := func(o inventory.Card) bool { return o.Attribute == c.Attribute }
		v := cardValue{Value: c.Attribute, Int: c.AttributeInt}
		if c.Attribute != "" && c.Offers(size) && !slices.ContainsFunc(pool.Cards, chosen) && !slices.Contains(cards, v) {
			cards = append(cards, v)
		}
	}
	req := &claim.Spec.Devices.Requests[0]
	var sel *resourcev1.CELDeviceSelector
	if req.Exactly != nil {
		sel = req.Exactly.Selectors[0].CEL
	} else {
		sel = req.FirstAvailable[len(req.FirstAvailable)-1].Selectors[0].CEL
	}
	// The claim says what it asks for (claimText): only the cards after it are
	// written anew.
	asked, ok := strings.CutSuffix(sel.Expression, ExclusionSelector(driver, attribute, cards[:n]))
	text := asked + ExclusionSelector(driver, attribute, cards)
	if !ok || len(cards) == n || len(text) > maxSelectorBytes {
		return
	}
	sel.Expression = text
}

// nodeAffinity requires one of the named nodes, by name: a node's host name
// label is not always its name. The API server allows one name per term; the
// terms are alternatives. It is nil for no names. controller-restrictions-pods
// admits exactly this shape.
func nodeAffinity(names []string) *corev1.Affinity {
	if len(names) == 0 {
		return nil
	}
	terms := make([]corev1.NodeSelectorTerm, 0, len(names))
	for _, n := range names {
		terms = append(terms, corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{{
			Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpIn, Values: []string{n},
		}}})
	}
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms},
	}}
}

// podNodesHash is nodesHash of the nodes the pod's affinity names, and "other"
// for an affinity that nodeAffinity does not build.
func podNodesHash(pod *corev1.Pod) string {
	a := pod.Spec.Affinity
	if a == nil || a.NodeAffinity == nil && a.PodAffinity == nil && a.PodAntiAffinity == nil {
		return ""
	}
	const other = "other"
	if a.NodeAffinity == nil || a.PodAffinity != nil || a.PodAntiAffinity != nil || a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil ||
		len(a.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) > 0 {
		return other
	}
	var names []string
	for _, t := range a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		if len(t.MatchExpressions) != 0 || len(t.MatchFields) != 1 || t.MatchFields[0].Key != metav1.ObjectNameField ||
			t.MatchFields[0].Operator != corev1.NodeSelectorOpIn || len(t.MatchFields[0].Values) != 1 {
			return other
		}
		names = append(names, t.MatchFields[0].Values[0])
	}
	if len(names) == 0 {
		return other
	}
	return nodesHash(names)
}

// claimAffinity is the node affinity of an allocation pod for the claim: nil
// for a claim without a list. The controller's copy keeps the hash of the names
// only, so the claim is read once from the API server, which happens only when a
// pod is made. known is false when that claim is gone or another one.
func (r *GPUReservationReconciler) claimAffinity(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim) (affinity *corev1.Affinity, known bool, err error) {
	want := claimNodesHash(claim)
	if want == "" {
		return nil, true, nil
	}
	now, err := r.claimNow(ctx, ga, claim)
	if now == nil || err != nil {
		return nil, false, err
	}
	names := storedNodes(now)
	return nodeAffinity(names), nodesHash(names) == want, nil
}

// renewPod deletes an allocation pod of a managed pool that must be made
// again, and returns when to look again; zero leaves the pod as it is. It is
// one made for a claim with another list: the controller may have stopped
// between the deletion of the claim and that of its pod. Or one the scheduler
// set aside because it was allocating the claim for another pod: it would come
// back to it after up to five minutes only.
func (r *GPUReservationReconciler) renewPod(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim, pod *corev1.Pod, now time.Time) (time.Duration, error) {
	hash := claimNodesHash(claim)
	if !r.slots.manages(claimClass(claim)) || !pod.DeletionTimestamp.IsZero() || !isAllocationPod(pod, ga) && !selfBoundedPod(pod, ga) {
		return 0, nil
	}
	if podNodesHash(pod) != hash {
		return shortRequeue, r.deletePodAsRead(ctx, pod, "it was made for other nodes than its claim")
	}
	if hash == "" || !setAside(pod) {
		return 0, nil
	}
	if wait := pod.CreationTimestamp.Add(setAsideRetry).Sub(now); wait > 0 {
		return wait, nil
	}
	return shortRequeue, r.deletePodAsRead(ctx, pod, "the scheduler set it aside while it tried its claim for another pod")
}

// setAside tells whether the pod is not placed because the scheduler was
// allocating its claim for another pod (inProcessText).
func setAside(pod *corev1.Pod) bool {
	return pod.Spec.NodeName == "" && slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && strings.Contains(c.Message, inProcessText)
	})
}

// deletePodAsRead deletes the allocation pod only as it was read: one placed
// meanwhile stays, and is looked at again.
func (r *GPUReservationReconciler) deletePodAsRead(ctx context.Context, pod *corev1.Pod, why string) error {
	err := r.client.Delete(ctx, pod, client.PropagationPolicy(metav1.DeletePropagationBackground),
		client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion})
	switch {
	case apierrors.IsNotFound(err), apierrors.IsConflict(err):
		return nil
	case err != nil:
		return fmt.Errorf("delete allocation pod %s to make it again: %w", pod.Name, err)
	}
	logf.FromContext(ctx).Info("deleted allocation pod to make it again", "pod", pod.Name, "namespace", pod.Namespace, "reason", why)
	return nil
}
