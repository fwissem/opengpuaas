//go:build journeys

package portal

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// oneCardSizes is a real A100 80GB cut in mixed slices, as its driver
// publishes them.
var oneCardSizes = []string{"9728Mi", "9728Mi", "19968Mi", "40192Mi"}

// oneCardServer is journeyServer with one pool of one cut card: what the
// journeys meet on a cluster with one real card (test/e2e, E2E_REAL_CARD).
func oneCardServer(t *testing.T, publicURL string) testServer {
	t.Helper()
	s := journeyServer(t, publicURL)
	devs := make([]resourcev1.Device, len(oneCardSizes))
	for i, size := range oneCardSizes {
		devs[i] = dev("NVIDIA A100-SXM4-80GB", fmt.Sprintf("gpu-0-mig-%d", i), size, "GPU-0")
	}
	s.invr.slices = []resourcev1.ResourceSlice{{Spec: resourcev1.ResourceSliceSpec{
		Driver: driverA, NodeName: ptr.To("node-a"), Devices: devs,
		Pool: resourcev1.ResourcePool{Name: "node-a", Generation: 1, ResourceSliceCount: 1},
	}}}
	s.invr.gpuPools = []v1alpha1.GPUPool{gpuPool("pool-a", true, "9728Mi", "19968Mi", "40192Mi")}
	delete(s.invr.classes, "pool-b")

	cfg := s.srv.cfg
	cfg.Pools = []string{"pool-a"}
	inv := NewInventory(s.invr, cfg, s.srv.log, time.Now)
	srv, err := NewServer(cfg, s.srv.authn, s.srv.checker, s.srv.namespaces, s.srv.csrf, inv, s.kube, s.srv.log)
	if err != nil {
		t.Fatal(err)
	}
	s.srv, s.handler = srv, srv.Handler()
	return s
}

// holdSlice gives the journey's team its one 40192Mi slice, its whole limit.
func holdSlice(t *testing.T, s testServer, fx map[string]string) {
	t.Helper()
	seedJourneyReservation(s, fx)
	q := qty("40192Mi")
	setTeamPool(s, func(_ *v1alpha1.GPUTeamSpec, p *v1alpha1.TeamPool) { p.Quota = &q })
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	held := 0
	for i := range s.invr.assignments {
		if a := &s.invr.assignments[i]; a.Namespace == fx["namespace"] {
			a.Spec.Memory, a.Status.Device = &q, "gpu-0-mig-3"
			held++
		}
	}
	if held != 1 {
		t.Fatalf("the team holds %d reservations, want one", held)
	}
}

// fillCard has another team hold every slice of the card.
func fillCard(_ *testing.T, s testServer, fx map[string]string) {
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	for i, size := range oneCardSizes {
		a := assignment(fmt.Sprintf("hold-%d", i), "pool-a", "node-a", fmt.Sprintf("gpu-0-mig-%d", i), v1alpha1.PhaseReserved)
		a.Namespace, a.Status.Team, a.Spec.Memory = fx["otherNamespace"], fx["otherNamespace"], sliceOf(size)
		s.invr.assignments = append(s.invr.assignments, a)
	}
	fx["fullPool"] = "true"
}

// realFigures gives the reservation the slots of the last minutes and no hourly
// figure, as a real card's history is when the journey reads it.
func realFigures(_ *testing.T, s testServer, fx map[string]string) {
	seedJourneyReservation(s, fx)
	putHistory(s, fx["namespace"], fx["reservation"], usageSeries(time.Now().UTC().Truncate(30*time.Second), 30*time.Second, []int32{2870, 2870}, []int32{3, 3}), nil)
	fx["noHourly"] = "true"
}

// verifyOneCardSize: the reservation is of the size the fixtures name, not of
// another one of the same card.
func verifyOneCardSize(t *testing.T, s testServer, fx map[string]string) {
	t.Helper()
	verifyJourneyRequester(t, s, fx)
	if m := s.kube.get(fx["namespace"], fx["reservation"]).Spec.Memory; m == nil || m.String() != fx["sliceSize"] {
		t.Errorf("the journey reserved %v, want %s", m, fx["sliceSize"])
	}
}

// TestJourneysOneCard runs the journeys whose slice text, sizes or second pool
// come from the fixtures against one pool of one real card's sizes.
func TestJourneysOneCard(t *testing.T) {
	for id, c := range map[string]journeyCase{
		"U-reserve-slice":        {verify: verifyOneCardSize},
		"U-show-sizes":           {},
		"U-full-pool":            {seed: fillCard},
		"U-usage-range":          {seed: realFigures},
		"B-over-quota":           {seed: holdSlice, verify: refusalNoWrites},
		"B-other-team-namespace": {verify: refusalNoWrites},
		"B-double-click": {verify: func(t *testing.T, s testServer, fx map[string]string) {
			ciJourneys["B-double-click"].verify(t, s, fx)
			verifyOneCardSize(t, s, fx)
		}},
		"B-csrf": {verify: refusalNoWrites},
	} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			c.server = oneCardServer
			// As test/e2e gives them for the 40192Mi slice of one real card.
			runJourneyCase(t, id, c, map[string]string{"namespace": "team-b", "otherNamespace": "team-a", "team": "team-b", "reservation": "ci-reservation",
				"poolSlice": "pool-a", "poolWhole": "pool-a", "poolSecond": "pool-a",
				"sliceText": "39 GB", "sliceSize": "40192Mi", "onePool": "true", "sizeTexts": "9.5 GB,20 GB,39 GB"})
		})
	}
}

// runJourneyCase runs one browser journey against a portal of its own.
func runJourneyCase(t *testing.T, id string, c journeyCase, fx map[string]string) {
	t.Helper()
	var s testServer
	url, password := newJourneyFront(t, func(publicURL string) http.Handler {
		serve := journeyServer
		if c.server != nil {
			serve = c.server
		}
		s = serve(t, publicURL)
		if c.seed != nil {
			c.seed(t, s, fx)
		}
		// namespacesReady waits for seeded reservations, but a new name
		// has no row until the journey submits its first request.
		if s.kube.get(fx["namespace"], fx["reservation"]) == nil {
			fx["fresh"] = "true"
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.handler.ServeHTTP(w, r)
			if r.Method == http.MethodPost {
				syncJourneyReservations(s, fx["fullPool"] == "true")
				syncJourneyPools(s.kube, time.Now())
			}
		})
	})
	if err := runCIJourney(t, id, url, password, fx); err != nil {
		t.Errorf("FAIL %s, %v", id, err)
	}
	if c.verify != nil {
		c.verify(t, s, fx)
	}
}
