package portal

import (
	"context"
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
