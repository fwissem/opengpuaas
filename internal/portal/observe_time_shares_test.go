package portal

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestCardOverTimeHourlyBackfill: where the last 24 hours are filled from the
// hourly figures, a low mean is said to be one, never no activity.
func TestCardOverTimeHourlyBackfill(t *testing.T) {
	t.Parallel()
	now := billingNow
	hourly := func(hours int, use int32) *v1alpha1.UsageSeries {
		return usageSeries(now.Add(-time.Hour), time.Hour, repeat(hours, 1024), repeat(hours, use))
	}
	recent := func(use int32) *v1alpha1.UsageSeries {
		return usageSeries(now.Add(-5*time.Minute), 5*time.Minute, repeat(72, 1024), repeat(72, use))
	}
	for _, tt := range []struct {
		name string
		spec v1alpha1.GPUUsageHistorySpec
		want string
	}{
		{"hourly alone", v1alpha1.GPUUsageHistorySpec{Coarse: hourly(24, 0)},
			"Mean GPU use 0 % over the 24 h measured; a mean under 1 % in 100 % of that time, which can hide short work; the figures are hourly means."},
		{"hourly alone, at work", v1alpha1.GPUUsageHistorySpec{Coarse: hourly(24, 40)},
			"Mean GPU use 40 % over the 24 h measured; a mean under 1 % in 0 % of that time; the figures are hourly means."},
		{"hourly, then slots", v1alpha1.GPUUsageHistorySpec{Fine: recent(40), Coarse: hourly(24, 0)},
			"Mean GPU use 10 % over the 24 h measured; a mean under 1 % in 75 % of that time, which can hide short work; the figures before 18:00 UTC are hourly means."},
		{"slots alone", v1alpha1.GPUUsageHistorySpec{Fine: recent(0)},
			"Mean GPU use 0 % over the 6 h measured; no GPU activity (under 1 %) in 100 % of that time."},
		{"no hourly figure before the slots", v1alpha1.GPUUsageHistorySpec{Fine: recent(0), Coarse: hourly(6, 0)},
			"Mean GPU use 0 % over the 6 h measured; no GPU activity (under 1 %) in 100 % of that time."},
	} {
		got := cardOverTime(timeCard(t, true), cardHistoryRead{spec: &tt.spec}, range24h, now)
		if words := strings.ReplaceAll(got.Words, nbsp, " "); words != tt.want {
			t.Errorf("%s:\ngot  %s\nwant %s", tt.name, words, tt.want)
		}
	}
}

// bothPages are the text of the first pool on Over time and that of the
// capacity charts on Usage and billing, and the first as it was served.
func bothPages(t *testing.T, h *v1alpha1.PoolHourly) (pages map[string]string, raw string) {
	t.Helper()
	s := observeServer(t)
	putPoolHours(s, h)
	raw = section(t, observe(t, s, routeObserveTime), "pool-0")
	usage := section(t, s.do(http.MethodGet, routeAdminUsage, "root").Body.String(), "capacity")
	return map[string]string{"Over time": textOf(raw), "Usage and billing": textOf(usage)}, raw
}

// TestIdleShareOverCapacity: the day's share and the last day's leave out and
// cut the same hours as the tiles; the capacity chart keeps what was held.
func TestIdleShareOverCapacity(t *testing.T) {
	t.Parallel()
	now := newFakeClock().Now()
	const (
		left    = "Hours with clearly more held than the cards had are in no idle share."
		none    = "No idle share for the last 24 hours: more was held than the cards had."
		noChart = "No idle share: more was held than the cards had in every hour that held memory."
		lostRow = "80|0|100|0|0|0"
	)
	// The first 12 hours hold more than the cards, all of it idle.
	then := func(held int32) *v1alpha1.PoolHourly {
		h := poolHours(now, 24, 81920, 102400, 102400)
		for i := 12; i < 24; i++ {
			h.HeldMiB[i], h.IdleMiB[i] = held, 0
		}
		return h
	}
	for _, tt := range []struct {
		name       string
		h          *v1alpha1.PoolHourly
		tile, last string
		day, raw   string // of the idle table, "" without one, and a row of the capacity table
		left       bool
	}{
		{"cards lost for half the day", then(40960), "0 %", "0 % of the memory held in the 12 h counted of the last 24 was found idle.", "0", lostRow, true},
		{"a little over", poolHours(now, 24, 10000, 10100, 4950), "50 %", "50 % of the memory held in the last 24 hours was found idle.", "50", "", false},
		{"all hours over", poolHours(now, 24, 81920, 102400, 102400), "no data", none, "", lostRow, true},
		{"over, then nothing held", then(0), "no data", none, "", lostRow, true},
	} {
		pages, raw := bothPages(t, tt.h)
		wantTiles(t, raw, map[string]string{"Found idle": tt.tile})
		for page, text := range pages {
			containsAll(t, tt.name+", "+page, text, tt.last)
			if strings.Contains(text, left) != tt.left {
				t.Errorf("%s, %s: the hours left out are said: %v, want %v", tt.name, page, !tt.left, tt.left)
			}
			if tt.day == "" {
				containsAll(t, tt.name+", "+page, text, noChart)
				if strings.Contains(text, "Nothing was held") {
					t.Errorf("%s, %s: nothing is said to be held", tt.name, page)
				}
			}
		}
		if tt.day != "" && !slices.ContainsFunc(tableRows(t, raw, "Found idle, %"), func(r []string) bool { return r[2] == tt.day }) {
			t.Errorf("%s: no day at %s %%", tt.name, tt.day)
		}
		if tt.raw != "" && !slices.ContainsFunc(tableRows(t, raw, "Capacity, GB"), func(r []string) bool { return strings.Join(r[2:], "|") == tt.raw }) {
			t.Errorf("%s: the capacity table does not show what was held", tt.name)
		}
	}
}

