package portal

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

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
		"1 Lifetime request waiting for a decision Review requests",
		"1 Full pool with a waiting list",
		"1 Unhealthy card",
		"1 Reclaim due: a deleted reservation still runs pods",
	}
	wantLinks := []string{"/admin/approvals", "/admin/pools", "/admin/pools", "/admin"}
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
		t.Error("the page says nothing needs action beside four rows")
	}
	main := mainContent(body)
	for _, want := range []string{"Needs your action", `<p class="home-now">`, " reservations held", " waiting"} {
		if !strings.Contains(main, want) {
			t.Errorf("the home lacks %q:\n%s", want, textOf(main))
		}
	}
	// Read only: no form, no write route.
	if strings.Contains(main, "<form") || strings.Contains(strings.ToLower(main), `method="post"`) {
		t.Errorf("the home holds a form:\n%s", main)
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
