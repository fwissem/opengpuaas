package portal

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Routes of the Teams pages. The team in a path is the exact value of the
// team label (or of spec.team of a GPUTeam), a pool a listed pool.
const (
	routeAdminTeams         = "/admin/teams"
	routeAdminTeam          = "/admin/teams/{team}"
	routeAdminTeamEnabled   = "/admin/teams/{team}/enabled"
	routeAdminTeamPool      = "/admin/teams/{team}/pools/{pool}"
	routeAdminTeamPoolReset = "/admin/teams/{team}/pools/{pool}/reset"
	routeAdminTeamPoolsOff  = "/admin/teams/{team}/pools-off"
	routeAdminTeamPoolsOn   = "/admin/teams/{team}/pools-on"
)

// teamData is what the Teams pages and writes read: the team label key, the
// namespaces that carry it, and every GPUTeam.
type teamData struct {
	keys teams.Keys
	snap *teams.Teams
	objs []v1alpha1.GPUTeam
	// names are the teams of the labels and of the objects, sorted, and
	// nameSet the same as a set.
	names   []string
	nameSet map[string]bool
}

func (s *Server) readTeams(ctx context.Context) (*teamData, error) {
	keys, err := s.teamKeys(ctx)
	if err != nil {
		return nil, err
	}
	list := namespaceMetadata()
	if err := s.kube.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list namespaces: %w", err)
	}
	objs, err := s.gpuTeams(ctx)
	if err != nil {
		return nil, err
	}
	d := &teamData{keys: keys, snap: teams.Resolve(keys, objectMetas(list.Items)), objs: objs}
	all := slices.Clone(d.snap.Names())
	for i := range d.objs {
		all = append(all, d.objs[i].Spec.Team)
	}
	slices.Sort(all)
	d.names = slices.Compact(all)
	d.nameSet = make(map[string]bool, len(d.names))
	for _, n := range d.names {
		d.nameSet[n] = true
	}
	return d, nil
}

func (d *teamData) known(team string) bool { return d.nameSet[team] }

// objectsOf returns the GPUTeam objects that name team (spec.team), by their
// place in d.objs.
func (d *teamData) objectsOf(team string) []*v1alpha1.GPUTeam {
	var out []*v1alpha1.GPUTeam
	for i := range d.objs {
		if d.objs[i].Spec.Team == team {
			out = append(out, &d.objs[i])
		}
	}
	return out
}

// gpuTeamName is the name of the GPUTeam the portal creates for team: the
// value itself when it is a valid name; else the value in lower case with
// "_" as "-", a dot and the first 8 hex characters of the SHA-256 of the
// value, which always has a dot (the CRD's rule for a free name) and is the
// same every time, so that two values that differ only in case never collide.
// ok is false when even that is not a valid name (a value with an empty
// label inside), which the page tells the administrator to write by hand.
func gpuTeamName(team string) (name string, ok bool) {
	if len(validation.IsDNS1123Label(team)) == 0 {
		return team, true
	}
	sum := sha256.Sum256([]byte(team))
	name = strings.ReplaceAll(strings.ToLower(team), "_", "-") + "." + hex.EncodeToString(sum[:4])
	return name, len(validation.IsDNS1123Subdomain(name)) == 0
}

// teamPoolCell is a team's standing in one pool on the list.
type teamPoolCell struct {
	Pool, Title string
	// Access is the access in words; Open tells that the team may take a
	// new reservation in the pool now.
	Access string
	Open   bool
	// Bar tells that a bar is drawn (a limit is set); Percent is the share
	// of the limit used, at most 100; Over turns it red; Warn and Full are
	// the 80 % and 100 % states (TeamPoolView).
	Bar         bool
	Percent     int
	Over        bool
	Warn, Full  bool
	Used, Limit string
}

func (p poolStanding) cell() teamPoolCell {
	v := p.view("")
	c := teamPoolCell{Pool: p.Access.Pool, Title: p.Title, Access: p.accessText(), Open: p.open(),
		Bar: v.Bar, Percent: v.Percent, Over: p.Over, Warn: v.Warn, Full: v.Full, Used: gbText(&p.Used), Limit: gbText(p.Access.Limit)}
	return c
}

