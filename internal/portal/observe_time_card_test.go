package portal

import (
	"net/http"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
)

// TestObserveCardPageOverTime: the card's page draws its history over 24
// hours, or 14 days when asked, from the one read its figures come from; a
// window that is neither is refused before anything is read. The tab is on
// the pages of Observe, with their filters.
func TestObserveCardPageOverTime(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	path := cardPath(t, s, "pool-b", 0)
	putFigures(t, s, "pool-b", 0, 3*time.Minute, 40960, 88, 410, 70)
	name := controller.CardHistoryName("pool-b", poolCards(t, s, "pool-b")[0].card.ID)
	s.kube.histories["opengpuaas/"+name].Spec.Coarse = usageSeries(s.clk.Now().Add(-time.Hour), time.Hour, repeat(336, 20480), repeat(336, 40))
	gets := len(s.kube.historyGets)
	for query, want := range map[string]string{"": "last 24 hours (UTC)", "?range=24h": "last 24 hours (UTC)", "?range=14d": "last 14 days (UTC)"} {
		body := s.do(http.MethodGet, path+query, "root").Body.String()
		containsAll(t, query, section(t, body, "over-time"), want, `<details class="chart-table">`, `href="`+path+`?range=14d#over-time"`)
		if strings.Contains(mainContent(body), "<script") || !strings.Contains(body, `href="/static/charts.css"`) {
			t.Errorf("%q: a script, or no chart style", query)
		}
	}
	if rec := s.do(http.MethodGet, path+"?range=1y", "root"); rec.Code != http.StatusBadRequest {
		t.Errorf("range=1y: %d, want 400", rec.Code)
	}
	if n := len(s.kube.historyGets) - gets; n != 3 {
		t.Errorf("%d history reads for three pages and one refusal", n)
	}
	for _, p := range []string{routeObserve, routeObserveCards} {
		containsAll(t, p, observe(t, s, p+"?team=team-a"), `<a href="/admin/observe/time?team=team-a">Over time</a>`)
	}
}

// TestObserveCardPageOverTimeDynamic: the use of a Dynamic MIG card cut for
// two teams is its busiest slice's, though the driver could still give the
// card whole; held whole, it is the card's.
func TestObserveCardPageOverTimeDynamic(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	now := s.clk.Now()
	s.invr.assignments = []v1alpha1.GPUReservation{
		observedHold("team-a", "train", "pool-a", "node-a", "card-0-part-0", "20Gi", now, metav1.ConditionFalse),
		observedHold("team-b", "notebook", "pool-a", "node-a", "card-0-part-1", "20Gi", now, metav1.ConditionTrue),
		observedHold("team-c", "all", "pool-a", "node-a", "card-1-full", "80Gi", now, metav1.ConditionFalse),
	}
	putFigures(t, s, "pool-a", 0, 3*time.Minute, 30720, 73, 300, 62)
	putFigures(t, s, "pool-a", 1, 3*time.Minute, 61440, 95, 390, 75)
	block := func(i int) string {
		return strings.ReplaceAll(section(t, s.do(http.MethodGet, cardPath(t, s, "pool-a", i), "root").Body.String(), "over-time"), nbsp, " ")
	}
	containsAll(t, "the cut card", block(0), "GPU use, busiest slice, %, last 24 hours (UTC)", "Mean GPU use of the busiest slice 73 %")
	whole := block(1)
	containsAll(t, "the card held whole", whole, "Mean GPU use 95 %")
	if strings.Contains(whole, "busiest slice") {
		t.Error("a card held whole reads as slices")
	}
}

// renderObserveCardTimePages adds a card's page over both windows, and of a
// card without a history.
func renderObserveCardTimePages(t *testing.T, pages map[string]string) {
	t.Helper()
	s := observeServer(t)
	h := timeHistory(s.clk.Now())
	h.Fine.PowerWatts, h.Fine.TemperatureCelsius, h.Fine.State = repeat(288, 280), repeat(288, 61), repeat(288, 0)
	h.Coarse.PowerWatts, h.Coarse.TemperatureCelsius = repeat(336, 210), repeat(336, 55)
	for i := range h.Coarse.UtilizationPercent {
		if h.Coarse.UtilizationPercent[i] != v1alpha1.NoReading {
			h.Coarse.UtilizationPercent[i] = int32(20 + i/24%4*20 - i/6%2*15)
		}
	}
	for i := 200; i < 224; i++ {
		h.Fine.State[i] = v1alpha1.CardStateUnhealthy
	}
	card := poolCards(t, s, "pool-b")[0]
	putCardHistory(t, s, "pool-b", card, h.Fine)
	s.kube.histories["opengpuaas/"+controller.CardHistoryName("pool-b", card.card.ID)].Spec.Coarse = h.Coarse
	path := cardPath(t, s, "pool-b", 0)
	pages["root observe time card 24h"] = s.do(http.MethodGet, path, "root").Body.String()
	pages["root observe time card 14d"] = s.do(http.MethodGet, path+"?range=14d", "root").Body.String()
	pages["root observe time card none"] = s.do(http.MethodGet, cardPath(t, s, "pool-a", 1), "root").Body.String()
}
