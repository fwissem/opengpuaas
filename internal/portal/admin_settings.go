package portal

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/sysns"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Routes of the Settings page. Both are GET and change nothing: a cluster
// administrator applies the change the preview ends with. The portal writes MIG mode and
// notification selections, and only with the administrator's own token
// (admin_settings_mig.go, decision 35).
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
	// Teams, WithTeam, WithoutTeam and System count under the candidate keys.
	Teams, WithTeam, WithoutTeam, System int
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
	Notifications *noticeCard
	// TeamKey and OrgKey are the keys in force; OrgKey is "" when
	// organisations are off.
	TeamKey, OrgKey string
	// Teams, WithTeam and WithoutTeam count the teams and the namespaces
	// under those keys; System the system namespaces, counted apart.
	Teams, WithTeam, WithoutTeam, System int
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
	// MIG is the read-only block of the MIG mode.
	MIG migSettingView
	// Creations is the read-only line of the churn limit.
	Creations creationLimitView
	// Retention is the read-only line of the billing retention.
	Retention retentionView
	// CandLevel fills the form's level key; LevelKey is the key in force.
	CandLevel, LevelKey string
	// Levels are the service levels in order, read only; LevelsProblem says
	// why they cannot be shown. LevelPatch and LevelsPatch are the commands
	// that set the level key and the levels as they are now (the starting
	// point of an edit), LevelsOverlay the overlay lines. WithoutLevel counts
	// the namespaces of a team with no configured level.
	Levels                                 []levelRow
	LevelsProblem                          string
	LevelPatch, LevelsPatch, LevelsOverlay string
	WithoutLevel                           int
}

// keysSpec is the spec of an OpenGPUaaS patch that sets the label keys, in
// the order the page writes them; LevelLabel only when it changes.
type keysSpec struct {
	TeamLabel         string  `json:"teamLabel"`
	OrganisationLabel string  `json:"organisationLabel"`
	LevelLabel        *string `json:"levelLabel,omitempty"`
}

// ocPatch is the command that merges patch into the OpenGPUaaS cluster. The
// values are validated keys, label values and durations, so none holds the
// shell's single quote; one that did would be written as JSON's \u0027.
func ocPatch(patch any) string {
	data, err := json.Marshal(patch)
	if err != nil {
		return "" // cannot fail for strings, slices and maps of them
	}
	return `oc patch opengpuaas cluster --type merge -p '` + strings.ReplaceAll(string(data), "'", `\u0027`) + `'`
}

// levelRow is a service level of the Settings page.
type levelRow struct {
	Name, Default, Maximum string
	Namespaces             int
}