// teamRow is a team on the list.
type teamRow struct {
	Name, Org  string
	Namespaces []string
	// NoNamespace: a GPUTeam names it, no namespace carries its label.
	NoNamespace bool
	// NoObject: the team has no GPUTeam and runs on the pool defaults.
	NoObject bool
	// Off: the team is switched off. Over: it holds more than its limit in
	// a pool.
	Off, Over bool
	Pools     []teamPoolCell
}

// adminTeamsPage is the data of the Teams list.
type adminTeamsPage struct {
	// OrgOn: the organisation key is set, so the Organisation column shows.
	OrgOn bool
	Rows  bounded[teamRow]
	// Alerts are the warnings about teams over quota and switched off.
	Alerts []string
	// AsOf is the time of the figures.
	AsOf string
}

// teamsPage is the teams of td with their quota standing from inv, the teams
// part of the Teams and namespaces page.
func teamsPage(td *teamData, inv *InventoryView) *adminTeamsPage {
	page := &adminTeamsPage{OrgOn: td.keys.Org != "", AsOf: asOf(inv)}
	// Only the rows the page shows are built, each from the objects of its
	// team, found in one pass over the GPUTeams.
	names := td.names
	total := len(names)
	names = names[:min(total, settingsRowCap)]
	byTeam := map[string][]v1alpha1.GPUTeam{}
	for i := range td.objs {
		byTeam[td.objs[i].Spec.Team] = append(byTeam[td.objs[i].Spec.Team], td.objs[i])
	}
	var rows []teamRow
	alerts, moreAlerts := 0, 0
	alert := func(format string, args ...any) {
		if alerts++; alerts <= maxTeamAlerts {
			page.Alerts = append(page.Alerts, fmt.Sprintf(format, args...))
		} else {
			moreAlerts++
		}
	}
	for _, team := range names {
		pol := teams.Lookup(byTeam[team], team)
		row := teamRow{Name: team, Org: strings.Join(td.snap.Orgs(team), ", "), Namespaces: td.snap.Namespaces(team),
			NoObject: len(pol.Objects) == 0, Off: !pol.Enabled}
		row.NoNamespace = len(row.Namespaces) == 0
		for _, p := range inv.standings(team, pol, row.Namespaces, pools.AnyLevel) {
			row.Pools = append(row.Pools, p.cell())
			if p.Over {
				row.Over = true
				alert("Team %s is over its quota on %s: %s used, limit %s. Nothing running is stopped: "+
					"new reservations and renewals of the team are refused until its usage is under the limit.",
					team, p.Title, gbText(&p.Used), gbText(p.Access.Limit))
			}
		}
		if row.Off {
			alert("Team %s is switched off: its reservations keep running to their end and are flagged; "+
				"new reservations and renewals are refused.", team)
		}
		rows = append(rows, row)
	}
	if moreAlerts > 0 {
		page.Alerts = append(page.Alerts, fmt.Sprintf(
			"and %d more warnings, for more teams over quota or switched off: see the Status column.", moreAlerts))
	}
	page.Rows = bounded[teamRow]{Total: total, Rows: rows}
	return page
}

// maxTeamAlerts is the most warnings the Teams list writes; the rest is counted.
const maxTeamAlerts = 10

// capField is the cap of a namespace of the team in a pool's form.
type capField struct{ Namespace, Value string }

// teamPoolForm is one pool's form on a team's page.
type teamPoolForm struct {
	Pool, Title string
	// Default is the pool's own default; PoolEnabled that it is not switched off; PoolQuota
	// the quota every team gets in it unless overridden, in words.
	Default, PoolEnabled bool
	PoolQuota            string
	// Open is the access switch: on is "open for the team" (a default pool:
	// not switched off; another: granted).
	Open bool
	// Quota is the form's value of the team's own quota, empty for none.
	Quota string
	// Lifetime is the form's value of the team's own lifetime limit, empty
	// to follow the pool's (PoolLifetime, in words).
	Lifetime, PoolLifetime string
	Caps                   []capField
	// HasEntry tells that the object lists the pool: the reset is offered.
	HasEntry bool
	// Standing is the team's standing in the pool now.
	Standing teamPoolCell
	// Prefill tells that the form was opened from Approvals (decision 41):
	// Lifetime proposes the request's size, the field has the focus and the
	// save comes back to Approvals.
	Prefill bool
}

