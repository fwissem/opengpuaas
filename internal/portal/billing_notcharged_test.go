package portal

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/internal/billing"
)

// restoredRecords are records restored from a backup: the API server's times
// of their writes are gone, but for those in kept.
type restoredRecords struct {
	*billing.Memory
	kept []types.UID
}

func (m restoredRecords) List(ctx context.Context, q billing.Query) ([]billing.Record, error) {
	rs, err := m.Memory.List(ctx, q)
	for i := range rs {
		if !slices.Contains(m.kept, rs[i].UID) {
			rs[i].Written = time.Time{}
		}
	}
	return rs, err
}

// newNotChargedServer is a billing server with each warning of the report: a
// bill set aside, one whose hours are missing, and bills that nothing can
// check.
func newNotChargedServer(t *testing.T) testServer {
	t.Helper()
	s, mem := newBillingServer(t)
	half := billing.Weight(500_000)
	start := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	aside, missing := billed("aside", "team-b", "team-b", 20, start, 721, &half), billed("missing", "team-b", "team-b", 20, start, 0, &half)
	aside.Created, aside.Written = start, start.Add(3*time.Hour)
	missing.Created, missing.Written, missing.Intervals[0].WrongEnd = start, start.Add(50*time.Hour), true
	putRecords(t, mem, aside, missing)
	s.srv.billing = restoredRecords{Memory: mem, kept: []types.UID{aside.UID, missing.UID}}
	return s
}

// TestBillingWarningsTogether: the page that the accessibility check opens
// (renderPagesToDir) really has all three.
func TestBillingWarningsTogether(t *testing.T) {
	t.Parallel()
	admin := newNotChargedServer(t).do("GET", "/admin/usage?month=2026-01", "root").Body.String()
	for _, want := range []string{"2 bills have hours that cannot be right.", "res-aside", ">Not charged<", "res-missing", ">Hours missing<", "3 bills cannot be checked"} {
		if !strings.Contains(admin, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
}

// TestBillingNotChecked: bills that nothing can check stay charged, and the
// administrators' report says how many; a team's does not.
func TestBillingNotChecked(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	s.srv.billing = restoredRecords{Memory: mem}
	admin := s.do("GET", "/admin/usage?month=2026-01", "root").Body.String()
	if !strings.Contains(admin, "3 bills cannot be checked") || strings.Contains(admin, "cannot be right") {
		t.Error("the administrators' report does not say that 3 bills cannot be checked, or sets some aside")
	}
	if team := s.do("GET", "/billing?team=team-b", "alice").Body.String(); strings.Contains(team, "cannot be checked") {
		t.Error("the team's report says it")
	}
	csv := s.do("GET", "/api/v1/billing/2026-01/intervals.csv", "root").Body.String()
	if strings.Count(csv, "not_checked") != 3 || !strings.Contains(csv, "20.000000") {
		t.Errorf("the export does not mark the 3 charged bills:\n%s", csv)
	}
}

// TestBillingHoursMissing: a hold whose end was dated before its start has no
// hour in the bill, and the report, the files and Past reservations say so.
func TestBillingHoursMissing(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	half := billing.Weight(500_000)
	start := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	bad := billed("bad1", "team-b", "team-b", 20, start, 0, &half)
	bad.Created, bad.Written, bad.Intervals[0].WrongEnd = start, start.Add(50*time.Hour), true
	if _, err := mem.Put(t.Context(), bad); err != nil {
		t.Fatal(err)
	}
	admin := s.do("GET", "/admin/usage?month=2026-01", "root").Body.String()
	for _, want := range []string{"1 bill has hours that cannot be right.", "res-bad1", "Hours missing", `<td class="num">0.000000</td><td class="num">50.000000</td>`} {
		if !strings.Contains(admin, want) {
			t.Errorf("the administrators' report lacks %q", want)
		}
	}
	csv := s.do("GET", "/api/v1/billing/2026-01/intervals.csv", "root").Body.String()
	if !strings.Contains(csv, "wrong_dates,0.000000,50.000000") {
		t.Errorf("the export does not mark it:\n%s", csv)
	}
	if past := s.do("GET", "/admin/past?month=2026-01", "root").Body.String(); strings.Count(past, "Wrong dates") != 1 {
		t.Error("Past reservations does not mark it")
	}
}

// TestBillingNotCharged: 3 hours recorded as 721 by a clock that was ahead
// are in no figure; the administrators' report names the reservation, the
// team's says how much is set aside, and a file adds up to nothing for it.
func TestBillingNotCharged(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	half := billing.Weight(500_000)
	start := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	bad := billed("bad1", "team-b", "team-b", 20, start, 721, &half)
	bad.Created, bad.Written = start, start.Add(3*time.Hour)
	if _, err := mem.Put(t.Context(), bad); err != nil {
		t.Fatal(err)
	}
	inMonth := "648.000000" // 5 to 31 January

	admin := s.do("GET", "/admin/usage", "root").Body.String()
	for _, want := range []string{"1 bill has hours that cannot be right.", "res-bad1", "Not charged", "do not add them up", "BillingHoldNotRecorded",
		`<td class="num">` + inMonth + `</td><td class="num">3.000000</td>`, "12960.000000 GB-hours recorded"} {
		if !strings.Contains(admin, want) {
			t.Errorf("the administrators' report lacks %q", want)
		}
	}
	team := s.do("GET", "/billing?team=team-b", "alice").Body.String()
	if !strings.Contains(team, "An administrator checks this.") || strings.Contains(team, "res-bad1") || !strings.Contains(team, "12960.000000 GB-hours recorded") {
		t.Error("the team's report does not say what is set aside, or names the reservation")
	}
	if other := s.do("GET", "/billing?team=team-c", "alice").Body.String(); strings.Contains(other, "cannot be right") {
		t.Error("another team's report shows it")
	}

	if strings.Contains(admin, "cannot be checked") {
		t.Error("the report says that bills cannot be checked")
	}
	if past := s.do("GET", "/admin/past?month=2026-01", "root").Body.String(); strings.Count(past, "Wrong dates") != 1 {
		t.Errorf("Past reservations marks %d with wrong dates, want 1", strings.Count(past, "Wrong dates"))
	}

	rec := s.do("GET", "/api/v1/billing/2026-01/intervals.json", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("intervals: %d", rec.Code)
	}
	for _, row := range decodeBilling(t, rec.Body.String()).Rows {
		if row["reservation"] != "res-bad1" {
			if row["flag"] != "" || row["recorded_hours"] != nil {
				t.Errorf("a good interval is flagged: %v", row)
			}
			continue
		}
		for name, want := range map[string]any{"hours": 0.0, "gb_hours": 0.0, "cost_units": 0.0, "flag": "impossible_hours",
			"recorded_hours": 648.0, "possible_hours": 3.0} {
			if row[name] != want {
				t.Errorf("%s = %v, want %v", name, row[name], want)
			}
		}
	}
}
