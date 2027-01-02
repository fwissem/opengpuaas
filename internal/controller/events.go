package controller

import (
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
)

// eventBuffer holds the events of one reconcile until its status has been
// written. Events are gated on the condition the assignment had before, so
// emitting one before the write would repeat it whenever the write fails or a
// second reconcile starts from a stale cache.
type eventBuffer struct {
	target record.EventRecorder
	events []bufferedEvent
	// counts are the metric updates of the reconcile, applied with the
	// events: a reconcile whose status write fails does not count twice.
	counts []func()
	// committed is set once the status of the reconcile is written, or
	// needed no write. dropped is set when the write failed; unanswered with
	// it when the status may be written all the same.
	committed, dropped, unanswered bool
}

type bufferedEvent struct {
	object      runtime.Object
	annotations map[string]string
	eventType   string
	reason      string
	format      string
	args        []interface{}
	// always: the event records an action already taken (a pod deleted),
	// so it is emitted even when the status write fails.
	always bool
}

func (b *eventBuffer) Event(object runtime.Object, eventType, reason, message string) {
	b.events = append(b.events, bufferedEvent{object: object, eventType: eventType, reason: reason, format: "%s", args: []interface{}{message}})
}

func (b *eventBuffer) Eventf(object runtime.Object, eventType, reason, messageFmt string, args ...interface{}) {
	b.events = append(b.events, bufferedEvent{object: object, eventType: eventType, reason: reason, format: messageFmt, args: args})
}

func (b *eventBuffer) AnnotatedEventf(object runtime.Object, annotations map[string]string, eventType, reason, messageFmt string, args ...interface{}) {
	b.events = append(b.events, bufferedEvent{object: object, annotations: annotations, eventType: eventType, reason: reason, format: messageFmt, args: args})
}

// actionf buffers an event that records an action the reconcile has
// already taken: flush emits it whatever happens to the status write, since
// the retry will not take the action, nor record it, again.
func (b *eventBuffer) actionf(object runtime.Object, eventType, reason, messageFmt string, args ...interface{}) {
	b.events = append(b.events, bufferedEvent{object: object, eventType: eventType, reason: reason, format: messageFmt, args: args, always: true})
}

// flush emits the buffered events, unless the status write failed, or the
// reconcile failed before its status was written; the retry recomputes them.
// Events of actions already taken (actionf) are emitted in every case.
//
// The event recorder names an event after its object and the time it is
// recorded, in nanoseconds. Where the clock is coarser than that (Windows),
// two events of one object recorded in the same tick get the same name and
// the API server refuses the second, so the events are spaced by a tick.
func (b *eventBuffer) flush(err error) {
	defer func() { b.events, b.counts = nil, nil }()
	failed := b.dropped || (err != nil && !b.committed)
	var last int64
	for _, e := range b.events {
		if failed && !e.always {
			continue
		}
		for now := time.Now().UnixNano(); now == last; now = time.Now().UnixNano() {
			time.Sleep(time.Microsecond)
		}
		b.target.AnnotatedEventf(e.object, e.annotations, e.eventType, e.reason, e.format, e.args...)
		// The recorder read the clock during the call: wait for a later tick.
		last = time.Now().UnixNano()
	}
	if failed {
		return
	}
	for _, f := range b.counts {
		f()
	}
}

// count queues a metric update, applied by flush with the events.
func (b *eventBuffer) count(f func()) {
	b.counts = append(b.counts, f)
}
