package portal

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Routes of the Settings page. Both are GET and change nothing: the portal
// never writes its own configuration, a cluster administrator applies the
// change the preview ends with.
const (
	routeAdminSettings        = "/admin/settings"
	routeAdminSettingsPreview = "/admin/settings/preview"
)

// settingsRowCap bounds the rows of each table of the Settings preview.
const settingsRowCap = 500

// bounded is the first settingsRowCap rows of a table and the full count.
type bounded[T any] struct {
	Total int
	Rows  []T
}

func newBounded[T any](all []T) bounded[T] {
	return bounded[T]{Total: len(all), Rows: all[:min(len(all), settingsRowCap)]}
}

// Capped tells that rows were left out.
func (b bounded[T]) Capped() bool { return b.Total > len(b.Rows) }

// Cap is the most rows shown.
func (b bounded[T]) Cap() int { return settingsRowCap }

// settingsMove is a namespace whose team or organisation would change; From
// and To read "no team" or "team / organisation".
type settingsMove struct{ Namespace, From, To string }

// moveTable is one table of namespaces that move.
type moveTable struct {
	ID, Title string
	bounded[settingsMove]
}

// settingsFlag is a reservation that would turn TeamAccess False.
type settingsFlag struct{ Namespace, Name, Team, NewTeam, Reason string }

// settingsOrphan is a GPUTeam whose team would match no namespace.
type settingsOrphan struct {
	Name, Team string
	Namespaces int
}

// settingsPreview is the effect of candidate keys on the namespaces, the
// GPUTeams and the reservations.
type settingsPreview struct {
	// Teams, WithTeam and WithoutTeam count under the candidate keys.
	Teams, WithTeam, WithoutTeam int
	// Moves are the tables of namespaces that change team, lose, gain a
	// team or change organisation.
	Moves   []moveTable
	Orphans bounded[settingsOrphan]
	Flagged bounded[settingsFlag]
	// Patch is the command for the operator install, Overlay the lines for
	// a Kustomize install, in the data of ConfigMapName.
	Patch, Overlay, ConfigMapName string
}

// adminSettingsPage is the data of the Settings page and its preview.
type adminSettingsPage struct {
	// TeamKey and OrgKey are the keys in force; OrgKey is "" when
	// organisations are off.
	TeamKey, OrgKey string
	// Teams, WithTeam and WithoutTeam count the teams and the namespaces
	// under those keys.
	Teams, WithTeam, WithoutTeam int
	// CandTeam and CandOrg fill the form: the keys in force, or the
	// candidate keys asked for.
	CandTeam, CandOrg string
	// Problem says why the candidate keys are refused.
	Problem string
	Preview *settingsPreview
	// NewPoolsDefault is the setting "new pools are default", read only
	// (NewPoolsKnown false: the policy parameters cannot be read). Patch and
	// Overlay are the command and the overlay line that set the other value.
	NewPoolsDefault, NewPoolsKnown bool
	NewPoolsPatch, NewPoolsOverlay string
	// Idle is the read-only block of the idle settings.
	Idle idleSettingsView
}

// idleSetting fills the idle block from the parameters and the
// reservations the controller published usage on. A failed list leaves the
// source unknown; the page stands.
func (s *Server) idleSetting(ctx context.Context, params map[string]string, page *adminSettingsPage) {
	var list v1alpha1.GPUReservationList
	err := s.kube.List(ctx, &list)
	page.Idle = idleSettings(params, list.Items)
	if err != nil {
		s.log.Warn("listing the reservations failed; the activity source is not shown", "error", err)
		page.Idle.Source, page.Idle.SourceClass = "Not known: the reservations cannot be read now", ""
	}
}

// newPoolsSetting fills the read-only setting "new pools are default" from
// the policy parameters, as the controller reads it: absent is default. The
// portal never writes it (decision 19): the page shows the command that does.
func (s *Server) newPoolsSetting(params map[string]string, page *adminSettingsPage) {
	page.NewPoolsKnown = params != nil
	page.NewPoolsDefault = params == nil || params[teams.ParamNewPoolsDefault] != "false"
	other := strconv.FormatBool(!page.NewPoolsDefault)
	page.NewPoolsPatch = `oc patch opengpuaas cluster --type merge -p '{"spec":{"newPoolsDefault":` + other + `}}'`
	page.NewPoolsOverlay = teams.ParamNewPoolsDefault + ": " + strconv.Quote(other)
}

