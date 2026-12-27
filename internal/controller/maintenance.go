package controller

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// Maintenance mode (Part B): an administrator puts a card in maintenance
// from a date (GPUPool spec.maintenance). No reservation that would still
// hold the card after the date is placed on it (inventory.Options.Maintenance
// with the request's end, placement.Excluded, whole-card claims included);
// an extension of a reservation on it ends at the date at the latest; a
// Lifetime activation on it is held; running reservations are warned
// (condition Maintenance) and never stopped. A reservation ending exactly at
// the date may take the card: it still holds it through --expiry-grace.

// farFuture is the end of a reservation that never ends, for
// inventory.Options.MaintenanceEnd: after every date.
var farFuture = time.Date(9999, time.December, 31, 0, 0, 0, 0, time.UTC)

// maintenanceEnd is the end of a request being placed (reservation.End),
// against which the cards in maintenance are judged. When durations count
// from Reserved (fromReserved, decision 85) a request that never held a
// device ends at now + spec.duration: its first hold starts the duration.
func maintenanceEnd(ga *v1alpha1.GPUReservation, fromReserved bool, now time.Time) time.Time {
	st := &ga.Status
	if fromReserved && st.ReservedAt == nil && st.Device == "" && st.HoldEndedAt == nil && ga.Spec.Duration != nil &&
		!reservation.LifetimeActive(ga) {
		return now.Add(ga.Spec.Duration.Duration)
	}
	if end, endless := reservation.End(ga); !endless {
		return end
	}
	return farFuture
}

// cardMaintenance is a card of a reservation in maintenance: its card
// attribute's value and the date.
type cardMaintenance struct {
	card string
	from time.Time
}

func maintenanceDate(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// maintenanceBound is the bound of an extension of a reservation created at
// created: the level's maximum, or the date less the creation when the
// reservation's card is in maintenance and that is smaller (byMaintenance);
// at least a nanosecond, since NextExpiry reads 0 as no bound. A maximum not
// known (0) stays 0: the renewal is held anyway.
func maintenanceBound(maximum time.Duration, created time.Time, m *cardMaintenance) (bound time.Duration, byMaintenance bool) {
	if m == nil || maximum <= 0 {
		return maximum, false
	}
	if d := m.from.Sub(created); d < maximum {
		return max(d, time.Nanosecond), true
	}
	return maximum, false
}

// maintenanceCappedMessage is the RenewalCapped event of an extension the
// maintenance date stops.
func maintenanceCappedMessage(ga *v1alpha1.GPUReservation, m *cardMaintenance, expires time.Time) string {
	return fmt.Sprintf("spec.duration %s asks for an end after %s, when card %s goes into maintenance: "+
		"it can be extended to that date at most; it still expires at %s",
		reservation.Format(ga.Spec.Duration.Duration), maintenanceDate(m.from), m.card, maintenanceDate(expires))
}

// maintenanceBlocker is why a Lifetime activation is held: an endless
// reservation is past any date.
func maintenanceBlocker(m *cardMaintenance) string {
	return fmt.Sprintf("card %s is in maintenance from %s", m.card, maintenanceDate(m.from))
}

// maintenanceMessage is the message of Maintenance True. It names the card,
// the date and the reservation's end only, so that it changes (and the
// event is recorded again) when one of them moves, never for a renamed
// device.
func maintenanceMessage(ga *v1alpha1.GPUReservation, m *cardMaintenance, started bool) string {
	if started {
		return fmt.Sprintf("its card %s has been in maintenance since %s and the reservation is still running; "+
			"the administrator has been told", m.card, maintenanceDate(m.from))
	}
	until := "it is deleted (it never expires)"
	if end, endless := reservation.End(ga); !endless {
		until = maintenanceDate(end)
	}
	return fmt.Sprintf("its card %s is in maintenance from %s; the reservation keeps running until %s; "+
		"release it before then or reserve again on another card", m.card, maintenanceDate(m.from), until)
}

// maintenanceOf returns the earliest maintenance among the cards of the
// devices a reservation holds (Reserved, or Expired in its grace), read from
// the cache: nil when none is in maintenance or the reservation holds
// nothing. known is false while the pool has entries but the reservation's
// cards cannot be told: its claim is not in the cache or not allocated, or
// the driver is republishing the resource pool. The caller then holds what
// maintenance bounds (the renewal, a Lifetime activation) and leaves the
// condition as it is, as on an error: nothing past the date is decided on
// a guess.
func (r *GPUReservationReconciler) maintenanceOf(ctx context.Context, ga *v1alpha1.GPUReservation) (m *cardMaintenance, known bool, err error) {
	if !isReserved(ga) || ga.Status.ClaimName == "" {
		return nil, true, nil
	}
	_, entries, err := r.cardSettings(ctx, ga.Spec.Pool)
	if err != nil {
		return nil, false, err
	}
	if len(entries) == 0 {
		return nil, true, nil
	}
	var claim resourcev1.ResourceClaim
	if err := r.client.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: ga.Status.ClaimName}, &claim); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("get claim %s: %w", ga.Status.ClaimName, err)
	}
	if claim.Status.Allocation == nil {
		return nil, false, nil
	}
	var sl resourcev1.ResourceSliceList
	if err := r.client.List(ctx, &sl); err != nil {
		return nil, false, fmt.Errorf("list resource slices: %w", err)
	}
	for _, res := range claim.Status.Allocation.Devices.Results {
		card, cardKnown := inventory.CardAttribute(sl.Items, res.Driver, res.Pool, res.Device, r.inventoryOptions())
		if !cardKnown {
			return nil, false, nil
		}
		if from, ok := entries[card]; ok && card != "" && (m == nil || from.Before(m.from)) {
			m = &cardMaintenance{card: card, from: from}
		}
	}
	return m, true, nil
}

