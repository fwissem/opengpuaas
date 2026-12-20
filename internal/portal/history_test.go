package portal

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// pastRecord is the ended record of res-<uid> in ns, 20 GiB in pool-a for
// team ns, from start for hours, ended for reason ("": still open).
func pastRecord(uid, ns string, start time.Time, hours int, reason v1alpha1.UsageEndReason) billing.Record {
	r := billed(uid, ns, ns, 20, start, hours, nil)
	r.EndReason = reason
	if reason == "" {
		r.Intervals[0].End = time.Time{}
	}
	return r
}

func putRecords(t *testing.T, mem *billing.Memory, rs ...billing.Record) {
	t.Helper()
	for _, r := range rs {
		if _, err := mem.Put(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
}

// namespaceSection is the card of namespace ns on My reservations.
func namespaceSection(body, ns string) string {
	return regexp.MustCompile(`(?s)<section class="card" id="` + regexp.QuoteMeta(ns) + `">.*?</section>`).FindString(body)
}

// TestEndedWord: how a reservation ended, in the words of the pages, for
// every end reason of a record.
func TestEndedWord(t *testing.T) {
	t.Parallel()
	for reason, want := range map[v1alpha1.UsageEndReason]string{
		v1alpha1.UsageEndDeleted:      "Released",
		v1alpha1.UsageEndExpired:      "Expired",
		v1alpha1.UsageEndIdleReleased: "Idle",
		v1alpha1.UsageEndReclaimed:    "Reclaimed",
		v1alpha1.UsageEndOrphaned:     "Deleted",
	} {
		if got := endedWord(reason); got != want {
			t.Errorf("endedWord(%s) = %q, want %q", reason, got, want)
		}
	}
}

// TestPastRows: the ended records of the months read, once each, newest end
// first, each with its pool and size, times, duration and end in words.
func TestPastRows(t *testing.T) {
	t.Parallel()
	day := func(d int) time.Time { return time.Date(2026, 1, d, 0, 0, 0, 0, time.UTC) }
	older := pastRecord("u1", "team-b", day(2), 1, v1alpha1.UsageEndExpired)
	newer := pastRecord("u2", "team-b", day(5), 3, v1alpha1.UsageEndReclaimed)
	live := pastRecord("u3", "team-b", day(6), 1, "")
	cards := pastRecord("u4", "team-c", day(3), 1, v1alpha1.UsageEndDeleted)
	cards.Cards, cards.Memory = 2, 160<<30
	// older is in both months read: one row.
	rows := pastRows(nil, []billing.Record{older, newer, live}, []billing.Record{older, cards})
	var names []string
	for _, r := range rows {
		names = append(names, r.Name)
	}
	if strings.Join(names, ",") != "res-u2,res-u4,res-u1" {
		t.Fatalf("rows %v, want the ended records newest end first, once each", names)
	}
	want := pastRow{Namespace: "team-b", Name: "res-u2", Team: "team-b", Pool: "pool-a", PoolSize: "pool-a, 20 GB slice",
		From: day(5), To: day(5).Add(3 * time.Hour), Ended: "Reclaimed", Duration: "3 h"}
	if rows[0] != want {
		t.Errorf("row\n got %+v\nwant %+v", rows[0], want)
	}
	if rows[1].PoolSize != "pool-a, 2 cards" || rows[1].Ended != "Released" {
		t.Errorf("whole cards row %+v", rows[1])
	}
	// The duration as the "Ends in" chip writes it.
	short := pastRecord("u5", "team-b", day(7), 0, v1alpha1.UsageEndDeleted)
	short.Intervals[0].End = day(7).Add(20 * time.Second)
	long := pastRecord("u6", "team-b", day(8), 50, v1alpha1.UsageEndExpired)
	for _, r := range pastRows(nil, []billing.Record{short, long}) {
		if want := map[string]string{"res-u5": "< 1 min", "res-u6": "2 d 2 h"}[r.Name]; r.Duration != want {
			t.Errorf("%s: duration %q, want %q", r.Name, r.Duration, want)
		}
	}
}

// TestPastByNamespace (billing's rule): a namespace's rows are its records
// whose team is the namespace's team now; a namespace without a team shows
// nothing, and a namespace that changed team (or was recreated for another)
// does not show the other team's reservations.
func TestPastByNamespace(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	mine := pastRecord("u1", "team-b", at, 1, v1alpha1.UsageEndDeleted)
	before := pastRecord("u2", "team-b", at, 2, v1alpha1.UsageEndDeleted)
	before.Intervals[0].Team = "old-team"
	teamless := pastRecord("u3", "loose", at, 1, v1alpha1.UsageEndDeleted)
	unlisted := pastRecord("u4", "team-a", at, 1, v1alpha1.UsageEndDeleted)
	got := pastByNamespace(nil, map[string]string{"team-b": "team-b", "loose": ""}, []billing.Record{mine, before, teamless, unlisted})
	if len(got) != 1 || len(got["team-b"]) != 1 || got["team-b"][0].Name != "res-u1" {
		t.Errorf("rows %+v, want team-b's own record only", got)
	}
}

// TestNamespacesPastReservations: each namespace whose reservations the user
// may list shows, collapsed, the reservations of that namespace that ended
// this month or the last (from the billing records), and links to Billing;
// nothing of a namespace the user is not listed for, of an older month, or
// of a reservation still held.
func TestNamespacesPastReservations(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	dec := time.Date(2025, 12, 5, 0, 0, 0, 0, time.UTC)
	putRecords(t, mem,
		pastRecord("c1", "team-c", dec, 2, v1alpha1.UsageEndExpired),
		pastRecord("c0", "team-c", dec.AddDate(0, -1, 0), 2, v1alpha1.UsageEndExpired),
		// A namespace without a team: not listed for alice.
		pastRecord("o1", "other", dec, 1, v1alpha1.UsageEndDeleted),
		pastRecord("live", "team-b", billingNow.Add(-time.Hour), 0, ""),
	)
	// A reservation of team-b's namespace from when it belonged to another
	// team: not shown, as billing does not export it to team-b.
	moved := pastRecord("moved", "team-b", dec, 1, v1alpha1.UsageEndDeleted)
	moved.Intervals[0].Team = "old-team"
	putRecords(t, mem, moved)
	rec := s.do("GET", "/namespaces", "alice")
	body := rec.Body.String()
	if rec.Code != 200 {
		t.Fatalf("GET /namespaces: %d %s", rec.Code, body)
	}
	teamB, teamC := namespaceSection(body, "team-b"), namespaceSection(body, "team-c")
	containsAll(t, "team-b", teamB, "<details", "<summary>Past reservations</summary>", "res-b1", "<td>Released</td>",
		`<time datetime="2026-01-10T00:00:00Z"`, `<time datetime="2026-01-10T01:00:00Z"`, `<a href="/billing">`)
	containsAll(t, "team-c", teamC, "<summary>Past reservations</summary>", "res-c1", "<td>Expired</td>")
	containsAll(t, "team-b", teamB, `<th scope="row"><span class="nowrap">res-b1</span></th>`)
	for _, gone := range []string{"res-a1", "res-b2", "res-o1", "res-c0", "res-live", "res-moved"} {
		if strings.Contains(body, gone) {
			t.Errorf("My reservations shows %s", gone)
		}
	}
	if heads := tableHeaders(teamB); len(heads) != 2 || strings.Join(heads[1], ",") != "Name,GPU type and slice,From,To,Ended" {
		t.Errorf("team-b tables %q", heads)
	}
	// The API is unchanged.
	if api := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice").Body.String(); strings.Contains(api, "res-b1") ||
		strings.Contains(strings.ToLower(api), "past") {
		t.Errorf("the API carries the past reservations: %s", api)
	}
}

// TestNamespacesPastCap: at most 20 past reservations a namespace, the
// newest.
func TestNamespacesPastCap(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	for i := range 25 {
		putRecords(t, mem, pastRecord("n"+string(rune('a'+i)), "team-c", time.Date(2026, 1, 1+i/2, i%2, 0, 0, 0, time.UTC), 1,
			v1alpha1.UsageEndExpired))
	}
	teamC := namespaceSection(s.do("GET", "/namespaces", "alice").Body.String(), "team-c")
	if n := strings.Count(teamC, "<td>Expired</td>"); n != 20 {
		t.Errorf("%d rows, want 20", n)
	}
	if !strings.Contains(teamC, "res-ny") || strings.Contains(teamC, "res-na<") {
		t.Errorf("the rows are not the newest:\n%s", teamC)
	}
}

// TestNamespacesPastHidden: a namespace whose reservations the user may not
// list shows no past reservation.
func TestNamespacesPastHidden(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	s.sar.mu.Lock()
	s.sar.rules = removeRule(s.sar.rules, rule{"alice", "list", auth.APIGroup, "gpureservations", "", "team-c"})
	s.sar.mu.Unlock()
	putRecords(t, mem, pastRecord("c1", "team-c", billingNow.Add(-48*time.Hour), 2, v1alpha1.UsageEndExpired))
	body := s.do("GET", "/namespaces", "alice").Body.String()
	teamC := namespaceSection(body, "team-c")
	if teamC == "" || strings.Contains(teamC, "Past reservations") || strings.Contains(body, "res-c1") {
		t.Errorf("team-c, not listable, shows past reservations:\n%s", teamC)
	}
}

// TestNamespacesPastUnreadable: the page stands when the records cannot be
// read, and says so.
func TestNamespacesPastUnreadable(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	s.srv.billing = &failingStore{}
	rec := s.do("GET", "/namespaces", "alice")
	if rec.Code != 200 || !strings.Contains(namespaceSection(rec.Body.String(), "team-b"), "The past reservations cannot be read now.") {
		t.Errorf("records unreadable: %d\n%s", rec.Code, rec.Body.String())
	}
}

func removeRule(rules []rule, gone rule) []rule {
	var out []rule
	for _, r := range rules {
		if r != gone {
			out = append(out, r)
		}
	}
	return out
}

// Decision 42: once reservations of a namespace ended, its empty state says
// "No reservation is held now."; "No reservations yet" stays for a namespace
// that never had one.
func TestNamespacesEmptyStateAfterReservationsEnded(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t) // team-b has records this month, team-c none
	putRecords(t, mem, pastRecord("n1", "team-b", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 1, v1alpha1.UsageEndDeleted))
	body := s.do("GET", "/namespaces", "alice").Body.String()
	if teamB := namespaceSection(body, "team-b"); !strings.Contains(teamB, "No reservation is held now.") || strings.Contains(teamB, "No reservations yet") {
		t.Errorf("team-b, with a past reservation:\n%s", textOf(teamB))
	}
	if teamC := namespaceSection(body, "team-c"); !strings.Contains(teamC, "No reservations yet") {
		t.Errorf("team-c, without any:\n%s", textOf(teamC))
	}
}

// Decision 42: a past reservation whose device was a whole card (the
// catalog's rule) reads "1 card", never "80 GB slice", even when its record
// carries no card count (a sliced pool).
func TestPastRowsNameWholeCards(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	cat := s.srv.catalog(t.Context())
	whole := billed("w1", "team-b", "team-b", 80, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 1, nil)
	whole.EndReason = v1alpha1.UsageEndDeleted
	slice := billed("s1", "team-b", "team-b", 20, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 1, nil)
	slice.EndReason = v1alpha1.UsageEndDeleted
	for name, want := range map[string]string{"res-w1": "SIM-A 80" + nb + "GB, 1 card", "res-s1": "SIM-A 80" + nb + "GB, 20 GB slice"} {
		rows := pastRows(cat, []billing.Record{whole, slice})
		i := slices.IndexFunc(rows, func(r pastRow) bool { return r.Name == name })
		if i < 0 || rows[i].PoolSize != want {
			t.Errorf("%s: %+v, want %q", name, rows, want)
		}
	}
}

// The user's past table says where to ask for a reclaim's reason, since
// neither the record nor the reservation keeps it after the release.
func TestNamespacesPastReclaimedSaysWhereToAskTheReason(t *testing.T) {
	t.Parallel()
	s, _ := newBillingServer(t)
	mem, _ := s.srv.billing.(*billing.Memory)
	putRecords(t, mem, pastRecord("r9", "team-b", s.clk.Now().Add(-48*time.Hour), 3, v1alpha1.UsageEndReclaimed))
	if body := namespacesBody(t, s); !strings.Contains(body, `<td>Reclaimed <span class="muted">by an administrator; the reason is not kept after the release, ask a cluster administrator</span></td>`) {
		t.Errorf("the past table does not say where the reason was:\n%s", textOf(mainContent(body)))
	}
}
