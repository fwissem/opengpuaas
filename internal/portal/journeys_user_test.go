package portal

import (
	"fmt"
	"slices"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func userJourneyCases() map[string]journeyCase {
	reserved := func(_ *testing.T, s testServer, fx map[string]string) { seedJourneyReservation(s, fx) }
	return map[string]journeyCase{
		"U-inventory":              {},
		"U-reserve-slice":          {verify: verifyJourneyRequester},
		"U-reserve-cost":           {seed: seedJourneyCost, verify: verifyJourneyMarked},
		"U-reserve-whole-card":     {verify: verifyJourneyRequester},
		"U-add-days":               {seed: reserved, verify: verifyJourneyHours(25)},
		"U-release":                {seed: reserved, verify: verifyJourneyReleased},
		"U-full-pool":              {seed: seedJourneyFullPool},
		"U-use-in-pod":             {seed: reserved},
		"U-help-search":            {},
		"U-help":                   {},
		"U-add-days-bound":         {seed: reserved, verify: verifyJourneyHours(1)},
		"U-lifetime-request":       {seed: reserved},
		"U-ending-soon":            {seed: reserved},
		"U-past-reservations":      {},
		"U-billing":                {},
		"U-limit-table":            {seed: seedJourneyLimit},
		"U-no-team":                {},
		"U-theme":                  {},
		"U-no-reload-while-typing": {seed: reserved},
		"U-show-sizes":             {},
		"U-offline-pool":           {seed: seedJourneyOffline},
	}
}

func verifyJourneyRequester(t *testing.T, s testServer, fx map[string]string) {
	t.Helper()
	a := s.kube.get(fx["namespace"], fx["reservation"])
	if a == nil {
		t.Fatal("the requested reservation was not created")
	}
	if a.Spec.Requester != "alice" {
		t.Error("wrong requester on the created reservation")
	}
}

// seedJourneyCost gives the pool a price and opens it to OpenShift AI.
func seedJourneyCost(_ *testing.T, s testServer, fx map[string]string) {
	openToAI(s, "true", fx["poolSlice"])
	changePool(s, fx["poolSlice"], func(gp *v1alpha1.GPUPool) {
		gp.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{price(s.clk.Now().Add(-time.Hour), "EUR", "0.02")}
	})
}

func verifyJourneyMarked(t *testing.T, s testServer, fx map[string]string) {
	t.Helper()
	verifyJourneyRequester(t, s, fx)
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if len(s.kube.created) != 1 || !s.kube.created[0].Spec.OpenShiftAI {
		t.Errorf("want one reservation marked for OpenShift AI, got %d", len(s.kube.created))
	}
}

func verifyJourneyReleased(t *testing.T, s testServer, fx map[string]string) {
	t.Helper()
	if s.kube.get(fx["namespace"], fx["reservation"]) != nil {
		t.Error("the released reservation still exists")
	}
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if len(s.kube.deleted) != 1 {
		t.Errorf("want one deletion, got %d", len(s.kube.deleted))
	}
}

func seedJourneyFullPool(_ *testing.T, s testServer, fx map[string]string) {
	// Use the same sliced pool as waitingAssignment. The journey fixture
	// starts empty, unlike fillPoolB which assumes part 2 is already held.
	fx["fullPool"] = "true"
	fx["poolSlice"] = fx["poolSecond"]
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	for i := range 4 {
		a := assignment(fmt.Sprintf("hold-%d", i), fx["poolSlice"], "node-b", fmt.Sprintf("card-0-part-%d", i), v1alpha1.PhaseReserved)
		a.Namespace = fx["otherNamespace"]
		a.Status.Team = fx["otherNamespace"]
		s.invr.assignments = append(s.invr.assignments, a)
	}
}
func seedJourneyLimit(t *testing.T, s testServer, fx map[string]string) {
	t.Helper()
	seedJourneyReservation(s, fx)
	setTeamPool(s, func(_ *v1alpha1.GPUTeamSpec, p *v1alpha1.TeamPool) { q := qty("20Gi"); p.Quota = &q })
	a := s.kube.get(fx["namespace"], fx["reservation"])
	if a == nil {
		t.Fatal("missing reservation for the team limit")
	}
	a.Status.Team = fx["team"]
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	for i, held := range s.invr.assignments {
		if held.Namespace == a.Namespace && held.Name == a.Name {
			s.invr.assignments[i] = *a
			return
		}
	}
	s.invr.assignments = append(s.invr.assignments, *a)
}

func seedJourneyOffline(_ *testing.T, s testServer, _ map[string]string) {
	// Retain the published sizes, but remove every live slice of the second driver.
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	s.invr.slices = slices.DeleteFunc(s.invr.slices, func(sl resourcev1.ResourceSlice) bool { return sl.Spec.Driver == driverB })
}