// AdvancedOpen tells that the team has a lifetime limit override or a
// namespace cap in the pool, or that the form was opened from Approvals: the
// page then draws the advanced fields open, so that a value that is set is
// never hidden.
func (f teamPoolForm) AdvancedOpen() bool {
	return f.Lifetime != "" || f.Prefill || slices.ContainsFunc(f.Caps, func(c capField) bool { return c.Value != "" })
}

// adminTeamPage is the data of a team's page.
type adminTeamPage struct {
	Team, Org  string
	OrgOn      bool
	Namespaces []string
	// Object is the name of the GPUTeam, empty for none; Version the
	// resourceVersion the forms were made from.
	Object  string
	Version string
	Enabled bool
	// Problem is set when several objects name the team: no form is shown.
	Problem string
	Pools   []teamPoolForm
	Trail   []trailRow
	// Changed tells that the spec moved since the last entry of the trail.
	Changed      bool
	ChangedSince string
	AsOf         string
}

func (s *Server) handleAdminTeamPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	team := r.PathValue("team")
	td, err := s.readTeams(r.Context())
	if err != nil {
		s.log.Error("reading the teams failed", "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	if !td.known(team) {
		s.refuseNotFound(w, r)
		return
	}
	inv, ok := s.inventoryView(w, r)
	if !ok {
		return
	}
	pol := teams.Lookup(td.objs, team)
	page := &adminTeamPage{
		Team: team, Org: strings.Join(td.snap.Orgs(team), ", "), OrgOn: td.keys.Org != "",
		Namespaces: td.snap.Namespaces(team), Enabled: pol.Enabled, Trail: []trailRow{}, AsOf: asOf(inv),
	}
	objs := td.objectsOf(team)
	switch len(objs) {
	case 0:
	case 1:
		page.Object, page.Version = objs[0].Name, objs[0].ResourceVersion
		page.Trail = trailRows(objs[0])
		page.ChangedSince, page.Changed = changedOutside(objs[0])
	default:
		page.Object = strings.Join(pol.Objects, ", ")
		page.Problem = "More than one GPUTeam names this team (" + page.Object + "): the controller applies " +
			"the most restrictive reading of them. Remove the duplicates with oc; the portal changes none of them."
	}
	prefillPool, prefillSize, prefilled := limitPrefill(r, inv.catalog)
	for _, st := range inv.standings(team, pol, page.Namespaces, pools.AnyLevel) {
		cp, _ := inv.catalog.Pool(st.Access.Pool)
		pp, has := pol.Pools[st.Access.Pool]
		f := teamPoolForm{
			Pool: st.Access.Pool, Title: st.Title, Default: cp.Default, PoolEnabled: !cp.SwitchedOff(),
			PoolQuota: gbText(cp.TeamQuota), Open: openSwitch(cp.Default, pp.Access), Quota: gbField(pp.Quota),
			Lifetime: gbField(pp.LifetimeLimit), PoolLifetime: lifetimeText(cp.LifetimeLimit),
			HasEntry: has, Standing: st.cell(),
		}
		if prefilled && prefillPool == f.Pool {
			f.Lifetime, f.Prefill = prefillSize, true
		}
		for _, ns := range page.Namespaces {
			c := capField{Namespace: ns}
			if mem, ok := pp.Caps[ns]; ok {
				c.Value = gbField(&mem)
			}
			f.Caps = append(f.Caps, c)
		}
		page.Pools = append(page.Pools, f)
	}
	data, ok := s.adminPage(w, r, id, "teams")
	if !ok {
		return
	}
	data.AdminD = page
	s.render(w, r, "admin_team", data)
}

// openSwitch is the access switch of a pool for a team: on when the team may
// use the pool (a default pool the team did not switch off, or a pool granted
// to it).
func openSwitch(poolDefault bool, access v1alpha1.PoolAccess) bool {
	if poolDefault {
		return access != v1alpha1.PoolAccessOff
	}
	return access == v1alpha1.PoolAccessOn
}

// teamWrite is a write of one team's settings, from the checks every one
// makes to the commit.
type teamWrite struct {
	s    *Server
	w    http.ResponseWriter
	r    *http.Request
	id   auth.Identity
	team string
	td   *teamData
	// obj is the GPUTeam the write changes, nil for a team that has none yet.
	obj *v1alpha1.GPUTeam
	// old is the spec before (the defaults without an object), spec the one
	// the handler changes.
	old, spec v1alpha1.GPUTeamSpec
}

