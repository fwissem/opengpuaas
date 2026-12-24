// Package notify posts maintenance warnings and signed reservation notices
// to the administrator's webhook. Publishers never wait on the bounded queue.
package notify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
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
// Dropped: no place in the queue, or the settings or the reservation could
// not be read. Withdrawn: no longer true, replaced by a newer notice, or its
// event switched off. ResultNotConfigured (no url mounted) is not counted.
const (
	ResultSent          = "sent"
	ResultFailed        = "failed"
	ResultDropped       = "dropped"
	ResultRefused       = "refused"
	ResultWithdrawn     = "withdrawn"
	ResultNotConfigured = "not-configured"
)

const (
	// queueSize bounds the events waiting for the worker; a full queue
	// drops the new one (of a reservation notice: see noticeQueue).
	queueSize = 256
	// Reservation notices cannot use the quarter reserved for maintenance.
	maintenanceReserve = queueSize / 4
	// Serve a waiting reservation after at most this many maintenance events.
	maintenanceBurst = 4
	// maxBody is the largest body the CRDs' bounds allow, with room.
	maxBody = 16 << 10
)

// Event describes maintenance or a reservation notice. For a reservation,
// Pool is the display name and From is the instant of the cause.
// Never marshal Event directly. Each wire format has its own allowlist.
type Event struct {
	Kind             string
	Pool, Card, Node string
	From             time.Time
	Reservations     int32
	Teams            []string

	// Reservation notices only. Cause is a private stable reservation UID
	// plus its persisted notice marker. Never log or send it.
	Team  string
	Cause string `json:"-"`
	// Namespace and Name are the reservation's, for the check before sending.
	// Never log or send them.
	Namespace string `json:"-"`
	Name      string `json:"-"`
	// PoolRef is the GPUPool object name for local failure attribution only.
	PoolRef string `json:"-"`
	// PolicyUID pins this queued notice to its original installation.
	PolicyUID string `json:"-"`
}

// ID is stable across retries. Keep the 0.2 maintenance hash unchanged.
func (e Event) ID() string {
	if !e.maintenance() {
		sum := sha256.Sum256([]byte("reservation\x00" + e.Kind + "\x00" + e.Cause))
		return hex.EncodeToString(sum[:])
	}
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

func (e Event) maintenance() bool {
	return e.Team == "" && e.Cause == "" && e.PoolRef == "" && (e.Kind == EventScheduled || e.Kind == EventStarted || e.Kind == EventCleared)
}

// body includes the delivery ID in the signed bytes.
func (e Event) body() ([]byte, error) {
	if !e.maintenance() {
		return e.reservationBody()
	}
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

// Only these event names may reach the sender or become metric labels.
func (e Event) supported() bool {
	switch e.Kind {
	case kindExpirySoon, "stop_time", "request_served", "idle_warning":
		return true
	default:
		return e.maintenance()
	}
}

// The metrics, registered by the controller (Collectors).
var (
	deliveries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: MetricDeliveries,
		Help: "Webhook deliveries of maintenance warnings, reservation notices and tests by event and result: sent, failed (after the retries), dropped (queue full, or the state to check could not be read), refused (configuration, a name or a local target) or withdrawn (a reservation notice no longer true, replaced or switched off).",
	}, []string{"event", "result"})
	configured = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: MetricConfigured,
		Help: "1 when the maintenance webhook Secret holds a valid configuration, else 0.",
	})
	queueLength = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: MetricQueueLength,
		Help: "Webhook events, maintenance warnings and reservation notices, waiting to be sent.",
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
	for _, e := range []string{kindExpirySoon, "stop_time", "request_served", "idle_warning"} {
		for _, r := range []string{ResultSent, ResultFailed, ResultDropped, ResultRefused, ResultWithdrawn} {
			deliveries.WithLabelValues(e, r)
		}
	}
	for _, r := range []string{ResultSent, ResultFailed, ResultRefused} {
		deliveries.WithLabelValues("test", r)
	}
	return []prometheus.Collector{deliveries, configured, queueLength}
}

func count(e Event, result string) { deliveries.WithLabelValues(e.Kind, result).Inc() }

// NoticeVerdict is what the live state makes of a waiting reservation notice.
type NoticeVerdict int

// The zero value sends nothing: a state that cannot be read never permits.
const (
	NoticeUnreadable NoticeVerdict = iota
	NoticeStands
	NoticeWithdrawn
)

// FailFunc reports a delivery that failed or was refused (the controller
// records a Warning event on the GPUPool). reason never names the address
// (no scheme, host or port), nor a key. For reservation notices the callback
// receives only Kind and the local GPUPool object name in Pool.
type FailFunc func(ctx context.Context, e Event, reason string)

