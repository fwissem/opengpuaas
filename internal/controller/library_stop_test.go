package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime/pprof"
	"slices"
	"strings"
	"testing"
	"time"

	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// The controller's queue in controller-runtime 0.24 can lock itself when the
// manager stops: it hands a request to a worker that has just left, waits for
// ever, and keeps the lock the other workers need to say they are done. By
// then every decision has ended; the manager only waits out its grace period
// (30 s) and reports an error. The more requests are due, the likelier it is,
// so the crowds of quota_crowd_test.go meet it most. Corrected in 0.25:
// remove this file and its use in startManager with that update.

// forgiveStuckQueue runs stop, and takes a stop that ran out of its grace
// period for a good one when one more queue is stuck than before it and
// nothing of the manager still runs beside it: in a cluster too the next
// controller goes on from there. Every other error stays, also that of a stop
// that hangs for a reason of ours, with a stuck queue or without. others are
// what was stillRunning before that manager started: another manager's.
func forgiveStuckQueue(others []string, stop func() error) error {
	before, err := stuckQueues()
	if err != nil {
		return errors.Join(err, stop())
	}
	stopErr := stop()
	// The manager joins an error of its own to this one: then the text begins otherwise.
	if !errors.Is(stopErr, context.DeadlineExceeded) || !strings.HasPrefix(stopErr.Error(), "failed waiting for all runnables") {
		return stopErr
	}
	after, err := stuckQueues()
	if err != nil {
		return errors.Join(stopErr, err)
	}
	if after <= before {
		return stopErr
	}
	// A cache can still be on its way out for a moment.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		running, err := stillRunning(others...)
		if err != nil {
			return errors.Join(stopErr, err)
		}
		if len(running) == 0 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w; beside the library's stuck queue still runs:\n%s", stopErr, strings.Join(running, "\n\n"))
		}
	}
	testLogger().Info("the library's queue got stuck in the stop, as controller-runtime 0.24 can; going on", "error", stopErr.Error())
	return nil
}

// stuckQueues counts the queues of this process that wait to hand over a
// request. One that works does so for an instant only.
func stuckQueues() (int, error) {
	stuck, err := goroutines(func(g string) bool {
		state, _, _ := strings.Cut(g, "\n")
		return strings.Contains(state, "[chan send") && strings.Contains(g, "priorityqueue.(*priorityqueue[...]).handleReadyItems")
	})
	return len(stuck), err
}

// stillRunning are the reconciles, and the jobs added to a manager, that have
// not ended, but others, the stacks of an earlier call. A controller that waits
// for its workers is none: a worker behind a stuck queue has ended its reconcile.
func stillRunning(others ...string) ([]string, error) {
	number := func(g string) string { n, _, _ := strings.Cut(g, " ["); return n }
	return goroutines(func(g string) bool {
		if slices.ContainsFunc(others, func(o string) bool { return number(o) == number(g) }) {
			return false
		}
		return strings.Contains(g, "controller.(*Controller[...]).reconcileHandler(") ||
			strings.Contains(g, "created by sigs.k8s.io/controller-runtime/pkg/manager.(*runnableGroup).reconcile ") &&
				!strings.Contains(g, "controller.(*Controller[...]).Start(")
	})
}

// goroutines are the stacks of this process that match.
func goroutines(match func(stack string) bool) ([]string, error) {
	var stacks bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
		return nil, fmt.Errorf("read the goroutines: %w", err)
	}
	var found []string
	for g := range strings.SplitSeq(stacks.String(), "\n\n") {
		if match(g) {
			found = append(found, g)
		}
	}
	return found, nil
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
		{"another error beside the grace period, with a stuck queue", true, kerrors.NewAggregate([]error{other, graceOver}), other},
	} {
		t.Run(tt.name, func(t *testing.T) {
			others, err := stillRunning() // the suite's own controller
			if err != nil {
				t.Fatal(err)
			}
			got := forgiveStuckQueue(others, func() error {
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

// TestOwnHangIsNotForgiven: a reconcile or a job of ours that does not end in
// the stop is an error, also when the library's queue got stuck in that stop:
// the next controller would run beside it.
//
// serial: it counts the goroutines of the whole process.
func TestOwnHangIsNotForgiven(t *testing.T) {
	for _, tt := range []struct {
		name           string
		reconcile, job bool // hangs
		wantErr        bool
	}{
		{name: "a stuck queue alone"},
		{name: "a reconcile", reconcile: true, wantErr: true},
		{name: "a job", job: true, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			others, err := stillRunning() // the suite's own controller
			if err != nil {
				t.Fatal(err)
			}
			grace, skip := time.Second, true
			mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
				Metrics: metricsserver.Options{BindAddress: "0"}, GracefulShutdownTimeout: &grace,
			})
			if err != nil {
				t.Fatal(err)
			}
			started, release := make(chan struct{}), make(chan struct{})
			c, err := controller.New("own-hang", mgr, controller.Options{
				SkipNameValidation: &skip,
				Reconciler: reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) {
					close(started)
					if tt.reconcile {
						<-release
					}
					return reconcile.Result{}, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Watch(source.Func(func(_ context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
				q.Add(reconcile.Request{})
				return nil
			})); err != nil {
				t.Fatal(err)
			}
			if tt.job {
				if err := mgr.Add(manager.RunnableFunc(func(context.Context) error { <-release; return nil })); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- mgr.Start(ctx) }()
			<-started
			got := forgiveStuckQueue(others, func() error {
				stickQueue(t)
				cancel()
				stopErr := <-done
				if !tt.reconcile && !tt.job { // this queue is not the manager's own: its stop ends in time
					stopErr = fmt.Errorf("failed waiting for all runnables to end within grace period of 1s: %w", context.DeadlineExceeded)
				}
				return stopErr
			})
			close(release)
			if (got != nil) != tt.wantErr {
				t.Errorf("the stop says %v, want an error: %v", got, tt.wantErr)
			}
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) { // the next case counts too
				running, err := stillRunning(others...)
				if err != nil {
					t.Fatal(err)
				}
				if len(running) == 0 {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("still running after its release:\n%s", strings.Join(running, "\n\n"))
				}
			}
		})
	}
}
