package portal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestAdminHistoryHoldsFewEvents: an event's message has no bound at the API
// and a team writes those of its namespace, so the history reads ten events at
// a time, one list in the whole portal, together with the Observe pages.
func TestAdminHistoryHoldsFewEvents(t *testing.T) {
	t.Parallel()
	s := problemsServer(t)
	for i := range 45 {
		s.kube.events = append(s.kube.events, assignmentEvent("team-a", "x", fmt.Sprintf("Reason%02d", i), "m", s.clk.Now()))
	}
	k := &eventLists{Kube: s.srv.kube, limits: map[int64]bool{}}
	s.srv.kube = k
	var wg sync.WaitGroup
	for range 3 {
		for _, p := range []string{"/admin", problemsPath} {
			wg.Go(func() {
				if rec := s.do(http.MethodGet, p, "root"); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "cannot be read") {
					t.Errorf("GET %s: %d, or events not read", p, rec.Code)
				}
			})
		}
	}
	wg.Wait()
	if k.most != 1 || !reflect.DeepEqual(k.limits, map[int64]bool{10: true}) {
		t.Errorf("of %d event lists, %d at once with the limits %v; want one at a time of 10", k.seen, k.most, k.limits)
	}
}

// slowEvents lets the first lists of events through and holds the others until
// their request gives up.
type slowEvents struct {
	Kube
	let, lists atomic.Int32
}

func (k *slowEvents) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.EventList); ok && k.lists.Add(1) > k.let.Load() {
		<-ctx.Done()
		return ctx.Err()
	}
	return k.Kube.List(ctx, list, opts...)
}

// TestAdminHistoryTakesItsTimeOnly: a history that takes long, as under a flood
// of a team's events, costs the page its last events and not the page: what was
// read is shown, said to be in part, and kept for the next loads.
func TestAdminHistoryTakesItsTimeOnly(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.kube.put(reservedAssignment("team-a", "first", s.clk.Now(), s.clk.Now().Add(time.Hour)))
	for i := range 200 {
		s.kube.events = append(s.kube.events, assignmentEvent("team-a", "x", fmt.Sprintf("Reason%03d", i), "m", s.clk.Now()))
	}
	k := &slowEvents{Kube: s.srv.kube}
	k.let.Store(8)
	s.srv.kube, s.srv.historyTime = k, 50*time.Millisecond
	rec := s.do(http.MethodGet, "/admin", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin: %d", rec.Code)
	}
	containsAll(t, "the page", rec.Body.String(), "team-a/first", ">Reason000<", "Some events may be missing")
	lists := k.lists.Load()
	containsAll(t, "the next load", s.do(http.MethodGet, "/admin", "root").Body.String(), ">Reason000<", "Some events may be missing")
	if n := k.lists.Load(); n != lists {
		t.Errorf("the next load listed events %d times more", n-lists)
	}

	// Nothing at all in time: that is a failure, never an empty history.
	s.clk.Advance(historyCacheTTL)
	k.let.Store(0)
	containsAll(t, "nothing read", s.do(http.MethodGet, "/admin", "root").Body.String(), "team-a/first", "The history cannot be read now.")
}

// heldEvents holds the lists of events until open is closed, and says on
// started that one is held.
type heldEvents struct {
	Kube
	started, open chan struct{}
	lists         atomic.Int32
}

func (k *heldEvents) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.EventList); ok {
		if k.lists.Add(1) == 1 {
			close(k.started)
		}
		<-k.open
	}
	return k.Kube.List(ctx, list, opts...)
}

// TestAdminHistoryWaitEndsWithTheRequest: a load that waits for another's read
// of the history gives up when its own request ends, and a request that ended
// gets nothing, not even from the cache.
func TestAdminHistoryWaitEndsWithTheRequest(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	k := &heldEvents{Kube: s.srv.kube, started: make(chan struct{}), open: make(chan struct{})}
	s.srv.kube = k
	first := make(chan error, 1)
	go func() {
		_, _, err := s.srv.historyEvents(t.Context())
		first <- err
	}()
	<-k.started
	ctx, cancel := context.WithCancel(t.Context())
	second := make(chan error, 1)
	go func() {
		_, _, err := s.srv.historyEvents(ctx)
		second <- err
	}()
	cancel()
	select {
	case err := <-second:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the waiting load: %v, want its cancellation", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("the waiting load outlives its request")
	}
	close(k.open)
	if err := <-first; err != nil {
		t.Fatalf("the first load: %v", err)
	}
	if _, _, err := s.srv.historyEvents(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("an ended request got the cached history (%v)", err)
	}
}

// TestAdminHistoryOfAnEndedRequestIsNotKept: when the browser goes away in the
// middle of a read, what was read is not the history of the others.
func TestAdminHistoryOfAnEndedRequestIsNotKept(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for i := range 200 {
		s.kube.events = append(s.kube.events, assignmentEvent("team-a", "x", fmt.Sprintf("Reason%03d", i), "m", s.clk.Now()))
	}
	k := &slowEvents{Kube: s.srv.kube}
	k.let.Store(8)
	s.srv.kube = k
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if events, _, err := s.srv.historyEvents(ctx); err == nil {
		t.Errorf("an ended request got %d events", len(events))
	}
	k.let.Store(1000)
	if _, capped, err := s.srv.historyEvents(t.Context()); err != nil || capped {
		t.Errorf("the next load: in part %v, %v; want the whole history", capped, err)
	}
}

// TestAdminHistoryDroppedDuringARead: an administrator's write does not wait
// for a read of the history, and what that read found, which may lack the
// write's event, is not kept.
func TestAdminHistoryDroppedDuringARead(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	k := &heldEvents{Kube: s.srv.kube, started: make(chan struct{}), open: make(chan struct{})}
	s.srv.kube = k
	read := make(chan error, 1)
	go func() {
		_, _, err := s.srv.historyEvents(t.Context())
		read <- err
	}()
	<-k.started
	dropped := make(chan struct{})
	go func() {
		s.srv.dropHistory()
		close(dropped)
	}()
	select {
	case <-dropped:
	case <-time.After(2 * time.Second):
		t.Error("the write waits for the read")
	}
	close(k.open)
	if err := <-read; err != nil {
		t.Fatal(err)
	}
	<-dropped
	lists := k.lists.Load()
	if _, _, err := s.srv.historyEvents(t.Context()); err != nil || k.lists.Load() == lists {
		t.Errorf("the history of before the write was kept (%v)", err)
	}
}
