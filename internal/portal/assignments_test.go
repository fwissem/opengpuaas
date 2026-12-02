package portal

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/internal/teams"
)

// TestRenewProposalKeepsCurrentDuration (review Go M1): the Renew form never
// proposes less than the current spec.duration, so submitting it as it is
// never shortens a reservation (here a level without a default); when the
// level's maximum was lowered below the current duration, Renew is not
// offered and the page says why.
func TestRenewProposalKeepsCurrentDuration(t *testing.T) {
	t.Parallel()
	t.Run("no default", func(t *testing.T) {
		t.Parallel()
		s := newTestServer(t)
		now := s.clk.Now()
		s.kube.mu.Lock()
		delete(s.kube.params.Data, "timedDefault.default")
		s.kube.mu.Unlock()
		s.kube.put(reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(47*time.Hour))) // 48h
		body := s.do("GET", "/namespaces", "alice").Body.String()
		if !strings.Contains(body, `action="/namespaces/team-b/assignments/long/renew"`) || !strings.Contains(body, `name="duration" value="48h"`) {
			t.Errorf("the Renew form does not propose the current 48h:\n%s", body)
		}
	})
	t.Run("maximum lowered", func(t *testing.T) {
		t.Parallel()
		s := newTestServer(t)
		now := s.clk.Now()
		s.kube.mu.Lock()
		s.kube.namespaces["team-b"].Labels[teams.DefaultLevelKey] = "gold" // at most 12h
		s.kube.mu.Unlock()
		s.kube.put(reservedAssignment("team-b", "over", now.Add(-time.Hour), now.Add(19*time.Hour))) // 20h
		body := s.do("GET", "/namespaces", "alice").Body.String()
		if strings.Contains(body, `action="/namespaces/team-b/assignments/over/renew"`) {
			t.Error("Renew is offered above the lowered maximum")
		}
		if want := "The maximum of level gold was lowered: it keeps its end date and cannot be extended."; !strings.Contains(body, want) {
			t.Errorf("the page lacks %q:\n%s", want, body)
		}
	})
}

// TestNamespacesPageReadsOncePerRequest: the API calls of My namespaces do
// not grow with the number of the user's namespaces, and every namespace is
// still shown with its assignments.
func TestNamespacesPageReadsOncePerRequest(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	const extra = 30
	s.sar.mu.Lock()
	reader := s.srv.namespaces.reader.(*fakeReader)
	reader.mu.Lock()
	for i := range extra {
		ns := fmt.Sprintf("many-%02d", i)
		reader.namespaces = append(reader.namespaces, namespace(ns, teamed(ns)))
		s.kube.mu.Lock()
		s.kube.namespaces[ns] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: teamed(ns)}}
		s.kube.mu.Unlock()
		s.sar.rules = append(s.sar.rules,
			rule{"alice", "list", "", "pods", "", ns},
			rule{"alice", "list", "opengpuaas.io", "gpureservations", "", ns})
		s.kube.put(reservedAssignment(ns, "mine", now.Add(-time.Hour), now.Add(5*time.Hour)))
	}
	reader.mu.Unlock()
	s.sar.mu.Unlock()
	// The maximum of a namespace's level is read from the namespace object
	// (its level label) and the policy parameters (the annotation of 0.1 is
	// gone: decision 25).
	s.kube.mu.Lock()
	s.kube.namespaces["many-00"].Labels[teams.DefaultLevelKey] = "gold"
	s.kube.params.Data["timedDefault.gold"], s.kube.params.Data["timedMaximum.gold"] = "90m", "90m"
	s.kube.mu.Unlock()

	// The keys and the user's namespaces are cached across requests: warm
	// them, so that the counts are those of one request.
	if rec := s.do("GET", "/namespaces", "alice"); rec.Code != http.StatusOK {
		t.Fatalf("GET /namespaces: %d %s", rec.Code, rec.Body.String())
	}
	lists0, gets0 := s.kube.apiCalls()
	params0 := s.kube.paramReads()
	rec := s.do("GET", "/namespaces", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /namespaces: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for i := range extra {
		for _, want := range []string{fmt.Sprintf(`<section class="card" id="many-%02d">`, i), fmt.Sprintf(`id="many-%02d/mine"`, i)} {
			if !strings.Contains(body, want) {
				t.Fatalf("page lacks %q", want)
			}
		}
	}
	// team-b is writable and has a team: the page shows both.
	if !strings.Contains(body, `id="team-b"`) || !strings.Contains(body, "open, default pool") {
		t.Error("the page lost team-b or its quota")
	}
	if !strings.Contains(body, "Longest duration: 1h30m") {
		t.Error("the page lost the namespace's own maximum duration")
	}
	s.kube.mu.Lock()
	for _, o := range s.kube.listOpts[lists0:] {
		if o.LabelSelector != nil {
			t.Errorf("a list filtered by label %v: the annotations of the user's namespaces must not depend on it", o.LabelSelector)
		}
	}
	s.kube.mu.Unlock()
	lists1, gets1 := s.kube.apiCalls()
	// One list of the namespaces, one of the assignments, one of the GPUTeams.
	if lists := lists1 - lists0; lists > 3 {
		t.Errorf("GET /namespaces made %d lists for %d namespaces, want at most 3", lists, extra+2)
	}
	if gets := gets1 - gets0; gets > 1 {
		t.Errorf("GET /namespaces made %d gets for %d namespaces, want at most 1 (the policy parameters)", gets, extra+2)
	}
	if n := s.kube.paramReads() - params0; n != 1 {
		t.Errorf("GET /namespaces read the policy parameters %d times, want 1", n)
	}
}

