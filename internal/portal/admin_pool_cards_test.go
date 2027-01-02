package portal

import (
	"html"
	"net/http"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
)

// TestPoolCardHistoriesFanOut: the card histories are read side by side, at
// most cardHistoryFetchers at once (each Get pauses so that they overlap);
// the results stay in page order.
func TestPoolCardHistoriesFanOut(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	cards := len(poolCards(t, s, "pool-a")) + len(poolCards(t, s, "pool-b"))
	s.kube.historyPause = 50 * time.Millisecond
	body := s.do(http.MethodGet, routeAdminPools, "root").Body.String()
	if most, want := s.kube.historyMaxInFlight, min(cards, cardHistoryFetchers); most != want {
		t.Errorf("%d card history Gets at once, want %d", most, want)
	}
	if n := strings.Count(body, "No measurements yet"); n != cards {
		t.Errorf("%d cards say no measurements, want %d", n, cards)
	}
}

// poolCards are the inventory cards of pool, as the Pools page reads them.
func poolCards(t *testing.T, s testServer, pool string) []CardView {
	t.Helper()
	v, err := s.srv.inventory.View(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range v.Pools {
		if p.Name == pool {
			return p.Cards
		}
	}
	t.Fatalf("no pool %s", pool)
	return nil
}

// putCardHistory stores the history of card c of pool in the application
// namespace, as the controller names it.
func putCardHistory(t *testing.T, s testServer, pool string, c CardView, fine *v1alpha1.UsageSeries) {
	t.Helper()
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if s.kube.histories == nil {
		s.kube.histories = map[string]*v1alpha1.GPUUsageHistory{}
	}
	name := controller.CardHistoryName(pool, c.card.ID)
	s.kube.histories["opengpuaas/"+name] = &v1alpha1.GPUUsageHistory{ObjectMeta: metav1.ObjectMeta{Namespace: "opengpuaas", Name: name},
		Spec: v1alpha1.GPUUsageHistorySpec{Card: &v1alpha1.HistoryCardRef{ID: c.card.ID, Node: c.node}, Pool: pool, Fine: fine}}
}

// cardBlocks are the items of the Pools page's card lists, by "pool/number".
func cardBlocks(body string) []string {
	parts := strings.Split(body, `<li class="pool-card`)
	out := make([]string, 0, len(parts))
	for _, p := range parts[1:] {
		if i := strings.Index(p, "</ol>"); i >= 0 {
			p = p[:i]
		}
		out = append(out, p)
	}
	return out
}

// TestPoolCardCharts (decision 38 (6)): each card of the Pools page shows its
// memory and GPU use over 24 hours, its power draw and temperature where the
// source gives them, and its unhealthy and maintenance hours shaded on the
// time axis, each named in the legend; a card without a history says when
// the first measurement is expected. One Get per card, in the application
// namespace, by the controller's name.
func TestPoolCardCharts(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	cards := poolCards(t, s, "pool-a")
	if len(cards) < 2 {
		t.Fatalf("%d cards in pool-a, want 2", len(cards))
	}
	fine := usageSeries(now.Add(-5*time.Minute), 5*time.Minute, repeat(288, 30720), repeat(288, 40))
	fine.PowerWatts, fine.TemperatureCelsius = repeat(288, 300), repeat(288, 65)
	fine.State = repeat(288, v1alpha1.CardStateOK)
	for i := 200; i < 212; i++ {
		fine.State[i] = v1alpha1.CardStateUnhealthy
	}
	for i := 212; i < 224; i++ {
		fine.State[i] = v1alpha1.CardStateMaintenance
	}
	putCardHistory(t, s, "pool-a", cards[0], fine)
	gets0 := len(s.kube.historyGets)
	body := s.do(http.MethodGet, routeAdminPools, "root").Body.String()
	blocks := cardBlocks(body)
	if len(blocks) < 2 {
		t.Fatalf("%d card blocks", len(blocks))
	}
	containsAll(t, "the page", body, `<link rel="stylesheet" href="/static/charts.css">`)
	containsAll(t, "card 1", html.UnescapeString(blocks[0]),
		`<figcaption>GPU memory used, GB, last 24 hours (UTC)</figcaption>`,
		`<li><span class="key key-limit"></span>Card 80 GB</li>`,
		"peak 30 at",
		`<figcaption>GPU power draw, W, last 24 hours (UTC)</figcaption>`,
		`<figcaption>GPU temperature, °C, last 24 hours (UTC)</figcaption>`,
		`<rect class="span-unhealthy"`, `<rect class="span-maintenance"`,
		`<li><span class="key key-unhealthy"></span>Unhealthy</li>`,
		`<li><span class="key key-maintenance"></span>In maintenance</li>`,
		`<details class="chart-table"><summary>Show card 1 usage as table</summary>`,
		`<th scope="col" class="num">GPU power draw, W</th><th scope="col" class="num">GPU temperature, °C</th>`,
	)
	if n := strings.Count(blocks[0], `<figure class="chart">`); n != 4 {
		t.Errorf("card 1 has %d charts, want memory, use, power and temperature", n)
	}
	containsAll(t, "card 2", blocks[1], "No measurements yet. The first is expected within 6 min.")
	if strings.Contains(blocks[1], `<figure class="chart">`) {
		t.Error("card 2 has a chart without a history")
	}
	// One Get per card of the listed pools, all in the application namespace.
	gets := s.kube.historyGets[gets0:]
	want := 0
	for _, pool := range s.srv.cfg.Pools {
		want += len(poolCards(t, s, pool))
	}
	if len(gets) != want {
		t.Errorf("%d history gets %q, want one per card (%d)", len(gets), gets, want)
	}
	for _, g := range gets {
		if !strings.HasPrefix(g, "opengpuaas/card-") {
			t.Errorf("a history get outside the application namespace's card histories: %s", g)
		}
	}
}

// Power and temperature are drawn only where the source gave them; a
// history of another pool under the same name is not the card's.
func TestPoolCardChartsWithoutPower(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	cards := poolCards(t, s, "pool-a")
	putCardHistory(t, s, "pool-a", cards[0], usageSeries(now.Add(-5*time.Minute), 5*time.Minute, repeat(288, 1024), repeat(288, 3)))
	putCardHistory(t, s, "pool-a", cards[1], usageSeries(now.Add(-5*time.Minute), 5*time.Minute, repeat(288, 1024), repeat(288, 3)))
	s.kube.histories["opengpuaas/"+controller.CardHistoryName("pool-a", cards[1].card.ID)].Spec.Pool = "pool-b"
	blocks := cardBlocks(s.do(http.MethodGet, routeAdminPools, "root").Body.String())
	if n := strings.Count(blocks[0], `<figure class="chart">`); n != 2 || strings.Contains(blocks[0], "GPU power draw") ||
		strings.Contains(blocks[0], "temperature") {
		t.Errorf("card 1: %d charts, want memory and use only", n)
	}
	if !strings.Contains(blocks[1], "No measurements yet") {
		t.Error("another pool's history is drawn on card 2")
	}
}

// TestLastDayCardFields: a card's temperature (the highest) and state (the
// bits of the slot's readings combined) roll up into the chart's 5-minute
// slots, like memory and use, from a 30-second fine ring.
func TestLastDayCardFields(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	fine := usageSeries(now.Add(-30*time.Second), 30*time.Second, repeat(288, 1024), repeat(288, 10))
	fine.TemperatureCelsius, fine.State = repeat(288, 50), repeat(288, v1alpha1.CardStateOK)
	fine.TemperatureCelsius[287], fine.State[286], fine.State[287] = 70, v1alpha1.CardStateUnhealthy, v1alpha1.CardStateMaintenance
	got, _ := lastDay(&v1alpha1.GPUUsageHistorySpec{Fine: fine}, now)
	n := len(got.MemoryMiB)
	if got.TemperatureCelsius[n-1] != 70 || got.TemperatureCelsius[n-2] != 50 {
		t.Errorf("temperature %v, want the highest of each slot", got.TemperatureCelsius[n-2:])
	}
	if got.State[n-1] != v1alpha1.CardStateUnhealthy|v1alpha1.CardStateMaintenance || got.State[n-2] != v1alpha1.CardStateOK {
		t.Errorf("state %v, want the bits combined", got.State[n-2:])
	}
}

// Decision 42: a card whose history carries no power or temperature reading
// while another card's does says so under its charts.
func TestCardChartsSayWhenPowerIsMissing(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	cards := poolCards(t, s, "pool-a")
	if len(cards) < 2 {
		t.Fatalf("%d cards in pool-a, want 2", len(cards))
	}
	full := usageSeries(now.Add(-5*time.Minute), 5*time.Minute, repeat(288, 30720), repeat(288, 40))
	full.PowerWatts, full.TemperatureCelsius = repeat(288, 300), repeat(288, 65)
	putCardHistory(t, s, "pool-a", cards[0], full)
	putCardHistory(t, s, "pool-a", cards[1], usageSeries(now.Add(-5*time.Minute), 5*time.Minute, repeat(288, 20480), repeat(288, 12)))
	blocks := cardBlocks(s.do(http.MethodGet, routeAdminPools, "root").Body.String())
	const note = "No power or temperature reading for this card."
	if len(blocks) < 2 || !strings.Contains(blocks[1], note) || strings.Contains(blocks[0], note) {
		t.Errorf("the note is on the wrong card: %d blocks", len(blocks))
	}
}