// TestOlderHoursOnBothPages: wherever the charts are, hours that do not say
// what was measured are said to give only the least of the idle share.
func TestOlderHoursOnBothPages(t *testing.T) {
	t.Parallel()
	now := newFakeClock().Now()
	const older = "Older hours do not say whether the GPU was measured, so an idle share over them is only the least it can be."
	for _, tt := range []struct {
		name string
		h    *v1alpha1.PoolHourly
		want int
	}{
		{"all older", oldPoolHours(now, 48, 81920, 40960, 10240), 1},
		{"one day of both", withUnmeasured(oldPoolHours(now, 24, 81920, 40960, 10240), 12, 6, 10240), 1},
		{"all measured", poolHours(now, 48, 81920, 40960, 10240), 0},
		{"older, nothing held", oldPoolHours(now, 48, 81920, 0, 0), 0},
	} {
		pages, _ := bothPages(t, tt.h)
		for page, text := range pages {
			if n := strings.Count(text, older); n != tt.want {
				t.Errorf("%s, %s: said %d times, want %d", tt.name, page, n, tt.want)
			}
			if strings.Contains(text, "Found idle or without data") {
				t.Errorf("%s, %s: a most that is not known", tt.name, page)
			}
		}
	}
}

// TestLastDayWithGaps: over a last day with hours missing, the words are about
// the hours recorded.
func TestLastDayWithGaps(t *testing.T) {
	t.Parallel()
	now := billingNow
	for _, tt := range []struct {
		name string
		h    *v1alpha1.PoolHourly
		want string
	}{
		{"nothing held", poolHours(now, 2, 81920, 0, 0), "Nothing was held in the 2 h recorded of the last 24."},
		{"held", poolHours(now, 2, 81920, 40960, 10240), "25 % of the memory held in the 2 h recorded of the last 24 was found idle."},
		{"no data", withUnmeasured(oldPoolHours(now, 2, 81920, 40960, 0), 2, 2, 40960), "100 % of the memory held in the 2 h recorded of the last 24 has no data."},
		{"older, never idle", oldPoolHours(now, 2, 81920, 40960, 0), "No idle memory was found in the 2 h recorded of the last 24."},
		{"all but the open hour", poolHours(now, 23, 81920, 0, 0), "Nothing was held in the last 24 hours."},
		{"one more missing", poolHours(now, 22, 81920, 0, 0), "Nothing was held in the 22 h recorded of the last 24."},
	} {
		if _, _, got := capacityCharts("0", "p", tt.h, now); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestObserveTimePoolWithoutCards: a pool of the page can be chosen in its
// form, with or without a card, under the title of its section.
func TestObserveTimePoolWithoutCards(t *testing.T) {
	t.Parallel()
	s := timeServer(t)
	s.srv.cfg.Pools = append(slices.Clone(s.srv.cfg.Pools), "pool-empty")
	page := observe(t, s, routeObserveTime)
	_, rest, ok := strings.Cut(page, `<option value="pool-empty">`)
	if !ok {
		t.Fatal("the pool without a card is not in the form")
	}
	title, _, _ := strings.Cut(rest, "<")
	containsAll(t, "its section", section(t, page, "pool-2"), "<h2>"+title+"</h2>")
	if n := strings.Count(page, `<option value="pool-a"`); n != 1 {
		t.Errorf("pool-a is there %d times", n)
	}
	chosen := observe(t, s, routeObserveTime+"?pool=pool-empty")
	containsAll(t, "chosen", chosen, `<option value="pool-empty" selected>`, `id="pool-2"`)
	if strings.Contains(chosen, `id="pool-0"`) {
		t.Error("another pool is shown")
	}
}

// TestHeldInWithoutASource: with nothing to poll, a young reservation is not
// measured at once, as the pool's history counts it.
func TestHeldInWithoutASource(t *testing.T) {
	t.Parallel()
	a := observedHold("team-a", "r", "pool-a", "node-a", "gpu-0", "20Gi", billingNow, "")
	a.Status.Conditions[0].LastTransitionTime = metav1.NewTime(billingNow.Add(-time.Minute))
	for off, want := range map[bool]heldNow{true: {Total: 1}, false: {}} {
		if got := heldIn("pool-a", []v1alpha1.GPUReservation{a}, off, billingNow); got != want {
			t.Errorf("off %v: %+v, want %+v", off, got, want)
		}
	}
}
