package portal

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// TestOldTeamsAndNamespacesRoutesRedirect: the old list routes answer 303 to
// the new page, with the anchor of the part they led to, so old links and
// bookmarks work; a user gets the refusal of every Admin route, and the
// anchors exist on the new page.
func TestOldTeamsAndNamespacesRoutesRedirect(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	for old, anchor := range map[string]string{routeAdminTeams: "teams", routeAdminNamespaces: "namespaces"} {
		rec := s.do(http.MethodGet, old, "root")
		if want := routeAdminTeamsNamespaces + "#" + anchor; rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != want {
			t.Errorf("GET %s: %d %q, want 303 to %s", old, rec.Code, rec.Header().Get("Location"), want)
		}
		if rec := s.do(http.MethodGet, old, "alice"); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s as a user: %d, want 404", old, rec.Code)
		}
		if body := s.do(http.MethodGet, routeAdminTeamsNamespaces, "root").Body.String(); !strings.Contains(body, `id="`+anchor+`"`) {
			t.Errorf("the page has no anchor %s", anchor)
		}
	}
	if rec := s.do(http.MethodGet, routeAdminTeamsNamespaces, "alice"); rec.Code != http.StatusNotFound {
		t.Errorf("GET %s as a user: %d, want 404", routeAdminTeamsNamespaces, rec.Code)
	}
}

// TestTeamsAndNamespacesNestsNamespacesUnderTheirTeam: a team row with its
// quota, its namespaces under it with their forms (the write routes of the
// namespace pages), and the namespaces without a team in their own group
// after the teams.
func TestTeamsAndNamespacesNestsNamespacesUnderTheirTeam(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	body := s.do(http.MethodGet, routeAdminTeamsNamespaces, "root").Body.String()
	at := func(marker string) int {
		t.Helper()
		i := strings.Index(body, marker)
		if i < 0 {
			t.Fatalf("the page lacks %s:\n%s", marker, mainContent(body))
		}
		return i
	}
	if !(at(`<tr id="team-team-a">`) < at(`<tr id="ns-team-a">`) && at(`<tr id="ns-team-a">`) < at(`<tr id="team-team-b">`) &&
		at(`<tr id="team-team-c">`) < at(`<th scope="rowgroup"`) && at(`<th scope="rowgroup"`) < at(`<tr id="ns-other">`)) {
		t.Errorf("rows out of order: teams, their namespaces under them, then the namespaces without a team:\n%s", mainContent(body))
	}
	if !strings.Contains(body, `<form method="post" action="/admin/namespaces/team-a"`) {
		t.Error("the namespace form does not post to the namespace route")
	}
	if row := regexp1(t, body, `(?s)<tr id="team-team-a">.*?</tr>`); !strings.Contains(textOf(row), "60 GB of") {
		t.Errorf("the quota is not on the team row: %s", textOf(row))
	}
}

// TestTeamsAndNamespacesHasNoDuplicateId: a namespace named like a team (the
// fixture's team-a) must not give a form field the id of the team's row, or
// the label of the field would point at the row.
func TestTeamsAndNamespacesHasNoDuplicateId(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	body := s.do(http.MethodGet, routeAdminTeamsNamespaces, "root").Body.String()
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`\sid="([^"]+)"`).FindAllStringSubmatch(body, -1) {
		if seen[m[1]] {
			t.Errorf("the id %q is used twice", m[1])
		}
		seen[m[1]] = true
	}
	if !strings.Contains(body, `<label for="nsteam-team-a">Team of team-a</label>`) || !strings.Contains(body, `id="nsteam-team-a"`) {
		t.Error("the team field of a namespace is not labelled by its own id")
	}
}