// maintenanceUnknown is why a Lifetime activation is held while the
// reservation's cards cannot be told (maintenanceOf known false).
const maintenanceUnknown = "the card of the reservation cannot be read now (its driver is republishing its devices), " +
	"so whether it is in maintenance is not known"

// maintenanceHold is why maintenance holds a Lifetime activation: the card
// is in maintenance, or that cannot be told now; "" when neither.
func maintenanceHold(m *cardMaintenance, known bool) string {
	switch {
	case !known:
		return maintenanceUnknown
	case m != nil:
		return maintenanceBlocker(m)
	}
	return ""
}

// applyMaintenance sets the Maintenance condition of a reservation whose card
// is in maintenance from m (nil: none) at now. A reservation that holds its
// device past the date (reservation.HoldsPast) is True: Scheduled with one
// Warning event (again when the message changes) before the date, InProgress
// with one Warning event from it. A True condition the maintenance no longer
// concerns turns False (Cleared) with one Normal event. A reservation never
// concerned has none. It returns when the date comes, for the requeue.
func (r *GPUReservationReconciler) applyMaintenance(ga *v1alpha1.GPUReservation, m *cardMaintenance, now time.Time) time.Duration {
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionMaintenance)
	wasTrue := prev != nil && prev.Status == metav1.ConditionTrue
	if m == nil || !reservation.HoldsPast(ga, m.from) {
		if wasTrue {
			msg := "the maintenance no longer concerns this reservation: the entry was removed or the reservation ends before it"
			setCondition(ga, v1alpha1.ConditionMaintenance, metav1.ConditionFalse, v1alpha1.ReasonMaintenanceCleared, msg)
			r.recorder.Event(ga, corev1.EventTypeNormal, v1alpha1.EventMaintenanceCleared, msg)
		}
		return 0
	}
	started := !now.Before(m.from)
	reason, event := v1alpha1.ReasonMaintenanceScheduled, v1alpha1.EventMaintenanceScheduled
	if started {
		reason, event = v1alpha1.ReasonMaintenanceInProgress, v1alpha1.EventMaintenanceStarted
	}
	msg := maintenanceMessage(ga, m, started)
	if !wasTrue || prev.Reason != reason || prev.Message != msg {
		r.recorder.Event(ga, corev1.EventTypeWarning, event, msg)
	}
	setCondition(ga, v1alpha1.ConditionMaintenance, metav1.ConditionTrue, reason, msg)
	if started {
		return 0
	}
	return m.from.Sub(now)
}

