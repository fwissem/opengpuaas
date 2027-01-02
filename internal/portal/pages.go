package portal

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Routes of the pages and of the static files.
const (
	routeRoot         = "/"
	routeInventory    = "/inventory"
	routeAPIInventory = "/api/v1/inventory"
	routeStatic       = "/static/"
)

// staticMaxAge is how long browsers keep a static file.
const staticMaxAge = "public, max-age=3600"

// pageData is what every page template gets.
type pageData struct {
	User   string
	Admin  bool
	Active string
	// CacheSeconds is the longest age of the inventory shown.
	CacheSeconds int
	Inv          *InventoryView
	// InvTiles are the Inventory page's tiles (inventoryTiles), on the page
	// data so that the API's InventoryView stays as it is.
	InvTiles []tile
	// InvLegend is the legend of the Inventory's slice bars (inventoryPage).
	InvLegend []legendItem
	// CSRF is the token the page's forms send back.
	CSRF string
	// CSRFField is the name of the form field that carries CSRF.
	CSRFField string
	NS        *namespacesPage
	Assign    *assignPage
	Message   *messagePage
	Confirm   *confirmPage
	Change    *changePage
	// AdminSection is the Admin view's section shown, the current entry of
	// the side menu's Administration group; the Admin* fields are the data
	// of its pages.
	AdminSection string
	AdminA       *adminAssignmentsPage
	AdminP       *adminPoolsPage
	AdminPool    *poolPage
	NewPool      *newPoolPage
	AdminTN      *adminTeamsNamespacesPage
	AdminD       *adminTeamPage
	AdminS       *adminSettingsPage
	AdminM       *migSwitchPage
	AdminN       *nodeSwitchPage
	AdminL       *adminApprovalsPage
	AdminPast    *adminPastPage
	AdminO       *adminOverviewPage
	AdminH       *adminHomePage
	Observe      *observePage
	ObserveTime  *timePage
	// ApprovalsWaiting is the count of the Lifetime requests waiting for a
	// decision, the badge of the Approvals tab.
	ApprovalsWaiting int
	// WritesDisabled, set by renderStatus, is the banner shown while the
	// public URL is not configured.
	WritesDisabled string
	// Flash is the result of the write that led here (flashTexts);
	// FlashInfo tells a neutral result (flashNeutral), not a success;
	// FlashLink is the link the toast ends with (flashLinks), if any.
	Flash     string
	FlashInfo bool
	FlashLink flashLink
	// SignOut is the data of the sign-out pages.
	SignOut *signOutPage
	// Help is the data of the Help page.
	Help *helpPage
	// Billing is the data of the billing report pages.
	Billing *billingPage
	// Guide is the guide a Help or Admin Guide page shows.
	Guide *guide
	// Live is the version of a page of figures (decision 45, pageVersion),
	// the body's data-live: portal.js polls /api/v1/version on it and
	// reloads it when the version moves. Empty on a form, a confirmation or
	// a refusal, which nothing reloads under the reader's hands.
	Live string
}

// pageFuncs are the functions the page templates call.
var pageFuncs = template.FuncMap{"localTime": localTime, "withLocalTimes": withLocalTimes, "emptyState": newEmptyState, "eventWords": eventWords, "gb": inGB, "days": inDays, "priceBlock": newPriceBlock}

// tile is one tile of the base layout's "tiles" partial (decision 34): its
// label, its figure, one line under it and, for a share, a meter of Percent.
// Link follows the line when it has an address (the reader's other teams).
type tile struct {
	Label, Figure, Note string
	Meter               bool
	Percent             int
	Link                tileLink
	// Lines follow the note, one per item (a team and its limits).
	Lines []tileLine
}

// tileLine is one line of a tile: a link, then its text.
type tileLine struct {
	Link tileLink
	Text string
}

// tileLink is a link of a tile's line.
type tileLink struct{ Href, Text string }

// emptyState is the data of the base layout's "emptystate" partial: the
// title at heading level Heading (2 on its own, 3 or 4 inside a card), one
// sentence, and one action when Href is set.
type emptyState struct {
	Heading      int
	Title, Body  string
	Href, Action string
}

