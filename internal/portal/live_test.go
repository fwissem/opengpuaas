package portal

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

// segment is the part of a version: 0 the inventory's, 1 the reservations',
// 2 an administrator's approvals count.
func (v versionAnswer) segment(i int) string { return strings.Split(v.V, ".")[i] }

// putInv stores ga in the cluster behind the inventory, whose build lists
// every reservation (the version reads that list): a replacement by
// namespace and name, else an addition.
func putInv(s testServer, ga *v1alpha1.GPUReservation) {
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	for i := range s.invr.assignments {
		if a := &s.invr.assignments[i]; a.Namespace == ga.Namespace && a.Name == ga.Name {
			*a = *ga.DeepCopy()
			return
		}
	}
	s.invr.assignments = append(s.invr.assignments, *ga.DeepCopy())
}

// getInv is a copy of the reservation ns/name behind the inventory.
func getInv(s testServer, ns, name string) *v1alpha1.GPUReservation {
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	for i := range s.invr.assignments {
		if a := &s.invr.assignments[i]; a.Namespace == ns && a.Name == name {
			return a.DeepCopy()
		}
	}
	return nil
}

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
	// A page fills the caches the poll reads (TestVersionPollFillsNoUserCache).
	s.do(http.MethodGet, routeNamespacesPage, "alice")
	s.do(http.MethodGet, routeInventory, "root")
	putInv(s, reservedAssignment("team-a", "first", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
	s.srv.inventory.Expire()
	alice0, root0 := pollVersion(t, s, "alice"), pollVersion(t, s, "root")
	if alice0.segment(1) == root0.segment(1) {
		t.Errorf("alice and root share the reservations part of %q; the administrator's covers more", alice0.V)
	}
	// Asked again, unchanged.
	if again := pollVersion(t, s, "alice"); again.V != alice0.V {
		t.Errorf("alice's version moved with nothing changed: %q then %q", alice0.V, again.V)
	}
	// Another team's reservation (team-a is nobody's but the administrator's),
	// seen once the listing cache has expired.
	putInv(s, reservedAssignment("team-a", "theirs", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
	s.clk.Advance(cfg.SARCacheTTL)
	alice1, root1 := pollVersion(t, s, "alice"), pollVersion(t, s, "root")
	if alice1.segment(1) != alice0.segment(1) {
		t.Errorf("another team's reservation changed alice's reservations part: %q then %q", alice0.V, alice1.V)
	}
	if root1.V == root0.V {
		t.Errorf("a new reservation left the administrator's version at %q", root0.V)
	}
	// Alice's own namespace: a new reservation, then a change of it.
	putInv(s, reservedAssignment("team-b", "mine", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
	s.clk.Advance(cfg.SARCacheTTL)
	alice2 := pollVersion(t, s, "alice")
	if alice2.V == alice1.V {
		t.Errorf("alice's own reservation left her version at %q", alice1.V)
	}
	// A write that changes nothing the pages show (a new resourceVersion
	// alone) moves nothing; a phase change does.
	mine := getInv(s, "team-b", "mine")
	mine.ResourceVersion = "7"
	putInv(s, mine)
	s.clk.Advance(cfg.SARCacheTTL)
	if v := pollVersion(t, s, "alice"); v.V != alice2.V {
		t.Errorf("a resourceVersion alone moved alice's version: %q then %q", alice2.V, v.V)
	}
	mine.Status.Phase = v1alpha1.PhaseExpired
	putInv(s, mine)
	s.clk.Advance(cfg.SARCacheTTL)
	alice3 := pollVersion(t, s, "alice")
	if alice3.V == alice2.V {
		t.Errorf("a phase change of alice's reservation left her version at %q", alice2.V)
	}
	// A namespace alice may only read (team-c) counts too.
	putInv(s, reservedAssignment("team-c", "read", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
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

// The controller writes status.usage every activity interval for every
// measured reservation: the figures (peak, average, GPU seconds, sampledAt)
// move no version, or every page of figures would reload each interval.
// What the pages show as a state does: the phase, the device, the usage
// state (unknown, idle since, release scheduled), a deletion, the waiting
// place, the Lifetime approval and its condition, and the spec (generation).
func TestVersionIgnoresTheUsageFigures(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cfg := testConfig()
	now := s.clk.Now()
	ga := reservedAssignment("team-b", "measured", now.Add(-time.Hour), now.Add(time.Hour))
	ga.Status.Usage = &v1alpha1.GPUReservationUsage{}
	putInv(s, ga)
	s.do(http.MethodGet, routeNamespacesPage, "alice")
	last := pollVersion(t, s, "alice").V
	// put stores a change of the reservation as the controller's status
	// write would and moves the caches past their window.
	put := func(change func(ga *v1alpha1.GPUReservation)) {
		ga = getInv(s, "team-b", "measured")
		change(ga)
		rv, _ := strconv.Atoi(ga.ResourceVersion)
		ga.ResourceVersion = strconv.Itoa(rv + 1)
		putInv(s, ga)
		s.clk.Advance(cfg.SARCacheTTL)
	}
	same := func(what string, change func(ga *v1alpha1.GPUReservation)) {
		put(change)
		if v := pollVersion(t, s, "alice").V; v != last {
			t.Errorf("%s moved the version: %q then %q", what, last, v)
		}
		last = pollVersion(t, s, "alice").V
	}
	moves := func(what string, change func(ga *v1alpha1.GPUReservation)) {
		put(change)
		v := pollVersion(t, s, "alice").V
		if v == last {
			t.Errorf("%s left the version at %q", what, last)
		}
		last = v
	}
	peak, avg := int32(80), int32(40)
	same("the usage figures", func(ga *v1alpha1.GPUReservation) {
		at := metav1.NewTime(s.clk.Now())
		ga.Status.Usage.PeakGPUPercent, ga.Status.Usage.AverageGPUPercent = &peak, &avg
		ga.Status.Usage.GPUSeconds, ga.Status.Usage.ObservedSeconds = 600, 1200
		ga.Status.Usage.SampledAt, ga.Status.Usage.LastActivity = &at, &at
		q := resource.MustParse("10Gi")
		ga.Status.Usage.PeakMemory, ga.Status.Usage.SuggestedSize = &q, &q
	})
	same("another sample", func(ga *v1alpha1.GPUReservation) {
		at := metav1.NewTime(s.clk.Now())
		ga.Status.Usage.SampledAt = &at
		ga.Status.Usage.GPUSeconds = 610
	})
	moves("idle since", func(ga *v1alpha1.GPUReservation) {
		at := metav1.NewTime(s.clk.Now())
		ga.Status.Usage.IdleSince = &at
	})
	flag := func(status metav1.ConditionStatus) func(ga *v1alpha1.GPUReservation) {
		return func(ga *v1alpha1.GPUReservation) {
			at := metav1.NewTime(s.clk.Now())
			ga.Status.Usage.SampledAt = &at
			meta.SetStatusCondition(&ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionIdle, Status: status, Reason: "Test"})
		}
	}
	put(flag(metav1.ConditionFalse))
	last = pollVersion(t, s, "alice").V
	moves("the idle flag, idle since the same time", flag(metav1.ConditionTrue))
	same("another sample of a flagged reservation", flag(metav1.ConditionTrue))
	other := reservedAssignment("team-a", "theirs", now.Add(-time.Hour), now.Add(time.Hour))
	other.Status.Usage = &v1alpha1.GPUReservationUsage{}
	for _, status := range []metav1.ConditionStatus{metav1.ConditionFalse, metav1.ConditionTrue} {
		flag(status)(other)
		putInv(s, other)
		same("the idle flag of a namespace alice does not see", func(*v1alpha1.GPUReservation) {})
	}
	moves("the device", func(ga *v1alpha1.GPUReservation) { ga.Status.Device = "card-1-part-2" })
	moves("the phase", func(ga *v1alpha1.GPUReservation) { ga.Status.Phase = v1alpha1.PhaseExpired })
	moves("a deletion", func(ga *v1alpha1.GPUReservation) {
		at := metav1.NewTime(s.clk.Now())
		ga.DeletionTimestamp = &at
	})
	moves("the waiting place", func(ga *v1alpha1.GPUReservation) {
		ga.Status.Waiting = &v1alpha1.GPUReservationWaiting{Position: 2, Length: 3}
	})
	moves("the Lifetime condition", func(ga *v1alpha1.GPUReservation) {
		ga.Spec.Kind = v1alpha1.KindLifetime
		ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionLifetime,
			Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonAwaitingApproval})
	})
	moves("the approval", func(ga *v1alpha1.GPUReservation) {
		ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "root"}
	})
	moves("the spec (generation)", func(ga *v1alpha1.GPUReservation) { ga.Generation++ })
	// The pods using it are events, not a periodic write: their count counts.
	moves("the consumers", func(ga *v1alpha1.GPUReservation) { ga.Status.Consumers = append(ga.Status.Consumers, "pod-3") })
}

// An administrator's version covers the count of the Lifetime requests
// waiting, which the answer also carries for the bell; a user's answer never
// carries it (F6).
func TestVersionCoversTheApprovalsCount(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.do(http.MethodGet, routeInventory, "root")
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
	reader := s.srv.namespaces.reader.(*fakeReader)
	nsLists := func() int {
		reader.mu.Lock()
		defer reader.mu.Unlock()
		return reader.lists
	}
	// The pages fill the caches; the polls read them.
	s.do(http.MethodGet, routeNamespacesPage, "alice")
	s.do(http.MethodGet, routeInventory, "root")
	pollVersion(t, s, "alice")
	pollVersion(t, s, "root")
	before, invBefore, nsBefore, sarBefore := lists(), s.invr.listCount(), nsLists(), s.sar.count()
	for range 5 {
		pollVersion(t, s, "alice")
		pollVersion(t, s, "root")
	}
	if n := lists() - before; n != 0 {
		t.Errorf("ten polls within the window listed %d times on the API", n)
	}
	if n, m := nsLists()-nsBefore, s.sar.count()-sarBefore; n != 0 || m != 0 {
		t.Errorf("ten polls within the window listed the namespaces %d times and made %d access reviews", n, m)
	}
	if n := s.invr.listCount() - invBefore; n != 0 {
		t.Errorf("ten polls within the window read the inventory %d times", n)
	}
}

// An answer the shared caches cannot give (the inventory, whose build lists
// the reservations) is 503, plain: the script then stops.
func TestVersionUnavailableWhenTheListFails(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.invr.mu.Lock()
	s.invr.listErr = errors.New("api down")
	s.invr.mu.Unlock()
	rec := s.do(http.MethodGet, routeVersion, "alice", "Accept", "application/json")
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "<html") {
		t.Errorf("reservations unlistable: %d %q, want 503 plain", rec.Code, rec.Body.String())
	}
}

// The poll reads the per-user caches and never fills them (security review
// M1: a listing is up to 100 namespaces and 200 access reviews wide): a poll
// with a cold cache lists no namespace and makes no review, a page fills
// them, and past their window the poll still follows the namespaces the
// last warm answer knew, again without a list or a review.
func TestVersionPollFillsNoUserCache(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cfg := testConfig()
	reader := s.srv.namespaces.reader.(*fakeReader)
	nsLists := func() int {
		reader.mu.Lock()
		defer reader.mu.Unlock()
		return reader.lists
	}
	putInv(s, reservedAssignment("team-b", "mine", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
	l0, r0 := nsLists(), s.sar.count()
	cold := pollVersion(t, s, "alice")
	if n, m := nsLists()-l0, s.sar.count()-r0; n != 0 || m != 0 {
		t.Errorf("a cold poll listed the namespaces %d times and made %d access reviews", n, m)
	}
	s.do(http.MethodGet, routeNamespacesPage, "alice")
	warm := pollVersion(t, s, "alice")
	if warm.V == cold.V {
		t.Errorf("a warm poll answers the cold answer %q: alice's reservation is not covered", cold.V)
	}
	s.clk.Advance(cfg.SARCacheTTL)
	l1, r1 := nsLists(), s.sar.count()
	if v := pollVersion(t, s, "alice"); v.V != warm.V {
		t.Errorf("past the window the version moved with nothing changed: %q then %q", warm.V, v.V)
	}
	mine := getInv(s, "team-b", "mine")
	mine.Status.Phase = v1alpha1.PhaseExpired
	putInv(s, mine)
	s.clk.Advance(cfg.SARCacheTTL)
	if v := pollVersion(t, s, "alice"); v.V == warm.V {
		t.Errorf("past the window the poll no longer follows alice's namespace: %q", v.V)
	}
	if n, m := nsLists()-l1, s.sar.count()-r1; n != 0 || m != 0 {
		t.Errorf("past the window the polls listed the namespaces %d times and made %d access reviews", n, m)
	}
	// The administrator too: past the window one access review confirms him
	// (R6 L3), and the version stays his.
	s.do(http.MethodGet, routeInventory, "root")
	root := pollVersion(t, s, "root")
	s.clk.Advance(cfg.SARCacheTTL)
	r2 := s.sar.count()
	if v := pollVersion(t, s, "root"); v.Approvals == nil || v.V != root.V || s.sar.count() != r2+1 {
		t.Errorf("past the window the administrator's poll answered %s (was %s) with %d reviews, want 1", v.raw, root.raw, s.sar.count()-r2)
	}
}

// The same for a team user (RULE 0 re-check, round 2): the namespace listing
// is still cached but its access reviews are not, so the poll follows the
// remembered namespaces; polling alone must not keep them past liveSetTTL.
func TestVersionPollNamespaceFallbackEnds(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cfg := testConfig()
	putInv(s, reservedAssignment("team-b", "mine", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(24*time.Hour)))
	cold := pollVersion(t, s, "alice")
	s.do(http.MethodGet, routeNamespacesPage, "alice")
	warm := pollVersion(t, s, "alice")
	if warm.V == cold.V {
		t.Fatalf("a warm poll answers the cold answer %q: alice's reservation is not covered", cold.V)
	}
	ns := s.srv.namespaces
	l, ok := ns.Cached(alice)
	if !ok {
		t.Fatal("the page left no namespace listing")
	}
	key := ns.lastKeys.Load().Team + "\x00" + alice.Key()
	keep := func() { ns.cache.Set(key, listing{namespaces: l.Namespaces, capped: l.Capped}) }
	for elapsed := time.Duration(0); elapsed <= liveSetTTL+cfg.SARCacheTTL; elapsed += cfg.SARCacheTTL {
		s.clk.Advance(cfg.SARCacheTTL)
		keep()
		pollVersion(t, s, "alice")
	}
	keep()
	if v := pollVersion(t, s, "alice"); v.V != cold.V {
		t.Errorf("polling alone kept alice's namespaces past liveSetTTL: %q, cold %q", v.V, cold.V)
	}
}

// An answer the poll took from the user's remembered one is not remembered
// again (RULE 0 re-check, M1): polling every step keeps no administrator
// answer alive past liveSetTTL after the last fresh one.
func TestVersionPollFallbackEnds(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cfg := testConfig()
	s.do(http.MethodGet, routeInventory, "root")
	if v := pollVersion(t, s, "root"); v.Approvals == nil {
		t.Fatalf("a warm administrator's poll carries no approvals: %s", v.raw)
	}
	s.sar.revoke(rule{"group:portal-admins", auth.AdminVerb, auth.APIGroup, "gpureservations", "admin", ""})
	for elapsed := time.Duration(0); elapsed <= liveSetTTL+cfg.SARCacheTTL; elapsed += cfg.SARCacheTTL {
		s.clk.Advance(cfg.SARCacheTTL)
		pollVersion(t, s, "root")
	}
	if v := pollVersion(t, s, "root"); v.Approvals != nil {
		t.Errorf("polling alone kept the administrator's answer past liveSetTTL: %s", v.raw)
	}
}

// A namespace without a team is listed but shows no reservation (decision
// 44): its reservations move no version (N1).
func TestVersionIgnoresNoTeamNamespaces(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cfg := testConfig()
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, rule{"alice", "list", auth.APIGroup, "gpureservations", "", "other"})
	s.sar.mu.Unlock()
	s.do(http.MethodGet, routeNamespacesPage, "alice")
	list, err := s.srv.namespaces.UserNamespaces(t.Context(), alice)
	if err != nil || !slices.ContainsFunc(list, func(n Namespace) bool { return n.Name == "other" && n.NoTeam }) {
		t.Fatalf("other is not listed without a team: %+v, %v", list, err)
	}
	v0 := pollVersion(t, s, "alice")
	// Pending, holding no device: the inventory's slices do not move.
	stray := reservedAssignment("other", "stray", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour))
	stray.Status = v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhasePending}
	putInv(s, stray)
	s.clk.Advance(cfg.SARCacheTTL)
	if v := pollVersion(t, s, "alice"); v.V != v0.V {
		t.Errorf("a reservation of a namespace without a team moved the version: %q then %q", v0.V, v.V)
	}
}

// The page carries its own version as the body's data-live (code review 4):
// the script's baseline is the page's, so a change between the render and
// the first poll reloads the page; with nothing changed the first poll
// answers the page's version and reloads nothing.
func TestPageCarriesItsVersion(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cfg := testConfig()
	putInv(s, reservedAssignment("team-b", "mine", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
	body := s.do(http.MethodGet, routeNamespacesPage, "alice").Body.String()
	m := regexp.MustCompile(`<body data-live="([0-9a-f.]+)">`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("My reservations carries no version:\n%s", body[:min(len(body), 1500)])
	}
	if v := pollVersion(t, s, "alice"); v.V != m[1] {
		t.Errorf("the first poll answers %q, the page carried %q: a reload for nothing", v.V, m[1])
	}
	mine := getInv(s, "team-b", "mine")
	mine.Status.Phase = v1alpha1.PhaseExpired
	putInv(s, mine)
	s.clk.Advance(cfg.SARCacheTTL)
	if v := pollVersion(t, s, "alice"); v.V == m[1] {
		t.Errorf("a change after the render leaves the poll at the page's version %q", m[1])
	}
	// An administrator's page carries his, approvals count included.
	root := s.do(http.MethodGet, routeAdmin, "root").Body.String()
	m = regexp.MustCompile(`<body data-live="([0-9a-f.]+)">`).FindStringSubmatch(root)
	if m == nil || strings.Count(m[1], ".") != 2 {
		t.Fatalf("Reservations carries no administrator's version: %v", m)
	}
	if v := pollVersion(t, s, "root"); v.V != m[1] {
		t.Errorf("the administrator's first poll answers %q, the page carried %q", v.V, m[1])
	}
}

// Final campaign, R6 L3: the remembered answer never grants the administrator
// reading. Once the right is withdrawn and the cached review is stale, the
// next poll is the non-admin answer, not 30 minutes later.
func TestVersionPollDropsAWithdrawnAdmin(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cfg := testConfig()
	s.do(http.MethodGet, routeInventory, "root")
	if v := pollVersion(t, s, "root"); v.Approvals == nil {
		t.Fatalf("a warm administrator's poll carries no approvals: %s", v.raw)
	}
	s.sar.revoke(rule{"group:portal-admins", auth.AdminVerb, auth.APIGroup, "gpureservations", "admin", ""})
	s.clk.Advance(cfg.SARCacheTTL + time.Second)
	if v := pollVersion(t, s, "root"); v.Approvals != nil {
		t.Errorf("a withdrawn administrator's poll still carries the approvals: %s", v.raw)
	}
}
