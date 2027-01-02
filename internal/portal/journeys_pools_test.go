package portal

import (
	"context"
	"maps"
	"net/http"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// poolWorkflow is one browser journey of the managed pools. It starts on the
// server that the tests of these pages use.
type poolWorkflow struct {
	// why keeps the journey off the lab.
	why  string
	site func(*testing.T) testServer
	fx   map[string]string
	// problem says what is wrong with the stored objects after the journey.
	problem func(testServer) string
	// writesNothing: the objects are the same after the journey.
	writesNothing bool
}

// journeyCase is the entry of w in the CI journeys.
func (w poolWorkflow) journeyCase() journeyCase {
	return journeyCase{
		server: poolJourneyServer(w.site),
		seed:   func(_ *testing.T, _ testServer, fx map[string]string) { maps.Copy(fx, w.fx) },
		verify: func(t *testing.T, s testServer, _ map[string]string) {
			if problem := w.problemNow(s); problem != "" {
				t.Error(problem)
			}
		},
	}
}

func (w poolWorkflow) problemNow(s testServer) string {
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	return w.problem(s)
}

// poolWorkflowReader reads the pools where the pages write them, with its lock.
type poolWorkflowReader struct{ adminWorkflowReader }

func (r poolWorkflowReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*v1alpha1.GPUPoolClass); ok {
		return r.pools.Get(ctx, key, obj, opts...)
	}
	return r.adminWorkflowReader.Get(ctx, key, obj, opts...)
}

// poolJourneyServer is the server of site behind publicURL, on the real clock:
// a browser waits, and the clock of the tests does not move.
func poolJourneyServer(site func(*testing.T) testServer) func(*testing.T, string) testServer {
	return func(t *testing.T, publicURL string) testServer {
		t.Helper()
		s := site(t)
		old, cfg := s.srv, s.srv.cfg
		cfg.PublicURL = publicURL
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		inv := NewInventory(poolWorkflowReader{adminWorkflowReader{Reader: s.invr, pools: s.kube}}, cfg, old.log, time.Now)
		srv, err := NewServer(cfg, old.authn, old.checker, old.namespaces, old.csrf, inv, s.kube, old.log)
		if err != nil {
			t.Fatal(err)
		}
		srv.SetPoolClasses(old.poolClasses, old.poolJudge, old.poolWriter)
		s.srv, s.handler = srv, srv.Handler()
		return s
	}
}

func poolWorkflows() map[string]poolWorkflow {
	fresh := map[string]string{"newModel": newPoolCard}
	made := func(s testServer) string {
		if len(s.kube.poolClasses) != 1 {
			return "want exactly one pool"
		}
		for _, c := range s.kube.poolClasses {
			if c.Spec.Model != newPoolCard || !c.Spec.AllNodes {
				return "the pool has other cards than those confirmed"
			}
		}
		return ""
	}
	moved := map[string]string{"poolManaged": nodesPool, "poolNode": "node-b", "reservation": "runs"}
	onlyNodeB := func(s testServer) string {
		c := s.kube.poolClasses[nodesPool]
		if c == nil || !c.DeletionTimestamp.IsZero() || !pools.SameNodes(nodesOf(c), v1alpha1.PoolClassNodes{Nodes: []string{"node-b"}}) {
			return "want the pool, not being deleted, on node-b only"
		}
		return ""
	}
	const retired = "it creates a pool, whose technical name is never free again"
	return map[string]poolWorkflow{
		"P-create":       {why: retired, site: newPoolSite, fx: fresh, problem: made},
		"P-double-click": {why: retired, site: newPoolSite, fx: fresh, problem: made},
		"P-session-ended": {why: "a session that did not end would create a pool", site: newPoolSite, fx: fresh, writesNothing: true, problem: func(s testServer) string {
			if len(s.kube.poolClasses) != 0 {
				return "a pool was created without a session"
			}
			return ""
		}},
		"P-nodes": {why: "it takes nodes out of a pool that other scenarios use", fx: moved, problem: onlyNodeB,
			site: func(t *testing.T) testServer { return poolNodesSite(t, "node-a", "node-b") }},
		"P-two-tabs": {why: "a check that failed would delete a pool for ever", site: poolDeleteSite, fx: moved, problem: onlyNodeB},
		"P-delete-blocked": {why: "a check that failed would delete a pool for ever", fx: moved, writesNothing: true, problem: func(s testServer) string {
			if c := s.kube.poolClasses[nodesPool]; c == nil || !c.DeletionTimestamp.IsZero() || len(poolWrites(s).calls) != 0 {
				return "a deletion was sent while a reservation holds the pool"
			}
			return ""
		}, site: func(t *testing.T) testServer { return poolNodesSite(t, "node-a") }},
		"P-delete": {why: "it deletes a pool for ever", site: poolDeleteSite, fx: moved, problem: func(s testServer) string {
			if c := s.kube.poolClasses[nodesPool]; c == nil || c.DeletionTimestamp.IsZero() || len(poolWrites(s).calls) != 1 {
				return "want one deletion, which waits for the operator"
			}
			return ""
		}},
		"P-open": {why: "an open pool gives its GPUs to the teams that have access", site: closedPoolSite,
			fx: map[string]string{"poolManaged": "pool-a", "poolTitle": "Training"}, problem: func(s testServer) string {
				if gp := s.kube.gpuPools[0]; !gp.Spec.SwitchedOn(true) || gp.Spec.DisplayName != "Training" || len(s.kube.writes) != 1 {
					return "want one save, which only switches the pool on"
				}
				return ""
			}},
		"P-first-price": {why: "a first price stays for ever, and can open the pool", fx: map[string]string{"poolManaged": "pool-a"}, site: func(t *testing.T) testServer {
			s := newPriceServer(t)
			s.kube.poolClasses["pool-a"] = acceptedPool("pool-a")
			return s
		}, problem: func(s testServer) string {
			p := s.kube.gpuPools[0].Spec.Pricing
			if len(p) != 1 || p[0].CostPerGBHour != "0.55" {
				return "want one price of 0.55 per GB-hour"
			}
			if ago := time.Since(p[0].From.Time); ago < 0 || ago > 5*time.Minute {
				return "the first price did not start at its save"
			}
			return ""
		}},
	}
}

func TestPoolWorkflows(t *testing.T) {
	for id, w := range poolWorkflows() {
		t.Run(id, func(t *testing.T) {
			s := poolJourneyServer(w.site)(t, testPublicURL)
			path := routeAdminNewPool
			if name := w.fx["poolManaged"]; name != "" {
				path = poolAddress(name)
			}
			if rec := s.do("GET", path, "root"); rec.Code != http.StatusOK {
				t.Fatalf("%s: %d", path, rec.Code)
			}
			// A journey that did nothing must not pass.
			if problem := w.problemNow(s); (problem == "") != w.writesNothing {
				t.Errorf("before the journey: %q", problem)
			}
			if len(poolWrites(s).calls)+len(s.kube.writes) != 0 {
				t.Error("the fixture recorded a write")
			}
		})
	}
}
