package portal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// newPriceServer is a portal with the managed pool pool-a and pool-b, made by
// hand, both without a price, at a time with a fraction of a second.
func newPriceServer(t *testing.T) testServer {
	t.Helper()
	s, _ := newPoolServer(t, "pool-a")
	s.kube.gpuPools = []v1alpha1.GPUPool{poolObject("pool-a"), poolObject("pool-b")}
	s.clk.Advance(300 * time.Millisecond)
	return s
}

// firstPrice is the form of a first price at once.
func firstPrice(rv string, kv ...string) map[string][]string {
	return unconfirmed(poolSave(rv, append([]string{"action", "add-price", "priceStart", "now", "costPerGBHour", "0.5"}, kv...)...))
}

// priceBlockOf is the price block of a pool on Pools and cards.
func priceBlockOf(t *testing.T, s testServer, pool string) string {
	t.Helper()
	_, block, ok := strings.Cut(priceBlocks(t, s), `<h4 id="pricing-`+pool+`"`)
	if !ok {
		t.Fatalf("no price block of %s", pool)
	}
	block, _, _ = strings.Cut(block, "<!-- next pool -->")
	return block
}

const offersNow = `name="priceStart" value="now"`

// asksDay is a field for the day that the browser does not let empty.
var asksDay = regexp.MustCompile(`<input type="date"[^>]* required`)

// dayAfter is the UTC day n days after the clock of s.
func dayAfter(s testServer, n int) string {
	return s.clk.Now().UTC().AddDate(0, 0, n).Format(time.DateOnly)
}

// applyPrice is what the controller does with the only entry of the pool, seen
// at.
func applyPrice(s testServer, pool string, at time.Time) {
	gp := s.kube.pool(pool)
	p := gp.Spec.Pricing[0]
	gp.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{PriceWeight: p, EffectiveFrom: metav1.NewTime(at)}}
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	i := slices.IndexFunc(s.kube.gpuPools, func(o v1alpha1.GPUPool) bool { return o.Name == pool })
	s.kube.gpuPools[i].Status = gp.Status
}

