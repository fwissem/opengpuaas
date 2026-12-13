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
// maintenance webhook's events (decision 87). away holds, by pool and card,
// the entries still in spec whose card left the inventory (the node drained
// for the work, a driver republishing): status.maintenance drops them, and
// their leaving and coming back must send nothing. It lives in the leader's
// memory only: after a restart a card that comes back is scheduled again,
// with the same delivery id. Only the publish loop uses it.
type maintenanceNotices struct {
	away map[string]v1alpha1.CardMaintenanceStatus
}

// events are the changes of pool's status.maintenance from before to after,
// written with spec.maintenance spec: an entry new or with another date is
// scheduled (started when its date has passed), an entry whose date passes
// is started, an entry removed from spec is cleared. Counts and teams
// changing send nothing; an entry gone from status but still in spec (its
// card out of the inventory) waits in away.
func (m *maintenanceNotices) events(pool string, spec []v1alpha1.CardMaintenance, before, after []v1alpha1.CardMaintenanceStatus) []notify.Event {
	key := func(card string) string { return pool + "/" + card }
	prev := map[string]v1alpha1.CardMaintenanceStatus{}
	for _, st := range before {
		prev[st.Card] = st
	}
	for k, st := range m.away {
		// k == key(st.Card): the entry is of this pool.
		if _, ok := prev[st.Card]; !ok && k == key(st.Card) {
			prev[st.Card] = st
		}
	}
	var out []notify.Event
	for _, st := range after {
		p, ok := prev[st.Card]
		delete(prev, st.Card)
		delete(m.away, key(st.Card))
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
			if m.away == nil {
				m.away = map[string]v1alpha1.CardMaintenanceStatus{}
			}
			m.away[key(p.Card)] = p
			continue
		}
		delete(m.away, key(p.Card))
		out = append(out, maintenanceEvent(pool, notify.EventCleared, p))
	}
	return out
}

func maintenanceEvent(pool, kind string, st v1alpha1.CardMaintenanceStatus) notify.Event {
	return notify.Event{
		Kind: kind, Pool: pool, Card: st.Card, Node: st.Node, From: st.From.Time,
		Reservations: st.Reservations, Teams: slices.Clone(st.Teams),
	}
}

// notifyMaintenance enqueues the webhook events of a status written for
// obj, the GPUPool as read before the write. Without a webhook it does
// nothing.
func (p *SizesPublisher) notifyMaintenance(obj *v1alpha1.GPUPool, written []v1alpha1.CardMaintenanceStatus) {
	if p.notify == nil {
		return
	}
	for _, e := range p.notices.events(obj.Name, obj.Spec.Maintenance, obj.Status.Maintenance, written) {
		p.notify(e)
	}
}

// maintenanceWebhookFailed records the Warning event of a warning the
// webhook did not take on its GPUPool, read from the cache.
func maintenanceWebhookFailed(reader client.Reader, recorder record.EventRecorder) notify.FailFunc {
	return func(ctx context.Context, e notify.Event, reason string) {
		var gp v1alpha1.GPUPool
		if err := reader.Get(ctx, client.ObjectKey{Name: e.Pool}, &gp); err != nil {
			return // deleted meanwhile: the log line and the counter remain
		}
		recorder.Event(&gp, corev1.EventTypeWarning, EventMaintenanceWebhookFailed, reason)
	}
}
