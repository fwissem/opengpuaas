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