// TestFirstPriceAtOnce: the first price of a managed pool starts at the second
// of its save, never before; one made by hand keeps to a later day.
func TestFirstPriceAtOnce(t *testing.T) {
	t.Parallel()
	for _, cost := range []string{"0.5", "0"} {
		t.Run(cost, func(t *testing.T) {
			t.Parallel()
			s := newPriceServer(t)
			block := priceBlockOf(t, s, "pool-a")
			tomorrow := dayAfter(s, 1)
			for _, want := range []string{offersNow + " required", `name="priceStart" value="day" required`, `name="priceProposed" value="` + tomorrow + `"`} {
				if !strings.Contains(block, want) {
					t.Fatalf("the form lacks %s:\n%s", want, block)
				}
			}
			for _, want := range []string{"It starts at once and stays: another price starts on a later day.", "The first price can start at once",
				"The pool is switched on: with a price in force it opens as soon as nothing else is missing."} {
				if !strings.Contains(textOf(block), want) {
					t.Errorf("the form does not say %q:\n%s", want, textOf(block))
				}
			}
			if strings.Contains(block, " checked") {
				t.Error("a start is chosen beforehand")
			}
			if asksDay.MatchString(block) {
				t.Error("a browser asks for a day that the first choice does not need")
			}

			// The date field is sent too, as the page proposed it.
			rec := s.adminPost(t, "/admin/pools/pool-a", "root", firstPrice("7", "priceFrom", tomorrow, "priceProposed", tomorrow, "costPerGBHour", cost), true)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("%d %s, want 303", rec.Code, textOf(mainContent(rec.Body.String())))
			}
			saved, gp := s.clk.Now(), s.kube.pool("pool-a")
			if len(gp.Spec.Pricing) != 1 || gp.Spec.Pricing[0].CostPerGBHour != cost || !gp.Spec.Pricing[0].From.Time.Equal(saved.Truncate(time.Second)) {
				t.Fatalf("saved %+v at %s, want one entry from the second of the save", gp.Spec.Pricing, saved)
			}
			second := saved.UTC().Truncate(time.Second).Format(time.RFC3339)
			if tr := trailOf(gp); len(tr) != 1 || !strings.HasSuffix(tr[0].What, ": pricing: from "+second+", "+cost+" per GB-hour") {
				t.Errorf("trail %+v", tr)
			}

			// In force only from the time that the controller gave it.
			if block := priceBlockOf(t, s, "pool-a"); strings.Contains(block, "In force since") || strings.Contains(block, offersNow) {
				t.Errorf("in force, or a second first price, before the controller applied it:\n%s", textOf(block))
			}
			s.clk.Advance(time.Minute)
			seen := s.clk.Now().Truncate(time.Second)
			applyPrice(s, "pool-a", seen)
			block = priceBlockOf(t, s, "pool-a")
			if !strings.Contains(block, "<dt>In force since</dt><dd>"+string(withLocalTimes(seen.UTC().Format(time.RFC3339)))) || strings.Contains(block, "effectiveFrom") {
				t.Errorf("not in force since the time of the controller:\n%s", block)
			}
			if strings.Contains(block, offersNow) || !asksDay.MatchString(block) {
				t.Error("a second price is offered at once")
			}
		})
	}

	t.Run("switched off", func(t *testing.T) {
		t.Parallel()
		s := newPriceServer(t)
		s.kube.gpuPools[0].Spec.Enabled = new(false)
		if block := priceBlockOf(t, s, "pool-a"); !strings.Contains(block, offersNow) || strings.Contains(block, "The pool is switched on") {
			t.Errorf("the form of a pool that is switched off:\n%s", textOf(block))
		}
	})
	t.Run("made by hand", func(t *testing.T) {
		t.Parallel()
		s := newPriceServer(t)
		if block := priceBlockOf(t, s, "pool-b"); strings.Contains(block, "priceStart") {
			t.Errorf("a pool made by hand offers a start at once:\n%s", block)
		}
		wantPriceRefused(t, s, "pool-b", firstPrice("7"), http.StatusUnprocessableEntity, "choose a later day")
	})
	t.Run("no such start", func(t *testing.T) {
		t.Parallel()
		wantPriceRefused(t, newPriceServer(t), "pool-a", firstPrice("7", "priceStart", "yesterday"), http.StatusUnprocessableEntity, "")
	})
	t.Run("no cost", func(t *testing.T) {
		t.Parallel()
		wantPriceRefused(t, newPriceServer(t), "pool-a", firstPrice("7", "costPerGBHour", ""), http.StatusUnprocessableEntity, "needs a cost")
	})
}

// TestFirstPriceStartIsChosen: a first price never starts at once for somebody
// who chose nothing, or who set another day than the page proposed.
func TestFirstPriceStartIsChosen(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		form func(proposed, later string) []string
		// night: the page stays open until the next day.
		night bool
		code  int
		text  string
	}{
		{"nothing chosen", func(p, _ string) []string { return []string{"priceStart", "", "priceFrom", p, "priceProposed", p} }, false, http.StatusUnprocessableEntity, "choose when the first price starts"},
		{"now, with a later day", func(p, later string) []string { return []string{"priceFrom", later, "priceProposed", p} }, false, http.StatusUnprocessableEntity, "the price would start now"},
		{"now, with a day and no proposal", func(p, _ string) []string { return []string{"priceFrom", p} }, false, http.StatusUnprocessableEntity, "the price would start now"},
		{"now, open over midnight", func(p, _ string) []string { return []string{"priceFrom", p, "priceProposed", p} }, true, http.StatusSeeOther, ""},
		{"now, with a later day, open over midnight", func(p, later string) []string { return []string{"priceFrom", later, "priceProposed", p} }, true, http.StatusUnprocessableEntity, "the price would start now"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newPriceServer(t)
			form := firstPrice("7", tc.form(dayAfter(s, 1), dayAfter(s, 2))...)
			if tc.night {
				s.clk.Advance(24 * time.Hour)
			}
			if tc.code != http.StatusSeeOther {
				wantPriceRefused(t, s, "pool-a", form, tc.code, tc.text)
				return
			}
			if rec := s.adminPost(t, "/admin/pools/pool-a", "root", form, true); rec.Code != tc.code {
				t.Errorf("%d %s, want %d", rec.Code, textOf(mainContent(rec.Body.String())), tc.code)
			}
		})
	}
}

