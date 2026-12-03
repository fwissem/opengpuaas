package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// Whole-card pools (docs/architecture.md section 5): a reservation asks for
// N whole cards (spec.cards) and gets one claim with one exact request of N
// devices of the card's full size. The scheduler allocates a claim for the
// node of the pod that triggers it, node-local slices offer only that
// node's devices and the result carries one node selector, so the N devices
// are on one node. Fit is read from the slices (Rule 2): the cards each node
// holds and how many of them are whole and free (inventory.WholeCards).

// buildWholeCardClaim returns the claim of a reservation of whole cards,
// without owner reference: one exact request "gpu" for N devices of the
// class whose memory is the card memory (the size of a device that consumes
// its whole card), no alternatives, constraints or configuration. The card
// memory is recorded in AnnotationCardMemory.
func buildWholeCardClaim(ga *v1alpha1.GPUReservation, deviceClass, driver string, cardMemory resource.Quantity) *resourcev1.ResourceClaim {
	return buildWholeCardClaimExcluding(ga, deviceClass, driver, cardMemory, nil)
}

// buildWholeCardClaimExcluding is buildWholeCardClaim whose selector also
// rules out the excluded cards (cards in maintenance, unhealthy cards), in
// the form ExclusionSelector builds, which claimMismatch accepts.
func buildWholeCardClaimExcluding(ga *v1alpha1.GPUReservation, deviceClass, driver string, cardMemory resource.Quantity,
	excl *cardExclusion) *resourcev1.ResourceClaim {
	sel := CELSelector(driver, cardMemory)
	if excl != nil {
		sel += ExclusionSelector(driver, excl.Attribute, excl.Cards)
	}
	n, _ := ga.Spec.WholeCards()
	claim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        ClaimName(ga.Name),
			Namespace:   ga.Namespace,
			Labels:      objectLabels(ga),
			Annotations: map[string]string{AnnotationCardMemory: cardMemory.String()},
		},
	}
	claim.Spec.Devices.Requests = []resourcev1.DeviceRequest{{
		Name: RequestName,
		Exactly: &resourcev1.ExactDeviceRequest{
			DeviceClassName: deviceClass,
			AllocationMode:  resourcev1.DeviceAllocationModeExactCount,
			Count:           int64(n),
			Selectors:       celSelectors(sel),
		},
	}}
	return claim
}

// wholeCardMemory is the memory a whole card of the pool counts, every card
// sharing it and each able to be taken whole (inventory.Card.Whole); else
// nil and the words of why (CardMemoryUnknown).
func wholeCardMemory(pool *inventory.Pool) (*resource.Quantity, string) {
	if m, ok := pool.WholeCardMemory(); ok {
		return &m, ""
	}
	if slices.ContainsFunc(pool.Cards, func(c inventory.Card) bool { return !c.Whole() }) {
		return nil, notWholeMessage(pool.Name)
	}
	return nil, cardMemoryUnknownMessage(pool.Name)
}

func notWholeMessage(pool string) string {
	return fmt.Sprintf("a card of pool %s publishes no device that takes the whole card, so whole cards cannot be reserved there; "+
		"the request waits until every card can be taken whole", pool)
}

// recordedCardMemory is the card memory recorded on a whole-card claim
// (AnnotationCardMemory); zero when missing or not a quantity, which then
// matches no claim the controller builds.
func recordedCardMemory(claim *resourcev1.ResourceClaim) resource.Quantity {
	q, err := resource.ParseQuantity(claim.Annotations[AnnotationCardMemory])
	if err != nil {
		return resource.Quantity{}
	}
	return q
}

// poolClass reads the pool's DeviceClass, the reservation's spec.pool. A
// nil class with a nil error means the status says why and retry says when
// to look again.
func (r *GPUReservationReconciler) poolClass(ctx context.Context, ga *v1alpha1.GPUReservation) (*resourcev1.DeviceClass, time.Duration, error) {
	// Admission checked that the pool is offered; check again in case the
	// controller was restarted with fewer pools.
	className := ga.Spec.Pool
	if !r.cfg.offersPool(className) {
		r.setPending(ga, v1alpha1.ReasonUnknownPool, unknownPoolMessage(className, r.cfg.Pools))
		return nil, 0, nil
	}
	var class resourcev1.DeviceClass
	if err := r.client.Get(ctx, client.ObjectKey{Name: className}, &class); err != nil {
		if apierrors.IsNotFound(err) {
			r.setPending(ga, v1alpha1.ReasonDeviceClassNotFound, fmt.Sprintf("device class %s does not exist", className))
			return nil, missingClassRequeue, nil
		}
		return nil, 0, fmt.Errorf("get device class %s: %w", className, err)
	}
	return &class, 0, nil
}

