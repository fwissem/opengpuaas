package controller

import (
	"cmp"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/notify"
)

// dueReservationNotice returns the marker to persist before enqueueing a
// timing notice for its supplied date. A changed date changes the marker.
// The caller supplies the validated lead time and the stored markers.
func dueReservationNotice(now time.Time, at *metav1.Time, lead time.Duration, enabled, notified []string) string {
	if at == nil || len(enabled) == 0 || now.Before(at.Add(-lead)) {
		return ""
	}
	event := "expiry_soon"
	if !now.Before(at.Time) {
		event = "stop_time"
	}
	if !slices.Contains(enabled, event) {
		return ""
	}
	marker := event + "@" + at.UTC().Format(time.RFC3339)
	if slices.Contains(notified, marker) {
		return ""
	}
	return marker
}

const defaultExpiryNoticeHours = 24

func parseExpiryNoticeHours(raw string) (int, error) {
	if raw == "" {
		return defaultExpiryNoticeHours, nil
	}
	hours, err := strconv.Atoi(raw)
	if err != nil || hours < 1 || hours > 168 {
		return 0, errors.New("expiryNoticeHours must be between 1 and 168")
	}
	return hours, nil
}

func parseNotificationEvents(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	events := strings.SplitN(raw, ",", 5)
	if len(events) > 4 {
		return nil, errors.New("too many notification events")
	}
	slices.Sort(events)
	for i, event := range events {
		switch event {
		case "expiry_soon", "stop_time", "request_served", "idle_warning":
		default:
			return nil, errors.New("unknown notification event")
		}
		if i > 0 && events[i-1] == event {
			return nil, errors.New("duplicate notification event")
		}
	}
	return events, nil
}

// recordExpiryNotice warns before the reservation's actual expiry while it
// still holds its GPU. The marker is persisted with the updated expiry date;
// renewal therefore schedules its own warning, independent of pod stop time.
func recordExpiryNotice(st *v1alpha1.GPUReservationStatus, s Settings, now time.Time) time.Duration {
	at := st.ExpiresAt
	if at == nil || st.Phase != v1alpha1.PhaseReserved || !now.Before(at.Time) || !slices.Contains(s.NotificationEvents, "expiry_soon") {
		return 0
	}
	lead := time.Duration(s.ExpiryNoticeHours) * time.Hour
	if wait := at.Sub(now) - lead; wait > 0 {
		return wait
	}
	rememberReservationNotice(st, dueReservationNotice(now, at, lead, s.NotificationEvents, st.Notified))
	return 0
}

// recordStopNotice uses the separately published pod stop time. Call at or
// after the stop only once the existing consumer and renewal guards passed.
func recordStopNotice(st *v1alpha1.GPUReservationStatus, s Settings, now time.Time) {
	at := st.PodsStopAt
	if at == nil || st.Phase != v1alpha1.PhaseExpired || now.Before(at.Time) {
		return
	}
	rememberReservationNotice(st, dueReservationNotice(now, at, 0, s.NotificationEvents, st.Notified))
}

// recordReservationTransitions shares the optimistic status write with the
// transition. A stored join time survives allocation and controller restarts.
func recordReservationTransitions(orig, next *v1alpha1.GPUReservation, s Settings) {
	if len(s.NotificationEvents) == 0 || !next.DeletionTimestamp.IsZero() {
		return
	}
	before, st := &orig.Status, &next.Status
	if slices.Contains(s.NotificationEvents, "request_served") &&
		before.Phase == v1alpha1.PhasePending && !before.JoinedWaitingListAt.IsZero() &&
		st.Phase == v1alpha1.PhaseReserved && meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionReserved) {
		rememberReservationNotice(st, "served")
	}
	if slices.Contains(s.NotificationEvents, "idle_warning") &&
		!meta.IsStatusConditionTrue(before.Conditions, v1alpha1.ConditionIdle) &&
		meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionIdle) &&
		st.Usage != nil && !st.Usage.IdleSince.IsZero() {
		rememberReservationNotice(st, "idle@"+st.Usage.IdleSince.UTC().Format(time.RFC3339))
	}
}