// Notifier sends the events of its queue from one goroutine (Start), a
// leader-only manager.Runnable.
type Notifier struct {
	dir              string
	log              logr.Logger
	failed           FailFunc
	maintenanceQueue chan Event
	queueMu          sync.Mutex // guards notices and the combined bound
	notices          noticeQueue
	arrived          chan struct{} // wakes the worker for a reservation notice
	// waits are the pauses before the second, third and fourth tries.
	waits []time.Duration
	// state is the last configuration state logged, so each change is
	// logged once. Only the worker uses it.
	state string

	reservationCheck func(context.Context, Event) NoticeVerdict

	// Optional worker-only test hooks. Without both, keep the 0.2 refresh.
	testHooks TestHooks
	lastProbe *probeIdentity
	sender
}

// New returns the notifier of the Secret mounted at dir.
func New(dir string, log logr.Logger, failed FailFunc) *Notifier {
	return &Notifier{
		dir:              dir,
		log:              log,
		failed:           failed,
		arrived:          make(chan struct{}, 1),
		maintenanceQueue: make(chan Event, queueSize),
		waits:            []time.Duration{10 * time.Second, 30 * time.Second, 90 * time.Second},
		sender:           newSender(),
	}
}

// SetReservationCheck installs, before the worker starts, the check made
// before every try of a reservation notice: its event is still switched on
// and it is still true. Without a check nothing is sent.
func (n *Notifier) SetReservationCheck(check func(ctx context.Context, e Event) NoticeVerdict) {
	n.reservationCheck = check
}

// NeedLeaderElection makes the notifier run on the leader only, with the
// sizes publisher that enqueues.
func (n *Notifier) NeedLeaderElection() bool { return true }

// Enqueue adds e to the bounded queues without waiting for the worker.
// A reservation burst cannot use the capacity reserved for maintenance.
func (n *Notifier) Enqueue(e Event) {
	if !e.supported() {
		return
	}
	n.queueMu.Lock()
	defer n.queueMu.Unlock()
	defer n.updateQueueLength()
	full := n.notices.size+len(n.maintenanceQueue) >= queueSize
	switch {
	case !e.maintenance():
		n.notices.add(e, full)
		select {
		case n.arrived <- struct{}{}:
		default: // the worker is told already
		}
	case full:
		count(e, ResultDropped)
	default:
		n.maintenanceQueue <- e // below queueSize, its capacity: never blocks
	}
}

// updateQueueLength is called with queueMu held. The gauge covers both queues.
func (n *Notifier) updateQueueLength() {
	queueLength.Set(float64(n.notices.size + len(n.maintenanceQueue)))
}

// nextQueued gives maintenance priority, but after a bounded burst lets one
// waiting reservation through. When only one queue has work it can proceed.
func (n *Notifier) nextQueued(consecutive int) (Event, bool) {
	n.queueMu.Lock()
	defer n.queueMu.Unlock()
	defer n.updateQueueLength()
	if consecutive >= maintenanceBurst {
		if e, ok := n.notices.next(time.Now()); ok {
			return e, true
		}
	}
	select {
	case e := <-n.maintenanceQueue:
		return e, true
	default:
		return n.notices.next(time.Now())
	}
}

// Start sends the queued events until ctx ends, and re-reads the Secret
// every minute for the configured gauge. There is still just one worker;
// an in-flight delivery runs through its existing bounded retry sequence.
func (n *Notifier) Start(ctx context.Context) error {
	n.refresh(ctx)
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	consecutive := 0
	for {
		// Check shutdown and configuration refresh even when the queues are busy.
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			n.refresh(ctx)
		default:
		}
		if ctx.Err() != nil {
			return nil
		}
		e, ok := n.nextQueued(consecutive)
		if !ok {
			select {
			case <-ctx.Done():
				return nil
			case <-tick.C:
				n.refresh(ctx)
				continue
			case <-n.arrived:
				continue
			case e = <-n.maintenanceQueue:
				n.queueMu.Lock()
				n.updateQueueLength()
				n.queueMu.Unlock()
			}
		}
		n.deliver(ctx, e)
		if e.maintenance() {
			consecutive = min(consecutive+1, maintenanceBurst)
		} else {
			consecutive = 0
		}
	}
}

// refresh reads the Secret for the configured gauge and the log line.
func (n *Notifier) refresh(ctx context.Context) {
	if n.testHooks.Events == nil || n.testHooks.Begin == nil {
		_, _ = n.load(true)
		return
	}
	// Keep the maintenance diagnostic even when reservation events are all off
	// or the policy cannot be read. The probe still owns its stable-snapshot
	// gauge and delivery/marker decisions: this read only diagnoses the config.
	c, err := readConfig(n.dir)
	n.logConfiguration(c, err, false)
	n.refreshProbe(ctx)
}

// load reads the configuration, sets the gauge and logs a change of state.
// errNotConfigured: no url is mounted.
func (n *Notifier) load(maintenance bool) (*config, error) {
	c, err := readConfig(n.dir)
	if c != nil {
		configured.Set(1)
	} else {
		configured.Set(0)
	}
	n.logConfiguration(c, err, maintenance)
	return c, err
}