// TestPriceThatPricesNothing: no pool takes an entry, first or later, that
// gives the least it holds no price.
func TestPriceThatPricesNothing(t *testing.T) {
	t.Parallel()
	perCard, perGB := []string{"costPerGBHour", "", "costPerCardHour", "2"}, []string{"costPerGBHour", "2"}
	for _, tc := range []struct {
		name, pool string
		mode       v1alpha1.PoolMode
		cost       []string
		refused    bool
	}{
		{"slices, per card-hour", "pool-a", v1alpha1.PoolModeSliced, perCard, true},
		{"slices, 0 per card-hour", "pool-a", v1alpha1.PoolModeSliced, []string{"costPerGBHour", "", "costPerCardHour", "0"}, true},
		{"no kind, per card-hour", "pool-a", "", perCard, true},
		{"slices, both", "pool-a", v1alpha1.PoolModeSliced, []string{"costPerCardHour", "2"}, false},
		{"slices, 0 per GB-hour", "pool-a", v1alpha1.PoolModeSliced, []string{"costPerGBHour", "0"}, false},
		{"whole cards, per card-hour", "pool-a", v1alpha1.PoolModeWholeCard, perCard, false},
		{"whole cards, per GB-hour", "pool-a", v1alpha1.PoolModeWholeCard, perGB, false},
		{"by hand, per card-hour", "pool-b", v1alpha1.PoolModeSliced, perCard, true},
		{"by hand, whole cards, per card-hour", "pool-b", v1alpha1.PoolModeWholeCard, perCard, false},
	} {
		for _, start := range []string{"now", "day"} {
			if tc.pool == "pool-b" && start == "now" {
				continue // not offered
			}
			t.Run(tc.name+", "+start, func(t *testing.T) {
				t.Parallel()
				s := newPriceServer(t)
				for i := range s.kube.gpuPools {
					s.kube.gpuPools[i].Spec.Mode = tc.mode
				}
				form := firstPrice("7", append([]string{"priceStart", start}, tc.cost...)...)
				if start == "day" {
					form["priceFrom"] = []string{dayAfter(s, 2)}
				}
				if tc.refused {
					wantPriceRefused(t, s, tc.pool, form, http.StatusUnprocessableEntity, "enter a cost per GB-hour")
					return
				}
				if rec := s.adminPost(t, "/admin/pools/"+tc.pool, "root", form, true); rec.Code != http.StatusSeeOther {
					t.Errorf("%d %s, want 303", rec.Code, textOf(mainContent(rec.Body.String())))
				}
			})
		}
	}
}

// wantPriceRefused posts form and checks that nothing was written.
func wantPriceRefused(t *testing.T, s testServer, pool string, form map[string][]string, code int, text string) {
	t.Helper()
	before := s.kube.pool(pool)
	rec := s.adminPost(t, "/admin/pools/"+pool, "root", form, true)
	if body := textOf(mainContent(rec.Body.String())); rec.Code != code || !strings.Contains(body, text) {
		t.Errorf("%d %s, want %d with %q", rec.Code, body, code, text)
	}
	if after := s.kube.pool(pool); len(after.Spec.Pricing) != len(before.Spec.Pricing) || len(trailOf(after)) != len(trailOf(before)) {
		t.Errorf("a refusal wrote %+v", after.Spec.Pricing)
	}
}

// racingKube is an API server on which somebody else is faster than the next
// write.
type racingKube struct {
	*fakeKube
	first func()
}

func (k *racingKube) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	k.first()
	return k.fakeKube.Update(ctx, obj, opts...)
}