// back is the team's page.
func (tw *teamWrite) back() (string, string) {
	return routeAdminTeams + "/" + url.PathEscape(tw.team), "Back to team " + tw.team
}

func (tw *teamWrite) refuse(code int, title, msg string) {
	back, text := tw.back()
	tw.s.adminRefuse(tw.w, tw.r, tw.id, back, text, code, title, msg)
}

// beginTeamWrite makes the checks of every write of a team's settings: the
// rate limit, a team that exists, a listed pool when the route names one,
// the form, exactly one object or none, and the resourceVersion the form
// was made from. It writes the refusal and returns nil when one fails.
func (s *Server) beginTeamWrite(w http.ResponseWriter, r *http.Request, id auth.Identity) *teamWrite {
	if !s.allowWrite(w, r, id) {
		return nil
	}
	tw := &teamWrite{s: s, w: w, r: r, id: id, team: r.PathValue("team")}
	td, err := s.readTeams(r.Context())
	if err != nil {
		s.log.Error("reading the teams failed", "error", err)
		s.refuseUnavailable(w, r)
		return nil
	}
	tw.td = td
	if !td.known(tw.team) {
		s.refuseNotFound(w, r)
		return nil
	}
	if pool := r.PathValue("pool"); pool != "" && !slices.Contains(s.cfg.Pools, pool) {
		s.refuseNotFound(w, r)
		return nil
	}
	if err := r.ParseForm(); err != nil {
		s.refuseBadForm(w, r)
		return nil
	}
	objs := td.objectsOf(tw.team)
	version := ""
	switch len(objs) {
	case 0:
	case 1:
		tw.obj, version = objs[0], objs[0].ResourceVersion
	default:
		tw.refuse(http.StatusConflict, "More than one GPUTeam",
			"Multiple GPUTeam objects name this team. The portal leaves them unchanged. Remove duplicates with oc.")
		return nil
	}
	if r.PostForm.Get(formVersion) != version {
		tw.refuse(http.StatusConflict, changedTitle, changedAdminText)
		return nil
	}
	tw.old = v1alpha1.GPUTeamSpec{Team: tw.team, Enabled: true}
	if tw.obj != nil {
		tw.old = *tw.obj.Spec.DeepCopy()
	}
	tw.spec = *tw.old.DeepCopy()
	return tw
}

// index is where the settings of pool are in the spec, -1 when it has none.
func (tw *teamWrite) index(pool string) int {
	return slices.IndexFunc(tw.spec.Pools, func(p v1alpha1.TeamPool) bool { return p.Pool == pool })
}

// entry returns a copy of the settings of pool in the spec (none: an empty
// entry).
func (tw *teamWrite) entry(pool string) v1alpha1.TeamPool {
	if i := tw.index(pool); i >= 0 {
		return *tw.spec.Pools[i].DeepCopy()
	}
	return v1alpha1.TeamPool{Pool: pool}
}

// setEntry puts e in the spec; an entry that says nothing (it follows the
// pool in everything) is removed, as is none at all.
func (tw *teamWrite) setEntry(e v1alpha1.TeamPool) {
	i := tw.index(e.Pool)
	empty := e.Access == "" && e.Quota == nil && e.LifetimeLimit == nil && len(e.NamespaceCaps) == 0
	switch {
	case i >= 0 && empty:
		tw.spec.Pools = slices.Delete(tw.spec.Pools, i, i+1)
	case i >= 0:
		tw.spec.Pools[i] = e
	case !empty:
		tw.spec.Pools = append(tw.spec.Pools, e)
	}
	if len(tw.spec.Pools) == 0 {
		tw.spec.Pools = nil
	}
}

