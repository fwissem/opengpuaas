//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// seriesValue is the value of the series of the family with the labels, a
// counter or a gauge; 0 without one.
func seriesValue(families map[string]*dto.MetricFamily, name string, labels map[string]string) float64 {
	m := findSeries(families[name], labels)
	return m.GetCounter().GetValue() + m.GetGauge().GetValue()
}

// TestDemandFiguresOnMetrics: a known scenario read on the controller's
// /metrics. A request over its team's quota on the first pool is refused
// OverQuota and counts in opengpuaas_requests_rejected_by_pool_total of that
// pool and reason; a third 40Gi request on the full second pool waits
// NoCapacity and shows in opengpuaas_requests_waited_total and
// opengpuaas_requests_waiting of the second pool; the second pool's peak of
// devices in use is at least 2.
func TestDemandFiguresOnMetrics(t *testing.T) {
	requireAssignmentAPI(t)
	requireTwoSlices(t)
	waitPoolBFree(t)
	ns := newTestNamespace(t, "e2e-demand")
	reader := serviceAccountToken(t, ns, "metrics-reader")
	bindMetricsReader(t, ns, "metrics-reader")
	ca := serviceCA(t)
	ep := metricsEndpoints[0]
	addr := portForward(t, ep.service, ep.port)
	read := func() (map[string]*dto.MetricFamily, string) {
		code, body := metricsGet(t, ca, ep.service, addr, reader)
		if code != http.StatusOK {
			return nil, fmt.Sprintf("status %d", code)
		}
		parser := expfmt.NewTextParser(model.UTF8Validation)
		families, err := parser.TextToMetricFamilies(strings.NewReader(body))
		if err != nil {
			return nil, "parse: " + err.Error()
		}
		return families, ""
	}
	refusedLabels := map[string]string{"pool": firstPool(), "reason": v1alpha1.ReasonOverQuota}
	waitedLabels := map[string]string{"pool": secondPool}
	var refused0, waited0 float64
	poll(t, time.Minute, "the controller's /metrics", func(context.Context) (bool, string) {
		f, why := read()
		if f == nil {
			return false, why
		}
		refused0 = seriesValue(f, "opengpuaas_requests_rejected_by_pool_total", refusedLabels)
		waited0 = seriesValue(f, "opengpuaas_requests_waited_total", waitedLabels)
		return true, ""
	})

	team := newTeam(t, "e2e-demand")
	labelTeam(t, ns, team)
	setTeamPools(t, team, quotaPool(firstPool(), card.first.slice))
	within := newAssignment(ns, "within")
	reserved(t, within)
	over := newAssignment(ns, "over")
	createAssignment(t, over)
	waitOverQuota(t, over, "team "+team+" is over its GPU quota in pool "+firstPool())
	if card.real {
		// The pool that the team now fills is the same one: its slice and its
		// quota are given back first.
		deleteAssignment(t, over)
		deleteAssignment(t, within)
		setTeamPools(t, team)
		waitPoolBFree(t)
	}

	for _, name := range []string{"e2e-40-a", "e2e-40-b"} {
		ga := poolBAssignment(ns, name, card.second.slice)
		createAssignment(t, ga)
		waitReserved(t, ga)
	}
	third := poolBAssignment(ns, "e2e-40-c", card.second.slice)
	createAssignment(t, third)
	waitNoCapacity(t, third)

	poll(t, 2*time.Minute, "the demand series", func(context.Context) (bool, string) {
		f, why := read()
		if f == nil {
			return false, why
		}
		if got := seriesValue(f, "opengpuaas_requests_rejected_by_pool_total", refusedLabels) - refused0; got < 1 {
			return false, fmt.Sprintf("opengpuaas_requests_rejected_by_pool_total%v grew by %v, want 1", refusedLabels, got)
		}
		if got := seriesValue(f, "opengpuaas_requests_waited_total", waitedLabels) - waited0; got < 1 {
			return false, fmt.Sprintf("opengpuaas_requests_waited_total%v grew by %v, want 1", waitedLabels, got)
		}
		if got := seriesValue(f, "opengpuaas_requests_waiting", waitedLabels); got < 1 {
			return false, fmt.Sprintf("opengpuaas_requests_waiting%v = %v, want at least 1", waitedLabels, got)
		}
		peak := map[string]string{"pool": secondPool, "window": "1h"}
		if got := seriesValue(f, "opengpuaas_pool_devices_in_use_peak", peak); got < 2 {
			return false, fmt.Sprintf("opengpuaas_pool_devices_in_use_peak%v = %v, want at least 2", peak, got)
		}
		return true, ""
	})
}

// TestPoolsPageShowsTheDemandRow: the Admin Pools page has, in the card of
// every deployed pool, the Demand line ("last 24 h", or "since" a time after
// a controller restart) from its GPUPool's status.demand, with the link to
// the guide.
func TestPoolsPageShowsTheDemandRow(t *testing.T) {
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)
	pools := deployedPools(t)
	poll(t, 2*time.Minute, "a Demand line from the controller in every pool's card", func(context.Context) (bool, string) {
		code, _, page, err := portalDo(admin, http.MethodGet, host, "/admin/pools", nil)
		if err != nil || code != http.StatusOK {
			return false, fmt.Sprintf("GET /admin/pools: %d (%v)", code, err)
		}
		for _, p := range pools {
			_, card, ok := strings.Cut(string(page), `<section class="card" id="pool-`+p+`">`)
			card, _, _ = strings.Cut(card, "</section>")
			switch {
			case !ok:
				return false, "no card for pool " + p
			case !strings.Contains(card, `<p id="demand-`+p+`"><strong>Demand, `) || !strings.Contains(card, `href="/admin/guide#demand-figures"`):
				return false, "the card of " + p + " has no Demand line with its link"
			case strings.Contains(card, "no figures from the controller yet"):
				return false, "pool " + p + " has no status.demand yet"
			}
		}
		return true, ""
	})
}
