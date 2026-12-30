package portal

import (
	"context"
	"net/http"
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
	return poolSave(rv, append([]string{"action", "add-price", "priceStart", "now", "costPerGBHour", "0.5"}, kv...)...)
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
			for _, want := range []string{offersNow + " checked", `name="priceStart" value="day"`} {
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
			if strings.Contains(block, " required") {
				t.Error("a browser asks for a day that the first choice does not need")
			}

			// The date field is sent too: it does not count.
			rec := s.adminPost(t, "/admin/pools/pool-a", "root", firstPrice("7", "priceFrom", "2031-01-01", "costPerGBHour", cost), true)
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
			if strings.Contains(block, offersNow) || !strings.Contains(block, " required") {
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
	day := s.clk.Now().UTC().AddDate(0, 0, 3).Format(time.DateOnly)
	post := func(form map[string][]string) {
		t.Helper()
		if rec := s.adminPost(t, "/admin/pools/pool-a", "root", form, true); rec.Code != http.StatusSeeOther {
			t.Fatalf("%v: %d %s", form, rec.Code, textOf(mainContent(rec.Body.String())))
		}
	}
	post(firstPrice("7", "priceStart", "day", "priceFrom", day))
	if gp := s.kube.pool("pool-a"); len(gp.Spec.Pricing) != 1 || priceDay(gp.Spec.Pricing[0].From.Time) != day {
		t.Fatalf("planned %+v, want midnight of %s", gp.Spec.Pricing, day)
	}
	wantPriceRefused(t, s, "pool-a", firstPrice("8"), http.StatusUnprocessableEntity, "choose a later day")
	post(poolSave("8", "action", "remove-price", "removePriceFrom", day+"T00:00:00Z"))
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

// TestPriceSaveNeverClosesAPool: no save of the price form takes the price in
// force of an open pool, so the form has no closing to announce.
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
	open := func(when string) {
		t.Helper()
		if why, _ := pools.PoolClosed(s.kube.pool("pool-a"), nil, pools.ClassState{Ready: true}, nil, s.clk.Now()); len(why) != 0 {
			t.Errorf("%s: closed: %v", when, why)
		}
	}
	open("before")
	stamp := func(p v1alpha1.PriceWeight) string { return p.From.UTC().Format(time.RFC3339) }
	wantPriceRefused(t, s, "pool-a", poolSave("7", "action", "remove-price", "removePriceFrom", stamp(in)), http.StatusUnprocessableEntity, "already applied")
	for i, form := range []map[string][]string{
		poolSave("7", "action", "remove-price", "removePriceFrom", stamp(planned)),
		poolSave("8", "action", "add-price", "priceFrom", stamp(planned)[:10], "costPerGBHour", "0"),
	} {
		if rec := s.adminPost(t, "/admin/pools/pool-a", "root", form, true); rec.Code != http.StatusSeeOther {
			t.Fatalf("save %d: %d %s", i, rec.Code, textOf(mainContent(rec.Body.String())))
		}
		open("after a save")
	}
}
