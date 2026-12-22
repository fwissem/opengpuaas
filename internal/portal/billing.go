package portal

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Routes of the billing report and its exports (decision 16). Every one is
// a GET in s.api; the only billing write is the price editor's pool save.
const (
	routeBilling                  = "/billing"
	routeAdminBilling             = "/admin/billing" // answers 303 to routeAdminUsage
	routeAdminUsage               = "/admin/usage"
	routeBillingTeam              = "/api/v1/billing/{month}/teams/{team}"
	routeBillingTeamReportCSV     = routeBillingTeam + "/report.csv"
	routeBillingTeamReportJSON    = routeBillingTeam + "/report.json"
	routeBillingTeamIntervalsCSV  = routeBillingTeam + "/intervals.csv"
	routeBillingTeamIntervalsJSON = routeBillingTeam + "/intervals.json"
	routeBillingOrganisations     = "/api/v1/billing/{month}/organisations"
	routeBillingIntervalsCSV      = "/api/v1/billing/{month}/intervals.csv"
	routeBillingIntervalsJSON     = "/api/v1/billing/{month}/intervals.json"
)

const (
	// billingExportCap is the most rows one file holds (O9): beyond, 413.
	billingExportCap = 50_000
	// How long a month's records are reused (O10); every request still
	// runs its own access check.
	billingCacheCurrent = time.Minute
	billingCachePast    = 10 * time.Minute
	// BillingReadRateLimit is how many billing requests (pages and files)
	// one identity may send in a minute (F11): each one asks the API server
	// afresh whether the caller is an administrator.
	BillingReadRateLimit = 60
)

// billingCache holds each month's records, read in pages from the API
// server (never an informer), and what is computed from them.
type billingCache struct {
	mu     sync.Mutex
	months map[billing.Month]cachedRecords
	// flight merges the concurrent reads of one month, and the concurrent
	// computations of one derived value.
	flight singleflight.Group
}

// cachedRecords are a month's records, read at at and reused until expires,
// set when they are stored: the TTL of the month as it was then. derived
// holds the figures and rows computed from them (derived), dropped with
// them.
type cachedRecords struct {
	records     []billing.Record
	at, expires time.Time
	derived     map[string]computed
}

// computed is a value derived from a month's records, and when it was
// computed: the open intervals in it run to at.
type computed struct {
	v  any
	at time.Time
}

// derived returns compute(now), computed once for the records rs of m while
// they are the ones cached, with the time it was computed: the figures of a
// month are the same for every caller until its records are read again
// (F11), so a request no longer recomputes every team's. Concurrent misses
// share one computation. The value is shared: callers only read it.
func (c *billingCache) derived(m billing.Month, rs []billing.Record, key string, now time.Time, compute func(time.Time) any) computed {
	// cached tells whether rs are the records cached for m: the same slice,
	// or both empty, which give the same figures. The caller holds c.mu.
	cached := func() (cachedRecords, bool) {
		cur, ok := c.months[m]
		return cur, ok && len(cur.records) == len(rs) && (len(rs) == 0 || &cur.records[0] == &rs[0])
	}
	c.mu.Lock()
	cur, ok := cached()
	v, hit := cur.derived[key]
	c.mu.Unlock()
	switch {
	case !ok:
		return computed{compute(now), now} // not the cached records: nothing to share
	case hit:
		return v
	}
	// One flight per cached entry, told apart by the time it was read.
	read := cur.at
	got, _, _ := c.flight.Do(fmt.Sprintf("derived\x00%s\x00%s\x00%d", m, key, read.UnixNano()), func() (any, error) {
		v := computed{compute(now), now}
		c.mu.Lock()
		defer c.mu.Unlock()
		if cur, ok := cached(); ok && cur.at.Equal(read) {
			if cur.derived == nil {
				cur.derived = map[string]computed{}
				c.months[m] = cur
			}
			cur.derived[key] = v
		}
		return v, nil
	})
	v, _ = got.(computed)
	return v
}