// newEmptyState is the "emptyState" template function:
// emptyState heading title body [href action].
func newEmptyState(heading int, title, body string, action ...string) (emptyState, error) {
	e := emptyState{Heading: heading, Title: title, Body: body}
	if heading < 2 || heading > 4 {
		return e, fmt.Errorf("emptyState: heading level %d, want 2, 3 or 4", heading)
	}
	switch len(action) {
	case 0:
	case 2:
		e.Href, e.Action = action[0], action[1]
	default:
		return e, fmt.Errorf("emptyState: an action is a link and its words, got %q", action)
	}
	return e, nil
}

// localTime is t as a <time> in UTC, which portal.js localTimes() writes in
// the reader's zone; without script the UTC text stays (decision 33). The
// base layout's "localtime" partial calls it.
func localTime(t time.Time) template.HTML {
	t = t.UTC()
	//nolint:gosec // only digits, letters of month names and fixed markup: t's layouts, never input.
	return template.HTML(`<time datetime="` + t.Format(time.RFC3339) + `" title="` + t.Format(timeFormat) + `">` +
		t.Format("2 Jan 15:04 UTC") + `</time>`)
}

// textTime is an absolute time as the portal writes it in a sentence
// (timeFormat, with or without seconds) or as RFC 3339 in UTC.
var textTime = regexp.MustCompile(`\d{4}-\d\d-\d\d (?:\d\d:\d\d:\d\d|\d\d:\d\d) UTC|\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ`)

// withLocalTimes is s, escaped, with each absolute time in it as localTime:
// the sentences built in Go (a banner, a hold, a trail entry) keep their
// words and the API keeps its texts.
func withLocalTimes(s string) template.HTML {
	var b strings.Builder
	last := 0
	for _, m := range textTime.FindAllStringIndex(s, -1) {
		at, err := parseTextTime(s[m[0]:m[1]])
		if err != nil {
			continue
		}
		b.WriteString(template.HTMLEscapeString(s[last:m[0]]))
		b.WriteString(string(localTime(at)))
		last = m[1]
	}
	b.WriteString(template.HTMLEscapeString(s[last:]))
	return template.HTML(b.String()) //nolint:gosec // every part of s is escaped; the <time> markup is the portal's own.
}

// parseTextTime reads a time matched by textTime.
func parseTextTime(s string) (time.Time, error) {
	for _, layout := range []string{timeFormat, "2006-01-02 15:04:05 UTC", time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("not a time: %q", s)
}

// parsePages parses the page templates, each with the base layout. The
// templates are parsed once, at start; an error is fatal to the caller.
// html/template escapes every value for its context, so device attributes
// are shown as text.
func parsePages(files fs.FS) (map[string]*template.Template, error) {
	pages := map[string]*template.Template{}
	names := []string{
		"inventory", "namespaces", "assign", "message", "confirm", "confirm_change", "admin", "admin_pools",
		"admin_teams_namespaces", "admin_team", "admin_settings", "admin_approvals", "relogin", "signout",
		"help", "billing", "admin_usage", "admin_guide", "admin_past", "admin_settings_mig", "admin_home", "admin_node",
		"observe", "observe_cards", "observe_card", "observe_problems", "observe_time",
		"admin_pool", "admin_new_pool",
	}
	// The partials a page uses besides base.html: the table of the Lifetime
	// requests is Approvals' and the strip's on Reservations (F9 Q5).
	partials := map[string][]string{"help": {"guide_nav.html"}, "admin_guide": {"guide_nav.html"}, "admin": {"approvals_table.html"}, "admin_approvals": {"approvals_table.html"},
		"admin_pools": {"pool_pricing.html"},
		"observe":     {"observe_parts.html"}, "observe_cards": {"observe_parts.html"}, "observe_card": {"observe_parts.html", "time_parts.html"},
		// The charts over time, of Usage and billing and of Observe.
		"observe_problems": {"observe_parts.html"}, "admin_usage": {"time_parts.html"}, "observe_time": {"observe_parts.html", "time_parts.html"}}
	for _, name := range names {
		t, err := template.New(name).Funcs(pageFuncs).ParseFS(files, append([]string{"base.html", name + ".html"}, partials[name]...)...)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", name, err)
		}
		pages[name] = t
	}
	return pages, nil
}

// render writes a page, after rendering it completely: a template error
// gives a 500 and no partial page.
func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, data pageData) {
	s.renderStatus(w, r, http.StatusOK, name, data)
}