// logConfiguration diagnoses only changes and never logs Secret contents. A
// probe diagnostic names no address; the legacy maintenance diagnostic may
// name only the scheme and host, not the URL's path or query.
func (n *Notifier) logConfiguration(c *config, err error, maintenance bool) {
	state, msg := "configured", "maintenance webhook configured"
	var kv []any
	switch {
	case c != nil:
		if maintenance {
			kv = []any{"target", c.target()}
		}
	case errors.Is(err, errNotConfigured):
		state, msg = "off", "maintenance webhook not configured: no url in the mounted Secret, nothing is sent"
	case err != nil:
		// File errors can include the mount path; parsing errors contain only
		// fixed text about the field that was refused, never its value.
		reason := err.Error()
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			reason = "cannot read the mounted Secret"
		}
		state, msg = "invalid: "+reason, "maintenance webhook configuration refused, nothing is sent"
		kv = []any{"reason", reason}
	}
	if state != n.state {
		n.state = state
		n.log.Info(msg, kv...)
	}
}

// deliver sends e: up to 4 tries for a retryable failure, waits apart; it
// returns the delivery result, counted (but not-configured) and, when failed or
// refused, reported once.
func (n *Notifier) deliver(ctx context.Context, e Event) string {
	if !e.supported() {
		return ResultRefused
	}
	body, err := e.body()
	if err != nil {
		return n.done(ctx, e, ResultRefused, fmt.Sprintf("cannot write the message: %v", err))
	}
	for try := 0; ; try++ {
		c, err := n.load(e.maintenance())
		switch {
		case errors.Is(err, errNotConfigured):
			return ResultNotConfigured
		case err != nil:
			if !e.maintenance() {
				return n.done(ctx, e, ResultRefused, "invalid webhook configuration")
			}
			return n.done(ctx, e, ResultRefused, "the configuration is refused: "+err.Error())
		// The key may disappear between attempts. Never fall back to unsigned delivery.
		case !e.maintenance() && len(c.hmacKey) < minHMACKey:
			return n.done(ctx, e, ResultRefused, "reservation notifications require a signing key")
		}
		// An opt-out, a renewal and a release apply to queued notices and retries.
		if !e.maintenance() {
			verdict := NoticeUnreadable
			if n.reservationCheck != nil {
				verdict = n.reservationCheck(ctx, e)
			}
			switch {
			case ctx.Err() != nil:
				return ResultFailed
			case verdict == NoticeWithdrawn:
				return n.done(ctx, e, ResultWithdrawn, "no longer true or switched off")
			case verdict != NoticeStands:
				return n.done(ctx, e, ResultDropped, "the settings or the reservation could not be read")
			}
			if try == 0 {
				n.queueMu.Lock()
				n.notices.posting(e, time.Now())
				n.queueMu.Unlock()
			}
		}
		out, reason, postErr := n.post(ctx, c, e.ID(), body)
		// The log names the scheme and host, the Warning event does not.
		where := []any{"target", c.target()}
		if !e.maintenance() {
			// A transport error may contain request data. Only fixed categories
			// and numeric HTTP statuses from post are safe for diagnostics.
			where = nil
			if postErr != nil && out != outcomeRefused {
				reason = "webhook connection failed"
			}
		} else if postErr != nil {
			where = append(where, "error", postErr.Error())
		}
		switch {
		case out == outcomeSent:
			if e.maintenance() {
				n.log.Info("maintenance warning sent", "event", e.Kind, "pool", e.Pool, "card", e.Card, "target", c.target())
			}
			return n.done(ctx, e, ResultSent, "")
		case out == outcomeRefused:
			return n.done(ctx, e, ResultRefused, reason, where...)
		case out == outcomeFailed || try == len(n.waits):
			return n.done(ctx, e, ResultFailed, fmt.Sprintf("%s (try %d)", reason, try+1), where...)
		}
		if e.maintenance() {
			n.log.Info("maintenance warning not taken, trying again", append([]any{"event", e.Kind, "pool", e.Pool, "card", e.Card,
				"reason", reason, "in", n.waits[try].String()}, where...)...)
		} else {
			n.log.Info("retrying reservation notice", "event", e.Kind, "reason", reason, "in", n.waits[try].String())
		}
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
	count(e, result)
	if !e.maintenance() {
		n.log.Info("reservation notice delivery", "event", e.Kind, "result", result, "reason", reason)
		if n.failed != nil && (result == ResultFailed || result == ResultRefused) {
			n.failed(ctx, Event{Kind: e.Kind, Pool: e.PoolRef}, fmt.Sprintf("the %s notice was %s: %s", e.Kind, result, reason))
		}
		return result
	}
	if result == ResultFailed || result == ResultRefused {
		n.log.Info("maintenance warning not sent", append([]any{"event", e.Kind, "pool", e.Pool, "card", e.Card,
			"result", result, "reason", reason}, where...)...)
		if n.failed != nil {
			n.failed(ctx, e, fmt.Sprintf("the %s warning of card %s was %s: %s", e.Kind, e.Card, result, reason))
		}
	}
	return result
}
