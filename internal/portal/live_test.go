package portal

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// versionAnswer is a decoded answer of GET /api/v1/version and its body.
type versionAnswer struct {
	versionResponse
	raw string
}

// pollVersion asks GET /api/v1/version as user and returns the decoded answer.
func pollVersion(t *testing.T, s testServer, user string) versionAnswer {
	t.Helper()
	rec := s.do(http.MethodGet, routeVersion, user, "Accept", "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: GET %s = %d (body %q)", user, routeVersion, rec.Code, rec.Body.String())
	}
	checkSecurityHeaders(t, rec.Header())
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	var got versionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("%s: %v in %q", user, err, rec.Body.String())
	}
	if got.V == "" {
		t.Fatalf("%s: no version in %q", user, rec.Body.String())
	}
	return versionAnswer{got, rec.Body.String()}
}

// The version endpoint (decision 45) is a read route like the pages: an
// identity is needed (401 without, no redirect: the script's poll must never
// be sent to sign out), GET and HEAD only, no-store like every answer.
func TestVersionRoute(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	pollVersion(t, s, "alice")
	if rec := s.do(http.MethodGet, routeVersion, "", "Accept", "application/json"); rec.Code != http.StatusUnauthorized {
		t.Errorf("without identity: %d, want 401", rec.Code)
	}
	if rec := s.do(http.MethodHead, routeVersion, "alice"); rec.Code != http.StatusOK {
		t.Errorf("HEAD: %d, want 200", rec.Code)
	}
	if rec := s.do(http.MethodPost, routeVersion, "alice"); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Errorf("POST: %d, Allow %q", rec.Code, rec.Header().Get("Allow"))
	}
	// Mallory, with no namespace, still gets a version: the inventory's.
	if v := pollVersion(t, s, "mallory"); strings.Contains(v.raw, "approvals") {
		t.Errorf("a user's answer carries the approvals count: %s", v.raw)
	}
}

// The version covers exactly what the user may see: it changes with his own
// namespaces' reservations and with the inventory, never with another team's
// reservation alone (two users: alice of team-b and team-c, root over all).
func TestVersionFollowsWhatTheUserSees(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cfg := testConfig()
	alice0, root0 := pollVersion(t, s, "alice"), pollVersion(t, s, "root")
	if alice0.V == root0.V {
		t.Errorf("alice and root share a version %q; the administrator's covers more", alice0.V)
	}
	// Asked again, unchanged.
	if again := pollVersion(t, s, "alice"); again.V != alice0.V {
		t.Errorf("alice's version moved with nothing changed: %q then %q", alice0.V, again.V)
	}
	// Another team's reservation (team-a is nobody's but the administrator's),
	// seen once the listing cache has expired.
	s.kube.put(reservedAssignment("team-a", "theirs", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
	s.clk.Advance(cfg.SARCacheTTL)
	alice1, root1 := pollVersion(t, s, "alice"), pollVersion(t, s, "root")
	if alice1.V != alice0.V {
		t.Errorf("another team's reservation changed alice's version: %q then %q", alice0.V, alice1.V)
	}
	if root1.V == root0.V {
		t.Errorf("a new reservation left the administrator's version at %q", root0.V)
	}
	// Alice's own namespace: a new reservation, then a change of it.
	s.kube.put(reservedAssignment("team-b", "mine", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
	s.clk.Advance(cfg.SARCacheTTL)
	alice2 := pollVersion(t, s, "alice")
	if alice2.V == alice1.V {
		t.Errorf("alice's own reservation left her version at %q", alice1.V)
	}
	mine := s.kube.get("team-b", "mine")
	mine.ResourceVersion = "7"
	s.kube.put(mine)
	s.clk.Advance(cfg.SARCacheTTL)
	alice3 := pollVersion(t, s, "alice")
	if alice3.V == alice2.V {
		t.Errorf("a change of alice's reservation left her version at %q", alice2.V)
	}
	// A namespace alice may only read (team-c) counts too.
	s.kube.put(reservedAssignment("team-c", "read", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
	s.clk.Advance(cfg.SARCacheTTL)
	alice4 := pollVersion(t, s, "alice")
	if alice4.V == alice3.V {
		t.Errorf("a reservation of a namespace alice reads left her version at %q", alice3.V)
	}
	// The inventory: a card appears in pool-a; every user sees it.
	mallory0 := pollVersion(t, s, "mallory")
	s.invr.mu.Lock()
	s.invr.slices = append(s.invr.slices, partitionedCards(driverA, "node-c", "SIM-A-80GB", 1)...)
	s.invr.mu.Unlock()
	s.clk.Advance(InventoryCacheTTL)
	if v := pollVersion(t, s, "alice"); v.V == alice4.V {
		t.Errorf("a new card left alice's version at %q", alice4.V)
	}
	if v := pollVersion(t, s, "mallory"); v.V == mallory0.V {
		t.Errorf("a new card left mallory's version at %q", mallory0.V)
	}
}

// An administrator's version covers the count of the Lifetime requests
// waiting, which the answer also carries for the bell; a user's answer never
// carries it (F6).
func TestVersionCoversTheApprovalsCount(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	root0 := pollVersion(t, s, "root")
	if root0.Approvals == nil || *root0.Approvals != 0 {
		t.Fatalf("the administrator's answer lacks the count at zero: %s", root0.raw)
	}
	waitingLifetimeRequest(s, "team-a", "wanted")
	s.clk.Advance(approvalsWaitingTTL)
	root1 := pollVersion(t, s, "root")
	if root1.V == root0.V || root1.Approvals == nil || *root1.Approvals != 1 {
		t.Errorf("one request waiting: version %q then %q, approvals %v", root0.V, root1.V, root1.Approvals)
	}
	if alice := pollVersion(t, s, "alice"); alice.Approvals != nil || strings.Contains(alice.raw, "approvals") {
		t.Errorf("a user's answer carries the approvals count: %s", alice.raw)
	}
}

// The cost of a poll: nothing is listed while the caches are fresh, for a
// user or an administrator; the lists are the pages' own, once per window.
func TestVersionListsNothingWhileTheCachesAreFresh(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	lists := func() int {
		s.kube.mu.Lock()
		defer s.kube.mu.Unlock()
		n := 0
		for _, c := range s.kube.listKinds {
			n += c
		}
		return n
	}
	pollVersion(t, s, "alice")
	pollVersion(t, s, "root")
	before, invBefore := lists(), s.invr.listCount()
	for range 5 {
		pollVersion(t, s, "alice")
		pollVersion(t, s, "root")
	}
	if n := lists() - before; n != 0 {
		t.Errorf("ten polls within the window listed %d times on the API", n)
	}
	if n := s.invr.listCount() - invBefore; n != 0 {
		t.Errorf("ten polls within the window read the inventory %d times", n)
	}
}

// An answer the caches cannot give is 503, plain: the script then stops.
func TestVersionUnavailableWhenTheListFails(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.kube.mu.Lock()
	s.kube.reservationsListErr = errors.New("api down")
	s.kube.mu.Unlock()
	rec := s.do(http.MethodGet, routeVersion, "alice", "Accept", "application/json")
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "<html") {
		t.Errorf("reservations unlistable: %d %q, want 503 plain", rec.Code, rec.Body.String())
	}
}