// renderStatus is render with the status code code.
func (s *Server) renderStatus(w http.ResponseWriter, r *http.Request, code int, name string, data pageData) {
	data.CSRFField = auth.CSRFFieldName
	if code == http.StatusOK {
		data.Flash, data.FlashInfo, data.FlashLink = takeFlash(w, r)
	}
	// The banner, except on the page that already says it and on the page
	// of a refused identity, which offers nothing to write.
	if s.publicOrigin == "" && name != "relogin" && (data.Message == nil || data.Message.Text != writesDisabledText) {
		data.WritesDisabled = writesDisabledText
	}
	// The count of the Lifetime requests waiting, on every page of an
	// administrator (decision 41): the badge of the Approvals entry and the
	// bell. A normal user's page never carries it (F6).
	if data.Admin && data.User != "" {
		data.ApprovalsWaiting = s.approvalsWaiting(r.Context())
	}
	var buf bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&buf, "base.html", data); err != nil {
		s.log.Error("rendering a page failed", "page", name, "error", err)
		plain(w, http.StatusInternalServerError, "internal error")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}

// handleRoot sends the root to the inventory.
func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, routeInventory, http.StatusSeeOther)
}

// inventoryView returns the view, or writes the error response. The page
// after a save that changed a pool or a team (its flash, round 8) reads
// fresh: the Approvals row shows the limit just saved, not the cache's; a
// node switch, the node's new label.
func (s *Server) inventoryView(w http.ResponseWriter, r *http.Request) (*InventoryView, bool) {
	refresh := r.URL.Query().Get("refresh") != ""
	if c, err := r.Cookie(flashCookie); err == nil && slices.Contains([]string{"pool-saved", "team-saved", "node-off", "node-on"}, c.Value) {
		refresh = true
	}
	v, err := s.inventory.View(r.Context(), refresh)
	if err != nil {
		s.log.Error("inventory failed", "error", err)
		if r.Context().Err() != nil {
			s.refuseUnavailable(w, r)
			return nil, false
		}
		s.refuseInternal(w, r)
		return nil, false
	}
	return v, true
}

func (s *Server) handleInventoryPage(w http.ResponseWriter, r *http.Request) {
	v, ok := s.inventoryView(w, r)
	if !ok {
		return
	}
	id, _ := auth.FromContext(r.Context())
	admin, err := s.checker.IsAdmin(r.Context(), id)
	if err != nil {
		// Treated as not an administrator.
		s.log.Warn("admin check failed", "user", id.User, "error", err)
	}
	mine := s.readerTeams(r, id)
	page, legend := inventoryPage(v, s.now(), admin, mine)
	tiles := inventoryTiles(page)
	if t, ok := s.teamQuotaTile(r.Context(), mine); ok && len(tiles) > 0 {
		tiles[len(tiles)-1] = t
	}
	s.render(w, r, "inventory", pageData{
		User:         id.User,
		Admin:        admin,
		Active:       "inventory",
		CacheSeconds: int(InventoryCacheTTL.Seconds()),
		Inv:          page,
		InvTiles:     tiles,
		InvLegend:    legend,
		Live:         s.pageVersion(r, id),
	})
}

// readerTeams are the teams of the namespaces whose reservations the reader
// may list, as My reservations reads them (the cached listing, access reviews
// and team labels), sorted, each with one of its namespaces; nil when they
// cannot be read, and the page then names no team to a user. The answer is
// kept per identity for the access cache's TTL (SARCacheTTL, at most
// auth.DefaultCacheSize identities): a miss costs the cached namespace
// listing, the cached team labels and one cached access review per
// namespace of the reader; a hit costs nothing. A failure is not kept.
func (s *Server) readerTeams(r *http.Request, id auth.Identity) *readerTeamSet {
	if set, ok := s.teamSets.Get(id.Key()); ok {
		return set
	}
	l, err := s.namespaces.UserListing(r.Context(), id)
	if err != nil {
		s.log.Warn("the reader's namespaces cannot be read; the Inventory names no team", "user", id.User, "error", err)
		return nil
	}
	list, keys := l.Namespaces, l.Keys
	metas, err := s.namespaces.TeamNamespaces(r.Context(), keys)
	if err != nil {
		s.log.Warn("the team labels cannot be read; the Inventory names no team", "user", id.User, "error", err)
		return nil
	}
	set := &readerTeamSet{snap: teams.Resolve(keys, metas), ns: map[string]string{}}
	for _, n := range list {
		if m, ok := set.snap.Of(n.Name); ok && set.ns[m.Team] == "" && s.canListAssignments(r, id, n.Name) {
			set.ns[m.Team] = n.Name
			set.names = append(set.names, m.Team)
		}
	}
	slices.Sort(set.names)
	// The pools whose card nodes the reader sees (decision 38, withNodes).
	// When their access cannot be read the set is answered without them
	// and not kept, like any failure.
	if set.open = s.openPools(r.Context(), list, metas, set.snap); set.open == nil {
		return set
	}
	s.teamSets.Set(id.Key(), set)
	return set
}

