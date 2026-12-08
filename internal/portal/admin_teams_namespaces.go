package portal

import (
	"net/http"
	"slices"
	"strings"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// The Teams and namespaces page (portal simplification, proposal 4): the
// Teams list and the Namespaces list in one, a row per team with its quota
// and, under it, the namespaces of the team, each with the form that sets its
// team, organisation and level. The writes are those of the namespace and the
// team detail pages, with their own routes, access re-checks and
// confirmations; this page only reads and draws them.

// routeAdminTeamsNamespaces is the page; the old list routes
// (routeAdminTeams, routeAdminNamespaces) answer 303 to it.
const routeAdminTeamsNamespaces = "/admin/teams-namespaces"

// tnGroup is a team row and its namespaces, or a group of namespaces without
// one (Title and Note then name the group).
type tnGroup struct {
	Team        *teamRow
	Title, Note string
	Namespaces  []namespaceRow
}

// adminTeamsNamespacesPage is the data of the page; Teams or NS is nil on the
// confirmation of a team change, which draws only NS.
type adminTeamsNamespacesPage struct {
	Teams  *adminTeamsPage
	NS     *adminNamespacesPage
	Groups []tnGroup
}

// groupNamespaces lays the namespaces under their team's row: the teams in
// the list's order, then the namespaces without a team, then those whose team
// the capped list of teams does not show.
func groupNamespaces(t *adminTeamsPage, n *adminNamespacesPage) []tnGroup {
	var rows []namespaceRow
	if n != nil {
		rows = n.Rows.Rows
	}
	byTeam := map[string][]namespaceRow{}
	for _, r := range rows {
		byTeam[r.Team] = append(byTeam[r.Team], r)
	}
	var groups []tnGroup
	if t != nil {
		for i := range t.Rows.Rows {
			team := &t.Rows.Rows[i]
			groups = append(groups, tnGroup{Team: team, Namespaces: byTeam[team.Name]})
			delete(byTeam, team.Name)
		}
	}
	if rs := byTeam[""]; len(rs) > 0 {
		groups = append(groups, tnGroup{Title: "No team", Note: "no GPU access until a cluster administrator gives them a team", Namespaces: rs})
		delete(byTeam, "")
	}
	var rest []namespaceRow
	for _, rs := range byTeam {
		rest = append(rest, rs...)
	}
	if len(rest) > 0 {
		slices.SortFunc(rest, func(a, b namespaceRow) int { return strings.Compare(a.Name, b.Name) })
		groups = append(groups, tnGroup{Title: "Teams not listed above", Note: "the list of teams is capped", Namespaces: rest})
	}
	return groups
}

func (s *Server) handleAdminTeamsNamespacesPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	ctx := r.Context()
	td, err := s.readTeams(ctx)
	if err != nil {
		s.log.Error("reading the teams failed", "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	inv, ok := s.inventoryView(w, r)
	if !ok {
		return
	}
	ns, err := s.namespacesPage(ctx, id)
	if err != nil {
		s.refuseUnavailable(w, r)
		return
	}
	page := &adminTeamsNamespacesPage{Teams: teamsPage(td, inv), NS: ns}
	page.Groups = groupNamespaces(page.Teams, ns)
	s.renderTeamsNamespaces(w, r, id, page)
}

// renderTeamsNamespaces draws the page, with "Teams and namespaces" the
// current entry of the menu.
func (s *Server) renderTeamsNamespaces(w http.ResponseWriter, r *http.Request, id auth.Identity, page *adminTeamsNamespacesPage) {
	data, ok := s.adminPage(w, r, id, "teams")
	if !ok {
		return
	}
	data.AdminTN = page
	s.render(w, r, "admin_teams_namespaces", data)
}

// redirectTo answers an old page's route with 303 to where its content is
// now (a path, with the anchor of the part it led to), so old links and
// bookmarks work.
func redirectTo(to string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, to, http.StatusSeeOther)
	}
}