// commit writes the change: nothing when the spec is as it was, a Create for
// a team with no object (named by gpuTeamName), else an Update of the object
// that names the team. The entry of the trail goes in the same write.
func (tw *teamWrite) commit(ctx context.Context, what string) {
	s, w, r, id := tw.s, tw.w, tw.r, tw.id
	back, backText := tw.back()
	// A refusal leads back to the team's page; a save made from Approvals
	// returns there (decision 41).
	done := doneTarget(r, back)
	if equality.Semantic.DeepEqual(canonicalTeamSpec(tw.old), canonicalTeamSpec(tw.spec)) {
		redirectDone(w, r, done, "no-change")
		return
	}
	obj, verb := tw.obj.DeepCopy(), verbUpdate
	generation := int64(1)
	if tw.obj == nil {
		name, ok := gpuTeamName(tw.team)
		if !ok {
			tw.refuse(http.StatusUnprocessableEntity, invalidTitle, "No valid GPUTeam name can be made from the "+
				"team value, so the portal cannot create the object. Create it with oc.")
			return
		}
		obj, verb = &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: name}}, verbCreate
	} else {
		generation = tw.obj.Generation + 1
	}
	obj.Spec = tw.spec
	addTrail(obj, s.newTrailEntry(id, what, generation))
	if !s.commitAdmin(w, r, id, obj, verb == verbCreate, back, backText) {
		return
	}
	s.adminAudit(ctx, id, verb, resourceGPUTeams, "", obj.Name, clusterRef(kindGPUTeam, obj),
		reasonAdminTeamSaved, what+" (by "+id.User+")", "what", what, "team", tw.team)
	redirectDone(w, r, done, "team-saved")
}

func (s *Server) handleAdminTeamEnabled(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	tw := s.beginTeamWrite(w, r, id)
	if tw == nil {
		return
	}
	tw.spec.Enabled = r.PostForm.Get(formEnabled) != ""
	what := "Switched team " + tw.team + " off"
	if tw.spec.Enabled {
		what = "Switched team " + tw.team + " on"
	}
	if tw.old.Enabled && !tw.spec.Enabled && !tw.confirm(r.Context(), "Switch team "+tw.team+" off?", "Switch off",
		"No new reservation and no renewal for team "+tw.team+" in any pool.",
		"Running reservations are flagged. They continue until their end dates.") {
		return
	}
	tw.commit(r.Context(), what)
}

// confirm asks the administrator to confirm a change that reduces something
// (the rule of 5 Dec 2026) unless the form already carries the
// confirmation; it returns true when the write may go on. The spec is the one
// to be saved: a pool that it closes is said too, and asked again when the page
// did not say so.
func (tw *teamWrite) confirm(ctx context.Context, title, verb string, effects ...string) bool {
	back, _ := tw.back()
	closings := tw.closings(ctx)
	return tw.s.confirmChange(tw.w, tw.r, tw.id, change{title: title, verb: verb, effects: append(effects, closings...), undo: undoBySettingBack, back: back,
		facts: len(closings) > 0})
}