// maxWarnedNames bounds the teams and namespaces of a status.maintenance
// entry (the CRD's MaxItems).
const maxWarnedNames = 16

// maintenanceStatus is status.maintenance of a pool: each entry of
// spec.maintenance that names a card of the inventory, sorted by card, with
// the card's node, whether the date has passed at now, and the reservations
// holding a device of it that run past the date, with their teams and
// namespaces (sorted, at most maxWarnedNames). Nil without an inventory.
func maintenanceStatus(gp *v1alpha1.GPUPool, inv *inventory.Pool, gas []v1alpha1.GPUReservation, now time.Time) []v1alpha1.CardMaintenanceStatus {
	if inv == nil {
		return nil
	}
	var out []v1alpha1.CardMaintenanceStatus
	for _, e := range gp.Spec.Maintenance {
		i := slices.IndexFunc(inv.Cards, func(c inventory.Card) bool { return c.Attribute == e.Card })
		if i < 0 {
			continue
		}
		st := v1alpha1.CardMaintenanceStatus{Card: e.Card, Node: inv.Cards[i].Node, From: e.From, Started: !now.Before(e.From.Time)}
		for _, ga := range pools.CardHolders(&inv.Cards[i], gp.Name, gas) {
			if !reservation.HoldsPast(&ga, e.From.Time) {
				continue
			}
			st.Reservations++
			st.Teams = append(st.Teams, ga.Status.Team)
			st.Namespaces = append(st.Namespaces, ga.Namespace)
		}
		st.Teams, st.Namespaces = sortedNames(st.Teams), sortedNames(st.Namespaces)
		out = append(out, st)
	}
	slices.SortFunc(out, func(a, b v1alpha1.CardMaintenanceStatus) int { return cmp.Compare(a.Card, b.Card) })
	return out
}

// sortedNames sorts the non-empty names, once each, at most maxWarnedNames.
func sortedNames(names []string) []string {
	names = slices.DeleteFunc(names, func(s string) bool { return s == "" })
	slices.Sort(names)
	names = slices.Compact(names)
	return names[:min(len(names), maxWarnedNames)]
}

// earliestFutureMaintenance is the earliest date after now among the
// GPUPools' spec.maintenance: the publisher refreshes then, so that the free
// counts drop at the date. Zero when there is none.
func earliestFutureMaintenance(gps []v1alpha1.GPUPool, now time.Time) time.Time {
	var next time.Time
	for _, gp := range gps {
		for _, e := range gp.Spec.Maintenance {
			if e.From.After(now) && (next.IsZero() || e.From.Time.Before(next)) {
				next = e.From.Time
			}
		}
	}
	return next
}

// maintenanceKey is the reason and message of the Maintenance condition of a
// GPUReservation event object, "" when it has none: a change of it moves
// status.maintenance.
func maintenanceKey(o any) string {
	ga, ok := o.(*v1alpha1.GPUReservation)
	if !ok {
		return ""
	}
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionMaintenance); c != nil {
		return c.Reason + "/" + c.Message
	}
	return ""
}

// cardSettings reads, from the pool's GPUPool in the cache, the cards
// reserved for whole-card use and the cards in maintenance: the GPUPool watch
// requeues the pool's reservations when either changes. While the GPUPool
// does not exist, or the API server does not serve the kind, there is none.
func (r *GPUReservationReconciler) cardSettings(ctx context.Context, pool string) (map[string]bool, map[string]time.Time, error) {
	var gp v1alpha1.GPUPool
	if err := r.client.Get(ctx, client.ObjectKey{Name: pool}, &gp); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("read the cards reserved for whole-card use and in maintenance from GPUPool %s: %w", pool, err)
	}
	return pools.CardSet(gp.Spec.WholeCardOnlyCards), pools.MaintenanceSet(gp.Spec.Maintenance), nil
}
