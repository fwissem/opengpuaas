package portal

import (
	"cmp"
	"maps"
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
	// The team filter matches the team shown, the one billed at the end.
	Month, Namespace, Team, Pool, Sort string
	// Months are those within the retention, newest first; Namespaces, Teams
	// and Pools (by title, the name as value) those of the month's rows, and
	// a filter value the month does not offer.
	Months, Namespaces, Teams []string
	Pools                     []billingOption
	// Rows are the first TableCap of the Matching rows.
	Rows               []pastRow
	Matching, TableCap int
	// RetentionMonths is how far back the records reach.
	RetentionMonths int
}

// pastPage reads the month (within the retention), the filters and the sort
// of the request; false for a month that is not one.
func (s *Server) pastPage(r *http.Request) (*adminPastPage, billing.Month, bool) {
	q := r.URL.Query()
	cur, oldest := s.billingMonths(r.Context())
	m, err := billing.ParseMonth(cmp.Or(q.Get(queryMonth), cur.String()))
	if err != nil || m.Start().After(cur.Start()) || m.Start().Before(oldest.Start()) {
		return nil, m, false
	}
	p := &adminPastPage{Month: m.String(), Namespace: q.Get(queryNamespace), Team: q.Get(queryTeam), Pool: q.Get(queryPool),
		TableCap: adminTableCap}
	if sort := q.Get(querySort); sort == sortFrom || sort == "-"+sortFrom {
		p.Sort = sort
	}
	for x := cur; !x.Start().Before(oldest.Start()); x = x.Prev() {
		p.Months = append(p.Months, x.String())
	}
	p.RetentionMonths = len(p.Months) - 1
	return p, m, true
}

// handleAdminPastPage serves the reservations that ended in a month, to
// administrators (billingCaller: everything; anyone else 404), read through
// the billing month cache.
func (s *Server) handleAdminPastPage(w http.ResponseWriter, r *http.Request) {
	c, ok := s.billingCaller(w, r)
	if !ok {
		return
	}
	page, m, ok := s.pastPage(r)
	if !ok || !c.admin {
		s.refuseNotFound(w, r)
		return
	}
	rs, ok := s.billingRecordsOf(w, r, m)
	if !ok {
		return
	}
	cat := s.catalog(r.Context())
	var rows []pastRow
	titles := map[string]string{}
	for _, row := range pastRows(cat, rs) {
		page.Namespaces, page.Teams = append(page.Namespaces, row.Namespace), append(page.Teams, row.Team)
		titles[row.Pool] = poolTitle(cat, row.Pool)
		if (page.Namespace == "" || row.Namespace == page.Namespace) && (page.Team == "" || row.Team == page.Team) &&
			(page.Pool == "" || row.Pool == page.Pool) {
			rows = append(rows, row)
		}
	}
	page.Namespaces, page.Teams = filterOptions(page.Namespaces, page.Namespace), filterOptions(page.Teams, page.Team)
	for _, p := range filterOptions(slices.Collect(maps.Keys(titles)), page.Pool) {
		page.Pools = append(page.Pools, billingOption{Value: p, Text: cmp.Or(titles[p], p)})
	}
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

// filterOptions are the values of a filter, sorted, once each, with the
// value chosen even when the month has none of it, so that the form shows
// it rather than "All".
func filterOptions(values []string, chosen string) []string {
	if chosen != "" {
		values = append(values, chosen)
	}
	slices.Sort(values)
	return slices.DeleteFunc(slices.Compact(values), func(v string) bool { return v == "" })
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
func (p *adminPastPage) SortState(column string) string { return ariaSort(p.Sort, column) }
