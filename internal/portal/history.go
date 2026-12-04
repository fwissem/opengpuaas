package portal

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// pastNamespaceCap is the most past reservations a namespace shows on My
// namespaces; older ones are in the Billing exports.
const pastNamespaceCap = 20

// pastRow is a reservation that ended, from its billing record: the history
// of My namespaces and of the Admin view's Past reservations. It reaches back
// as far as the billing retention and only to reservations that were held.
type pastRow struct {
	Namespace, Name, Team string
	// PoolSize is the pool and the size in readable words, as on Admin
	// Reservations.
	PoolSize string
	// From is the start of the first interval, To the end of the last.
	From, To time.Time
	// Ended is how it ended, in words; Duration is To - From.
	Ended, Duration string
}

// endedWord is how a reservation ended, from its record's end reason.
func endedWord(r v1alpha1.UsageEndReason) string {
	switch r {
	case v1alpha1.UsageEndDeleted:
		return "Released"
	case v1alpha1.UsageEndIdleReleased:
		return "Idle"
	case v1alpha1.UsageEndOrphaned:
		// Gone without the controller's release (finalizer removed).
		return "Deleted"
	}
	return string(r) // Expired, Reclaimed
}

// pastRows are the ended records of months (one slice per month read), each
// once, newest end first, then by namespace and name.
func pastRows(cat *pools.Catalog, months ...[]billing.Record) []pastRow {
	seen := map[string]bool{}
	var rows []pastRow
	for _, rs := range months {
		for _, r := range rs {
			if !r.Ended() || len(r.Intervals) == 0 || seen[string(r.UID)] {
				continue
			}
			seen[string(r.UID)] = true
			first, last := r.Intervals[0], r.Intervals[len(r.Intervals)-1]
			size := pools.MemoryLabel(*resource.NewQuantity(r.Memory, resource.BinarySI)) + " slice"
			switch {
			case r.Cards == 1:
				size = "1 card"
			case r.Cards > 1:
				size = strconv.Itoa(int(r.Cards)) + " cards"
			}
			rows = append(rows, pastRow{
				Namespace: r.Namespace, Name: r.Name, Team: cmp.Or(last.Team, r.QuotaTeam),
				PoolSize: poolTitle(cat, r.Pool) + ", " + size, From: first.Start, To: last.End,
				Ended: endedWord(r.EndReason), Duration: formatDuration(last.End.Sub(first.Start).Round(time.Minute)),
			})
		}
	}
	slices.SortFunc(rows, func(a, b pastRow) int {
		return cmp.Or(b.To.Compare(a.To), strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
	})
	return rows
}

// namespacePast is the Past reservations of a namespace on My namespaces.
type namespacePast struct {
	Rows    []pastRow
	Problem string
}

// addPast gives each namespace whose reservations the user may list (the
// rule of the billing exports, exportable) the reservations of it that ended
// this month or the last, read through the billing month cache: at most
// pastNamespaceCap each. Nothing without the billing records; a failed read
// is said on each namespace, the page stands.
func (s *Server) addPast(ctx context.Context, views []NamespaceView, cat *pools.Catalog) {
	if s.billing == nil || !slices.ContainsFunc(views, func(v NamespaceView) bool { return !v.AssignmentsHidden }) {
		return
	}
	cur := billing.MonthOf(s.now())
	var rows []pastRow
	this, err := s.monthRecords(ctx, cur)
	var last []billing.Record
	if err == nil {
		last, err = s.monthRecords(ctx, cur.Prev())
	}
	if err != nil {
		s.log.Error("reading the billing records failed; My namespaces shows no past reservation", "error", err)
	} else {
		rows = pastRows(cat, this, last)
	}
	for i := range views {
		v := &views[i]
		if v.AssignmentsHidden {
			continue
		}
		v.Past = &namespacePast{Rows: []pastRow{}}
		if err != nil {
			v.Past.Problem = "The past reservations cannot be read now."
			continue
		}
		for _, r := range rows {
			if r.Namespace == v.Name && len(v.Past.Rows) < pastNamespaceCap {
				v.Past.Rows = append(v.Past.Rows, r)
			}
		}
	}
}
