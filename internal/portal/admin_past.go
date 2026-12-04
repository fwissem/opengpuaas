package portal

import (
	"cmp"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/fwissem/opengpuaas/internal/billing"
)

// routeAdminPast is the Admin view's Past reservations, a read view of the
// Reservations tab: the reservations that ended, from the billing records.
const routeAdminPast = "/admin/past"

// Query parameters of the Past reservations page; namespace and sort are the
// Reservations page's.
const (
	queryMonth = "month"
	queryTeam  = "team"
	queryPool  = "pool"
	// sortFrom sorts by From; the default is the newest end first.
	sortFrom = "from"
)

// adminPastPage is the data of the Past reservations page.
type adminPastPage struct {
	// Month and the filters applied ("" for all), Sort "" or (-)sortFrom.
	Month, Namespace, Team, Pool, Sort string
	// Months are those within the retention, newest first; Namespaces, Teams
	// and Pools those of the month's ended records, for the filters.
	Months, Namespaces, Teams, Pools []string
	// Rows are the first TableCap of the Matching rows.
	Rows               []pastRow
	Matching, TableCap int
	// RetentionMonths is how far back the records reach.
	RetentionMonths int
}

// handleAdminPastPage serves the reservations that ended in a month, to
// administrators (billingCaller: everything; anyone else 404), read through
// the billing month cache.
func (s *Server) handleAdminPastPage(w http.ResponseWriter, r *http.Request) {
	c, ok := s.billingCaller(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	cur, oldest := s.billingMonths(r.Context())
	m, ok := s.billingMonth(r.Context(), cmp.Or(q.Get(queryMonth), cur.String()))
	if !ok || !c.admin {
		s.refuseNotFound(w, r)
		return
	}
	rs, ok := s.billingRecordsOf(w, r, m)
	if !ok {
		return
	}
	page := &adminPastPage{Month: m.String(), Namespace: q.Get(queryNamespace), Team: q.Get(queryTeam), Pool: q.Get(queryPool),
		TableCap: adminTableCap}
	if sort := q.Get(querySort); sort == sortFrom || sort == "-"+sortFrom {
		page.Sort = sort
	}
	for x := cur; !x.Start().Before(oldest.Start()); x = x.Prev() {
		page.Months = append(page.Months, x.String())
	}
	page.RetentionMonths = len(page.Months) - 1
	var matching []billing.Record
	for _, rec := range rs {
		if !rec.Ended() {
			continue
		}
		teams := []string{rec.QuotaTeam}
		for _, iv := range rec.Intervals {
			teams = append(teams, iv.Team)
		}
		page.Namespaces, page.Pools = append(page.Namespaces, rec.Namespace), append(page.Pools, rec.Pool)
		page.Teams = append(page.Teams, teams...)
		if (page.Namespace == "" || rec.Namespace == page.Namespace) && (page.Pool == "" || rec.Pool == page.Pool) &&
			(page.Team == "" || slices.Contains(teams, page.Team)) {
			matching = append(matching, rec)
		}
	}
	for _, l := range []*[]string{&page.Namespaces, &page.Teams, &page.Pools} {
		slices.Sort(*l)
		*l = slices.DeleteFunc(slices.Compact(*l), func(v string) bool { return v == "" })
	}
	rows := pastRows(s.catalog(r.Context()), matching)
	if page.Sort != "" {
		dir := 1
		if page.Sort[0] == '-' {
			dir = -1
		}
		slices.SortFunc(rows, func(a, b pastRow) int {
			return cmp.Or(dir*a.From.Compare(b.From), strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
		})
	}
	page.Matching = len(rows)
	page.Rows = rows[:min(len(rows), adminTableCap)]
	data, ok := s.adminPage(w, r, c.id, "assignments")
	if !ok {
		return
	}
	data.AdminPast = page
	s.render(w, r, "admin_past", data)
}

// SortURL is the link of the From header: the month and the filters kept,
// reversed when the table is sorted by From already.
func (p *adminPastPage) SortURL(column string) string {
	q := url.Values{queryMonth: {p.Month}}
	for k, v := range map[string]string{queryNamespace: p.Namespace, queryTeam: p.Team, queryPool: p.Pool} {
		if v != "" {
			q.Set(k, v)
		}
	}
	s := column
	if p.Sort == column {
		s = "-" + column
	}
	q.Set(querySort, s)
	return routeAdminPast + "?" + q.Encode()
}

// SortState is the aria-sort of a column header: "" when not sorted by it.
func (p *adminPastPage) SortState(column string) string {
	// The same answer as the Reservations page's headers.
	return (&adminAssignmentsPage{Sort: p.Sort}).SortState(column)
}
