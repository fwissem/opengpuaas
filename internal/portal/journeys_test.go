//go:build journeys

package portal

import (
	"fmt"
	"net/http"
	"os"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/internal/auth"
)

func journeyServer(t *testing.T, publicURL string) testServer {
	t.Helper()
	cfg := testConfig()
	cfg.PublicURL = publicURL
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	reader, sar := fixture()
	checker := auth.NewChecker(sar, cfg.SARCacheTTL, cfg.RequestTimeout, time.Now)
	tokens := &fakeTokens{revoked: map[string]bool{}}
	authn := auth.NewAuthenticator(tokens, auth.AuthenticatorOptions{TokenHeader: cfg.TokenHeader, UserHeader: cfg.UserHeader, CacheTTL: cfg.IdentityCacheTTL, Timeout: cfg.RequestTimeout, Now: time.Now})
	ns := NewNamespaces(reader, checker, nil, cfg.NamespaceConcurrency, cfg.SARCacheTTL, cfg.RequestTimeout, time.Now)
	csrf, err := auth.NewCSRF()
	if err != nil {
		t.Fatal(err)
	}
	invr := newInvReader()
	invr.assignments = nil
	invr.gpuPools = append(invr.gpuPools, gpuPool("pool-b", true, "20Gi", "80Gi"))
	kube := newFakeKube()
	log := quietLog()
	inv := NewInventory(invr, cfg, log, time.Now)
	srv, err := NewServer(cfg, authn, checker, ns, csrf, inv, kube, log)
	if err != nil {
		t.Fatal(err)
	}
	return testServer{handler: srv.Handler(), srv: srv, tokens: tokens, sar: sar, clk: &fakeClock{t: time.Now().UTC()}, kube: kube, invr: invr}
}

func TestJourneysCI(t *testing.T) {
	if len(ciJourneys) == 0 {
		t.Fatal("no CI journeys registered")
	}
	var ids []string
	for id := range ciJourneys {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var failures atomic.Int32
	for _, id := range ids {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			status := "FAIL"
			defer func() {
				if t.Failed() {
					failures.Add(1)
				} else {
					status = "PASS"
				}
				t.Logf("%s %s", status, id)
				if path := os.Getenv("GITHUB_STEP_SUMMARY"); path != "" {
					f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
					if err != nil {
						t.Error("cannot open journey summary")
						return
					}
					_, err = fmt.Fprintf(f, "- %s %s\n", status, id)
					if closeErr := f.Close(); err != nil || closeErr != nil {
						t.Error("cannot write journey summary")
					}
				}
			}()
			if failures.Load() >= 5 {
				status = "NOT RUN"
				t.Fatal("not run after five failures")
			}
			c := ciJourneys[id]
			fx := map[string]string{"namespace": "team-b", "otherNamespace": "team-a", "team": "team-b", "poolSlice": "pool-a", "poolWhole": "pool-a", "poolSecond": "pool-b", "reservation": "ci-reservation", "newReservation": "ci-second", "noTeamNamespace": "other"}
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
		})
	}
}
