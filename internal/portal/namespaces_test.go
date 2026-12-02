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
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/teams"
)

func TestUserNamespaces(t *testing.T) {
	t.Parallel()
	reader, sar := fixture()
	clk := newFakeClock()
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, time.Second, clk.Now), defaultKeys, 2, time.Minute, time.Second, clk.Now)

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
	t.Parallel()
	reader, sar := fixture()
	clk := newFakeClock()
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, time.Second, clk.Now), defaultKeys, 4, time.Minute, time.Second, clk.Now)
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

	reader.namespaces = append(reader.namespaces, namespace("team-d", teamed("team-d")))
	sar.rules = append(sar.rules, rule{"alice", "create", "", "pods", "", "team-d"})
	clk.Advance(time.Minute)
	third, _ := n.UserNamespaces(ctx, alice)
	if reader.lists != 2 || len(third) != 3 || third[2].Name != "team-d" {
		t.Fatalf("after TTL: lists %d, namespaces %+v", reader.lists, third)
	}
}

func TestUserNamespacesReviewErrors(t *testing.T) {
	t.Parallel()
	reader, sar := fixture()
	sar.failNamespaces = []string{"team-b"}
	clk := newFakeClock()
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, time.Second, clk.Now), defaultKeys, 8, time.Minute, time.Second, clk.Now)

	if got, err := n.UserNamespaces(context.Background(), alice); !errors.Is(err, ErrIncomplete) || got != nil {
		t.Fatalf("a failed review must fail the listing: %+v, %v", got, err)
	}
	sar.failNamespaces = nil
	got, err := n.UserNamespaces(context.Background(), alice)
	if err != nil || len(got) != 2 {
		t.Fatalf("after recovery: %+v, %v", got, err)
	}
}

func TestUserNamespacesFresh(t *testing.T) {
	t.Parallel()
	reader, sar := fixture()
	clk := newFakeClock()
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, time.Second, clk.Now), defaultKeys, 8, time.Minute, time.Second, clk.Now)
	ctx := context.Background()
	if got, _ := n.UserNamespaces(ctx, alice); len(got) != 2 || !got[0].Writable {
		t.Fatalf("namespaces = %+v", got)
	}
	// Revoke alice's write right on team-b.
	sar.rules = slices.DeleteFunc(sar.rules, func(r rule) bool { return r.namespace == "team-b" })
	if got, _ := n.UserNamespaces(ctx, alice); len(got) != 2 {
		t.Fatal("cached listing not used")
	}
	got, err := n.UserNamespacesFresh(ctx, alice)
	if err != nil || !slices.Equal(got, []Namespace{{Name: "team-c"}}) {
		t.Fatalf("fresh listing = %+v, %v", got, err)
	}
	// The fresh answer replaces the cached one.
	if got, _ := n.UserNamespaces(ctx, alice); len(got) != 1 {
		t.Fatalf("fresh answer not stored: %+v", got)
	}
}

func TestUserNamespacesListError(t *testing.T) {
	t.Parallel()
	reader, sar := fixture()
	reader.err = errors.New("forbidden")
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, time.Second, nil), defaultKeys, 8, time.Minute, time.Second, nil)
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
	t.Parallel()
	const limit, total = 3, 10
	reader := &fakeReader{}
	for i := range total {
		reader.namespaces = append(reader.namespaces, namespace(fmt.Sprintf("ns-%02d", i), teamed("team")))
	}
	gate := &gatedSAR{started: make(chan struct{}, total), release: make(chan struct{})}
	n := NewNamespaces(reader, auth.NewChecker(gate, time.Minute, time.Second, nil), defaultKeys, limit, time.Minute, time.Second, nil)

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

func TestUserNamespacesCancelledCaller(t *testing.T) {
	t.Parallel()
	const total = 4
	reader := &fakeReader{}
	for i := range total {
		reader.namespaces = append(reader.namespaces, namespace(fmt.Sprintf("ns-%d", i), teamed("team")))
	}
	gate := &gatedSAR{started: make(chan struct{}, 2*total), release: make(chan struct{})}
	n := NewNamespaces(reader, auth.NewChecker(gate, time.Minute, time.Minute, nil), defaultKeys, 1, time.Minute, time.Minute, nil)

	first, cancel := context.WithCancel(context.Background())
	firstErr := make(chan error)
	go func() {
		_, err := n.UserNamespaces(first, alice)
		firstErr <- err
	}()
	<-gate.started
	second := make(chan []Namespace)
	go func() {
		list, _ := n.UserNamespaces(context.Background(), alice)
		second <- list
	}()
	cancel()
	if err := <-firstErr; !errors.Is(err, ErrIncomplete) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller: err = %v", err)
	}
	close(gate.release)
	if list := <-second; len(list) != total {
		t.Fatalf("the shared listing did not survive its first caller: %+v", list)
	}

	// An already cancelled context lists nothing.
	reader.lists = 0
	done, cancelDone := context.WithCancel(context.Background())
	cancelDone()
	if _, err := n.UserNamespacesFresh(done, auth.Identity{User: "bob"}); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("err = %v", err)
	}
	reader.mu.Lock()
	defer reader.mu.Unlock()
	if reader.lists != 0 {
		t.Fatalf("namespaces listed for a cancelled context: %d", reader.lists)
	}
}

