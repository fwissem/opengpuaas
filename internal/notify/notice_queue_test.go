package notify

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// noticeOf is a notice of team about the reservation uid; date is its
// marker's date, so another date is another cause.
func noticeOf(team, uid, kind string, date time.Time) Event {
	e := reservationPayloadFixture(kind)
	e.Team, e.From = team, date
	e.Cause = uid + "\x00" + kind + "@" + date.UTC().Format(time.RFC3339)
	return e
}

// startNoticeWorker runs the worker inside a synctest bubble with a
// receiver that takes everything, and returns the ids received so far.
func startNoticeWorker(t *testing.T, before func(*Notifier)) (*Notifier, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var ids []string
	n, _, _ := noticeDeliveryFixture(t, secretKey, func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		mu.Lock()
		defer mu.Unlock()
		ids = append(ids, r.Header.Get("X-OpenGPUaaS-Delivery"))
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})
	before(n)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- n.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	synctest.Wait()
	return n, func() []string {
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(ids)
	}
}

// TestNoticeQueueOneTeamNeverCostsAnother: a team that floods the queue
// while the receiver is blocked loses its own notices, never another
// team's, and the other team does not wait behind the flood (N1).
func TestNoticeQueueOneTeamNeverCostsAnother(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		quiet := noticeOf("beta", "beta-1", "request_served", time.Now())
		dropped := counter(t, quiet.Kind, ResultDropped)
		_, ids := startNoticeWorker(t, func(n *Notifier) {
			for i := range 2 * queueSize {
				n.Enqueue(noticeOf("alpha", fmt.Sprintf("alpha-%d", i), "idle_warning", time.Now()))
			}
			n.Enqueue(quiet)
		})
		got := ids()
		// The flood is capped at a team's places, the 64 of the guide, whatever is free.
		if len(got) != 64+1 {
			t.Errorf("%d notices sent, want the 64 places of a team and the quiet team's", len(got))
		}
		at := slices.Index(got, quiet.ID())
		if at < 0 || at > 1 {
			t.Errorf("the quiet team's notice came at place %d (-1: never), want at most 1", at)
		}
		if got := counter(t, quiet.Kind, ResultDropped) - dropped; got != 0 {
			t.Errorf("%.0f notices of the quiet team dropped", got)
		}
	})
}

// TestNoticeQueueFullStaysFair: with the places of the reservation notices
// all taken by several teams, a team below its share still gets in, at the
// cost of the team that waits with the most, and every notice is counted.
func TestNoticeQueueFullStaysFair(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kind = "idle_warning"
		sent, dropped := counter(t, kind, ResultSent), counter(t, kind, ResultDropped)
		var late []Event
		total := 0
		_, ids := startNoticeWorker(t, func(n *Notifier) {
			for _, team := range []string{"a", "b", "c", "d", "e", "f"} {
				for i := range queueSize / 4 {
					n.Enqueue(noticeOf(team, fmt.Sprintf("%s-%d", team, i), kind, time.Now()))
					total++
				}
			}
			for i := range 5 {
				late = append(late, noticeOf("late", fmt.Sprintf("late-%d", i), kind, time.Now()))
				n.Enqueue(late[i])
				total++
			}
		})
		got := ids()
		for i, e := range late {
			if !slices.Contains(got, e.ID()) {
				t.Errorf("notice %d of the team below its share was lost", i)
			}
		}
		s, d := counter(t, kind, ResultSent)-sent, counter(t, kind, ResultDropped)-dropped
		if s != queueSize-maintenanceReserve || int(s+d) != total {
			t.Errorf("sent %.0f and dropped %.0f of %d, want all counted and the queue used in full", s, d, total)
		}
	})
}

// TestNoticeQueueKeepsTheNewestPerReservation: only one notice waits per
// reservation and event, the newest; the ones it replaces are counted (N1).
func TestNoticeQueueKeepsTheNewestPerReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		replaced := counter(t, "expiry_soon", "withdrawn")
		var last Event
		served := noticeOf("alpha", "one", "request_served", time.Now())
		other := noticeOf("alpha", "two", "expiry_soon", time.Now().Add(time.Hour))
		_, ids := startNoticeWorker(t, func(n *Notifier) {
			n.Enqueue(served)
			n.Enqueue(other)
			for i := range 2 * queueSize {
				last = noticeOf("alpha", "one", "expiry_soon", time.Now().Add(time.Hour+time.Duration(i)*time.Second))
				n.Enqueue(last)
			}
		})
		if got, want := ids(), []string{served.ID(), other.ID(), last.ID()}; !slices.Equal(got, want) {
			t.Errorf("%d notices sent, want the other event, the other reservation and the newest warning only", len(got))
		}
		if got := counter(t, "expiry_soon", "withdrawn") - replaced; got != 2*queueSize-1 {
			t.Errorf("%.0f replaced notices counted, want %d", got, 2*queueSize-1)
		}
	})
}

