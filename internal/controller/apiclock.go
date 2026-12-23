package controller

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const (
	// clockTolerance is how far the clock of this node may be from the API
	// server's before the turns of a hold count as dated by two clocks that
	// differ (turnClock.at). It is below billing's margin, and below it this
	// node's time is written as it is.
	clockTolerance = time.Minute
	// slowAnswer is how long a request may take for its date to count: the
	// server wrote it at some moment in between.
	slowAnswer = 10 * time.Second
)

// dateKey is the context key of the *time.Time that takes the date of the
// answer to a request (datedTransport).
type dateKey struct{}

// datedTransport hands the Date header of an answer to the request that asked
// for it (dateKey). An answer kept by a cache (Age) or of a gateway (5xx) has
// none. One that was long on its way, by the measured time or by this node's
// clock (one can stand still, the other be changed), has one only when it
// shows that this node's clock is right: it lies within the request.
type datedTransport struct{ next http.RoundTripper }

// RoundTrip implements http.RoundTripper.
func (t datedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	date, asked := req.Context().Value(dateKey{}).(*time.Time)
	if !asked {
		return t.next.RoundTrip(req)
	}
	*date = time.Time{}
	began := time.Now()
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	ended := time.Now()
	at, _ := http.ParseTime(resp.Header.Get("Date")) // zero: none
	if at.IsZero() || resp.StatusCode >= http.StatusInternalServerError || resp.Header.Get("Age") != "" {
		return resp, nil
	}
	took, wall := ended.Sub(began), ended.Round(0).Sub(began.Round(0))
	fast := took < slowAnswer && wall.Abs() < slowAnswer
	// Less than clockTolerance in all, so that a right clock stays as it is.
	right := took < clockTolerance-slowAnswer && (took-wall).Abs() < slowAnswer &&
		at.After(began.Round(0).Add(-slowAnswer)) && at.Before(ended.Round(0).Add(slowAnswer))
	if fast || right {
		*date = at
	}
	return resp, nil
}

// readDates makes hc hand out the dates of its answers.
func readDates(hc *http.Client) {
	next := hc.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	hc.Transport = datedTransport{next: next}
}

// WrappedRoundTripper lets client-go reach the transport below.
func (t datedTransport) WrappedRoundTripper() http.RoundTripper { return t.next }

// serverTime is the API server's time, from its answer to a live read of the
// reservation key: the Date header, which nobody who may write a reservation,
// its metadata included, can touch. Zero: the answer had none. No answer is an
// error.
func serverTime(reader client.Reader) func(context.Context, client.ObjectKey) (time.Time, error) {
	return func(ctx context.Context, key client.ObjectKey) (time.Time, error) {
		var date time.Time
		err := reader.Get(context.WithValue(ctx, dateKey{}, &date), key, &v1alpha1.GPUReservation{})
		if client.IgnoreNotFound(err) != nil {
			return time.Time{}, fmt.Errorf("read the API server's time: %w", err)
		}
		return date, nil
	}
}

// turnClock is the clock of the turns of a hold in one reconcile (decision
// 103). It asks the API server at the first turn, and at most once. A nil one
// is this node's clock (tests).
type turnClock struct {
	ask func() (time.Time, error)
	now func() time.Time // this node's clock

	asked bool
	// ahead is how far this node's clock is ahead of the API server that
	// answered, 0 within clockTolerance; known is false when the answer had no date.
	ahead time.Duration
	known bool
	err   error
}

// newTurnClock is the clock of a reconcile of the reservation key.
func (r *GPUReservationReconciler) newTurnClock(ctx context.Context, key client.ObjectKey) *turnClock {
	if r.serverTime == nil {
		return nil
	}
	c := &turnClock{ask: func() (time.Time, error) { return r.serverTime(ctx, key) }, now: r.nodeNow}
	if c.now == nil {
		c.now = time.Now
	}
	return c
}

// at is the time of a turn that happens now: this node's while it agrees with
// the API server's. When they differ nothing says which one is wrong, so what
// starts a stretch of billed time (starts) takes the later of the two, and all
// else the earlier: while one of them is right, no stretch is longer than it
// was. Not known: the answer had no date. An error, no answer, stays (failed).
func (c *turnClock) at(starts bool) (at time.Time, known bool, err error) {
	if c == nil {
		return time.Now(), true, nil
	}
	if !c.asked {
		c.asked = true
		var date time.Time
		if date, c.err = c.ask(); c.err == nil && !date.IsZero() {
			c.known = true
			if ahead := c.now().Round(0).Sub(date); ahead.Abs() > clockTolerance {
				c.ahead = ahead
			}
		}
	}
	at = c.now()
	if starts {
		return c.later(at), c.known, c.err
	}
	return c.earlier(at), c.known, c.err
}

// earlier is now, a time by this node's clock, by the clock that is behind.
func (c *turnClock) earlier(now time.Time) time.Time {
	if c == nil {
		return now
	}
	return now.Add(-max(c.ahead, 0))
}

// later is now, a time by this node's clock, by the clock that is ahead.
func (c *turnClock) later(now time.Time) time.Time {
	if c == nil {
		return now
	}
	return now.Add(max(-c.ahead, 0))
}

// startOnThisNode is start, when a hold began, by this node's clock, now: at
// the latest it can have been, since the idle time counts from it.
func (c *turnClock) startOnThisNode(start, now time.Time) time.Time {
	if c == nil || c.ahead == 0 {
		return start
	}
	if start = start.Add(max(c.ahead, 0)); start.After(now) {
		return now
	}
	return start
}

// failed is the error of a turn that could not be dated: finish then writes
// nothing, and the reconcile is retried.
func (c *turnClock) failed() error {
	if c == nil {
		return nil
	}
	return c.err
}

// differs tells that the two clocks do.
func (c *turnClock) differs() bool { return c != nil && c.ahead != 0 }

// unknown tells that the API server's answer had no date.
func (c *turnClock) unknown() bool { return c != nil && c.asked && c.err == nil && !c.known }

// turn is setCondition for the conditions the billing follows. What can begin
// or end a hold is dated by both clocks (turnClock): each change of
// CardHealthy, and one of another condition to or from True.
func (r *GPUReservationReconciler) turn(ga *v1alpha1.GPUReservation, condType string, status metav1.ConditionStatus, reason, msg string) bool {
	c := meta.FindStatusCondition(ga.Status.Conditions, condType)
	if c != nil && c.Status == status || condType != v1alpha1.ConditionCardHealthy &&
		status != metav1.ConditionTrue && (c == nil || c.Status != metav1.ConditionTrue) {
		return setCondition(ga, condType, status, reason, msg)
	}
	// An activated Lifetime starts nothing: the hold is split there.
	starts := status == metav1.ConditionTrue && condType != v1alpha1.ConditionLifetime
	at, known, _ := r.clock.at(starts) // finish returns the error
	return setConditionAt(ga, at, known, condType, status, reason, msg)
}

// markUndated keeps status.undated after a condition turned: whether nothing
// said that the clock was right when the billed hold began, or since. wasHeld
// is whether one was billed before.
func markUndated(ga *v1alpha1.GPUReservation, wasHeld, known bool) {
	if held, _, _ := billedHold(ga); held && !wasHeld {
		ga.Status.Undated = !known
	} else if wasHeld && !known {
		ga.Status.Undated = true
	}
}
