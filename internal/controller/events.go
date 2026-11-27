package controller

import (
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
	// committed is set once the status of the reconcile is written, or
	// needed no write. dropped is set when the write failed.
	committed, dropped bool
}

type bufferedEvent struct {
	object      runtime.Object
	annotations map[string]string
	eventType   string
	reason      string
	format      string
	args        []interface{}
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

// flush emits the buffered events, unless the status write failed, or the
// reconcile failed before its status was written; the retry recomputes them.
func (b *eventBuffer) flush(err error) {
	defer func() { b.events = nil }()
	if b.dropped || (err != nil && !b.committed) {
		return
	}
	for _, e := range b.events {
		b.target.AnnotatedEventf(e.object, e.annotations, e.eventType, e.reason, e.format, e.args...)
	}
}
