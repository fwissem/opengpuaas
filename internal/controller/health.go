package controller

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// Card health (Part B): the driver reports a card unhealthy with a taint on
// one of its devices in the ResourceSlice (inventory.Health). The product
// only reads it. An unhealthy card leaves its pool (inventory, placement);
// a reservation that holds one of its devices is told and keeps running.

// cardUnhealthyMessage is the message of CardHealthy False. On a NoExecute
// taint Kubernetes itself evicts the pods that use the claim. paused: its
// billing pauses until the card recovers (decision 85).
func cardUnhealthyMessage(device string, h inventory.Health, noExecute, paused bool) string {
	running := "the reservation keeps running and is counted until you delete it"
	if noExecute {
		running = "Kubernetes evicts the pods that use it (the driver's NoExecute taint); the reservation is kept and counted until you delete it"
	}
	if paused {
		running += "; it is not billed until the card is healthy again"
	}
	return fmt.Sprintf("the card of %s is unhealthy (%s); %s; it cannot be renewed while the card is unhealthy; reserve again for a healthy card",
		device, pools.HealthText(h), running)
}

// applyCardHealth sets CardHealthy on a reserved reservation from the slices
// just listed: False with the card's reason (inventory.CardHealth) and one
// Warning event when it turns unhealthy (none for Gone: DevicePublished has
// told already), True (Recovered) with one Normal event once it is healthy
// again and its device is published (DevicePublished, judged first, not
// False), and left as it is when nothing is known or when it was never False
// (absent: always healthy). Only the first device is matched to the card the
// status records, so only it can be Gone. A node gone with its slices
// (nodeGone, decision 49) is the card Gone. Nothing is deleted or placed
// again.
func (r *GPUReservationReconciler) applyCardHealth(
	ga *v1alpha1.GPUReservation,
	claim *resourcev1.ResourceClaim,
	all []resourcev1.ResourceSlice,
	nodeGone bool,
) {
	health, evicts := inventory.HealthOK, false
	results := claim.Status.Allocation.Devices.Results
	if nodeGone && poolUnpublished(all, results) {
		// Gone with its node: no taint to read, so no NoExecute wording.
		health, results = inventory.HealthGone, nil
	}
	for i, res := range results {
		card := ""
		if i == 0 {
			card = ga.Status.Card
		}
		h, noExecute, known := inventory.CardHealth(all, res.Driver, res.Pool, res.Device, card, r.inventoryOptions())
		if !known {
			return
		}
		health, evicts = cmp.Or(health, h), evicts || noExecute
	}
	wasFalse := cardUnhealthy(ga)
	switch {
	case health != inventory.HealthOK:
		held, since, afterPause := billedHold(ga)
		device := cmp.Or(ga.Status.ReadableDevice, ga.Status.Device)
		msg := cardUnhealthyMessage(device, health, evicts, false)
		r.turn(ga, v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, string(health), msg)
		// The pause needs the turn's stored time; the message then says it.
		pauseBilling(ga, r.teamPublisher.Settings().PauseWhileCardUnhealthy, !wasFalse, held, since, afterPause, r.lastSplit(ga))
		if billed, _, paused := billedHold(ga); !billed && paused {
			msg = cardUnhealthyMessage(device, health, evicts, true)
			r.turn(ga, v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, string(health), msg)
		}
		if !wasFalse && health != inventory.HealthGone {
			r.recorder.Event(ga, corev1.EventTypeWarning, v1alpha1.EventCardUnhealthy, msg)
		}
	case wasFalse && !devicePublishedFalse(ga):
		msg := "the card is healthy again; the reservation can be renewed"
		r.turn(ga, v1alpha1.ConditionCardHealthy, metav1.ConditionTrue, v1alpha1.ReasonCardRecovered, msg)
		r.recorder.Event(ga, corev1.EventTypeNormal, v1alpha1.EventCardRecovered, msg)
	}
}

// applyHealth judges the cards of a reserved reservation from the slices just
// listed.
func (r *GPUReservationReconciler) applyHealth(ctx context.Context, ga *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim,
	all []resourcev1.ResourceSlice, nodeGone bool) {
	if severalCards(ga) > 0 {
		r.applyCardsHealth(ctx, ga, claim, all, nodeGone)
		return
	}
	r.applyCardHealth(ga, claim, all, nodeGone)
}

// countHealthTransitions counts the cards of the pool that turned unhealthy
// or healthy since the last publish. The first publish of a pool after a
// start seeds what is known and counts nothing. A card missing from a
// publish (a driver republishing) keeps its last health.
func (p *SizesPublisher) countHealthTransitions(pool *inventory.Pool) {
	if p.health == nil {
		p.health = map[string]map[string]inventory.Health{}
	}
	known, seeded := p.health[pool.Name]
	if !seeded {
		known = map[string]inventory.Health{}
		p.health[pool.Name] = known
		cardHealthTransitions.WithLabelValues(pool.Name, transitionUnhealthy)
		cardHealthTransitions.WithLabelValues(pool.Name, transitionHealthy)
	}
	for _, c := range pool.Cards {
		was := known[c.ID]
		known[c.ID] = c.Health
		if !seeded {
			continue
		}
		switch {
		case was == inventory.HealthOK && c.Health != inventory.HealthOK:
			cardHealthTransitions.WithLabelValues(pool.Name, transitionUnhealthy).Inc()
		case was != inventory.HealthOK && c.Health == inventory.HealthOK:
			cardHealthTransitions.WithLabelValues(pool.Name, transitionHealthy).Inc()
		}
	}
}

// healthLabel is the bounded reason label of metricCardsUnhealthy.
func healthLabel(h inventory.Health) string {
	switch h {
	case inventory.HealthMemoryErrors:
		return "memory_errors"
	case inventory.HealthOffBus:
		return "off_bus"
	}
	return "other"
}

// maxNamedUnhealthy bounds the cards the CardsHealthy message names.
const maxNamedUnhealthy = 5

// cardsHealthyCondition is the GPUPool condition CardsHealthy and the
// number of unhealthy cards, from the pool's inventory.
func cardsHealthyCondition(inv *inventory.Pool, gen int64) (metav1.Condition, int32) {
	sick := inv.Unhealthy()
	var named []string
	for _, c := range sick {
		named = append(named, fmt.Sprintf("%s (%s)", cmp.Or(c.Attribute, c.ID), pools.HealthText(c.Health)))
	}
	list := strings.Join(named[:min(len(named), maxNamedUnhealthy)], ", ")
	if len(named) > maxNamedUnhealthy {
		list += fmt.Sprintf(" and %d more", len(named)-maxNamedUnhealthy)
	}
	msg := fmt.Sprintf("%d cards unhealthy, they take no new reservation: %s", len(sick), list)
	if len(sick) == 1 {
		msg = "1 card unhealthy, it takes no new reservation: " + list
	}
	return poolCondition(v1alpha1.PoolConditionCardsHealthy, len(sick) == 0, v1alpha1.PoolReasonCardsHealthy,
		v1alpha1.PoolReasonCardsUnhealthy, msg, gen), int32(len(sick)) //nolint:gosec // G115: the cards of one pool, far below MaxInt32
}

// cardUnhealthy reports whether the reservation's card is flagged unhealthy:
// its renewal is refused.
func cardUnhealthy(ga *v1alpha1.GPUReservation) bool {
	return meta.IsStatusConditionFalse(ga.Status.Conditions, v1alpha1.ConditionCardHealthy)
}
