package portal

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestAdminHomeNeverSaysNothingWhenASourceIsUnreadable: a pool that cannot be
// shown, GPUPools that cannot be read, and a count of Lifetime requests that
// cannot be read each keep the page from saying that nothing needs action.
func TestAdminHomeNeverSaysNothingWhenASourceIsUnreadable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		breakIt func(s testServer)
		want    string
	}{
		{"pool that cannot be shown", func(s testServer) {
			s.invr.mu.Lock()
			delete(s.invr.classes, "pool-b")
			s.invr.mu.Unlock()
		}, "1 Pools that cannot be checked"},
		{"gpu pools unknown", func(s testServer) {
			s.invr.mu.Lock()
			s.invr.poolsErr = errors.New("etcd is down")
			s.invr.mu.Unlock()
		}, "Pool settings unavailable. Some pool checks may be incomplete."},
		{"approvals count unread", func(s testServer) {
			s.failList(&v1alpha1.GPUReservationList{}, errors.New("the API is down"))
		}, "Lifetime request count unavailable."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			tc.breakIt(s)
			text := textOf(mainContent(s.do(http.MethodGet, "/admin/home", "root").Body.String()))
			if strings.Contains(text, "Nothing needs your action") || !strings.Contains(text, tc.want) {
				t.Errorf("want %q and not the Nothing sentence:\n%s", tc.want, text)
			}
		})
	}
}

// TestAdminHomeFlagsAPoolWhoseWaitedSizeIsFull: a request waiting for a size
// with no free slice flags its pool although the pool still has free slices
// of another size (pool-a: 20 GB slices free, no free 80 GB device).
func TestAdminHomeFlagsAPoolWhoseWaitedSizeIsFull(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	w := assignment("w-80", "pool-a", "", "", v1alpha1.PhasePending)
	w.Spec.Memory = sliceOf("80Gi")
	w.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: "False", Reason: v1alpha1.ReasonNoCapacity}}
	s.invr.mu.Lock()
	s.invr.assignments = append(s.invr.assignments, w)
	s.invr.mu.Unlock()
	words, _ := homeRows(s.do(http.MethodGet, "/admin/home", "root").Body.String())
	if len(words) != 1 || !strings.HasPrefix(words[0], "1 Full pool with a waiting list") {
		t.Errorf("rows %q, want one full pool", words)
	}
}

// TestAdminHomeIgnoresDeletedReservationsWithPods: the normal delete with
// pods still running never makes the action list non-empty.
func TestAdminHomeIgnoresDeletedReservationsWithPods(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	gone := reservedAssignment("team-a", "gone", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour))
	gone.Status.ResourcePool, gone.Status.Device = "node-a", "card-0-part-2"
	gone.DeletionTimestamp, gone.Finalizers = &metav1.Time{Time: s.clk.Now()}, []string{"opengpuaas.io/test"}
	s.invr.assignments = append(s.invr.assignments, *gone)
	text := textOf(mainContent(s.do(http.MethodGet, "/admin/home", "root").Body.String()))
	if !strings.Contains(text, "Nothing needs your action") || !strings.Contains(text, "1 deleted reservation with pods still running") {
		t.Errorf("a delete with running pods:\n%s", text)
	}
}

// TestAdminHomeFlagsAPoolOnlyWhenAListedSizeIsFull: a request waiting for a
// size that has a free slice is no full pool, whatever the other sizes do.
func TestAdminHomeFlagsAPoolOnlyWhenAListedSizeIsFull(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	w := assignment("w-0", "pool-a", "", "", v1alpha1.PhasePending)
	w.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: "False", Reason: v1alpha1.ReasonNoCapacity}}
	s.invr.mu.Lock()
	s.invr.assignments = append(s.invr.assignments, w)
	s.invr.mu.Unlock()
	body := s.do(http.MethodGet, "/admin/home", "root").Body.String()
	if words, _ := homeRows(body); len(words) != 0 {
		t.Errorf("rows %q for a waiter of a size with free slices, want none", words)
	}
}

var homeRowRe = regexp.MustCompile(`(?s)<li class="home-row">(.*?)</li>`)

// homeRows are the rows of "Needs your action", as words and as the link of
// their action.
func homeRows(body string) (words, links []string) {
	for _, m := range homeRowRe.FindAllStringSubmatch(mainContent(body), -1) {
		words = append(words, textOf(m[1]))
		links = append(links, regexp.MustCompile(`href="([^"]+)"`).FindStringSubmatch(m[1])[1])
	}
	return words, links
}

// putHomeItems makes one of each thing that needs action: a Lifetime request
// waiting, a full pool with two waiting, an unhealthy card, and a deleted
// reservation whose pods still run.
func putHomeItems(s testServer) {
	waitingLifetimeRequest(s, "team-b", "wanted")
	fillPoolB(s, 2)
	taintDevices(s.invr, driverA, "offBus", "card-1-part-3")
	gone := reservedAssignment("team-a", "gone", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour))
	gone.Status.ResourcePool, gone.Status.Device = "node-a", "card-0-part-2"
	gone.DeletionTimestamp, gone.Finalizers = &metav1.Time{Time: s.clk.Now()}, []string{"opengpuaas.io/test"}
	s.invr.assignments = append(s.invr.assignments, *gone)
}