func TestFindStopsWhenContextEnds(t *testing.T) {
	t.Parallel()
	reader, sar := fixture()
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, time.Second, nil), defaultKeys, 1, time.Minute, time.Second, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := n.find(ctx, alice, teams.Keys{Team: teams.DefaultTeamKey}, alice.Key(), false); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("err = %v", err)
	}
	if sar.count() != 0 {
		t.Fatalf("reviews sent after the context ended: %d", sar.count())
	}
}

// A caller that missed the cache while another listing was finishing must
// not list again once that listing has stored its answer.
func TestLateNamespacesWaiterDoesNotListAgain(t *testing.T) {
	t.Parallel()
	reader, sar := fixture()
	clk := newFakeClock()
	n := NewNamespaces(reader, auth.NewChecker(sar, time.Minute, time.Second, clk.Now), defaultKeys, 2, time.Minute, time.Second, clk.Now)
	var once sync.Once
	n.beforeFlight = func() {
		once.Do(func() { n.cache.Set(teams.DefaultTeamKey+"\x00"+alice.Key(), []Namespace{{Name: "team-z"}}) })
	}
	got, err := n.UserNamespaces(context.Background(), alice)
	if err != nil || len(got) != 1 || got[0].Name != "team-z" || reader.lists != 0 {
		t.Fatalf("got %+v, err %v, lists %d; want the cached answer and no list", got, err, reader.lists)
	}
}

// gateReader holds every namespace list until release is closed, and counts
// the lists that started.
type gateReader struct {
	*fakeReader
	release chan struct{}
	mu      sync.Mutex
	started int
}

func (g *gateReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	g.mu.Lock()
	g.started++
	g.mu.Unlock()
	<-g.release
	return g.fakeReader.List(ctx, list, opts...)
}

func (g *gateReader) startedLists() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.started
}

// TestTeamNamespacesSharesTheListing: callers that find no fresh snapshot
// share one list, and each gets the namespaces of its own key even while
// another key is listed at the same time.
func TestTeamNamespacesSharesTheListing(t *testing.T) {
	t.Parallel()
	reader, sar := fixture()
	const other = "example.com/other-team"
	reader.namespaces = append(reader.namespaces, namespace("only-other", map[string]string{other: "x"}))
	gate := &gateReader{fakeReader: reader, release: make(chan struct{})}
	clk := newFakeClock()
	n := NewNamespaces(gate, auth.NewChecker(sar, time.Minute, time.Second, clk.Now), defaultKeys, 2, time.Minute, time.Second, clk.Now)

	names := func(metas []metav1.ObjectMeta) []string {
		var out []string
		for _, m := range metas {
			out = append(out, m.Name)
		}
		slices.Sort(out)
		return out
	}
	var wg sync.WaitGroup
	results := make([][]string, 12)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := teams.DefaultTeamKey
			if i%2 == 1 {
				key = other
			}
			metas, err := n.TeamNamespaces(context.Background(), teams.Keys{Team: key})
			if err != nil {
				t.Error(err)
				return
			}
			results[i] = names(metas)
		}()
	}
	// Let every caller reach the list, then answer.
	time.Sleep(100 * time.Millisecond)
	close(gate.release)
	wg.Wait()
	if got := gate.startedLists(); got != 2 {
		t.Errorf("%d lists for 12 callers of 2 keys, want 2", got)
	}
	for i, got := range results {
		want := []string{"only-other"}
		if i%2 == 0 {
			want = []string{"other", "team-a", "team-b", "team-c"} // "other" has the key with an empty value
		}
		if !slices.Equal(got, want) {
			t.Errorf("caller %d (key %d) got %v, want %v", i, i%2, got, want)
		}
	}
}