// settingsNamespaces reads the policy parameters once, the keys in force
// (and the parameters, nil when not readable) and every namespace's metadata,
// or writes the error response.
func (s *Server) settingsNamespaces(
	w http.ResponseWriter, r *http.Request,
) (teams.Keys, map[string]string, []metav1.ObjectMeta, bool) {
	params, perr := s.readParams(r.Context())
	keys, err := s.keysOf(params, perr)
	if err != nil {
		s.log.Error("the team label keys cannot be read", "error", err)
		s.refuseUnavailable(w, r)
		return teams.Keys{}, nil, nil, false
	}
	list := namespaceMetadata()
	if err := s.kube.List(r.Context(), list); err != nil {
		s.log.Error("listing the namespaces failed", "error", err)
		s.refuseUnavailable(w, r)
		return teams.Keys{}, nil, nil, false
	}
	return keys, s.paramsOrNil(params, perr), objectMetas(list.Items), true
}

// countTeams counts the teams and the namespaces with and without a team of
// a snapshot over total namespaces.
func countTeams(snap *teams.Teams, total int) (names, with, without int) {
	for _, team := range snap.Names() {
		with += len(snap.Namespaces(team))
	}
	return len(snap.Names()), with, total - with
}

func (s *Server) handleAdminSettingsPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	keys, params, metas, ok := s.settingsNamespaces(w, r)
	if !ok {
		return
	}
	page := settingsPage(keys, metas)
	s.newPoolsSetting(params, page)
	s.idleSetting(r.Context(), params, page)
	s.renderSettings(w, r, id, http.StatusOK, page)
}

// settingsPage is the page of the keys in force, the form filled with them.
func settingsPage(keys teams.Keys, metas []metav1.ObjectMeta) *adminSettingsPage {
	page := &adminSettingsPage{TeamKey: keys.Team, OrgKey: keys.Org, CandTeam: keys.Team, CandOrg: keys.Org}
	page.Teams, page.WithTeam, page.WithoutTeam = countTeams(teams.Resolve(keys, metas), len(metas))
	return page
}

func (s *Server) renderSettings(w http.ResponseWriter, r *http.Request, id auth.Identity, code int, page *adminSettingsPage) {
	data, ok := s.adminPage(w, r, id, "settings")
	if !ok {
		return
	}
	data.AdminS = page
	s.renderStatus(w, r, code, "admin_settings", data)
}