// rememberReservationNotice evicts the oldest inactive cause first. A gap
// in usage data must not re-arm the last idle stretch.
func rememberReservationNotice(st *v1alpha1.GPUReservationStatus, key string) {
	if key == "" || slices.Contains(st.Notified, key) {
		return
	}
	const limit = 8
	if len(st.Notified) < limit {
		st.Notified = append(st.Notified, key)
		return
	}
	// Only the latest occurrence of a protected marker needs a slot.
	keep := map[string]int{"served": -1}
	if st.ExpiresAt != nil {
		keep["expiry_soon@"+st.ExpiresAt.UTC().Format(time.RFC3339)] = -1
	}
	if st.PodsStopAt != nil {
		keep["stop_time@"+st.PodsStopAt.UTC().Format(time.RFC3339)] = -1
	}
	latestIdle := -1
	for i, old := range st.Notified {
		if _, ok := keep[old]; ok || strings.HasPrefix(old, warnedIdle) {
			keep[old] = i
		}
		if strings.HasPrefix(old, "idle@") {
			latestIdle = i
		}
	}
	if strings.HasPrefix(key, "idle@") {
		latestIdle = -1
	}
	kept := make([]string, 0, limit)
	remove := len(st.Notified) - limit + 1
	for i, old := range st.Notified {
		last, protected := keep[old]
		if remove > 0 && i != latestIdle && (!protected || last != i) {
			remove--
			continue
		}
		kept = append(kept, old)
	}
	st.Notified = append(kept, key)
}

// unnamedPool is what a notice says of a pool without a display name or a
// single card model, or that could not be read: its class name never leaves
// the cluster.
const unnamedPool = "unnamed pool"

// enqueueReservationNotices runs only after a successful optimistic write.
// The queue is bounded. A drop or a crash after the write cannot replay a cause.
func (r *GPUReservationReconciler) enqueueReservationNotices(orig, ga *v1alpha1.GPUReservation) {
	if r.reservationNotices == nil || ga.UID == "" || len(ga.Status.Notified) == 0 {
		return
	}
	settings := r.teamPublisher.Settings()
	for i, key := range ga.Status.Notified {
		if slices.Contains(orig.Status.Notified, key) || slices.Contains(ga.Status.Notified[:i], key) {
			continue
		}
		kind, at := reservationNoticeCause(key, &ga.Status)
		if at.IsZero() || settings.notificationPolicyUID == "" || !slices.Contains(settings.NotificationEvents, kind) {
			continue
		}
		r.reservationNotices.Enqueue(notify.Event{
			Kind: kind, From: at.UTC(), Team: ga.Status.Team, PolicyUID: settings.notificationPolicyUID,
			Pool: cmp.Or(r.reservationNoticePool, unnamedPool), PoolRef: ga.Spec.Pool,
			Namespace: ga.Namespace, Name: ga.Name, Cause: string(ga.UID) + "\x00" + key,
		})
	}
}

// reservationNoticeStands tells whether the notice e is still true of ga, the
// reservation of its name as stored at now.
func reservationNoticeStands(ga *v1alpha1.GPUReservation, e notify.Event, now time.Time) bool {
	uid, key, _ := strings.Cut(e.Cause, "\x00")
	if string(ga.UID) != uid || !ga.DeletionTimestamp.IsZero() {
		return false
	}
	st := &ga.Status
	switch e.Kind {
	case "expiry_soon":
		return st.Phase == v1alpha1.PhaseReserved && st.ExpiresAt != nil && st.ExpiresAt.Time.Equal(e.From) && now.Before(e.From)
	case "stop_time":
		return st.Phase == v1alpha1.PhaseExpired && st.PodsStopAt != nil && st.PodsStopAt.Time.Equal(e.From)
	case "idle_warning":
		// The marker, not status.usage.idleSince, names the idle stretch: the
		// figures of one stretch can be read again a little differently.
		c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionIdle)
		if c == nil || c.Status == metav1.ConditionFalse {
			return false
		}
		for _, old := range slices.Backward(st.Notified) {
			if strings.HasPrefix(old, "idle@") {
				return old == key
			}
		}
		return false
	default: // request_served tells of the past
		return true
	}
}

func reservationNoticeCause(key string, st *v1alpha1.GPUReservationStatus) (string, time.Time) {
	if key == "served" {
		if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionReserved); c != nil && c.Status == metav1.ConditionTrue {
			return "request_served", c.LastTransitionTime.Time
		}
		return "", time.Time{}
	}
	kind, raw, _ := strings.Cut(key, "@")
	switch kind {
	case "idle":
		kind = "idle_warning"
	case "expiry_soon", "stop_time":
	default:
		return "", time.Time{}
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return "", time.Time{}
	}
	return kind, at
}