// fillLevelsSetting fills the read-only levels of the page from the policy
// parameters: the levels, their Timed durations (reservation.ParseSettings,
// as the controller reads them) and the namespaces at each, and the commands
// a cluster administrator edits to change them (decision 19: the portal
// writes none).
func fillLevelsSetting(keys teams.Keys, params map[string]string, metas []metav1.ObjectMeta, page *adminSettingsPage) {
	page.LevelKey = keys.Level
	if keys.Level != "" {
		page.LevelPatch = ocPatch(map[string]any{"spec": map[string]string{teams.ParamLevelLabel: keys.Level}})
	}
	levels, err := teams.ParseLevels(params[teams.ParamLevels])
	if err != nil {
		page.LevelsProblem = "The service levels cannot be read now: " + err.Error() + "."
		return
	}
	timed, err := reservation.ParseSettings(params, levels)
	if err != nil {
		page.LevelsProblem = "The Timed durations cannot be read now: " + err.Error() + "."
		return
	}
	count := map[string]int{}
	for _, m := range metas {
		if keys.TeamOf(m.Labels) == "" {
			continue
		}
		if l := keys.LevelOf(m.Labels); levels.Rank(l) >= 0 {
			count[l]++
		} else {
			page.WithoutLevel++
		}
	}
	type level struct {
		Name    string `json:"name"`
		Default string `json:"timedDefault,omitempty"`
		Maximum string `json:"timedMaximum,omitempty"`
	}
	spec := make([]level, 0, len(levels))
	overlay := []string{teams.ParamLevelLabel + ": " + cmp.Or(keys.Level, `""`), teams.ParamLevels + ": " + strings.Join(levels, ",")}
	text := func(d time.Duration) string {
		if d == 0 {
			return ""
		}
		return reservation.Format(d)
	}
	for _, l := range levels {
		t := timed.Timed[l]
		lv := level{Name: l, Default: text(t.Default), Maximum: text(t.Maximum)}
		spec = append(spec, lv)
		row := levelRow{Name: l, Default: cmp.Or(lv.Default, "not configured"), Maximum: cmp.Or(lv.Maximum, "not configured"), Namespaces: count[l]}
		page.Levels = append(page.Levels, row)
		if lv.Default != "" {
			overlay = append(overlay, reservation.DefaultKeyPrefix+l+": "+lv.Default)
		}
		if lv.Maximum != "" {
			overlay = append(overlay, reservation.MaximumKeyPrefix+l+": "+lv.Maximum)
		}
	}
	page.LevelsPatch = ocPatch(map[string]any{"spec": map[string]any{teams.ParamLevels: spec}})
	page.LevelsOverlay = strings.Join(overlay, "\n")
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

// creationLimitView is the churn limit of the Settings page (decision 32),
// read only. Known is false when the policy parameters cannot be read.
type creationLimitView struct {
	Known                bool
	Problem, Line, Patch string
	// From* are where the durations count from (reservationDurationFrom,
	// decision 85), as the limit.
	FromProblem, FromLine, FromPatch string
	FromReserved                     bool
}

// creationLimit reads the limit from the policy parameters as the controller
// does; an invalid value is reported (the controller keeps its last valid
// one, which the portal cannot see) and the line shows the default.
func creationLimit(params map[string]string) creationLimitView {
	v := creationLimitView{Known: params != nil}
	if !v.Known {
		return v
	}
	n, err := reservation.ParseCreationsPerHour(params[reservation.ParamCreationsPerHour])
	if err != nil {
		n = reservation.DefaultCreationsPerHour
		v.Problem = err.Error() + ": the controller keeps its last valid value; the line below shows the default."
	}
	v.Line = fmt.Sprintf("New reservations: at most %d per namespace per rolling hour", n)
	if n == 0 {
		v.Line = "New reservations: no limit"
	}
	v.Patch = fmt.Sprintf(`oc patch opengpuaas cluster --type merge -p '{"spec":{"reservations":{"creationsPerHour":%d}}}'`, n)
	fromReserved, err := reservation.ParseDurationFrom(params[reservation.ParamDurationFrom])
	if err != nil {
		v.FromProblem = err.Error() + ": the controller keeps its last valid value. The current setting is unknown here. The line and command below show the legacy fallback. The 0.3 installation default is listed separately."
	}
	v.FromReserved = fromReserved
	from := reservation.DurationFromCreation
	v.FromLine = "Durations count from the creation"
	if fromReserved {
		from, v.FromLine = reservation.DurationFromReserved, "Durations count from the first reservation"
	}
	v.FromPatch = ocPatch(map[string]any{"spec": map[string]any{"reservations": map[string]string{"durationFrom": from}}})
	return v
}

// migSettingView is the MIG mode of the Settings page (decision 26), read
// only: the setting in force, what the listed pools' drivers publish, and
// the pools held back because they disagree.
type migSettingView struct {
	// Known is false when the policy parameters cannot be read: no mode and
	// no command are shown.
	Known bool
	// Mode is the setting as the controller applies it (Static or Dynamic);
	// Problem says why a value in the parameters is not applied as written.
	Mode, Problem string
	// Detected is what the listed pools' drivers publish, summed up from
	// each GPUPool's status.migMode by the same rule the operator applies
	// for OpenGPUaaS status.mig.detected; the portal never reads the
	// OpenGPUaaS.
	Detected string
	// Note is, for Dynamic, the Technology Preview wording: the portal's own
	// copy of the constant the operator writes to status.mig.note;
	// TechnologyPreview the same words, said whatever the mode (round 6).
	Note, TechnologyPreview string
	// Mismatch are the MIGModeMismatch messages of the listed pools.
	Mismatch []string
	// Patch and Overlay set the mode in force, the starting point of a change.
	Patch, Overlay string
	// Waiting are the listed pools whose driver publishes another mode than
	// the one in force (None aside): they take no new reservation.
	Waiting []string
	// The switch (decision 35, migSwitch): CanSwitch offers the
	// confirmation of Target; otherwise Why says why the card is read-only
	// ("" for an administrator the portal cannot offer it to at all).
	// Requested is spec.mig.mode while the operator has not applied it, and
	// Trail the install object's last switches in words, newest first
	// (round 7: at most migTrailShown).
	CanSwitch              bool
	Target, Why, Requested string
	Trail                  []string
}

// migPools lists the GPUPools for migSetting; a failed list is logged and
// leaves the detected mode unknown.
func (s *Server) migPools(ctx context.Context) *v1alpha1.GPUPoolList {
	var list v1alpha1.GPUPoolList
	if err := s.kube.List(ctx, &list); err != nil {
		s.log.Warn("listing the GPUPools failed; the detected MIG mode is not shown", "error", err)
		return nil
	}
	return &list
}

// migSetting fills the MIG block from the parameters and the GPUPools (nil:
// not known now). The portal writes neither here.
func (s *Server) migSetting(params map[string]string, list *v1alpha1.GPUPoolList, page *adminSettingsPage) {
	v := &page.MIG
	if params != nil {
		v.Known = true
		mode, err := inventory.ParseSetting(params[inventory.ParamMIGMode], params[inventory.ParamMIGTechnologyPreviewAcknowledged])
		if err != nil {
			v.Problem = err.Error() + "."
		}
		v.Mode, v.TechnologyPreview = string(mode), v1alpha1.MIGTechnologyPreviewNote
		ack := mode == inventory.ModeDynamic
		mig := map[string]any{"mode": v.Mode}
		if ack {
			mig["technologyPreviewAcknowledged"] = true
			v.Note = v1alpha1.MIGTechnologyPreviewNote
		}
		v.Patch = ocPatch(map[string]any{"spec": map[string]any{"mig": mig}})
		v.Overlay = inventory.ParamMIGMode + ": " + v.Mode + "\n" + inventory.ParamMIGTechnologyPreviewAcknowledged + ": " + strconv.Quote(strconv.FormatBool(ack))
	}
	if list == nil {
		v.Detected = "not known now"
		return
	}
	seen := map[string]bool{}
	for i := range list.Items {
		p := &list.Items[i]
		if !slices.Contains(s.cfg.Pools, p.Name) {
			continue
		}
		if p.Status.MIGMode != "" {
			seen[p.Status.MIGMode] = true
		}
		// One source for both: the pool's MIGModeMismatch condition.
		if m := migMismatch(p); m != "" {
			v.Mismatch = append(v.Mismatch, m)
			v.Waiting = append(v.Waiting, p.Name)
		}
	}
	slices.Sort(v.Waiting)
	// The rule of operator.MIGStatus, kept in step by hand: the portal does
	// not import the operator, which embeds the install manifests.
	switch {
	case seen[v1alpha1.MIGModeMixed] || seen[v1alpha1.MIGModeStatic] && seen[v1alpha1.MIGModeDynamic]:
		v.Detected = v1alpha1.MIGModeMixed
	case seen[v1alpha1.MIGModeStatic]:
		v.Detected = v1alpha1.MIGModeStatic
	case seen[v1alpha1.MIGModeDynamic]:
		v.Detected = v1alpha1.MIGModeDynamic
	case seen[v1alpha1.MIGModeNone]:
		v.Detected = v1alpha1.MIGModeNone
	default:
		v.Detected = "nothing yet"
	}
}

// retentionView is how long the billing records are kept (decision 16),
// read only; Known is false when the policy parameters cannot be read.
type retentionView struct {
	Known                   bool
	Months                  int
	Problem, Patch, Overlay string
	// Pause* are the billing pause on an unhealthy card
	// (billingPauseWhileCardUnhealthy, decision 85).
	PauseProblem, PauseLine, PausePatch string
}

// retentionSetting fills the retention line and the commands that set the
// value in force (decision 19: the portal writes none).
func retentionSetting(params map[string]string, page *adminSettingsPage) {
	if params == nil {
		return
	}
	v := &page.Retention
	v.Known = true
	v.Months, v.Problem = retentionOf(params)
	v.Patch = ocPatch(map[string]any{"spec": map[string]any{"billing": map[string]int{"retentionMonths": v.Months}}})
	v.Overlay = billing.ParamRetentionMonths + ": " + strconv.Quote(strconv.Itoa(v.Months))
	pause, err := billing.ParsePauseWhileCardUnhealthy(params[billing.ParamPauseWhileCardUnhealthy])
	if err != nil {
		v.PauseProblem = err.Error() + ": the controller keeps its last valid value. The current setting is unknown here. The line and command below show the legacy fallback. The 0.3 installation default is listed separately."
	}
	v.PauseLine = "Billing pause: Off"
	if pause {
		v.PauseLine = "Billing pause: On"
	}
	v.PausePatch = ocPatch(map[string]any{"spec": map[string]any{"billing": map[string]bool{"pauseWhileCardUnhealthy": pause}}})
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
) (teams.Keys, map[string]string, []metav1.ObjectMeta, types.UID, bool) {
	cm, perr := s.readPolicyMap(r.Context())
	params := cm.Data
	keys, err := s.keysOf(params, perr)
	if err != nil {
		s.log.Error("the team label keys cannot be read", "error", err)
		s.refuseUnavailable(w, r)
		return teams.Keys{}, nil, nil, "", false
	}
	list := namespaceMetadata()
	if err := s.kube.List(r.Context(), list); err != nil {
		s.log.Error("listing the namespaces failed", "error", err)
		s.refuseUnavailable(w, r)
		return teams.Keys{}, nil, nil, "", false
	}
	return keys, s.paramsOrNil(params, perr), objectMetas(list.Items), cm.UID, true
}

// countTeams counts the teams and the namespaces with and without a team of
// a snapshot over metas. The system namespaces (sysns, never listed on the
// Namespaces page) are counted apart from those without a team (decision
// 42), so the two pages agree.
func countTeams(snap *teams.Teams, metas []metav1.ObjectMeta) (names, with, without, system int) {
	for _, team := range snap.Names() {
		with += len(snap.Namespaces(team))
	}
	for _, m := range metas {
		if _, inTeam := snap.Of(m.Name); !inTeam && sysns.IsSystem(m.Name) {
			system++
		}
	}
	return len(snap.Names()), with, max(len(metas)-with-system, 0), system
}

func (s *Server) handleAdminSettingsPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	keys, params, metas, uid, ok := s.settingsNamespaces(w, r)
	if !ok {
		return
	}
	page := settingsPage(keys, metas)
	s.newPoolsSetting(params, page)
	fillLevelsSetting(keys, params, metas, page)
	s.idleSetting(r.Context(), params, page)
	s.migSetting(params, s.migPools(r.Context()), page)
	obj := s.migSwitch(r, id, &page.MIG)
	page.Notifications = s.notificationSettings(r.Context(), obj, uid)
	page.Creations = creationLimit(params)
	retentionSetting(params, page)
	s.renderSettings(w, r, id, http.StatusOK, page)
}