// reductions says what a change of the team's settings in pool, from old to
// next, takes away: the access, or a quota or a lifetime limit lowered below
// what the team holds. The pool's own values fill what an entry leaves
// unset; poolDefault is the pool's default flag now.
func (tw *teamWrite) reductions(ctx context.Context, pool string, poolDefault bool, old, next v1alpha1.TeamPool) []string {
	s := tw.s
	cat := s.catalog(ctx)
	title := plainPoolTitle(cat, pool)
	var out []string
	// The pool's own limits fill what an entry leaves unset: read from the
	// API, as poolDefault does, not from the inventory's catalog, which is
	// empty when the inventory cannot be read. A pool with no object has none.
	var gp v1alpha1.GPUPool
	if err := s.kube.Get(ctx, client.ObjectKey{Name: pool}, &gp); err != nil && !apierrors.IsNotFound(err) {
		s.log.Error("reading a GPUPool failed", "pool", pool, "error", err)
		out = append(out, "The limits of pool "+title+" cannot be read now, so this change may lower a quota or a lifetime limit of team "+tw.team+".")
	}
	cp := gp.Spec
	if openSwitch(poolDefault, old.Access) && !openSwitch(poolDefault, next.Access) {
		out = append(out, "Pool "+title+" is switched off for team "+tw.team+": no new reservation and no renewal in it; running reservations are flagged and keep running.")
	}
	// What the team, and each of its namespaces, holds in the pool now:
	// zero when the inventory knows no holding, unknown (nil) when it
	// cannot be read.
	var held, heldLifetime *resource.Quantity
	heldBy := map[string]*resource.Quantity{}
	if inv, err := s.inventory.View(ctx, false); err == nil {
		var zero, zeroLifetime resource.Quantity
		held, heldLifetime = &zero, &zeroLifetime
		for _, st := range inv.standings(tw.team, teams.Lookup(tw.td.objs, tw.team), tw.td.snap.Namespaces(tw.team), pools.AnyLevel) {
			if st.Access.Pool == pool {
				used, lifetime := st.Used, st.lifetimeUsed()
				held, heldLifetime = &used, &lifetime
				for _, n := range st.By {
					heldBy[n.Namespace] = &n.Used
				}
			}
		}
		for _, ns := range tw.td.snap.Namespaces(tw.team) {
			if heldBy[ns] == nil {
				heldBy[ns] = &resource.Quantity{}
			}
		}
	}
	if from, to := cmp.Or(old.Quota, cp.TeamQuota), cmp.Or(next.Quota, cp.TeamQuota); lowered(from, to, held) {
		out = append(out, "The quota of team "+tw.team+" in pool "+title+" "+loweredText(from, to, held)+". If the team holds more than the new quota, no new reservation and no renewal until it frees some; running reservations are not stopped.")
	}
	if from, to := orZero(cmp.Or(old.LifetimeLimit, cp.LifetimeLimit)), orZero(cmp.Or(next.LifetimeLimit, cp.LifetimeLimit)); lowered(from, to, heldLifetime) {
		out = append(out, "The lifetime limit of team "+tw.team+" in pool "+title+" "+loweredText(from, to, heldLifetime)+" by active Lifetime reservations. If the team holds more than the new limit, no Lifetime request is activated; running reservations are not stopped.")
	}
	// A cap is a quota of one namespace: lowered (or set) below what that
	// namespace holds, it is a reduction too.
	for _, c := range next.NamespaceCaps {
		var before *resource.Quantity
		if i := slices.IndexFunc(old.NamespaceCaps, func(o v1alpha1.NamespaceCap) bool { return o.Namespace == c.Namespace }); i >= 0 {
			before = &old.NamespaceCaps[i].Memory
		}
		to := c.Memory
		if lowered(before, &to, heldBy[c.Namespace]) {
			out = append(out, "The cap of "+c.Namespace+" in pool "+title+" "+loweredText(before, &to, heldBy[c.Namespace])+" by that namespace. If it holds more than the new cap, no new reservation for it until it frees some; running reservations are not stopped.")
		}
	}
	return out
}

func (s *Server) handleAdminTeamPoolSave(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	tw := s.beginTeamWrite(w, r, id)
	if tw == nil {
		return
	}
	pool := r.PathValue("pool")
	// The switch means "not switched off" on a default pool and "granted" on
	// another, so the write needs the pool's default as it is now, read
	// fresh, and as the form was drawn: when they differ the box would write
	// the opposite of what its label said.
	poolDefault, ok := s.poolDefault(r.Context(), pool)
	if !ok {
		s.refuseUnavailable(w, r)
		return
	}
	if r.PostForm.Get(formPoolDefault) != strconv.FormatBool(poolDefault) {
		tw.refuse(http.StatusConflict, changedTitle, changedAdminText)
		return
	}
	old := tw.entry(pool)
	next := *old.DeepCopy()
	open := r.PostForm.Get(formAccess) != ""
	switch {
	case open == openSwitch(poolDefault, old.Access):
		// The switch is as it was drawn: the access stays what it is (an On
		// on a default pool is as open as no access at all).
	case poolDefault && open:
		next.Access = ""
	case poolDefault:
		next.Access = v1alpha1.PoolAccessOff
	case open:
		next.Access = v1alpha1.PoolAccessOn
	default:
		next.Access = ""
	}
	var err error
	if next.Quota, err = parseGBKeep(r.PostForm.Get(formQuota), old.Quota); err != nil {
		tw.refuse(http.StatusUnprocessableEntity, invalidTitle, "The quota: "+err.Error()+".")
		return
	}
	// A form that does not send the field leaves the override as it is.
	if _, ok := r.PostForm[formLifetimeLimit]; ok {
		if next.LifetimeLimit, err = parseGBKeep(r.PostForm.Get(formLifetimeLimit), old.LifetimeLimit); err != nil {
			tw.refuse(http.StatusUnprocessableEntity, invalidTitle, "The lifetime limit: "+err.Error()+".")
			return
		}
	}
	if err := tw.setCaps(&next); err != nil {
		tw.refuse(http.StatusUnprocessableEntity, invalidTitle, err.Error()+".")
		return
	}
	if sameEntry(old, next) {
		// Nothing the admin can see changed: no write, whatever oc left in the entry.
		tw.commit(r.Context(), "")
		return
	}
	title := plainPoolTitle(s.catalog(r.Context()), pool)
	tw.setEntry(next)
	if !tw.confirm(r.Context(), "Change pool "+title+" for team "+tw.team+"?", "Save", tw.reductions(r.Context(), pool, poolDefault, old, next)...) {
		return
	}
	tw.commit(r.Context(), teamPoolChange(tw.team, title, old, next))
}