// claimFor builds the claim the reservation asks for in the class, with its
// owner reference: a size, or whole cards of cardMemory.
func (r *GPUReservationReconciler) claimFor(ga *v1alpha1.GPUReservation, class *resourcev1.DeviceClass,
	cardMemory resource.Quantity) (*resourcev1.ResourceClaim, error) {
	var want *resourcev1.ResourceClaim
	if _, whole := ga.Spec.WholeCards(); whole {
		want = buildWholeCardClaim(ga, class.Name, DriverName(class), cardMemory)
	} else {
		want = buildClaim(ga, class.Name, DriverName(class), nil)
	}
	if err := controllerutil.SetControllerReference(ga, want, r.client.Scheme()); err != nil {
		return nil, fmt.Errorf("set owner of claim %s: %w", want.Name, err)
	}
	return want, nil
}

// cardWord is "card" or "cards".
func cardWord(n int) string {
	if n == 1 {
		return "card"
	}
	return "cards"
}

// tooManyCards says why no node of the pool can hold n whole cards, "" when
// one can. Cards published for several nodes (no spec.nodeName) carry no
// one-node promise and are never counted (O11): a pool that has only such
// cards is said so.
func tooManyCards(pool *inventory.Pool, n int32) string {
	_, most := pool.WholeCards()
	switch {
	case int(n) <= most:
		return ""
	case most == 0 && slices.ContainsFunc(pool.Cards, func(c inventory.Card) bool { return c.Node == "" && c.Whole() }):
		return noNodeMessage(pool.Name)
	}
	return tooManyCardsMessage(pool.Name, n, most)
}

func noNodeMessage(pool string) string {
	return fmt.Sprintf("pool %s publishes its cards for several nodes, not node by node, so whole cards on one node cannot be promised: "+
		"whole cards are reserved only from cards published by their node", pool)
}

func tooManyCardsMessage(pool string, n int32, most int) string {
	return fmt.Sprintf("pool %s has at most %d %s on one node; %d cannot be reserved together", pool, most, cardWord(most), n)
}

// wholeCardsNoCapacityMessage begins with the portal's answer to the same
// request (pools.FullMessage, O14).
func wholeCardsNoCapacityMessage(pool string, n int32, best int) string {
	return fmt.Sprintf(pools.FullMessage+" No node has %d free whole %s of pool %s now; the most free on one node is %d. The request waits until cards are released.",
		pool, n, cardWord(int(n)), pool, best)
}

// modeMismatchMessage says what a request must set on the pool:
// wholeCardPool tells the pool's mode.
func modeMismatchMessage(pool string, wholeCardPool bool) string {
	if wholeCardPool {
		return fmt.Sprintf("pool %s takes whole cards: set spec.cards (1 to %d), not spec.memory", pool, v1alpha1.MaxWholeCards)
	}
	return fmt.Sprintf("pool %s is sliced: set spec.memory to one of its sizes, not spec.cards", pool)
}

func cardMemoryUnknownMessage(pool string) string {
	return fmt.Sprintf("the cards of pool %s differ in memory, so a request of whole cards cannot be counted against the quota; it waits until they agree",
		pool)
}

// errCardMemoryUnknown is a whole-card holding that cannot be counted: its
// pool's cards differ in memory. Quota is then not decided on it.
var errCardMemoryUnknown = errors.New("the card memory of a pool holding whole cards is not known")

func heldCardsUnknownMessage(pool string) string {
	return fmt.Sprintf("the cards of pool %s differ in memory, so the whole cards held there cannot be counted against the quota; "+
		"the request waits until they agree or those cards are released", pool)
}

// cardMemoryUnknown holds back a request of whole cards on a pool whose
// cards differ in memory (O18), or any request of a pool where whole cards
// held cannot be counted (msg says which). A change of the pool's slices
// requeues it.
func (r *GPUReservationReconciler) cardMemoryUnknown(ga *v1alpha1.GPUReservation, msg string) {
	if reservedReason(ga) != v1alpha1.ReasonCardMemoryUnknown {
		r.recorder.Event(ga, corev1.EventTypeWarning, v1alpha1.ReasonCardMemoryUnknown, msg)
		r.count(func() { countRejection(v1alpha1.ReasonCardMemoryUnknown) })
	}
	r.setPending(ga, v1alpha1.ReasonCardMemoryUnknown, msg)
}

// refuseShape fails a request without a claim whose shape the pool cannot
// take (PoolModeMismatch, TooManyCards); like UnknownSize it is judged again
// on every reconcile, so a mode changed back or a node with more cards
// recovers it.
func (r *GPUReservationReconciler) refuseShape(ga *v1alpha1.GPUReservation, reason, msg string) {
	r.reject(ga, reason, msg)
	ga.Status.Device, ga.Status.ResourcePool, ga.Status.Model, ga.Status.Card, ga.Status.ReadableDevice = "", "", "", "", ""
	ga.Status.Devices, ga.Status.Consumers = nil, nil
}