// readerTeamSet is readerTeams' answer.
type readerTeamSet struct {
	names []string
	// ns is a namespace of each team, the anchor of its card on My reservations.
	ns   map[string]string
	snap *teams.Teams
	// open are the pools open to the teams of the namespaces the reader may
	// write (openPools); nil when they could not be read.
	open map[string]bool
}

// has tells whether team is one of the reader's (none on a nil set).
func (t *readerTeamSet) has(team string) bool { return t != nil && slices.Contains(t.names, team) }

// teamQuotaTile is the Inventory's fourth tile for a reader with a team
// (decision 37): one line per team of his, linked to its section of My
// namespaces (decision 42), with what it holds of its limit in each pool it
// may use. The figure is the first limit of a single team, the count of
// teams otherwise; ok is false without a team, and the tile stays the
// largest free slice.
func (s *Server) teamQuotaTile(ctx context.Context, mine *readerTeamSet) (tile, bool) {
	if mine == nil || len(mine.names) == 0 {
		return tile{}, false
	}
	t := tile{Label: "My team's limit"}
	reads := teamReads{ctx: ctx, s: s}
	for _, team := range mine.names {
		st, _, err := reads.standings(team, mine.snap, pools.AnyLevel)
		text, figure := teamQuotaLine(st, err)
		t.Figure = figure
		t.Lines = append(t.Lines, tileLine{Link: tileLink{Href: "/namespaces#team-" + mine.ns[team], Text: team}, Text: text})
	}
	if len(mine.names) > 1 {
		t.Figure = strconv.Itoa(len(mine.names)) + " teams"
	}
	return t, true
}

// teamQuotaLine is the text of a team's line on the tile and the figure the
// tile shows for a reader with that one team: its first limit, "No limit"
// when the pools it may use have none, and "Switched off" or "-" when no
// limit applies to it now.
func teamQuotaLine(st []poolStanding, err error) (text, figure string) {
	if err != nil {
		return "its limit cannot be read now", "-"
	}
	var parts []string
	figure = "No limit"
	limited := false
	for _, p := range st {
		if p.Reason == v1alpha1.ReasonTeamDisabled {
			return "switched off", "Switched off"
		}
		switch {
		case !p.open():
		case p.Access.Limit != nil:
			f := strings.TrimSuffix(gb(p.Used), nbsp+"GB") + " / " + gb(*p.Access.Limit)
			parts = append(parts, p.Title+": "+f)
			if !limited {
				figure, limited = f, true
			}
		default:
			parts = append(parts, p.Title+": no limit")
		}
	}
	if len(parts) == 0 {
		return "no pool open", "-"
	}
	return strings.Join(parts, ", "), figure
}

func (s *Server) handleInventoryAPI(w http.ResponseWriter, r *http.Request) {
	if v, ok := s.inventoryView(w, r); ok {
		id, _ := auth.FromContext(r.Context())
		writeJSON(w, s.withNodes(r, id, v))
	}
}

// handleStatic serves the embedded static files. It needs no identity, so
// that the assets of a page load before and after a login; they hold nothing
// of the cluster. Only GET and HEAD, only regular files: no directory
// listing.
func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		plain(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	name := r.URL.Path[len(routeStatic):]
	if name == "" || !fs.ValidPath(name) || path.Clean(name) != name {
		plain(w, http.StatusNotFound, "not found")
		return
	}
	if info, err := fs.Stat(s.static, name); err != nil || !info.Mode().IsRegular() {
		plain(w, http.StatusNotFound, "not found")
		return
	}
	w.Header().Set("Cache-Control", staticMaxAge)
	http.ServeFileFS(w, r, s.static, name) //nolint:gosec // G703: name passed fs.ValidPath and path.Clean above and is served from the embedded fs, not the disk
}