// billingFigures is billing.Figures of the month's records grouped by g,
// computed once per grouping while rs are the month's cached records, and
// the time it was computed: open intervals run to it, at most the records'
// own TTL ago.
func (s *Server) billingFigures(m billing.Month, rs []billing.Record, now time.Time, g grouping) ([]billing.Line, time.Time) {
	c := s.billingRecords.derived(m, rs, fmt.Sprintf("figures%+v", g), now, func(at time.Time) any { return billing.Figures(rs, m, at, g.key) })
	lines, _ := c.v.([]billing.Line)
	return lines, c.at
}

// billingRows is billing.Rows of the month's records, computed once while rs
// are the month's cached records, and the time it was computed.
func (s *Server) billingRows(m billing.Month, rs []billing.Record, now time.Time) ([]billing.Row, time.Time) {
	c := s.billingRecords.derived(m, rs, "rows", now, func(at time.Time) any { return billing.Rows(rs, m, at) })
	rows, _ := c.v.([]billing.Row)
	return rows, c.at
}

// fresh returns the stored records of m while they have not expired at now.
func (c *billingCache) fresh(m billing.Month, now time.Time) ([]billing.Record, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	got, ok := c.months[m]
	if !ok || now.Before(got.at) || !now.Before(got.expires) {
		return nil, false
	}
	return got.records, true
}

