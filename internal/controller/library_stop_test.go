package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
)

// The controller's queue in controller-runtime 0.24 can lock itself when the
// manager stops: it hands a request to a worker that has just left, waits for
// ever, and keeps the lock the other workers need to say they are done. By
// then every decision has ended; the manager only waits out its grace period
// (30 s) and reports an error. The more requests are due, the likelier it is,
// so the crowds of quota_crowd_test.go meet it most. Corrected in 0.25:
// remove this file and its use in startManager with that update.

// forgiveStuckQueue runs stop, and takes a stop that ran out of its grace
// period for a good one when one more queue is stuck than before it: in a
// cluster too the next controller goes on from there. Every other error stays,
// also that of a stop that hangs for another reason.
func forgiveStuckQueue(stop func() error) error {
	before, err := stuckQueues()
	if err != nil {
		return errors.Join(err, stop())
	}
	stopErr := stop()
	if !errors.Is(stopErr, context.DeadlineExceeded) {
		return stopErr
	}
	after, err := stuckQueues()
	if err != nil {
		return errors.Join(stopErr, err)
	}
	if after <= before {
		return stopErr
	}
	testLogger().Info("the library's queue got stuck in the stop, as controller-runtime 0.24 can; going on", "error", stopErr.Error())
	return nil
}

// stuckQueues counts the queues of this process that wait to hand over a
// request. One that works does so for an instant only.
func stuckQueues() (int, error) {
	var stacks bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
		return 0, fmt.Errorf("read the goroutines: %w", err)
	}
	n := 0
	for g := range strings.SplitSeq(stacks.String(), "\n\n") {
		state, _, _ := strings.Cut(g, "\n")
		if strings.Contains(state, "[chan send") && strings.Contains(g, "priorityqueue.(*priorityqueue[...]).handleReadyItems") {
			n++
		}
	}
	return n, nil
}

// handOver is a queue's metrics; the queue reports a request it is about to
// hand over with Dec, which waits here until the test lets it go on.
type handOver struct{ reached, goOn chan struct{} }

func (h handOver) Dec()          { close(h.reached); <-h.goOn }
func (handOver) Inc()            {}
func (handOver) Set(float64)     {}
func (handOver) Observe(float64) {}

func (h handOver) NewDepthMetric(string) workqueue.GaugeMetric                         { return h }
func (h handOver) NewAddsMetric(string) workqueue.CounterMetric                        { return h }
func (h handOver) NewLatencyMetric(string) workqueue.HistogramMetric                   { return h }
func (h handOver) NewWorkDurationMetric(string) workqueue.HistogramMetric              { return h }
func (h handOver) NewUnfinishedWorkSecondsMetric(string) workqueue.SettableGaugeMetric { return h }
func (h handOver) NewRetriesMetric(string) workqueue.CounterMetric                     { return h }
func (h handOver) NewLongestRunningProcessorSecondsMetric(string) workqueue.SettableGaugeMetric {
	return h
}

// stickQueue stops a queue of the library in the middle of a hand-over, which
// sticks it for good.
func stickQueue(t *testing.T) {
	t.Helper()
	before, err := stuckQueues()
	if err != nil {
		t.Fatal(err)
	}
	h := handOver{reached: make(chan struct{}), goOn: make(chan struct{})}
	q := priorityqueue.New("stuck", func(o *priorityqueue.Opts[string]) { o.MetricProvider = h })
	left := make(chan struct{})
	go func() { q.Get(); close(left) }()
	q.Add("request")
	<-h.reached
	q.ShutDown()
	<-left
	close(h.goOn)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		n, err := stuckQueues()
		if err != nil {
			t.Fatal(err)
		}
		if n == before+1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d queues stuck, want %d: is the library corrected? Then remove this file and its use in startManager", n, before+1)
		}
	}
}

// TestForgiveStuckQueue: only the library's own stuck queue is forgiven, and
// only in the stop it happened in.
//
// serial: it counts the stuck queues of the whole process.
func TestForgiveStuckQueue(t *testing.T) {
	graceOver := fmt.Errorf("failed waiting for all runnables to end within grace period of 30s: %w", context.DeadlineExceeded)
	other := errors.New("cache did not sync")
	for _, tt := range []struct {
		name  string
		stuck bool
		err   error
		want  error
	}{
		{"clean stop", false, nil, nil},
		{"grace period over with a stuck queue", true, graceOver, nil},
		{"grace period over for another reason, after an earlier stuck queue", false, graceOver, graceOver},
		{"another error with a stuck queue", true, other, other},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := forgiveStuckQueue(func() error {
				if tt.stuck {
					stickQueue(t)
				}
				return tt.err
			})
			if !errors.Is(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
