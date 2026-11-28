package portal

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

func TestUserNamespaces(t *testing.T) {
	reader, sar := fixture()
	clk := newFakeClock()
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, clk.Now), DefaultOptInLabel, 2, time.Minute, clk.Now)

	got, err := n.UserNamespaces(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	want := []Namespace{{Name: "team-b", Writable: true}, {Name: "team-c", Writable: false}}
	if !slices.Equal(got, want) {
		t.Fatalf("namespaces = %+v, want %+v", got, want)
	}

	// Someone with no rights sees nothing, not even the opted-in names.
	none, err := n.UserNamespaces(context.Background(), auth.Identity{User: "mallory", Groups: []string{"system:authenticated"}})
	if err != nil || len(none) != 0 {
		t.Fatalf("namespaces of a user without rights = %+v, %v", none, err)
	}
}

func TestUserNamespacesCache(t *testing.T) {
	reader, sar := fixture()
	clk := newFakeClock()
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, clk.Now), DefaultOptInLabel, 4, time.Minute, clk.Now)
	ctx := context.Background()

	first, _ := n.UserNamespaces(ctx, alice)
	first[0].Name = "mutated"
	second, _ := n.UserNamespaces(ctx, alice)
	if reader.lists != 1 {
		t.Fatalf("lists = %d, want 1 (cached)", reader.lists)
	}
	if second[0].Name != "team-b" {
		t.Fatal("caller mutated the cached list")
	}

	reader.namespaces = append(reader.namespaces, namespace("team-d", optedIn))
	sar.rules = append(sar.rules, rule{"alice", "create", "", "pods", "", "team-d"})
	clk.Advance(time.Minute)
	third, _ := n.UserNamespaces(ctx, alice)
	if reader.lists != 2 || len(third) != 3 || third[2].Name != "team-d" {
		t.Fatalf("after TTL: lists %d, namespaces %+v", reader.lists, third)
	}
}

func TestUserNamespacesReviewErrors(t *testing.T) {
	reader, sar := fixture()
	sar.failNamespaces = []string{"team-b"}
	clk := newFakeClock()
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, clk.Now), DefaultOptInLabel, 8, time.Minute, clk.Now)

	got, err := n.UserNamespaces(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []Namespace{{Name: "team-c"}}) {
		t.Fatalf("a failed review must count as denied: %+v", got)
	}
	sar.failNamespaces = nil
	got, _ = n.UserNamespaces(context.Background(), alice)
	if len(got) != 2 {
		t.Fatalf("a listing with failed reviews was cached: %+v", got)
	}
}

func TestUserNamespacesListError(t *testing.T) {
	reader, sar := fixture()
	reader.err = errors.New("forbidden")
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, nil), DefaultOptInLabel, 8, time.Minute, nil)
	if _, err := n.UserNamespaces(context.Background(), alice); err == nil {
		t.Fatal("want the list error")
	}
}

// gatedSAR allows everything, holding each review until release is closed,
// and records the largest number of reviews in flight.
type gatedSAR struct {
	mu       sync.Mutex
	inFlight int
	peak     int
	started  chan struct{}
	release  chan struct{}
}

func (g *gatedSAR) Create(_ context.Context, sar *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	g.mu.Lock()
	g.inFlight++
	g.peak = max(g.peak, g.inFlight)
	g.mu.Unlock()
	g.started <- struct{}{}
	<-g.release
	g.mu.Lock()
	g.inFlight--
	g.mu.Unlock()
	out := sar.DeepCopy()
	out.Status.Allowed = true
	return out, nil
}

func TestUserNamespacesBoundedConcurrency(t *testing.T) {
	const limit, total = 3, 10
	reader := &fakeReader{}
	for i := range total {
		reader.namespaces = append(reader.namespaces, namespace(fmt.Sprintf("ns-%02d", i), optedIn))
	}
	gate := &gatedSAR{started: make(chan struct{}, total), release: make(chan struct{})}
	n := NewNamespaces(reader, auth.NewChecker(gate, time.Minute, nil), DefaultOptInLabel, limit, time.Minute, nil)

	done := make(chan []Namespace)
	go func() {
		list, _ := n.UserNamespaces(context.Background(), alice)
		done <- list
	}()
	// Wait until the limit is reached while every review is held, then let
	// them all go.
	for range limit {
		<-gate.started
	}
	close(gate.release)
	if list := <-done; len(list) != total {
		t.Fatalf("namespaces = %d, want %d", len(list), total)
	}
	if gate.peak != limit {
		t.Fatalf("peak reviews in flight = %d, want %d", gate.peak, limit)
	}
}
