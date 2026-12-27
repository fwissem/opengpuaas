// Package notify posts the maintenance warnings of the GPUPools to a webhook
// an administrator sets (decision 87): one minimal, signed JSON per change of
// a card's maintenance, from a bounded queue that the publisher never waits
// on. Delivery is at most once; the Pools page stays the source of truth.
package notify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
)

// The events: an entry new or moved, its date passing, its removal.
const (
	EventScheduled = "scheduled"
	EventStarted   = "started"
	EventCleared   = "cleared"
)

// The results of a delivery, the label result of the deliveries counter.
// ResultNotConfigured (no url mounted) is not counted.
const (
	ResultSent          = "sent"
	ResultFailed        = "failed"
	ResultDropped       = "dropped"
	ResultRefused       = "refused"
	ResultNotConfigured = "not-configured"
)

const (
	// queueSize bounds the events waiting for the worker; a full queue
	// drops the new one.
	queueSize = 256
	// maxBody is the largest body the CRDs' bounds allow, with room.
	maxBody = 16 << 10
)

// Event is one change of a card's maintenance. It carries team names and a
// count only: no namespace, reservation, user, price or usage.
type Event struct {
	Kind             string
	Pool, Card, Node string
	From             time.Time
	Reservations     int32
	Teams            []string
}

// ID is the delivery id: the same for the same change (pool, card, date,
// event), so that a receiver drops a repeat (retries and a stale cache
// re-sending the change).
func (e Event) ID() string {
	sum := sha256.Sum256([]byte(e.Pool + "/" + e.Card + "/" + e.From.UTC().Format(time.RFC3339) + "/" + e.Kind))
	return hex.EncodeToString(sum[:])
}

// payload is the body, version v1.
type payload struct {
	Version      string   `json:"version"`
	ID           string   `json:"id"`
	Event        string   `json:"event"`
	Pool         string   `json:"pool"`
	Card         string   `json:"card"`
	Node         string   `json:"node"`
	From         string   `json:"from"`
	Reservations int32    `json:"reservations"`
	Teams        []string `json:"teams"`
	Text         string   `json:"text"`
}

// body is the JSON posted for e; the id is inside it, so it is signed.
func (e Event) body() ([]byte, error) {
	teams := e.Teams
	if teams == nil {
		teams = []string{}
	}
	return json.Marshal(payload{
		Version: "v1", ID: e.ID(), Event: e.Kind, Pool: e.Pool, Card: e.Card, Node: e.Node,
		From: e.From.UTC().Format(time.RFC3339), Reservations: e.Reservations, Teams: teams, Text: e.text(),
	})
}

// text is one plain sentence a chat webhook shows as is.
func (e Event) text() string {
	card := "Card " + e.Card + " of pool " + e.Pool
	if e.Node != "" {
		card += " (node " + e.Node + ")"
	}
	from := e.From.UTC().Format(time.RFC3339)
	// A reservation whose team is not recorded is counted, not named.
	teams := ""
	switch len(e.Teams) {
	case 0:
	case 1:
		teams = " of team " + e.Teams[0]
	default:
		teams = " of teams " + strings.Join(e.Teams, ", ")
	}
	held, onIt := "no reservation runs on it", ""
	switch {
	case e.Reservations == 1:
		held, onIt = "1 reservation"+teams+" still runs", " on it"
	case e.Reservations > 1:
		held, onIt = fmt.Sprintf("%d reservations%s still run", e.Reservations, teams), " on it"
	}
	switch e.Kind {
	case EventStarted:
		return card + " has been in maintenance since " + from + "; " + held + onIt + "."
	case EventCleared:
		return card + " is no longer in maintenance from " + from + ": the entry was removed."
	}
	return card + " goes into maintenance on " + from + "; " + held + " then."
}

// The metrics, registered by the controller (Collectors).
var (
	deliveries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: MetricDeliveries,
		Help: "Maintenance webhook deliveries by event and result: sent, failed (after the retries), dropped (queue full) or refused (configuration or a local target).",
	}, []string{"event", "result"})
	configured = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: MetricConfigured,
		Help: "1 when the maintenance webhook Secret holds a valid configuration, else 0.",
	})
	queueLength = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: MetricQueueLength,
		Help: "Maintenance webhook events waiting to be sent.",
	})
)

// The metric names.
const (
	MetricDeliveries  = "opengpuaas_maintenance_webhook_deliveries_total"
	MetricConfigured  = "opengpuaas_maintenance_webhook_configured"
	MetricQueueLength = "opengpuaas_maintenance_webhook_queue_length"
)

// Collectors are the metrics, every series started at zero.
func Collectors() []prometheus.Collector {
	for _, e := range []string{EventScheduled, EventStarted, EventCleared} {
		for _, r := range []string{ResultSent, ResultFailed, ResultDropped, ResultRefused} {
			deliveries.WithLabelValues(e, r)
		}
	}
	return []prometheus.Collector{deliveries, configured, queueLength}
}

// FailFunc reports a delivery that failed or was refused (the controller
// records a Warning event on the GPUPool). reason never names the address
// (no scheme, host or port), nor a key.
type FailFunc func(ctx context.Context, e Event, reason string)