// store keeps the records of m read at now, 60 s for the month of now and
// 10 minutes for a past one, and drops what has expired.
func (c *billingCache) store(m billing.Month, rs []billing.Record, now time.Time) {
	ttl := billingCachePast
	if m == billing.MonthOf(now) {
		ttl = billingCacheCurrent
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.months == nil {
		c.months = map[billing.Month]cachedRecords{}
	}
	for k, v := range c.months {
		if !now.Before(v.expires) {
			delete(c.months, k)
		}
	}
	c.months[m] = cachedRecords{records: rs, at: now, expires: now.Add(ttl)}
}

// monthRecords returns the records with an interval in m, from the cache
// while they are fresh; concurrent misses of a month share one read. The
// records are shared: callers only read them.
func (s *Server) monthRecords(ctx context.Context, m billing.Month) ([]billing.Record, error) {
	c := &s.billingRecords
	if rs, ok := c.fresh(m, s.now()); ok {
		return rs, nil
	}
	ch := c.flight.DoChan(m.String(), func() (any, error) {
		// Look again: a read that ended just before may have stored it.
		if rs, ok := c.fresh(m, s.now()); ok {
			return rs, nil
		}
		// The shared read runs detached from the first caller's end, bounded
		// on its own (as the namespace listing).
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.RequestTimeout)
		defer cancel()
		rs, err := s.billing.List(fctx, billing.Query{Month: &m})
		if err != nil {
			return nil, err
		}
		c.store(m, rs, s.now())
		return rs, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		rs, _ := res.Val.([]billing.Record)
		return rs, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// billingCaller is who reads the figures and what they may read (design
// 5.1): an administrator everything; a user the teams of the namespaces
// listed for them, the intervals of those where they may list reservations,
// never an organisation.
type billingCaller struct {
	id    auth.Identity
	admin bool
	// org: the organisation key is set; read for administrators only.
	org    bool
	teams  []string
	listed []Namespace
}

func (c billingCaller) sees(team string) bool { return c.admin || slices.Contains(c.teams, team) }

// billingCaller resolves the caller, or writes the error response.
func (s *Server) billingCaller(w http.ResponseWriter, r *http.Request) (billingCaller, bool) {
	id, _ := auth.FromContext(r.Context())
	if !s.billingLimiter.allow(id.Key()) {
		s.log.Info("billing rate limit exceeded", "path", r.URL.Path, "user", id.User)
		w.Header().Set("Retry-After", "1")
		s.refuse(w, r, refusal{code: http.StatusTooManyRequests, plain: "too many requests", title: "Too many requests",
			text: "Too many billing reports in a short time. Wait a minute and try again."})
		return billingCaller{}, false
	}
	if s.billing == nil {
		s.log.Error("billing report asked for, but the portal has no application namespace to read the records from")
		s.refuseUnavailable(w, r)
		return billingCaller{}, false
	}
	admin, err := s.checker.IsAdminFresh(r.Context(), id)
	if err != nil {
		s.log.Error("admin check failed", "path", r.URL.Path, "user", id.User, "error", err)
		s.refuseUnavailable(w, r)
		return billingCaller{}, false
	}
	c := billingCaller{id: id, admin: admin}
	if admin {
		keys, err := s.teamKeys(r.Context())
		if err != nil {
			s.log.Error("the team label keys cannot be read", "error", err)
			s.refuseUnavailable(w, r)
			return billingCaller{}, false
		}
		c.org = keys.Org != ""
		return c, true
	}
	l, ok := s.userListing(w, r, id)
	if !ok {
		return billingCaller{}, false
	}
	list, keys := l.Namespaces, l.Keys
	metas, err := s.namespaces.TeamNamespaces(r.Context(), keys)
	if err != nil {
		s.log.Error("listing the namespaces failed", "error", err)
		s.refuseUnavailable(w, r)
		return billingCaller{}, false
	}
	snap := teams.Resolve(keys, metas)
	for _, n := range list {
		if m, ok := snap.Of(n.Name); ok && !slices.Contains(c.teams, m.Team) {
			c.teams = append(c.teams, m.Team)
		}
	}
	slices.Sort(c.teams)
	c.listed = list
	return c, true
}

// exportable are the namespaces whose intervals a user may export: listed
// for them, and where they may list reservations (cached access reviews). A
// review that fails is an error, never a silent "no": a finance file must
// not be partial.
func (s *Server) exportable(r *http.Request, c billingCaller) (map[string]bool, error) {
	out := map[string]bool{}
	for _, n := range c.listed {
		if n.NoTeam {
			// No team, no team report to export (decision 44).
			continue
		}
		ok, err := s.checker.Can(r.Context(), c.id, verbList, auth.APIGroup, resourceAssignments, n.Name, "")
		if err != nil {
			return nil, fmt.Errorf("access review in namespace %s: %w", n.Name, err)
		}
		if ok {
			out[n.Name] = true
		}
	}
	return out, nil
}

// exportableOr503 is exportable, or the 503 answer.
func (s *Server) exportableOr503(w http.ResponseWriter, r *http.Request, c billingCaller) (map[string]bool, bool) {
	out, err := s.exportable(r, c)
	if err != nil {
		s.log.Error("the billing export's access reviews failed", "user", c.id.User, "error", err)
		s.refuseUnavailable(w, r)
		return nil, false
	}
	return out, true
}

// retentionOf reads billingRetentionMonths of the policy parameters as the
// controller does: absent is the default. A value out of range is not
// applied (problem says so); the controller then keeps the last valid value
// it read, which the portal does not know, so the default stands here.
func retentionOf(params map[string]string) (months int, problem string) {
	v := params[billing.ParamRetentionMonths]
	if v == "" {
		return billing.DefaultRetentionMonths, ""
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < billing.MinRetentionMonths || n > billing.MaxRetentionMonths {
		return billing.DefaultRetentionMonths, fmt.Sprintf("The value %q of %s is not a number of months from %d to %d: the controller keeps "+
			"the last valid value it read, and the report offers the default, %d months.", v, billing.ParamRetentionMonths,
			billing.MinRetentionMonths, billing.MaxRetentionMonths, billing.DefaultRetentionMonths)
	}
	return n, ""
}

// billingExport is the writer of the files of m for c: the organisation, the
// list prices and what changes them are for administrators only. The columns
// of the money are there when the site has a currency (parameters that cannot
// be read: when the file holds an amount).
func (s *Server) billingExport(ctx context.Context, c billingCaller, m billing.Month) billing.Export {
	params, err := s.readParams(ctx)
	if err != nil {
		s.log.Warn("the policy parameters cannot be read: the currency of the site is not known", "error", err)
	}
	currency, err := billing.ParseCurrency(params[billing.ParamCurrency])
	return billing.Export{Month: m, WithOrganisation: c.admin && c.org, Currency: err == nil && currency != "", Admin: c.admin}
}

// billingMonths are the current month and the oldest within retention: the
// keeper deletes the records whose last interval ended before the oldest.
func (s *Server) billingMonths(ctx context.Context) (cur, oldest billing.Month) {
	params, err := s.readParams(ctx)
	if err != nil {
		params = nil
		s.log.Warn("the policy parameters cannot be read: the billing retention is not known, the default is used",
			"months", billing.DefaultRetentionMonths, "error", err)
	}
	months, _ := retentionOf(params)
	cur = billing.MonthOf(s.now())
	return cur, billing.MonthOf(cur.Start().AddDate(0, -months, 0))
}

// billingMonth reads a month: YYYY-MM, not after the current one, not
// before the retention.
func (s *Server) billingMonth(ctx context.Context, v string) (billing.Month, bool) {
	m, err := billing.ParseMonth(v)
	if err != nil {
		return m, false
	}
	cur, oldest := s.billingMonths(ctx)
	return m, !m.Start().After(cur.Start()) && !m.Start().Before(oldest.Start())
}

// billingAdminRequest resolves an administrator and the month of the path,
// and reads the month's records: 404 to a user. It writes the error
// response.
func (s *Server) billingAdminRequest(w http.ResponseWriter, r *http.Request) (billingCaller, billing.Month, []billing.Record, bool) {
	c, ok := s.billingCaller(w, r)
	if !ok {
		return c, billing.Month{}, nil, false
	}
	m, ok := s.billingMonth(r.Context(), r.PathValue("month"))
	if !ok || !c.admin {
		s.refuseNotFound(w, r)
		return c, m, nil, false
	}
	rs, ok := s.billingRecordsOf(w, r, m)
	return c, m, rs, ok
}

func (s *Server) billingRecordsOf(w http.ResponseWriter, r *http.Request, m billing.Month) ([]billing.Record, bool) {
	rs, err := s.monthRecords(r.Context(), m)
	if err != nil {
		s.log.Error("reading the billing records failed", "month", m.String(), "error", err)
		s.refuseUnavailable(w, r)
		return nil, false
	}
	return rs, true
}

// sendBilling answers n rows written by write: CSV when file ends in .csv,
// else JSON; an attachment named file unless it is empty; 413 above the cap.
func (s *Server) sendBilling(w http.ResponseWriter, r *http.Request, n int, file string, write func(io.Writer) error) {
	if n > billingExportCap {
		s.refuse(w, r, refusal{code: http.StatusRequestEntityTooLarge,
			plain: fmt.Sprintf("more than %d rows: narrow it to one team", billingExportCap)})
		return
	}
	ct := "application/json; charset=utf-8"
	if path.Ext(file) == ".csv" {
		ct = "text/csv; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	if file != "" {
		// The month and a team (a label value) only: safe in the header.
		w.Header().Set("Content-Disposition", `attachment; filename="`+file+`"`)
	}
	if err := write(w); err != nil {
		s.log.Error("writing a billing file failed", "path", r.URL.Path, "error", err)
	}
}

// billingFile is one of a team's files.
type billingFile struct {
	intervals bool
	// ext is "csv" or "json"; "" is the JSON report, not as a file.
	ext string
}

// handleBillingTeam serves a team's report or intervals: 404 for a team that
// is not the caller's, and a user's intervals only of the namespaces they
// may list reservations of.
func (s *Server) handleBillingTeam(f billingFile) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, ok := s.billingCaller(w, r)
		if !ok {
			return
		}
		m, ok := s.billingMonth(r.Context(), r.PathValue("month"))
		team := r.PathValue("team")
		if !ok || len(validation.IsValidLabelValue(team)) > 0 || !c.sees(team) {
			s.refuseNotFound(w, r)
			return
		}
		rs, ok := s.billingRecordsOf(w, r, m)
		if !ok {
			return
		}
		e := s.billingExport(r.Context(), c, m)
		file := "opengpuaas-billing-" + m.String() + "-" + team
		if f.intervals {
			var allowed map[string]bool
			if !c.admin {
				if allowed, ok = s.exportableOr503(w, r, c); !ok {
					return
				}
			}
			all, at := s.billingRows(m, rs, s.now())
			e.GeneratedAt = at
			var rows []billing.Row
			for _, row := range all {
				if row.Team == team && (c.admin || allowed[row.Namespace]) {
					rows = append(rows, row)
				}
			}
			if s.teamGone(w, r, c, team, len(rows)) {
				return
			}
			file += "-intervals." + f.ext
			s.sendBilling(w, r, len(rows), file, func(out io.Writer) error {
				if f.ext == "csv" {
					return e.WriteCSV(out, rows)
				}
				return e.WriteJSON(out, rows)
			})
			return
		}
		all, at := s.billingFigures(m, rs, s.now(), grouping{every: true, withOrg: e.WithOrganisation})
		e.GeneratedAt = at
		var lines []billing.Line
		for _, l := range all {
			if l.Team == team {
				lines = append(lines, l)
			}
		}
		if s.teamGone(w, r, c, team, len(lines)) {
			return
		}
		file += "-report." + f.ext
		if f.ext == "" {
			file = ""
		}
		s.sendBilling(w, r, len(lines), file, func(out io.Writer) error {
			if f.ext == "csv" {
				return e.WriteLinesCSV(out, lines)
			}
			return e.WriteLinesJSON(out, lines)
		})
	}
}

// handleBillingOrganisations serves the figures per organisation, to
// administrators while the organisation key is set; 404 otherwise.
func (s *Server) handleBillingOrganisations(w http.ResponseWriter, r *http.Request) {
	c, m, rs, ok := s.billingAdminRequest(w, r)
	if !ok {
		return
	}
	if !c.org {
		s.refuseNotFound(w, r)
		return
	}
	lines, at := s.billingFigures(m, rs, s.now(), grouping{group: groupOrganisation})
	e := s.billingExport(r.Context(), c, m)
	e.GeneratedAt = at
	s.sendBilling(w, r, len(lines), "", func(out io.Writer) error { return e.WriteLinesJSON(out, lines) })
}

// handleBillingIntervals serves every interval of the month, to
// administrators.
func (s *Server) handleBillingIntervals(ext string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, m, rs, ok := s.billingAdminRequest(w, r)
		if !ok {
			return
		}
		rows, at := s.billingRows(m, rs, s.now())
		e := s.billingExport(r.Context(), c, m)
		e.GeneratedAt = at
		s.sendBilling(w, r, len(rows), "opengpuaas-billing-"+m.String()+"-intervals."+ext, func(out io.Writer) error {
			if ext == "csv" {
				return e.WriteCSV(out, rows)
			}
			return e.WriteJSON(out, rows)
		})
	}
}

// billingOption is an option of a select of the report's form.
type billingOption struct{ Value, Text string }

// The groupings of the report page.
const (
	groupTeam         = "team"
	groupOrganisation = "organisation"
	groupNamespace    = "namespace"
	groupPool         = "pool"
	groupModel        = "model"
	groupKind         = "kind"
)

var groupTitles = map[string]string{
	groupTeam: "Team", groupOrganisation: "Organisation", groupNamespace: "Namespace", groupPool: "Pool", groupModel: "Card model",
	groupKind: "Kind",
}

// billingLine is a row of the report table. An empty Used is not measured,
// an empty Cost unpriced (never 0); an empty CardHours no whole card (the row
// holds slices only, "none"); Unpriced is the GB-hours without a weight of a
// row that has a cost too.
type billingLine struct {
	Key, Organisation, Team string
	// FiguresOnly marks a namespace whose intervals are not in the user's
	// export (a teammate's).
	FiguresOnly                              bool
	GBHours, CardHours, Used, Cost, Unpriced string
}

func lineView(l billing.Line, key string) billingLine {
	v := billingLine{Key: key, Organisation: l.Organisation, Team: l.Team,
		GBHours: billing.Decimal(l.GBHours()), Cost: costText(l)}
	if l.CardSeconds.Sign() > 0 {
		v.CardHours = billing.Decimal(l.CardHours())
	}
	if l.UsedMeasured {
		v.Used = billing.Decimal(new(big.Rat).SetFrac64(l.UsedGPUSeconds, 3600))
	}
	if v.Cost != "" && l.UnpricedByteSeconds.Sign() > 0 {
		v.Unpriced = billing.Decimal(l.UnpricedGBHours())
	}
	return v
}

// costText is what l costs: its cost units, then each amount of money with
// its currency, never added up; "" when nothing of it had a price.
func costText(l billing.Line) string {
	var parts []string
	if l.Cost != nil {
		parts = append(parts, billing.Decimal(l.Cost))
	}
	for _, c := range slices.Sorted(maps.Keys(l.Amounts)) {
		parts = append(parts, billing.Cents(l.Amounts[c])+" "+c)
	}
	return strings.Join(parts, ", ")
}

// billingPage is the data of the report page, a user's (one team) or the
// Admin view's (every team).
type billingPage struct {
	Admin                 bool
	Month, Team, Group    string
	AsOf                  time.Time
	Months, Teams         []string
	Groups                []billingOption
	Current               bool
	KeyTitle              string
	OrgColumn, TeamColumn bool
	KeyColumns            int
	Lines                 []billingLine
	Total                 *billingLine
	Count, More           int
	Unpriced              string
	// NotCharged counts the intervals with impossible hours, which are in no
	// figure of the page, NotChargedGBHours is what they recorded and
	// NotChargedRows names them (administrators only).
	NotCharged        int
	NotChargedGBHours string
	NotChargedRows    []notChargedView
	// NotChecked counts the intervals nothing can check, for administrators:
	// they are in the figures.
	NotChecked int
	// OrgOn tells the Admin view that the organisation key is set.
	OrgOn bool
	// Base is the API path of the files of the page.
	Base string
	// NoTeam: none of the user's namespaces has a team.
	NoTeam bool
	// AdminLink leads an administrator from /billing to every team's report.
	AdminLink bool
}

// notChargedView is an interval with impossible hours on the
// administrators' report: the hours it recorded in the month, and the most
// the reservation can have held.
type notChargedView struct {
	Namespace, Reservation, Team string
	Start, End                   time.Time // End zero: still open
	Recorded, Possible           string
	// Missing: its end is before its start, so its hours are not recorded.
	Missing bool
}

func (s *Server) handleBillingPage(w http.ResponseWriter, r *http.Request) {
	s.billingPage(w, r, false)
}

func (s *Server) handleAdminBillingPage(w http.ResponseWriter, r *http.Request) {
	s.billingPage(w, r, true)
}

// billingPage renders the report of a month: on /billing one team of the
// caller's, on /admin/billing every team.
func (s *Server) billingPage(w http.ResponseWriter, r *http.Request, adminView bool) {
	c, ok := s.billingCaller(w, r)
	if !ok {
		return
	}
	// The filter follows the caller, not the route (the route already
	// requires an administrator).
	if adminView && !c.admin {
		s.refuseNotFound(w, r)
		return
	}
	q := r.URL.Query()
	now := s.now()
	cur, oldest := s.billingMonths(r.Context())
	m, ok := s.billingMonth(r.Context(), cmp.Or(q.Get("month"), cur.String()))
	team := q.Get("team")
	if !ok || !adminView && team != "" && (len(validation.IsValidLabelValue(team)) > 0 || !c.sees(team)) {
		s.refuseNotFound(w, r)
		return
	}
	page := &billingPage{Admin: adminView, Month: m.String(), Current: m == cur, AsOf: now,
		AdminLink: c.admin && !adminView}
	// A user without a team: nothing to read.
	if !adminView && !c.admin && len(c.teams) == 0 {
		page.NoTeam = true
		s.renderBilling(w, r, c, page)
		return
	}
	rs, ok := s.billingRecordsOf(w, r, m)
	if !ok {
		return
	}
	for x := cur; !x.Start().Before(oldest.Start()); x = x.Prev() {
		page.Months = append(page.Months, x.String())
	}
	if !adminView {
		page.Teams = c.teams
		if c.admin {
			page.Teams = nil
			byTeam, _ := s.billingFigures(m, rs, now, grouping{group: groupTeam})
			for _, l := range byTeam {
				page.Teams = append(page.Teams, l.Team)
			}
		}
		if team == "" && len(page.Teams) > 0 {
			team = page.Teams[0]
		}
		if team != "" && !slices.Contains(page.Teams, team) {
			page.Teams = append(page.Teams, team) // an administrator's team with no figure this month
		}
		page.Team = team
		page.Base = "/api/v1/billing/" + m.String() + "/teams/" + url.PathEscape(team)
	} else {
		page.Base = "/api/v1/billing/" + m.String()
	}
	groups := []string{groupNamespace, groupPool, groupModel, groupKind}
	if adminView {
		groups = []string{groupTeam, groupNamespace, groupPool, groupModel, groupKind}
		if c.org {
			groups = slices.Insert(groups, 1, groupOrganisation)
		}
	}
	page.Group = q.Get("group")
	if !slices.Contains(groups, page.Group) {
		page.Group = groups[0]
	}
	for _, g := range groups {
		page.Groups = append(page.Groups, billingOption{Value: g, Text: groupTitles[g]})
	}
	page.KeyTitle = groupTitles[page.Group]
	page.OrgColumn = adminView && c.org && page.Group == groupTeam
	page.TeamColumn = adminView && page.Group == groupNamespace
	page.KeyColumns = 1
	if page.OrgColumn || page.TeamColumn {
		page.KeyColumns = 2
	}
	var exportable map[string]bool
	if !c.admin && page.Group == groupNamespace {
		if exportable, ok = s.exportableOr503(w, r, c); !ok {
			return
		}
	}
	page.OrgOn = c.org
	cat := s.catalog(r.Context())
	lines, linesAt := s.billingFigures(m, rs, now, grouping{group: page.Group, withTeam: !adminView, withOrg: page.OrgColumn})
	var mine []billing.Line
	for _, l := range lines {
		if !adminView && l.Team != team {
			continue
		}
		mine = append(mine, l)
		page.Count++
		if len(page.Lines) == adminTableCap {
			continue
		}
		v := lineView(l, keyText(page.Group, l.Key, cat))
		v.FiguresOnly = exportable != nil && !exportable[l.Namespace]
		page.Lines = append(page.Lines, v)
	}
	page.More = page.Count - len(page.Lines)
	// The total is the sum of the page's lines, shown or not, from the same
	// computation as the rows (decision 42): it never trails them.
	page.AsOf = linesAt
	if len(mine) > 0 {
		total := sumLines(mine)
		v := lineView(total, "")
		page.Total = &v
		if total.UnpricedByteSeconds.Sign() > 0 {
			page.Unpriced = billing.Decimal(total.UnpricedGBHours())
		}
		if page.NotCharged = total.NotCharged; page.NotCharged > 0 {
			page.NotChargedGBHours = billing.Decimal(total.NotChargedGBHours())
		}
		if adminView {
			rows, _ := s.billingRows(m, rs, now)
			page.NotChargedRows = notCharged(rows)
			for _, r := range rows {
				if r.NotChecked {
					page.NotChecked++
				}
			}
		}
	}
	s.renderBilling(w, r, c, page)
}

// sumLines is one line with the figures of lines added up.
func sumLines(lines []billing.Line) billing.Line {
	t := billing.NewLine(billing.Key{})
	for _, l := range lines {
		t.Add(l)
	}
	return t
}

// notCharged are the intervals of rows with impossible hours, for the
// administrators' report, at most adminTableCap of them.
func notCharged(rows []billing.Row) []notChargedView {
	hours := func(secs int64) string { return billing.Decimal(big.NewRat(secs, 3600)) }
	var out []notChargedView
	for _, r := range rows {
		if r.Impossible && len(out) < adminTableCap {
			out = append(out, notChargedView{Namespace: r.Namespace, Reservation: r.Reservation, Team: r.Team, Start: r.Start, End: r.End,
				Recorded: hours(r.Recorded), Possible: hours(r.Possible), Missing: r.WrongEnd})
		}
	}
	return out
}

// renderBilling renders the report page: /billing under the Billing entry
// of the navigation, or /admin/usage under the Admin view's Usage and
// billing entry, which adds the Overview's charts under the report.
func (s *Server) renderBilling(w http.ResponseWriter, r *http.Request, c billingCaller, page *billingPage) {
	name, data := "billing", s.basePage(r, c.id, "billing")
	if page.Admin {
		var ok bool
		if data, ok = s.adminPage(w, r, c.id, "usage"); !ok {
			return
		}
		name = "admin_usage"
		data.AdminO, data.Live = s.overviewPage(r.Context()), s.pageVersion(r, c.id)
	}
	data.Billing = page
	s.render(w, r, name, data)
}

// grouping is how the report lines are grouped; its value is also the key of
// the figures in the cache (billingFigures). group is one of the page's
// groupings ("" groups everything in one line); withTeam keeps the team (a
// user's page, filtered to one team), withOrg the organisation. every keeps
// every key but the size instead, the organisation only with withOrg (a team's
// report).
type grouping struct {
	group                    string
	every, withTeam, withOrg bool
}

// key is the line of k under g.
func (g grouping) key(k billing.Key) billing.Key {
	if g.every {
		k.Size = billing.Holding{} // no column tells it
		if !g.withOrg {
			k.Organisation = ""
		}
		return k
	}
	var out billing.Key
	switch g.group {
	case groupTeam:
		out.Team = k.Team
	case groupOrganisation:
		out.Organisation = k.Organisation
	case groupNamespace:
		out.Team, out.Namespace = k.Team, k.Namespace
	case groupPool:
		out.Pool = k.Pool
	case groupModel:
		out.Model = k.Model
	case groupKind:
		out.Kind = k.Kind
	}
	if g.withTeam {
		out.Team = k.Team
	}
	if g.withOrg {
		out.Organisation = k.Organisation
	}
	return out
}

// keyText is the first column of a row; a pool by its display name.
func keyText(group string, k billing.Key, cat *pools.Catalog) string {
	switch group {
	case groupTeam:
		return k.Team
	case groupOrganisation:
		return cmp.Or(k.Organisation, "no organisation")
	case groupNamespace:
		return k.Namespace
	case groupPool:
		return poolTitle(cat, k.Pool)
	case groupModel:
		return cmp.Or(k.Model, "unknown")
	}
	return k.Kind
}

// teamGone answers 404 for an administrator's request for a team that has
// no row in the month (n is 0) and does not exist in the cluster: a user's
// team always exists, an administrator may name anything. A team that is gone
// but has rows keeps its report. It returns whether it answered.
func (s *Server) teamGone(w http.ResponseWriter, r *http.Request, c billingCaller, team string, n int) bool {
	if !c.admin || n > 0 {
		return false
	}
	td, err := s.readTeams(r.Context())
	if err != nil {
		s.log.Error("reading the teams failed", "error", err)
		s.refuseUnavailable(w, r)
		return true
	}
	if td.known(team) || s.teamHasRows(r.Context(), team) {
		return false
	}
	s.refuseNotFound(w, r)
	return true
}

// teamHasRows tells whether team has a row in any month within the
// retention: a team deleted since keeps its reports, empty months too. A
// month that cannot be read counts as "has rows" (never a false 404).
func (s *Server) teamHasRows(ctx context.Context, team string) bool {
	cur, oldest := s.billingMonths(ctx)
	for m := cur; !m.Start().Before(oldest.Start()); m = m.Prev() {
		rs, err := s.monthRecords(ctx, m)
		if err != nil {
			return true
		}
		lines, _ := s.billingFigures(m, rs, s.now(), grouping{every: true})
		if slices.ContainsFunc(lines, func(l billing.Line) bool { return l.Team == team }) {
			return true
		}
	}
	return false
}

// redirectBilling answers the old /admin/billing with 303 to the report of
// Usage and billing, with the month, team and grouping it was asked for.
func redirectBilling(w http.ResponseWriter, r *http.Request) {
	to := routeAdminUsage
	if q := r.URL.RawQuery; q != "" {
		to += "?" + q
	}
	http.Redirect(w, r, to+"#report", http.StatusSeeOther) //nolint:gosec // the path is the constant; the asker's query stays after its "?"
}