// handleAdminSettingsPreview shows what candidate keys would change. It
// reads, joins and renders; nothing is written.
func (s *Server) handleAdminSettingsPreview(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	team, org := r.URL.Query().Get("team"), r.URL.Query().Get("org")
	candidate, parseErr := teams.ParseKeys(team, org, "")
	keys, params, metas, ok := s.settingsNamespaces(w, r)
	if !ok {
		return
	}
	page := settingsPage(keys, metas)
	s.newPoolsSetting(params, page)
	s.idleSetting(r.Context(), params, page)
	page.CandTeam, page.CandOrg = team, org
	if parseErr != nil {
		page.Problem = parseErr.Error()
		s.renderSettings(w, r, id, http.StatusBadRequest, page)
		return
	}
	preview, err := s.previewKeys(r.Context(), keys, candidate, metas)
	if err != nil {
		s.log.Error("the settings preview failed", "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	page.Preview = preview
	s.renderSettings(w, r, id, http.StatusOK, page)
}

// memberText writes a namespace's team and organisation for a table.
func memberText(m teams.Member) string {
	switch {
	case m.Team == "":
		return "no team"
	case m.Org == "":
		return m.Team
	}
	return m.Team + " / " + m.Org
}

// previewKeys joins what the candidate keys would change: the namespaces
// that move (teams.Diff), the GPUTeams left without a namespace and the
// reservations that would lose their team access. The keys are validated
// (teams.ParseKeys), so the commands need no quoting.
func (s *Server) previewKeys(ctx context.Context, current, candidate teams.Keys, metas []metav1.ObjectMeta) (*settingsPreview, error) {
	now, next := teams.Resolve(current, metas), teams.Resolve(candidate, metas)
	p := &settingsPreview{}
	p.Teams, p.WithTeam, p.WithoutTeam = countTeams(next, len(metas))
	var moved, lost, gained, orgChanged []settingsMove
	for _, m := range teams.Diff(now, next) {
		row := settingsMove{Namespace: m.Namespace, From: memberText(m.From), To: memberText(m.To)}
		switch {
		case m.From.Team == "":
			gained = append(gained, row)
		case m.To.Team == "":
			lost = append(lost, row)
		case m.From.Team != m.To.Team:
			moved = append(moved, row)
		default:
			orgChanged = append(orgChanged, row)
		}
	}
	p.Moves = []moveTable{
		{ID: "moved", Title: "Namespaces that change team", bounded: newBounded(moved)},
		{ID: "lost", Title: "Namespaces that lose their team", bounded: newBounded(lost)},
		{ID: "gained", Title: "Namespaces that gain a team", bounded: newBounded(gained)},
		{ID: "org-change", Title: "Namespaces that change organisation", bounded: newBounded(orgChanged)},
	}

	var gts v1alpha1.GPUTeamList
	// A cluster that does not serve GPUTeam has none.
	if err := s.kube.List(ctx, &gts); err != nil && !meta.IsNoMatchError(err) {
		return nil, fmt.Errorf("list GPUTeams: %w", err)
	}
	var orphans []settingsOrphan
	for i := range gts.Items {
		team := gts.Items[i].Spec.Team
		// Only a team the change leaves empty: one with no namespace today is not an effect of it.
		if len(now.Namespaces(team)) > 0 && len(next.Namespaces(team)) == 0 {
			orphans = append(orphans, settingsOrphan{Name: gts.Items[i].Name, Team: team, Namespaces: len(now.Namespaces(team))})
		}
	}
	slices.SortFunc(orphans, func(a, b settingsOrphan) int { return cmp.Compare(a.Name, b.Name) })
	p.Orphans = newBounded(orphans)

	var gas v1alpha1.GPUReservationList
	if err := s.kube.List(ctx, &gas); err != nil {
		return nil, fmt.Errorf("list GPUReservations: %w", err)
	}
	var flagged []settingsFlag
	for i := range gas.Items {
		ga := &gas.Items[i]
		// Only a reservation that is running keeps running to its expiry: a
		// finished one (Expired, Failed), one waiting for a device and one
		// being released are not what the change turns off. One without team
		// access already stays as it is; one not admitted yet has no team.
		if ga.Status.Phase != v1alpha1.PhaseReserved || ga.Status.Team == "" || !renewableByTeam(ga) {
			continue
		}
		m, _ := next.Of(ga.Namespace)
		// The controller's own rule; the team switch is not part of a key change.
		if status, reason := teams.Access(true, m.Team, ga.Status.Team, true); status == metav1.ConditionFalse {
			flagged = append(flagged, settingsFlag{Namespace: ga.Namespace, Name: ga.Name, Team: ga.Status.Team, NewTeam: cmp.Or(m.Team, "no team"), Reason: reason})
		}
	}
	slices.SortFunc(flagged, func(a, b settingsFlag) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	p.Flagged = newBounded(flagged)

	p.Patch = fmt.Sprintf(`oc patch opengpuaas cluster --type merge -p '{"spec":{"teamLabel":"%s","organisationLabel":"%s"}}'`, candidate.Team, candidate.Org)
	overlay := []string{"teamLabel: " + candidate.Team}
	// The organisation line when it is set, or is switched off by this change.
	switch {
	case candidate.Org != "":
		overlay = append(overlay, "organisationLabel: "+candidate.Org)
	case current.Org != "":
		overlay = append(overlay, `organisationLabel: ""`)
	}
	p.Overlay = strings.Join(overlay, "\n")
	p.ConfigMapName = cmp.Or(s.cfg.PolicyParams.Name, "opengpuaas-policy-params")
	return p, nil
}
