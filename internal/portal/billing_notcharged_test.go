package portal

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/internal/billing"
)

// TestBillingNotCharged: 3 hours recorded as 721 by a clock that was ahead
// are in no figure; the administrators' report names the reservation, the
// team's says how much is set aside, and a file adds up to nothing for it.
func TestBillingNotCharged(t *testing.T) {
	t.Parallel()
	s, mem := newBillingServer(t)
	half := billing.Weight(500_000)
	start := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	bad := billed("bad1", "team-b", "team-b", 20, start, 721, &half)
	bad.Created, bad.Written = start.Add(-time.Minute), start.Add(3*time.Hour)
	if _, err := mem.Put(t.Context(), bad); err != nil {
		t.Fatal(err)
	}
	inMonth := "648.000000" // 5 to 31 January

	admin := s.do("GET", "/admin/usage", "root").Body.String()
	for _, want := range []string{"1 bill has more hours than the reservation can have held.", "res-bad1", "Not charged",
		`<td class="num">` + inMonth + `</td><td class="num">3.000000</td>`, "12960.000000 GB-hours recorded"} {
		if !strings.Contains(admin, want) {
			t.Errorf("the administrators' report lacks %q", want)
		}
	}
	team := s.do("GET", "/billing?team=team-b", "alice").Body.String()
	if !strings.Contains(team, "An administrator checks this.") || strings.Contains(team, "res-bad1") || !strings.Contains(team, "12960.000000 GB-hours recorded") {
		t.Error("the team's report does not say what is set aside, or names the reservation")
	}
	if other := s.do("GET", "/billing?team=team-c", "alice").Body.String(); strings.Contains(other, "more hours than the reservation") {
		t.Error("another team's report shows it")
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