// Notifier sends the events of its queue from one goroutine (Start), a
// leader-only manager.Runnable.
type Notifier struct {
	dir    string
	log    logr.Logger
	failed FailFunc
	queue  chan Event
	// waits are the pauses before the second, third and fourth tries.
	waits []time.Duration
	// state is the last configuration state logged, so each change is
	// logged once. Only the worker uses it.
	state string
	sender
}

// New returns the notifier of the Secret mounted at dir.
func New(dir string, log logr.Logger, failed FailFunc) *Notifier {
	return &Notifier{
		dir:    dir,
		log:    log,
		failed: failed,
		queue:  make(chan Event, queueSize),
		waits:  []time.Duration{10 * time.Second, 30 * time.Second, 90 * time.Second},
		sender: newSender(),
	}
}

// NeedLeaderElection makes the notifier run on the leader only, with the
// sizes publisher that enqueues.
func (n *Notifier) NeedLeaderElection() bool { return true }

// Enqueue adds e to the queue and never waits: a full queue drops it.
func (n *Notifier) Enqueue(e Event) {
	select {
	case n.queue <- e:
	default:
		deliveries.WithLabelValues(e.Kind, ResultDropped).Inc()
	}
	queueLength.Set(float64(len(n.queue)))
}

// Start sends the queued events until ctx ends, and re-reads the Secret
// every minute for the configured gauge.
func (n *Notifier) Start(ctx context.Context) error {
	n.refresh(ctx)
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			n.refresh(ctx)
		case e := <-n.queue:
			queueLength.Set(float64(len(n.queue)))
			n.deliver(ctx, e)
		}
	}
}

// refresh reads the Secret for the configured gauge and the log line.
func (n *Notifier) refresh(context.Context) {
	_, _ = n.load()
}

// load reads the configuration, sets the gauge and logs a change of state.
// errNotConfigured: no url is mounted.
func (n *Notifier) load() (*config, error) {
	c, err := readConfig(n.dir)
	state, msg := "configured", "maintenance webhook configured"
	var kv []any
	switch {
	case c != nil:
		configured.Set(1)
		kv = []any{"target", c.target()}
	case errors.Is(err, errNotConfigured):
		configured.Set(0)
		state, msg = "off", "maintenance webhook not configured: no url in the mounted Secret, nothing is sent"
		kv = []any{"dir", n.dir}
	default:
		configured.Set(0)
		state, msg = "invalid: "+err.Error(), "maintenance webhook configuration refused, nothing is sent"
		kv = []any{"reason", err.Error()}
	}
	if state != n.state {
		n.state = state
		n.log.Info(msg, kv...)
	}
	return c, err
}

// deliver sends e: up to 4 tries for a retryable failure, waits apart; it
// returns the result, counted (but not-configured) and, when failed or
// refused, reported once.
func (n *Notifier) deliver(ctx context.Context, e Event) string {
	body, err := e.body()
	if err != nil {
		return n.done(ctx, e, ResultRefused, fmt.Sprintf("cannot encode the warning: %v", err))
	}
	for try := 0; ; try++ {
		c, err := n.load()
		switch {
		case errors.Is(err, errNotConfigured):
			return ResultNotConfigured
		case err != nil:
			return n.done(ctx, e, ResultRefused, "the configuration is refused: "+err.Error())
		}
		out, reason, postErr := n.post(ctx, c, e.ID(), body)
		// The log names the scheme and host, the Warning event does not.
		where := []any{"target", c.target()}
		if postErr != nil {
			where = append(where, "error", postErr.Error())
		}
		switch {
		case out == outcomeSent:
			n.log.Info("maintenance warning sent", "event", e.Kind, "pool", e.Pool, "card", e.Card, "target", c.target())
			return n.done(ctx, e, ResultSent, "")
		case out == outcomeRefused:
			return n.done(ctx, e, ResultRefused, reason, where...)
		case out == outcomeFailed || try == len(n.waits):
			return n.done(ctx, e, ResultFailed, fmt.Sprintf("%s (try %d)", reason, try+1), where...)
		}
		n.log.Info("maintenance warning not taken, trying again", append([]any{"event", e.Kind, "pool", e.Pool, "card", e.Card,
			"reason", reason, "in", n.waits[try].String()}, where...)...)
		t := time.NewTimer(n.waits[try])
		select {
		case <-ctx.Done():
			t.Stop()
			return ResultFailed
		case <-t.C:
		}
	}
}

// done counts the result and reports a failure or refusal, unless ctx ended
// (the process stops; nothing is reported). where are key-value pairs for
// the log line only (the target, the network error).
func (n *Notifier) done(ctx context.Context, e Event, result, reason string, where ...any) string {
	if ctx.Err() != nil {
		return result
	}
	deliveries.WithLabelValues(e.Kind, result).Inc()
	if result == ResultFailed || result == ResultRefused {
		n.log.Info("maintenance warning not sent", append([]any{"event", e.Kind, "pool", e.Pool, "card", e.Card,
			"result", result, "reason", reason}, where...)...)
		if n.failed != nil {
			n.failed(ctx, e, fmt.Sprintf("the %s warning of card %s was %s: %s", e.Kind, e.Card, result, reason))
		}
	}
	return result
}
