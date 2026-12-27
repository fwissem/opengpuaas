package controller

import (
	"cmp"
	"context"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/notify"
)

// EventMaintenanceWebhookFailed is the Warning event on a GPUPool whose
// maintenance warning the webhook did not take (decision 87). It never
// names the url.
const EventMaintenanceWebhookFailed = "MaintenanceWebhookFailed"

// maintenanceNotices turns the status writes of the GPUPools into the
// maintenance webhook's events (decision 87). known holds, by pool and card,
// the entries the events already told of: those of the pool's last status
// written, and those still in spec whose card left the inventory (the node
// drained for the work, a driver republishing), which status.maintenance
// drops and whose leaving and coming back send nothing. A write is compared
// with known, not with the GPUPool as read for it: the cache may not show
// the publisher's previous write yet, and each pass then sent the same
// warning again (M2). A pool not in known (the first write of this leader)
// starts from its stored status.maintenance, which is written before its
// events are enqueued: a new leader does not send again what the stored
// status shows. It lives in the leader's memory: a card out of the
// inventory at a restart is scheduled again when it comes back, with the
// same delivery id. Only the publish loop uses it, from one goroutine.
type maintenanceNotices struct {
	known map[string]map[string]v1alpha1.CardMaintenanceStatus
}

// events are the changes of pool's status.maintenance from what known holds
// (before, its stored status, the first time) to after, written with
// spec.maintenance spec: an entry new or with another date is scheduled
// (started when its date has passed), an entry whose date passes is
// started, an entry removed from spec is cleared. Counts and teams changing
// send nothing; an entry gone from status but still in spec (its card out of
// the inventory) stays in known.
func (m *maintenanceNotices) events(pool string, spec []v1alpha1.CardMaintenance, before, after []v1alpha1.CardMaintenanceStatus) []notify.Event {
	prev, seen := m.known[pool]
	if !seen {
		prev = make(map[string]v1alpha1.CardMaintenanceStatus, len(before))
		for _, st := range before {
			prev[st.Card] = st
		}
	}
	next := make(map[string]v1alpha1.CardMaintenanceStatus, len(after))
	var out []notify.Event
	for _, st := range after {
		p, ok := prev[st.Card]
		delete(prev, st.Card)
		next[st.Card] = st
		switch {
		case !ok || !p.From.Equal(&st.From):
			kind := notify.EventScheduled
			if st.Started {
				kind = notify.EventStarted
			}
			out = append(out, maintenanceEvent(pool, kind, st))
		case !p.Started && st.Started:
			out = append(out, maintenanceEvent(pool, notify.EventStarted, st))
		}
	}
	gone := slices.SortedFunc(maps.Values(prev), func(a, b v1alpha1.CardMaintenanceStatus) int { return cmp.Compare(a.Card, b.Card) })
	for _, p := range gone {
		inSpec := slices.ContainsFunc(spec, func(e v1alpha1.CardMaintenance) bool { return e.Card == p.Card && e.From.Equal(&p.From) })
		if inSpec {
			next[p.Card] = p
			continue
		}
		out = append(out, maintenanceEvent(pool, notify.EventCleared, p))
	}
	if m.known == nil {
		m.known = map[string]map[string]v1alpha1.CardMaintenanceStatus{}
	}
	m.known[pool] = next
	return out
}

func maintenanceEvent(pool, kind string, st v1alpha1.CardMaintenanceStatus) notify.Event {
	return notify.Event{
		Kind: kind, Pool: pool, Card: st.Card, Node: st.Node, From: st.From.Time,
		Reservations: st.Reservations, Teams: slices.Clone(st.Teams),
	}
}

// notifyMaintenance enqueues the webhook events of a status written for
// obj, the GPUPool as read before the write (its stored status counts for
// this leader's first write only, see maintenanceNotices). Without a webhook
// it does nothing.
func (p *SizesPublisher) notifyMaintenance(obj *v1alpha1.GPUPool, written []v1alpha1.CardMaintenanceStatus) {
	if p.notify == nil {
		return
	}
	for _, e := range p.notices.events(obj.Name, obj.Spec.Maintenance, obj.Status.Maintenance, written) {
		p.notify(e)
	}
}

// EventReservationWebhookFailed identifies a failed reservation notice.
const EventReservationWebhookFailed = "ReservationWebhookFailed"

// webhookFailed receives only the local pool reference in e.Pool for
// reservation failures. Display labels are never lookup keys.
func webhookFailed(reader client.Reader, recorder record.EventRecorder) notify.FailFunc {
	return func(ctx context.Context, e notify.Event, reason string) {
		var warning string
		switch e.Kind {
		case notify.EventScheduled, notify.EventStarted, notify.EventCleared:
			warning = EventMaintenanceWebhookFailed
		case "expiry_soon", "stop_time", "request_served", "idle_warning":
			warning = EventReservationWebhookFailed
		default:
			return
		}
		var gp v1alpha1.GPUPool
		if err := reader.Get(ctx, client.ObjectKey{Name: e.Pool}, &gp); err != nil {
			return // deleted meanwhile: the log line and the counter remain
		}
		recorder.Event(&gp, corev1.EventTypeWarning, warning, reason)
	}
}