// faviconMaxAge is how long browsers keep the answer to /favicon.ico.
const faviconMaxAge = "public, max-age=86400"

// handleFavicon answers the /favicon.ico browsers ask for by themselves
// (the pages name /static/favicon.svg): 204, at once, with no identity and
// nothing of the cluster, kept for a day, instead of a 404 page.
func (s *Server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		plain(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	w.Header().Set("Cache-Control", faviconMaxAge)
	w.WriteHeader(http.StatusNoContent)
}

// flashCookie carries the result of a write across the redirect that follows
// it. It holds a key of flashTexts, never text: a forged value shows nothing.
const flashCookie = "opengpuaas_flash"

// flashTexts are the results the pages announce (a message and, with script,
// a toast) after a successful write.
var flashTexts = map[string]string{
	"renewed":         "Reservation renewed.",
	"extended":        "Days added.",
	"time-stored":     "Stored. Not granted if the GPU's node is no longer in the pool.",
	"lifetime":        "Lifetime requested. It keeps its end date until an administrator approves.",
	"released":        "Reservation released.",
	"reclaimed":       "Reservation reclaimed: its pods are being stopped.",
	"namespace-saved": "Namespace updated.",
	"pool-saved":      "Pool saved.",
	// The writes of a managed pool.
	"pool-created":        "Pool created. It is being prepared.",
	"pool-nodes-changed":  "Nodes changed. The operator looks at them now.",
	"pool-deletion-asked": "Deletion asked. This page shows how far it is.",
	"pool-deleted":        "Pool deleted.",
	"pool-as-wanted":      "Nothing was changed: the pool is already like this.",
	"price-added":         "Price entry added.",
	"price-removed":       "Entry removed. A price that had started by the controller's clock stays: look at the prices of the pool.",
	// The maintenance editor (decision 42: each action its own words).
	"maintenance-set":     "Card put in maintenance.",
	"maintenance-cleared": "Maintenance cleared.",
	"team-saved":          "Team saved.",
	"no-change":           "Nothing changed: the values are the ones already set.",

	// The Approvals page and the direct switch.
	"lifetime-approved": "Lifetime approved.",
	"lifetime-refused":  "Lifetime refused.",
	"lifetime-set":      "Made Lifetime.",

	// The MIG switch of the Settings page.
	"notifications-changed": "Reservation notification settings saved.",
	"mig-dynamic":           "MIG mode set to Dynamic. The operator applies it within seconds; the driver's Dynamic MIG setting (an alpha feature gate) is still yours to change.",
	"mig-static":            "MIG mode set to Static. The operator applies it within seconds; the driver's Dynamic MIG setting (an alpha feature gate) is still yours to change.",

	// The node switch of Pools and cards (decision 91).
	// What happens to the node's GPU setup depends on the setting
	// switchGPUStack: its card below says it (W22 section 6).
	"node-off": "Node taken out of OpenGPUaaS. Its reservations run to their end; its card below shows its GPU setup.",
	"node-on":  "Node brought back to OpenGPUaaS. Its card below shows when it rejoins its pools.",
}

// flashLink is the link a toast ends with: where to do what it names.
type flashLink struct{ Href, Text string }

// flashLinks are the toasts that lead somewhere (round 7): the switch's
// other half is in the guide.
var flashLinks = map[string]flashLink{
	"mig-dynamic": {"/admin/guide#change-the-mig-mode", "How to change it"},
	"mig-static":  {"/admin/guide#change-the-mig-mode", "How to change it"},
	"node-off":    {guideNodes, "How to use it"},
}

// redirectDone redirects to the page to after a successful write and has that
// page announce the result key.
func redirectDone(w http.ResponseWriter, r *http.Request, to, key string) {
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: key, Path: "/", MaxAge: 60, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// flashNeutral are the results that are no success to celebrate (decision
// 42): the toast is a plain information, not a green check.
var flashNeutral = map[string]bool{"lifetime-refused": true, "no-change": true, "pool-as-wanted": true, "time-stored": true}

// takeFlash returns the result announced by the previous write, whether it
// is a neutral one, its link if any, and clears it.
func takeFlash(w http.ResponseWriter, r *http.Request) (text string, neutral bool, link flashLink) {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return "", false, flashLink{}
	}
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: "", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	return flashTexts[c.Value], flashNeutral[c.Value], flashLinks[c.Value]
}
