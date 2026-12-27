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
	"github.com/fwissem/opengpuaas/internal/teams"
)

// pastNamespaceCap is the most past reservations a namespace shows on My
// namespaces; older ones are in the Billing exports.
const pastNamespaceCap = 20

// pastRow is a reservation that ended, from its billing record: the history
// of My reservations and of the Admin view's Past reservations. It reaches back
// as far as the billing retention and only to reservations that were held.
type pastRow struct {
	// Team is the team billed at its end (recordTeam).
	Namespace, Name, Team string
	// Pool is the pool's name; PoolSize the pool and the size in readable
	// words, as on Admin Reservations.
	Pool, PoolSize string
	// From is the start of the first interval, To the end of the last.
	From, To time.Time
	// Ended is how it ended, in words; Duration is To - From, as the "Ends
	// in" chip writes a time.
	Ended, Duration string
	// WrongDates: the dates came from a wrong clock (decision 103).
	WrongDates bool
}

// recordTeam is the team of r's last interval, the quota team without one.
func recordTeam(r billing.Record) string {
	if n := len(r.Intervals); n > 0 && r.Intervals[n-1].Team != "" {
		return r.Intervals[n-1].Team
	}
	return r.QuotaTeam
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

// wholeCardOf tells that a device of memory in pool is a whole card by the
// catalog's rule (decision 42): a record of a sliced pool carries no card
// count, yet its 80 GB device of an 80 GB card is a card, not a slice.
func wholeCardOf(cat *pools.Catalog, pool string, memory resource.Quantity) bool {
	cp, ok := cat.Pool(pool)
	if !ok || cp.Inventory == nil {
		return false
	}
	for i := range cp.Inventory.Cards {
		if c := &cp.Inventory.Cards[i]; c.Whole() && c.FullSize.Cmp(memory) == 0 {
			return true
		}
	}
	return false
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
			memory := *resource.NewQuantity(r.Memory, resource.BinarySI)
			size := pools.MemoryLabel(memory) + " slice"
			switch {
			case r.Cards == 1, r.Cards == 0 && wholeCardOf(cat, r.Pool, memory):
				size = "1 card"
			case r.Cards > 1:
				size = strconv.Itoa(int(r.Cards)) + " cards"
			}
			rows = append(rows, pastRow{
				Namespace: r.Namespace, Name: r.Name, Team: recordTeam(r),
				Pool: r.Pool, PoolSize: poolTitle(cat, r.Pool) + ", " + size, From: first.Start, To: last.End,
				Ended: endedWord(r.EndReason), Duration: leftText(last.End.Sub(first.Start)), WrongDates: r.Impossible(),
			})
		}
	}
	slices.SortFunc(rows, func(a, b pastRow) int {
		return cmp.Or(b.To.Compare(a.To), strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
	})
	return rows
}

// namespacePast is the Past reservations of a namespace on My reservations.
type namespacePast struct {
	Rows    []pastRow
	Problem string
}

// pastByNamespace is billing's rule for a user's intervals applied to the
// records of months: of each namespace of teams (a namespace the user may
// list reservations of, with its team now; "" for none), the records whose
// team (recordTeam) is that team, at most pastNamespaceCap rows each. A
// namespace without a team gets nothing; one that changed team, or was
// recreated for another, does not get the other team's reservations.
func pastByNamespace(cat *pools.Catalog, teams map[string]string, months ...[]billing.Record) map[string][]pastRow {
	kept := make([][]billing.Record, len(months))
	for i, rs := range months {
		for _, r := range rs {
			if team := teams[r.Namespace]; team != "" && recordTeam(r) == team {
				kept[i] = append(kept[i], r)
			}
		}
	}
	out := map[string][]pastRow{}
	for _, row := range pastRows(cat, kept...) {
		if len(out[row.Namespace]) < pastNamespaceCap {
			out[row.Namespace] = append(out[row.Namespace], row)
		}
	}
	return out
}

// addPast gives each namespace whose reservations the user may list and
// that has a team (under keys, those of the user's listing) the reservations
// of it that ended this month or the last with that team, read through the
// billing month cache (pastByNamespace). Nothing without the billing records;
// a failed read is said on each namespace, the page stands.
func (s *Server) addPast(ctx context.Context, views []NamespaceView, cat *pools.Catalog, keys teams.Keys) {
	if s.billing == nil || !slices.ContainsFunc(views, func(v NamespaceView) bool { return !v.AssignmentsHidden }) {
		return
	}
	nsTeams := map[string]string{}
	metas, err := s.namespaces.TeamNamespaces(ctx, keys)
	if err != nil {
		s.log.Error("listing the namespaces failed; My reservations shows no past reservation", "error", err)
	} else {
		snap := teams.Resolve(keys, metas)
		for _, v := range views {
			if m, ok := snap.Of(v.Name); ok && !v.AssignmentsHidden && m.Team != "" {
				nsTeams[v.Name] = m.Team
			}
		}
	}
	var byNS map[string][]pastRow
	if err == nil && len(nsTeams) > 0 {
		cur := billing.MonthOf(s.now())
		var this, last []billing.Record
		if this, err = s.monthRecords(ctx, cur); err == nil {
			last, err = s.monthRecords(ctx, cur.Prev())
		}
		if err != nil {
			s.log.Error("reading the billing records failed; My reservations shows no past reservation", "error", err)
		}
		byNS = pastByNamespace(cat, nsTeams, this, last)
	}
	for i := range views {
		v := &views[i]
		switch _, teamed := nsTeams[v.Name]; {
		case err != nil && !v.AssignmentsHidden:
			v.Past = &namespacePast{Problem: "The past reservations cannot be read now."}
		case teamed:
			v.Past = &namespacePast{Rows: byNS[v.Name]}
		}
	}
}