// TestNoticeExpiryOncePerHour: a reservation gets at most one expiry
// warning per hour however often its end moves; the newest end is still
// told, once the hour has passed. Other reservations and events do not wait.
func TestNoticeExpiryOncePerHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, ids := startNoticeWorker(t, func(*Notifier) {})
		end := time.Now().Add(20 * time.Hour)
		first := noticeOf("alpha", "one", "expiry_soon", end)
		n.Enqueue(first)
		want := []string{first.ID()}
		if got := ids(); !slices.Equal(got, want) {
			t.Fatalf("the first warning: %d sent, want 1", len(got))
		}
		var last Event
		for i := range 50 {
			time.Sleep(time.Minute)
			last = noticeOf("alpha", "one", "expiry_soon", end.Add(time.Duration(i+1)*time.Second))
			n.Enqueue(last)
		}
		other := noticeOf("alpha", "two", "expiry_soon", end)
		idle := noticeOf("alpha", "one", "idle_warning", end)
		n.Enqueue(other)
		n.Enqueue(idle)
		want = append(want, other.ID(), idle.ID())
		if got := ids(); !slices.Equal(got, want) {
			t.Fatalf("within the hour: %d sent, want the first warning, the other reservation and the other event", len(got))
		}
		time.Sleep(15 * time.Minute)
		if got := ids(); !slices.Equal(got, append(want, last.ID())) {
			t.Fatalf("after the hour: %d sent, want the newest end once more", len(got))
		}
	})
}

// TestNoticeExpiryHourAfterAFailure: the hour counts from the first try of a
// warning, also when it could not be delivered (N-c, as the guide says).
func TestNoticeExpiryHourAfterAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tries := 0
		n, _, _ := noticeDeliveryFixture(t, secretKey, func(r *http.Request) (*http.Response, error) {
			_ = r.Body.Close()
			tries++
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
		})
		n.waits = []time.Duration{10 * time.Second, 30 * time.Second, 90 * time.Second}
		first := time.Now()
		end := first.Add(20 * time.Hour)
		if got := n.deliver(t.Context(), noticeOf("alpha", "one", "expiry_soon", end)); got != ResultFailed || tries != 4 {
			t.Fatalf("deliver = %s after %d tries, want failed after 4", got, tries)
		}
		moved := noticeOf("alpha", "one", "expiry_soon", end.Add(time.Hour))
		n.Enqueue(moved)
		time.Sleep(time.Until(first.Add(expiryEvery - time.Second)))
		if _, ok := n.nextQueued(0); ok {
			t.Error("the warning of the new end left within the hour")
		}
		time.Sleep(time.Second)
		if got, ok := n.nextQueued(0); !ok || got.ID() != moved.ID() {
			t.Error("the warning of the new end did not leave after the hour")
		}
	})
}

// TestReservationNoticeUnreadableStateIsCounted: a notice that cannot be
// checked is not sent, and is counted (N4).
func TestReservationNoticeUnreadableStateIsCounted(t *testing.T) {
	n, _, failed := noticeDeliveryFixture(t, secretKey, func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		t.Error("an unchecked notice reached the transport")
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})
	n.SetReservationCheck(nil)
	before := counter(t, "expiry_soon", ResultDropped)
	if got := n.deliver(t.Context(), reservationPayloadFixture("expiry_soon")); got != ResultDropped || len(failed.list()) != 0 {
		t.Errorf("deliver = %s with %d failures, want dropped with none", got, len(failed.list()))
	}
	if got := counter(t, "expiry_soon", ResultDropped) - before; got != 1 {
		t.Errorf("counted %.0f, want 1", got)
	}
}

// TestCollectorsStartEveryEventAtZero: an alert on an increase needs the
// series before the first loss (L5).
func TestCollectorsStartEveryEventAtZero(t *testing.T) {
	deliveries.Reset()
	t.Cleanup(func() { Collectors() })
	reg := prometheus.NewRegistry()
	reg.MustRegister(Collectors()...)
	got := map[string]bool{}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != MetricDeliveries {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			got[labels["event"]+"/"+labels["result"]] = true
		}
	}
	for _, event := range []string{"expiry_soon", "stop_time", "request_served", "idle_warning"} {
		for _, result := range []string{"sent", "failed", "dropped", "refused", "withdrawn"} {
			if !got[event+"/"+result] {
				t.Errorf("no series for %s/%s", event, result)
			}
		}
	}
	for _, s := range []string{"scheduled/dropped", "test/sent", "test/failed", "test/refused"} {
		if !got[s] {
			t.Errorf("no series for %s", s)
		}
	}
}