// TestAdminHomeListsWhatNeedsAction: the home lists, one row each with its
// count and a link to the page that acts on it, the Lifetime requests
// waiting, the full pools with a waiting list, the unhealthy cards and the
// reclaims due; a "Now" line gives the figures of the moment.
func TestAdminHomeListsWhatNeedsAction(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	putHomeItems(s)

	rec := s.do(http.MethodGet, "/admin/home", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/home: %d", rec.Code)
	}
	checkSecurityHeaders(t, rec.Header())
	body := rec.Body.String()
	if strings.Count(body, "<h1") != 1 || !strings.Contains(body, "<h1>Administration</h1>") || !strings.Contains(body, "<title>Home - OpenGPUaaS</title>") {
		t.Errorf("want one h1 Administration and the title Home:\n%s", mainContent(body))
	}
	if !strings.Contains(body, currentEntry("/admin/home", "home", "Home")) {
		t.Error("Home is not the current entry of the Administration menu")
	}
	words, links := homeRows(body)
	wantWords := []string{
		"1 Lifetime request awaiting a decision Review requests",
		"1 Full pool with a waiting list",
		"1 Unhealthy card",
	}
	wantLinks := []string{"/admin/approvals", "/admin/pools", "/admin/pools"}
	if len(words) != len(wantWords) {
		t.Fatalf("%d rows %q, want %d", len(words), words, len(wantWords))
	}
	for i, want := range wantWords {
		if !strings.HasPrefix(words[i], want) {
			t.Errorf("row %d is %q, want it to start with %q", i, words[i], want)
		}
		if links[i] != wantLinks[i] {
			t.Errorf("row %d links to %s, want %s", i, links[i], wantLinks[i])
		}
	}
	if strings.Contains(body, "Nothing needs your action") {
		t.Error("the page says nothing needs action beside three rows")
	}
	main := mainContent(body)
	// The deleted reservation whose pods still run is informational: in the
	// Now line, never a row of the action list.
	for _, want := range []string{"Needs your action", `<p class="home-now">`, " reservations held", " waiting", "1 deleted reservation with pods still running"} {
		if !strings.Contains(main, want) {
			t.Errorf("the home lacks %q:\n%s", want, textOf(main))
		}
	}
	// Read only: no form, no write route.
	if strings.Contains(main, "<form") || strings.Contains(strings.ToLower(main), `method="post"`) {
		t.Errorf("the home holds a form:\n%s", main)
	}
}

// TestAdminHomeAsksToNameAnUntitledPool (F15 c, Q2): a pool with neither a
// display name nor a card model is "GPU pool <n>", and the home asks to name
// it; a pool named by its model, or one given a display name, is not listed.
func TestAdminHomeAsksToNameAnUntitledPool(t *testing.T) {
	t.Parallel()
	s := newRealNamesServer(t)
	words, links := homeRows(s.do(http.MethodGet, "/admin/home", "root").Body.String())
	i := slices.IndexFunc(words, func(w string) bool { return strings.HasPrefix(w, "1 Pool with no display name") })
	if i < 0 || !strings.Contains(words[i], "GPU pool 3 has no display name - name it") || links[i] != "/admin/pools" {
		t.Fatalf("rows %q, links %q: want the untitled pool, linked to the Pools page", words, links)
	}
	if strings.Contains(words[i], "SIM-A") {
		t.Errorf("a pool named by its model is listed: %q", words[i])
	}
	setPoolSpec(s, realPoolC, func(sp *v1alpha1.GPUPoolSpec) { sp.DisplayName = "Training" })
	s.clk.Advance(InventoryCacheTTL + time.Second)
	unnamed := func(w string) bool { return strings.Contains(w, "no display name") }
	if words, _ := homeRows(s.do(http.MethodGet, "/admin/home", "root").Body.String()); slices.ContainsFunc(words, unnamed) {
		t.Errorf("a named pool is still listed: %q", words)
	}
	// A pool whose DeviceClass is missing is "GPU pool 2" too, but naming
	// it fixes nothing: it is listed as a pool that cannot be checked only.
	s.invr.mu.Lock()
	delete(s.invr.classes, realPoolB)
	s.invr.mu.Unlock()
	s.clk.Advance(InventoryCacheTTL + time.Second)
	words, _ = homeRows(s.do(http.MethodGet, "/admin/home", "root").Body.String())
	if slices.ContainsFunc(words, unnamed) || !slices.ContainsFunc(words, func(w string) bool { return strings.Contains(w, "Pools that cannot be checked GPU pool 2") }) {
		t.Errorf("a pool with no class: rows %q", words)
	}
}

// TestAdminHomeSaysWhenNothingNeedsAction: with nothing to decide, no full
// pool, no unhealthy card and no reclaim due, the list is one sentence.
func TestAdminHomeSaysWhenNothingNeedsAction(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	body := s.do(http.MethodGet, "/admin/home", "root").Body.String()
	if words, _ := homeRows(body); len(words) != 0 {
		t.Errorf("rows %q, want none", words)
	}
	if !strings.Contains(textOf(mainContent(body)), "Nothing needs your action") {
		t.Errorf("the empty list does not say so:\n%s", textOf(mainContent(body)))
	}
	// Approvals has no menu entry: Home leads to it also with an empty queue.
	if !strings.Contains(mainContent(body), `<a href="/admin/approvals">Lifetime requests (Approvals)</a>`) {
		t.Error("Home has no standing link to Approvals")
	}
}

// TestAdminHomeIsForAdministrators: a user gets the refusal of the other
// Admin pages, which names no team.
func TestAdminHomeIsForAdministrators(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	waitingLifetimeRequest(s, "team-b", "wanted")
	for _, user := range []string{"alice", "mallory", ""} {
		home, other := s.do(http.MethodGet, "/admin/home", user), s.do(http.MethodGet, "/admin/pools", user)
		if home.Code != other.Code || home.Code == http.StatusOK {
			t.Errorf("%q: GET /admin/home %d, /admin/pools %d", user, home.Code, other.Code)
		}
		if strings.Contains(home.Body.String(), "team-") || home.Body.String() != other.Body.String() {
			t.Errorf("%q: the refusal differs from the other Admin pages or names a team:\n%s", user, home.Body.String())
		}
	}
}