// settingsPage is the page of the keys in force, the form filled with them.
func settingsPage(keys teams.Keys, metas []metav1.ObjectMeta) *adminSettingsPage {
	page := &adminSettingsPage{TeamKey: keys.Team, OrgKey: keys.Org, CandTeam: keys.Team, CandOrg: keys.Org, CandLevel: keys.Level}
	page.Teams, page.WithTeam, page.WithoutTeam, page.System = countTeams(teams.Resolve(keys, metas), metas)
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
	q := r.URL.Query()
	team, org := q.Get("team"), q.Get("org")
	keys, params, metas, uid, ok := s.settingsNamespaces(w, r)
	if !ok {
		return
	}
	// A preview that names no level key keeps the one in force.
	level := keys.Level
	if q.Has("level") {
		level = q.Get("level")
	}
	candidate, parseErr := teams.ParseKeys(team, org, level)
	page := settingsPage(keys, metas)
	s.newPoolsSetting(params, page)
	fillLevelsSetting(keys, params, metas, page)
	s.idleSetting(r.Context(), params, page)
	s.migSetting(params, s.migPools(r.Context()), page)
	obj := s.migSwitch(r, id, &page.MIG)
	page.Notifications = s.notificationSettings(r.Context(), obj, uid)
	page.Creations = creationLimit(params)
	retentionSetting(params, page)
	page.CandTeam, page.CandOrg, page.CandLevel = team, org, level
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
	p.Teams, p.WithTeam, p.WithoutTeam, p.System = countTeams(next, metas)
	var moved, lost, gained, orgChanged, levelChanged []settingsMove
	for _, m := range teams.Diff(now, next) {
		row := settingsMove{Namespace: m.Namespace, From: memberText(m.From), To: memberText(m.To)}
		switch {
		case m.From.Team == "":
			gained = append(gained, row)
			continue
		case m.To.Team == "":
			lost = append(lost, row)
			continue
		case m.From.Team != m.To.Team:
			moved = append(moved, row)
			continue
		}
		// The same team: the organisation and the level may both move.
		if m.From.Org != m.To.Org {
			orgChanged = append(orgChanged, row)
		}
		if m.From.Level != m.To.Level {
			levelChanged = append(levelChanged, settingsMove{Namespace: m.Namespace,
				From: cmp.Or(m.From.Level, "no level"), To: cmp.Or(m.To.Level, "no level")})
		}
	}
	p.Moves = []moveTable{
		{ID: "moved", Title: "Namespaces that change team", bounded: newBounded(moved)},
		{ID: "lost", Title: "Namespaces that lose their team", bounded: newBounded(lost)},
		{ID: "gained", Title: "Namespaces that gain a team", bounded: newBounded(gained)},
		{ID: "org-change", Title: "Namespaces that change organisation", bounded: newBounded(orgChanged)},
		{ID: "level-change", Title: "Namespaces that change level", bounded: newBounded(levelChanged)},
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

	// The level key only when this change moves it.
	spec := keysSpec{TeamLabel: candidate.Team, OrganisationLabel: candidate.Org}
	if candidate.Level != current.Level {
		spec.LevelLabel = &candidate.Level
	}
	p.Patch = ocPatch(map[string]any{"spec": spec})
	overlay := []string{"teamLabel: " + candidate.Team}
	// The organisation line when it is set, or is switched off by this change.
	switch {
	case candidate.Org != "":
		overlay = append(overlay, "organisationLabel: "+candidate.Org)
	case current.Org != "":
		overlay = append(overlay, `organisationLabel: ""`)
	}
	switch {
	case candidate.Level == current.Level:
	case candidate.Level != "":
		overlay = append(overlay, "levelLabel: "+candidate.Level)
	default:
		overlay = append(overlay, `levelLabel: ""`)
	}
	p.Overlay = strings.Join(overlay, "\n")
	p.ConfigMapName = cmp.Or(s.cfg.PolicyParams.Name, "opengpuaas-policy-params")
	return p, nil
}