// TestNamespacesShowWholeCards: a reservation of whole cards shows its card
// count where a slice shows its size, on the page and in the API.
func TestNamespacesShowWholeCards(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	ga := reservedAssignment("team-b", "two-cards", now.Add(-time.Hour), now.Add(5*time.Hour))
	two := int32(2)
	ga.Spec.Memory, ga.Spec.Cards = nil, &two
	s.kube.put(ga)
	body := s.do("GET", "/namespaces", "alice").Body.String()
	if !regexp.MustCompile(`<dt>Pool and size</dt><dd>[^<]+, 2 whole cards</dd>`).MatchString(body) {
		t.Errorf("the page does not show the cards:\n%s", mainContent(body))
	}
	api := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice").Body.String()
	if !strings.Contains(api, `"cards":2`) {
		t.Errorf("the API does not give the cards: %s", api)
	}
}

// TestNamespacesPageFewNamespaces: a user with few namespaces costs one get
// of each namespace and one list of its assignments, not the cluster-wide
// lists, and one list of the GPUTeams; the single-namespace API costs one
// namespace.
func TestNamespacesPageFewNamespaces(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, path := range []string{"/namespaces", "/api/v1/namespaces/team-b/assignments"} {
		if rec := s.do("GET", path, "alice"); rec.Code != http.StatusOK { // warms the caches
			t.Fatalf("GET %s: %d", path, rec.Code)
		}
	}
	for _, tc := range []struct {
		path        string
		lists, gets int
	}{
		// alice has team-b and team-c, and may list the assignments of both:
		// the namespaces and the policy parameters, an assignment list each
		// and the list of the GPUTeams.
		{"/namespaces", 3, 3},
		// The namespace, the policy parameters; its assignments.
		{"/api/v1/namespaces/team-b/assignments", 1, 2},
	} {
		lists0, gets0 := s.kube.apiCalls()
		if rec := s.do("GET", tc.path, "alice"); rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", tc.path, rec.Code)
		}
		lists1, gets1 := s.kube.apiCalls()
		if lists, gets := lists1-lists0, gets1-gets0; lists != tc.lists || gets != tc.gets {
			t.Errorf("GET %s made %d lists and %d gets, want %d and %d", tc.path, lists, gets, tc.lists, tc.gets)
		}
	}
}

// addUserNamespaces gives alice n more namespaces, each with a team and
// an assignment "res-NN"; alice may list the assignments in all but the
// first.
func addUserNamespaces(s testServer, n int) (names []string) {
	now := s.clk.Now()
	s.sar.mu.Lock()
	defer s.sar.mu.Unlock()
	reader := s.srv.namespaces.reader.(*fakeReader)
	reader.mu.Lock()
	defer reader.mu.Unlock()
	for i := range n {
		ns := fmt.Sprintf("tt-%02d", i)
		names = append(names, ns)
		reader.namespaces = append(reader.namespaces, namespace(ns, teamed(ns)))
		s.kube.mu.Lock()
		s.kube.namespaces[ns] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: teamed(ns)}}
		s.kube.mu.Unlock()
		s.sar.rules = append(s.sar.rules, rule{"alice", "list", "", "pods", "", ns})
		if i > 0 {
			s.sar.rules = append(s.sar.rules, rule{"alice", "list", "opengpuaas.io", "gpureservations", "", ns})
		}
		s.kube.put(reservedAssignment(ns, fmt.Sprintf("res-%02d", i), now.Add(-time.Hour), now.Add(5*time.Hour)))
	}
	return names
}

