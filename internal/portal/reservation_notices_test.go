package portal

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// The strip uses local status even without a webhook. Membership of the
// same team and permission to get a named reservation do not grant list.
func TestReservationNoticesRequireNamespaceList(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		verb    string
		visible bool
	}{
		{"get alone", "get", false},
		{"visible but get only", "get", true},
		{"list alone", "list", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			reader := s.srv.namespaces.reader.(*fakeReader)
			reader.namespaces = append(reader.namespaces, namespace("team-b-ml", teamed("team-b")))
			s.sar.rules = append(s.sar.rules, rule{"alice", tc.verb, auth.APIGroup, "gpureservations", "", "team-b-ml"})
			if tc.visible {
				// Namespace discovery requires pod access separately from the
				// reservation list check. Use the same read-only access in both cases.
				s.sar.rules = append(s.sar.rules, rule{"alice", "list", "", "pods", "", "team-b-ml"})
			}
			now := s.clk.Now()
			stop := now.Add(time.Hour)
			for _, row := range []struct {
				ns, name string
				marked   bool
			}{
				{"team-b", "visible-notice", true},
				{"team-b", "unmarked-request", false},
				{"team-b-ml", "sibling-notice", true},
			} {
				r := reservedAssignment(row.ns, row.name, now.Add(-time.Hour), stop)
				r.Status.Team = "team-b"
				if row.marked {
					r.Status.Notified = []string{"expiry_soon@" + stop.UTC().Format(time.RFC3339)}
				}
				s.kube.put(r)
			}
			rec := s.do(http.MethodGet, "/namespaces", "alice")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /namespaces returned %d", rec.Code)
			}
			body := rec.Body.String()
			strip := section(t, body, "notices")
			if !strings.Contains(strip, "Notices") || !strings.Contains(strip, "visible-notice") {
				t.Error("missing local notice for a listable reservation")
			}
			if !strings.Contains(body, "unmarked-request") || strings.Contains(strip, "unmarked-request") {
				t.Error("an unmarked reservation belongs on the page but outside the strip")
			}
			switch {
			case tc.verb == "list":
				if !strings.Contains(strip, "sibling-notice") {
					t.Error("list permission alone must expose the sibling notice")
				}
			case tc.visible:
				if !strings.Contains(body, "team-b-ml") {
					t.Error("read-only sibling namespace was not discovered")
				}
				if strings.Contains(body, "sibling-notice") || strings.Contains(strip, "team-b-ml") {
					t.Error("visible namespace disclosed a notice without reservation list permission")
				}
			case strings.Contains(body, "sibling-notice") || strings.Contains(body, "team-b-ml"):
				t.Error("page disclosed a sibling namespace or reservation without list permission")
			}
		})
	}
}

// TestReservationNoticesOrderAndLimit: the strip shows the ten newest
// notices, newest date first, says how many it leaves out, and shows no
// expiry warning for a date the reservation no longer ends at (L1, L2).
func TestReservationNoticesOrderAndLimit(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now().UTC().Truncate(time.Second)
	stamp := func(at time.Time) string { return at.Format(time.RFC3339) }
	end := now.Add(3 * time.Hour)
	renewed := reservedAssignment("team-b", "renewed", now.Add(-48*time.Hour), end)
	renewed.Status.Notified = []string{"served", "expiry_soon@" + stamp(now.Add(-time.Hour)), "expiry_soon@" + stamp(end)}
	s.kube.put(renewed)
	idle := reservedAssignment("team-b", "sleepy", now.Add(-48*time.Hour), now.Add(48*time.Hour))
	for i := range 8 {
		idle.Status.Notified = append(idle.Status.Notified, "idle@"+stamp(now.Add(-time.Duration(20-i)*time.Hour)))
	}
	s.kube.put(idle)
	stopped := reservedAssignment("team-b", "stopped", now.Add(-48*time.Hour), now.Add(-2*time.Hour))
	stopped.Status.Notified = []string{"idle@" + stamp(now.Add(-40*time.Hour)), "stop_time@" + stamp(now.Add(-30*time.Minute))}
	s.kube.put(stopped)

	rec := s.do(http.MethodGet, "/namespaces", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /namespaces returned %d", rec.Code)
	}
	strip := section(t, rec.Body.String(), "notices")
	if got := strings.Count(strip, "<li>"); got != 10 {
		t.Errorf("%d notices shown, want 10", got)
	}
	at := func(when time.Time) string { return when.Format(time.DateTime) + " UTC" }
	last := -1
	for _, want := range []string{
		"Expiry warning: the reservation ends at " + at(end),
		"The pods still using the GPU were stopped at " + at(now.Add(-30*time.Minute)),
		at(now.Add(-13 * time.Hour)), at(now.Add(-14 * time.Hour)), at(now.Add(-20 * time.Hour)),
	} {
		i := strings.Index(strip, want)
		if i <= last {
			t.Errorf("%q is at %d, want it after the newer notice at %d", want, i, last)
		}
		last = i
	}
	if strings.Contains(strip, at(now.Add(-time.Hour))) {
		t.Error("the warning for the end before the renewal is still shown")
	}
	if strings.Contains(strip, at(now.Add(-40*time.Hour))) || !strings.Contains(strip, "2 older notices are not shown") {
		t.Error("the older notices must be left out and counted")
	}
}