// canonicalTeamSpec is spec with the caps of every pool in order, so that two
// specs that differ only in the order oc left the caps in are equal.
func canonicalTeamSpec(spec v1alpha1.GPUTeamSpec) v1alpha1.GPUTeamSpec {
	c := *spec.DeepCopy()
	for i := range c.Pools {
		sortCaps(c.Pools[i].NamespaceCaps)
	}
	return c
}

// poolDefault reads whether pool is a default pool now, from its GPUPool
// without a cache (the default of a pool with no object, from the inventory's
// catalog); ok is false when that cannot be read.
func (s *Server) poolDefault(ctx context.Context, pool string) (def, ok bool) {
	var gp v1alpha1.GPUPool
	err := s.kube.Get(ctx, client.ObjectKey{Name: pool}, &gp)
	switch {
	case err == nil:
		return gp.Spec.OpenToEveryTeam(s.managed(pool)), true
	case !apierrors.IsNotFound(err):
		s.log.Error("reading a GPUPool failed", "pool", pool, "error", err)
		return false, false
	}
	cp, found := s.catalog(ctx).Pool(pool)
	return cp.Default, found
}

// setCaps reads the cap fields of the form into e: one per namespace of the
// team, an empty field removing that cap; a cap for a namespace outside the
// team is refused (the controller would ignore it). A field the form does
// not send leaves that namespace's cap as it is.
func (tw *teamWrite) setCaps(e *v1alpha1.TeamPool) error {
	nss := tw.td.snap.Namespaces(tw.team)
	var keys []string
	for k := range tw.r.PostForm {
		if strings.HasPrefix(k, formCapPrefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		ns := strings.TrimPrefix(k, formCapPrefix)
		if !slices.Contains(nss, ns) {
			return fmt.Errorf("a cap can be set only for a namespace of team %s, and %q is not one",
				tw.team, shorten(ns, 63))
		}
		var current *resource.Quantity
		if i := slices.IndexFunc(e.NamespaceCaps, func(c v1alpha1.NamespaceCap) bool { return c.Namespace == ns }); i >= 0 {
			current = &e.NamespaceCaps[i].Memory
		}
		q, err := parseGBKeep(tw.r.PostForm.Get(k), current)
		if err != nil {
			return fmt.Errorf("the cap of %s: %w", ns, err)
		}
		e.NamespaceCaps = slices.DeleteFunc(e.NamespaceCaps, func(c v1alpha1.NamespaceCap) bool {
			return c.Namespace == ns
		})
		if q != nil {
			e.NamespaceCaps = append(e.NamespaceCaps, v1alpha1.NamespaceCap{Namespace: ns, Memory: *q})
		}
	}
	sortCaps(e.NamespaceCaps)
	if len(e.NamespaceCaps) == 0 {
		e.NamespaceCaps = nil
	}
	return nil
}

// sameEntry tells that two settings of a pool are the same as far as the
// page shows them: the caps in any order.
func sameEntry(a, b v1alpha1.TeamPool) bool {
	a, b = *a.DeepCopy(), *b.DeepCopy()
	sortCaps(a.NamespaceCaps)
	sortCaps(b.NamespaceCaps)
	return equality.Semantic.DeepEqual(a, b)
}

// teamPoolChange says what a save changed in a team's pool, for the trail
// and the event.
func teamPoolChange(team, pool string, old, next v1alpha1.TeamPool) string {
	var parts []string
	if old.Access != next.Access {
		parts = append(parts, "access "+accessWord(next.Access)+" (was "+accessWord(old.Access)+")")
	}
	if !equality.Semantic.DeepEqual(old.Quota, next.Quota) {
		parts = append(parts, "quota "+gbText(next.Quota)+" (was "+gbText(old.Quota)+")")
	}
	if !equality.Semantic.DeepEqual(old.LifetimeLimit, next.LifetimeLimit) {
		parts = append(parts, "lifetime limit "+overrideText(next.LifetimeLimit)+" (was "+overrideText(old.LifetimeLimit)+")")
	}
	for _, c := range next.NamespaceCaps {
		same := func(o v1alpha1.NamespaceCap) bool { return o.Namespace == c.Namespace && o.Memory.Cmp(c.Memory) == 0 }
		if !slices.ContainsFunc(old.NamespaceCaps, same) {
			parts = append(parts, "cap of "+c.Namespace+" "+gbText(&c.Memory))
		}
	}
	for _, o := range old.NamespaceCaps {
		kept := func(c v1alpha1.NamespaceCap) bool { return o.Namespace == c.Namespace }
		if !slices.ContainsFunc(next.NamespaceCaps, kept) {
			parts = append(parts, "no cap for "+o.Namespace)
		}
	}
	// pool is the display name (decision 42: the trail reads as the page).
	return "Pool " + pool + " for team " + team + ": " + strings.Join(parts, ", ")
}

// overrideText is a team's own lifetime limit in words: none follows the pool.
func overrideText(q *resource.Quantity) string {
	if q == nil {
		return "the pool's"
	}
	return gbText(q)
}

func accessWord(a v1alpha1.PoolAccess) string {
	switch a {
	case v1alpha1.PoolAccessOn:
		return "granted"
	case v1alpha1.PoolAccessOff:
		return "switched off"
	}
	return "the pool's default"
}

func (s *Server) handleAdminTeamPoolReset(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	tw := s.beginTeamWrite(w, r, id)
	if tw == nil {
		return
	}
	pool := r.PathValue("pool")
	poolDefault, ok := s.poolDefault(r.Context(), pool)
	if !ok {
		s.refuseUnavailable(w, r)
		return
	}
	old, next := tw.entry(pool), v1alpha1.TeamPool{Pool: pool}
	tw.setEntry(next)
	if !tw.confirm(r.Context(), "Use the pool defaults of "+plainPoolTitle(s.catalog(r.Context()), pool)+" for team "+tw.team+"?", "Use the pool defaults",
		tw.reductions(r.Context(), pool, poolDefault, old, next)...) {
		return
	}
	tw.commit(r.Context(), "Pool "+pool+" for team "+tw.team+": back to the pool defaults")
}

func (s *Server) handleAdminTeamPoolsOff(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	tw := s.beginTeamWrite(w, r, id)
	if tw == nil {
		return
	}
	cat := s.catalog(r.Context())
	var switched []string
	for _, pool := range s.cfg.Pools {
		e := tw.entry(pool)
		if e.Access != v1alpha1.PoolAccessOff {
			switched = append(switched, plainPoolTitle(cat, pool))
		}
		e.Access = v1alpha1.PoolAccessOff
		tw.setEntry(e)
	}
	var effects []string
	if len(switched) > 0 {
		effects = []string{
			"Every listed pool is switched off for team " + tw.team + " (" + strings.Join(switched, ", ") + "): no new reservation and no renewal in any of them.",
			"Running reservations are flagged and keep running to their end; none is stopped.",
		}
	}
	if !tw.confirm(r.Context(), "Switch every pool off for team "+tw.team+"?", "Switch every pool off", effects...) {
		return
	}
	tw.commit(r.Context(), "Switched every pool off for team "+tw.team)
}

func (s *Server) handleAdminTeamPoolsOn(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	tw := s.beginTeamWrite(w, r, id)
	if tw == nil {
		return
	}
	for _, p := range slices.Clone(tw.spec.Pools) {
		if p.Access == v1alpha1.PoolAccessOff {
			p.Access = ""
			tw.setEntry(p)
		}
	}
	tw.commit(r.Context(), "Switched the pools back on for team "+tw.team)
}

// sortCaps puts the caps in the order of their namespaces.
func sortCaps(caps []v1alpha1.NamespaceCap) {
	slices.SortFunc(caps, func(a, b v1alpha1.NamespaceCap) int { return cmp.Compare(a.Namespace, b.Namespace) })
}