// TestNamespacesPageListFailures: a failed assignment list shows its problem
// on the namespaces whose
// assignments the user may list only, and a namespace whose assignments the
// user may not list shows none of them; with few namespaces and with many.
func TestNamespacesPageListFailures(t *testing.T) {
	t.Parallel()
	const (
		assignmentsProblem = "The assignments of this namespace cannot be read now."
	)
	for _, extra := range []int{2, 10} {
		for _, tc := range []struct {
			name                    string
			reservedErr             error
			wantAssignmentsProblems int
		}{
			// team-b and team-c, and the extra ones; the first extra one is
			// not listable.
			{name: "no failure"},
			{name: "assignment list fails", reservedErr: errors.New("assignment boom"), wantAssignmentsProblems: extra + 1},
		} {
			t.Run(fmt.Sprintf("%d namespaces, %s", extra, tc.name), func(t *testing.T) {
				t.Parallel()
				s := newTestServer(t)
				addUserNamespaces(s, extra)
				s.kube.mu.Lock()
				s.kube.reservationsListErr = tc.reservedErr
				s.kube.mu.Unlock()
				rec := s.do("GET", "/namespaces", "alice")
				if rec.Code != http.StatusOK {
					t.Fatalf("GET /namespaces: %d", rec.Code)
				}
				body := rec.Body.String()
				if n := strings.Count(body, assignmentsProblem); n != tc.wantAssignmentsProblems {
					t.Errorf("%d assignment problems, want %d", n, tc.wantAssignmentsProblems)
				}
				if strings.Contains(body, "tt-00/res-00") {
					t.Error("the assignment of a namespace the user may not list is shown")
				}
				if tc.reservedErr == nil && !strings.Contains(body, `id="tt-01/res-01"`) {
					t.Error("the assignment of a listable namespace is missing")
				}
			})
		}
	}
}

// TestNamespacesPageManyReadsAreShared: above namespaceGetMax the
// cluster-wide lists are reused for a short while by every page, so two loads
// make one set of lists; a write, or the end of the time, drops them.
func TestNamespacesPageManyReadsAreShared(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	addUserNamespaces(s, namespaceGetMax+2)
	load := func() int {
		t.Helper()
		lists0, _ := s.kube.apiCalls()
		if rec := s.do("GET", "/namespaces", "alice"); rec.Code != http.StatusOK {
			t.Fatalf("GET /namespaces: %d", rec.Code)
		}
		lists1, _ := s.kube.apiCalls()
		return lists1 - lists0
	}
	if n := load(); n != 3 {
		t.Fatalf("the first load made %d lists, want 3", n)
	}
	// The list of the GPUTeams is the one read of each page.
	if n := load(); n != 1 {
		t.Errorf("a second load within the time made %d lists, want 1", n)
	}
	s.clk.Advance(s.srv.cfg.SARCacheTTL + time.Second)
	if n := load(); n != 3 {
		t.Errorf("a load after the time made %d lists, want 3", n)
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20480Mi", "2h", "fresh-gpu"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /assign: %d %s", rec.Code, rec.Body.String())
	}
	if n := load(); n != 3 {
		t.Errorf("a load after a write made %d lists, want 3", n)
	}
	if body := s.do("GET", "/namespaces", "alice").Body.String(); !strings.Contains(body, `id="team-b/fresh-gpu"`) {
		t.Error("the page does not show the assignment just made")
	}
}

// TestAssignReadsPolicyParametersOnce: a write that shows the form again or
// creates the assignment reads the parameters, the namespace and the GPUTeams
// once: the fresh team check and the form share what it read.
func TestAssignReadsPolicyParametersOnce(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	params0 := s.kube.paramReads()
	_, gets0 := s.kube.apiCalls()
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20480Mi", "2h", "my-gpu"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /assign: %d %s", rec.Code, rec.Body.String())
	}
	if n := s.kube.paramReads() - params0; n != 1 {
		t.Errorf("POST /assign read the policy parameters %d times, want 1", n)
	}
	// The parameters and the namespace: no other Get.
	if _, gets1 := s.kube.apiCalls(); gets1-gets0 != 2 {
		t.Errorf("POST /assign made %d gets, want 2", gets1-gets0)
	}
	s.kube.mu.Lock()
	teamLists := s.kube.listKinds["*v1alpha1.GPUTeamList/"]
	s.kube.mu.Unlock()
	if teamLists != 1 {
		t.Errorf("POST /assign listed the GPUTeams %d times, want 1", teamLists)
	}
}

// paramReads counts the reads of the policy parameters so far.
func (k *fakeKube) paramReads() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.paramGets
}
