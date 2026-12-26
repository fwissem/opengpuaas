package portal

import (
	"net/http"
	"strings"
	"testing"
)

// TestPagesWithoutAPool: with an empty list, as the last pool leaves it, every
// page and file opens and no pool can be chosen or requested.
func TestPagesWithoutAPool(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	cfg := s.srv.cfg
	cfg.Pools, cfg.ManagedPools = nil, nil
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(cfg, s.srv.authn, s.srv.checker, s.srv.namespaces, s.srv.csrf, NewInventory(s.invr, cfg, s.srv.log, s.clk.Now), s.kube, s.srv.log)
	if err != nil {
		t.Fatal(err)
	}
	srv.now = s.clk.Now
	s.srv, s.handler = srv, srv.Handler()
	for _, path := range []string{
		routeInventory, routeAPIInventory, routeNamespacesPage, routeAssign, routeAssign + "?namespace=team-b", routeBilling, routeHelp,
		routeAdmin, routeAdminHome, routeAdminPools, routeAdminApprovals, "/admin/teams/team-b", routeAdminTeamsNamespaces, routeAdminSettings, routeAdminPast, routeAdminUsage,
		routeObserve, routeObserveCards, routeObserveProblems, routeObserveTime,
		routeObserveModelsCSV, routeObserveOutsideCSV, routeObserveCardsCSV, routeObserveProblemsCSV,
		routeObserveHoursCSV, routeObserveDaysCSV, routeObserveTeamsCSV,
	} {
		rec := s.do("GET", path, "root")
		if rec.Code != http.StatusOK {
			t.Errorf("%s: %d %.200s", path, rec.Code, rec.Body)
		}
	}
	if body := s.do("GET", routeAdminPools, "root").Body.String(); !strings.Contains(body, "Configured pools: none.") {
		t.Error("the technical details do not say that there is no pool")
	}
	for _, path := range []string{routeAssign + "?namespace=team-b", routeAssign + "?namespace=team-b&pool=pool-a"} {
		body := s.do("GET", path, "alice").Body.String()
		if strings.Contains(body, `id="duration"`) || strings.Contains(body, "pool=pool-") || !strings.Contains(body, "No GPU pool yet") {
			t.Errorf("%s offers a pool, or does not say that there is none:\n%s", path, body)
		}
	}
}