// TestFirstPriceOnlyOnce: a pool that ever had a price, in the settings or as
// the controller applied it by either clock, takes a new one on a later day
// only, also when that happened after the form was opened.
func TestFirstPriceOnlyOnce(t *testing.T) {
	t.Parallel()
	entry := v1alpha1.PriceWeight{From: metav1.NewTime(time.Date(2025, 7, 1, 0, 0, 0, 0, time.UTC)), CostPerGBHour: "0.4"}
	applied := []v1alpha1.AppliedPriceWeight{{PriceWeight: entry, EffectiveFrom: entry.From}}
	had := map[string]func(gp *v1alpha1.GPUPool){
		"in the settings":             func(gp *v1alpha1.GPUPool) { gp.Spec.Pricing = []v1alpha1.PriceWeight{entry} },
		"applied, gone from settings": func(gp *v1alpha1.GPUPool) { gp.Status.AppliedPricing = applied },
		"applied without its currency": func(gp *v1alpha1.GPUPool) {
			gp.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{PriceWeight: entry, EffectiveFrom: entry.From, CurrencyUnread: true}}
		},
		"by the API server's clock only": func(gp *v1alpha1.GPUPool) {
			gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: applied}
		},
		"by neither clock any more": func(gp *v1alpha1.GPUPool) { gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{} },
	}
	for name, change := range had {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newPriceServer(t)
			change(&s.kube.gpuPools[0])
			if block := priceBlockOf(t, s, "pool-a"); strings.Contains(block, "priceStart") {
				t.Errorf("a start at once is offered:\n%s", textOf(block))
			}
			// The status moved while the form was open: its version is old, its generation is not.
			form := firstPrice("6")
			form["generation"] = []string{"1"}
			wantPriceRefused(t, s, "pool-a", form, http.StatusUnprocessableEntity, "choose a later day")
			later := s.clk.Now().UTC().AddDate(0, 0, 2).Format(time.DateOnly)
			if rec := s.adminPost(t, "/admin/pools/pool-a", "root", firstPrice("7", "priceStart", "day", "priceFrom", later), true); rec.Code != http.StatusSeeOther {
				t.Errorf("a later day: %d %s", rec.Code, textOf(mainContent(rec.Body.String())))
			}
		})
	}
	t.Run("two saves of one page", func(t *testing.T) {
		t.Parallel()
		s := newPriceServer(t)
		if rec := s.adminPost(t, "/admin/pools/pool-a", "root", firstPrice("7"), true); rec.Code != http.StatusSeeOther {
			t.Fatalf("the first: %d", rec.Code)
		}
		form := firstPrice("7", "costPerGBHour", "9")
		form["generation"] = []string{"1"}
		wantPriceRefused(t, s, "pool-a", form, http.StatusConflict, changedTitle)
	})
	for name, change := range had {
		t.Run("between the look and the write: "+name, func(t *testing.T) {
			t.Parallel()
			s := newPriceServer(t)
			s.srv.kube = &racingKube{s.kube, func() {
				s.kube.mu.Lock()
				defer s.kube.mu.Unlock()
				change(&s.kube.gpuPools[0])
				s.kube.gpuPools[0].ResourceVersion = "8"
			}}
			rec := s.adminPost(t, "/admin/pools/pool-a", "root", firstPrice("7"), true)
			gp := s.kube.pool("pool-a")
			if rec.Code != http.StatusConflict || slices.ContainsFunc(gp.Spec.Pricing, func(p v1alpha1.PriceWeight) bool { return p.CostPerGBHour == "0.5" }) {
				t.Errorf("%d, prices %+v, want 409 and no new price", rec.Code, gp.Spec.Pricing)
			}
		})
	}
}

// TestFirstPricePlannedThenRemoved: a first price of a later day that was
// removed before its day never was a price: the next may start at once.
func TestFirstPricePlannedThenRemoved(t *testing.T) {
	t.Parallel()
	s := newPriceServer(t)
	from := midnight(s, 3)
	day := from.Format(time.DateOnly)
	saved := func(rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("%d %s", rec.Code, textOf(mainContent(rec.Body.String())))
		}
	}
	post := func(form map[string][]string) {
		t.Helper()
		saved(s.adminPost(t, "/admin/pools/pool-a", "root", unconfirmed(form), true))
	}
	post(firstPrice("7", "priceStart", "day", "priceFrom", day))
	if gp := s.kube.pool("pool-a"); len(gp.Spec.Pricing) != 1 || priceDay(gp.Spec.Pricing[0].From.Time) != day {
		t.Fatalf("planned %+v, want midnight of %s", gp.Spec.Pricing, day)
	}
	wantPriceRefused(t, s, "pool-a", firstPrice("8"), http.StatusUnprocessableEntity, "choose a later day")
	saved(removePlanned(t, s, "pool-a", from))
	if block := priceBlockOf(t, s, "pool-a"); !strings.Contains(block, offersNow) {
		t.Errorf("not offered after the removal:\n%s", textOf(block))
	}
	post(firstPrice("9"))
	if gp := s.kube.pool("pool-a"); len(gp.Spec.Pricing) != 1 || !gp.Spec.Pricing[0].From.Time.Equal(s.clk.Now().Truncate(time.Second)) {
		t.Errorf("saved %+v", gp.Spec.Pricing)
	}
}

// TestFirstPriceLostAnswer: when the answer to the save is lost the portal
// looks for exactly this entry, and never writes a second one.
func TestFirstPriceLostAnswer(t *testing.T) {
	t.Parallel()
	for _, stored := range []bool{true, false} {
		s := newPriceServer(t)
		lost := &lostKube{fakeKube: s.kube, stored: stored, err: errLost}
		s.srv.kube = lost
		rec := s.adminPost(t, "/admin/pools/pool-a", "root", firstPrice("7"), true)
		want, entries := http.StatusBadGateway, 0
		if stored {
			want, entries = http.StatusSeeOther, 1
		}
		if gp := s.kube.pool("pool-a"); rec.Code != want || lost.writes != 1 || len(gp.Spec.Pricing) != entries {
			t.Errorf("stored %v: %d after %d writes, prices %+v, want %d after one", stored, rec.Code, lost.writes, gp.Spec.Pricing, want)
		}
		if !stored {
			continue
		}
		s.srv.kube = s.kube
		wantPriceRefused(t, s, "pool-a", firstPrice("8"), http.StatusUnprocessableEntity, "choose a later day") // pressed again
	}
}

// TestPriceSaveNeverClosesAPool: no price that is added takes the price of an
// open pool, now or on the day that it starts, so the form has no closing to
// announce. Neither does the removal of one while the price before it goes on;
// what else a removal does is asked (TestPriceRemovalIsConfirmed), and what a
// change of the mode does (TestPoolSaveJudgesThePlannedPrices).
func TestPriceSaveNeverClosesAPool(t *testing.T) {
	t.Parallel()
	s := newPriceServer(t)
	now := s.clk.Now()
	in := v1alpha1.PriceWeight{CostPerGBHour: "1", From: metav1.NewTime(now.Add(-time.Hour).Truncate(time.Second))}
	planned := v1alpha1.PriceWeight{CostPerGBHour: "2", From: metav1.NewTime(now.UTC().Truncate(24*time.Hour).AddDate(0, 0, 5))}
	gp := &s.kube.gpuPools[0]
	gp.Spec.Default = new(true)
	gp.Spec.Pricing = []v1alpha1.PriceWeight{in, planned}
	gp.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{PriceWeight: in, EffectiveFrom: in.From}, {PriceWeight: planned, EffectiveFrom: planned.From}}
	// open looks at the pool as the controller applies its entries, each on its day.
	open := func(when string) {
		t.Helper()
		gp := s.kube.pool("pool-a")
		gp.Status.AppliedPricing = nil
		for _, p := range gp.Spec.Pricing {
			gp.Status.AppliedPricing = append(gp.Status.AppliedPricing, v1alpha1.AppliedPriceWeight{PriceWeight: p, EffectiveFrom: p.From})
		}
		for _, at := range []time.Time{s.clk.Now(), planned.From.Time, planned.From.AddDate(0, 0, 30)} {
			if why, _ := pools.PoolClosed(gp, nil, pools.ClassState{Ready: true}, nil, at); len(why) != 0 {
				t.Errorf("%s: closed at %s: %v", when, at, why)
			}
		}
	}
	open("before")
	stamp := func(p v1alpha1.PriceWeight) string { return p.From.UTC().Format(time.RFC3339) }
	wantPriceRefused(t, s, "pool-a", poolSave("7", "action", "remove-price", "removePriceFrom", stamp(in)), http.StatusUnprocessableEntity, "already applied")
	wantPriceRefused(t, s, "pool-a", poolSave("7", "action", "add-price", "priceFrom", dayAfter(s, 10), "costPerCardHour", "2"), http.StatusUnprocessableEntity, "enter a cost per GB-hour")
	for i, save := range []func() *httptest.ResponseRecorder{
		func() *httptest.ResponseRecorder { return removePlanned(t, s, "pool-a", planned.From.Time) },
		func() *httptest.ResponseRecorder {
			return s.adminPost(t, "/admin/pools/pool-a", "root", unconfirmed(poolSave("8", "action", "add-price", "priceFrom", stamp(planned)[:10], "costPerGBHour", "0")), true)
		},
	} {
		if rec := save(); rec.Code != http.StatusSeeOther {
			t.Fatalf("save %d: %d %s", i, rec.Code, textOf(mainContent(rec.Body.String())))
		}
		open("after a save")
	}
}
