package portal

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// midnight is 00:00 UTC of the day n days after the clock of s.
func midnight(s testServer, n int) time.Time {
	return s.clk.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, n)
}

// dayText is a date as the pages say it.
func dayText(at time.Time) string { return at.UTC().Format("2 Jan 2006, 15:04") + " UTC" }

// plan gives pool-a an entry that starts at from, in its settings and, when
// applied, in the list of the controller too.
func plan(s testServer, from time.Time, perGB, perCard string, applied bool) {
	gp := &s.kube.gpuPools[0]
	p := v1alpha1.PriceWeight{From: metav1.NewTime(from), CostPerGBHour: perGB, CostPerCardHour: perCard}
	gp.Spec.Pricing = append(gp.Spec.Pricing, p)
	if applied {
		gp.Status.AppliedPricing = append(gp.Status.AppliedPricing, v1alpha1.AppliedPriceWeight{PriceWeight: p, EffectiveFrom: p.From})
	}
}

// scheduleSite is pool-a, switched on and open, at 1 per GB-hour, the price in
// its settings as well.
func scheduleSite(t *testing.T, mode v1alpha1.PoolMode) testServer {
	t.Helper()
	s := closedPoolSite(t)
	gp := &s.kube.gpuPools[0]
	gp.Spec.Enabled, gp.Spec.Mode = new(true), mode
	gp.Spec.Pricing = []v1alpha1.PriceWeight{gp.Status.AppliedPricing[0].PriceWeight}
	return s
}

// slicePriced tells how pool-a, once the controller has applied its entries,
// treats a slice of 1 GiB in the hour before day and in the hour from it: open
// or closed, and with a price in the estimate or without.
func slicePriced(t *testing.T, s testServer, day time.Time) (before, after bool) {
	t.Helper()
	gp := s.kube.pool("pool-a")
	gp.Status.AppliedPricing = nil
	for _, p := range gp.Spec.Pricing {
		gp.Status.AppliedPricing = append(gp.Status.AppliedPricing, v1alpha1.AppliedPriceWeight{PriceWeight: p, EffectiveFrom: p.From})
	}
	hour := func(from time.Time) bool {
		why, _ := pools.PoolClosed(gp, s.kube.gpuTeams, pools.ClassState{Ready: true}, nil, from)
		priced := billing.PoolTariff(gp).Estimate(pools.LeastHolding(v1alpha1.PoolModeSliced), billing.Attrs{}, from, from.Add(time.Hour)).Unpriced == 0
		if priced != (len(why) == 0) {
			t.Fatalf("at %s: closed for %v, a slice priced %v", from, why, priced)
		}
		return priced
	}
	return hour(day.Add(-time.Hour)), hour(day)
}

// TestPoolSaveJudgesThePlannedPrices: a mode that a planned price does not fit
// closes the pool on that day, and slices then have no price. The first request
// asks, with the day, whether the controller applied the entry or it stands only
// in the settings. A price that fits, 0 included, asks nothing.
func TestPoolSaveJudgesThePlannedPrices(t *testing.T) {
	t.Parallel()
	for _, applied := range []bool{true, false} {
		where := map[bool]string{true: "applied, ", false: "only in the settings, "}[applied]
		for _, tc := range []struct {
			name, perGB, perCard string
			asks                 bool
		}{
			{"by the card only", "", "5", true},
			{"free by the card only", "", "0", true},
			{"by the GB", "2", "", false},
			{"free by the GB", "0", "", false},
			{"both", "2", "5", false},
		} {
			t.Run(where+tc.name, func(t *testing.T) {
				t.Parallel()
				s := scheduleSite(t, v1alpha1.PoolModeWholeCard)
				day := midnight(s, 1)
				plan(s, day, tc.perGB, tc.perCard, applied)
				form := openForm(formMode, "Sliced")
				text, fields, code := askPool(t, s, openedPool, form)
				if !tc.asks {
					if before, after := slicePriced(t, s, day); code != http.StatusSeeOther || !before || !after {
						t.Errorf("%d, open and priced before %v, after %v\n%s", code, before, after, text)
					}
					return
				}
				if code != http.StatusOK || len(s.kube.writes) != 0 {
					t.Fatalf("%d, %d writes without a question", code, len(s.kube.writes))
				}
				for _, want := range []string{"Pool SIM-A 80 GB closes on " + dayText(day) + ": " + noPriceText, "What runs goes on.",
					"The hours of slices without a price are not billed.", "No new reservation and no renewal"} {
					if !strings.Contains(text, want) {
						t.Errorf("lacks %q\n%s", want, text)
					}
				}
				form.Set(fieldConfirm, confirmYes) // alone it writes nothing
				if _, _, code := askPool(t, s, openedPool, form); code != http.StatusOK || len(s.kube.writes) != 0 {
					t.Fatalf("confirm=yes alone: %d, %d writes", code, len(s.kube.writes))
				}
				if _, _, code := askPool(t, s, openedPool, fields); code != http.StatusSeeOther || len(s.kube.writes) != 1 {
					t.Fatalf("confirmed: %d, %d writes", code, len(s.kube.writes))
				}
				if before, after := slicePriced(t, s, day); !before || after {
					t.Errorf("a slice priced before %v, after %v: the page said that this ends", before, after)
				}
			})
		}
	}

	ask := func(t *testing.T, s testServer, kv ...string) (string, int) {
		t.Helper()
		text, _, code := askPool(t, s, openedPool, openForm(kv...))
		return text, code
	}
	t.Run("the prices do not change with the save", func(t *testing.T) {
		t.Parallel()
		s := scheduleSite(t, v1alpha1.PoolModeSliced)
		plan(s, midnight(s, 1), "", "5", true) // closes the pool with and without the save
		if text, code := ask(t, s, formServiceLevel, "pool:default"); code != http.StatusSeeOther {
			t.Errorf("%d, asked about what the save does not do\n%s", code, text)
		}
	})
	t.Run("a price that fits follows", func(t *testing.T) {
		t.Parallel()
		s := scheduleSite(t, v1alpha1.PoolModeWholeCard)
		plan(s, midnight(s, 1), "", "5", true)
		plan(s, midnight(s, 3), "2", "", true)
		plan(s, midnight(s, 5), "", "5", false)
		text, code := ask(t, s, formMode, "Sliced")
		for _, want := range []string{"closes on " + dayText(midnight(s, 1)), "starts on " + dayText(midnight(s, 3)), "closes on " + dayText(midnight(s, 5))} {
			if !strings.Contains(text, want) {
				t.Errorf("%d, lacks %q\n%s", code, want, text)
			}
		}
	})
	t.Run("another reason now, the price later", func(t *testing.T) {
		t.Parallel()
		s := scheduleSite(t, v1alpha1.PoolModeWholeCard)
		s.kube.gpuTeams = nil
		s.kube.gpuPools[0].Spec.Default = new(true)
		plan(s, midnight(s, 1), "", "5", true)
		text, code := ask(t, s, formMode, "Sliced", formServiceLevel, "pool:grant")
		for _, want := range []string{"Pool SIM-A 80 GB closes: No team has access.", "Pool SIM-A 80 GB stays closed on " + dayText(midnight(s, 1)) + ": " + noPriceText} {
			if !strings.Contains(text, want) {
				t.Errorf("%d, lacks %q\n%s", code, want, text)
			}
		}
		if strings.Count(text, "No team has access.") != 1 {
			t.Errorf("a reason is said twice\n%s", text)
		}
	})
	t.Run("a price just written, not applied yet", func(t *testing.T) {
		t.Parallel()
		s := scheduleSite(t, v1alpha1.PoolModeWholeCard)
		s.kube.gpuPools[0].Status.AppliedPricing, s.kube.gpuPools[0].Spec.Pricing = nil, nil
		plan(s, s.clk.Now().Truncate(time.Second), "", "5", false)
		if text, code := ask(t, s, formMode, "Sliced"); code != http.StatusOK || !strings.Contains(text, "stays closed: "+noPriceText) {
			t.Errorf("%d, lacks that it does not open\n%s", code, text)
		}
	})
	t.Run("opens on a later day", func(t *testing.T) {
		t.Parallel()
		s := scheduleSite(t, v1alpha1.PoolModeSliced)
		s.kube.gpuPools[0].Status.AppliedPricing, s.kube.gpuPools[0].Spec.Pricing = nil, nil
		plan(s, midnight(s, 1), "", "5", true)
		text, code := ask(t, s, formMode, "WholeCard")
		for _, want := range []string{"Open pool Training?", staysClosed, "The first price starts on " + dayText(midnight(s, 1)), opensLater} {
			if !strings.Contains(text, want) {
				t.Errorf("%d, lacks %q\n%s", code, want, text)
			}
		}
	})
	t.Run("the day begins before the button", func(t *testing.T) {
		t.Parallel()
		s := scheduleSite(t, v1alpha1.PoolModeWholeCard)
		plan(s, midnight(s, 1), "", "5", true)
		_, fields, _ := askPool(t, s, openedPool, openForm(formMode, "Sliced"))
		s.clk.Advance(24 * time.Hour)
		text, _, code := askPool(t, s, openedPool, fields)
		if code != http.StatusOK || len(s.kube.writes) != 0 || !strings.Contains(text, "Changed: Pool SIM-A 80 GB closes: "+noPriceText) {
			t.Errorf("%d, %d writes\n%s", code, len(s.kube.writes), text)
		}
	})
}

// TestOpeningSaysWhenThePoolClosesAgain: a pool that opens now and closes on
// the day of a planned price does not only "open at once".
func TestOpeningSaysWhenThePoolClosesAgain(t *testing.T) {
	t.Parallel()
	for _, applied := range []bool{true, false} {
		s := scheduleSite(t, v1alpha1.PoolModeSliced)
		s.kube.gpuPools[0].Spec.Enabled = nil
		plan(s, midnight(s, 1), "", "5", applied)
		text, _, _ := askPool(t, s, openedPool, openForm())
		for _, want := range []string{opensAtOnce, "It closes on " + dayText(midnight(s, 1)) + ": " + noPriceText} {
			if !strings.Contains(text, want) {
				t.Errorf("applied %v: lacks %q\n%s", applied, want, text)
			}
		}
	}
}

// removal is the first request of the button Remove for the entry of from, as
// the page of s holds it.
func removal(t *testing.T, s testServer, pool string, from time.Time) url.Values {
	t.Helper()
	for _, form := range strings.Split(s.do("GET", routeAdminPools, "root").Body.String(), "<form ")[1:] {
		form, _, _ = strings.Cut(form, "</form>")
		if fields := hiddenFields(form); strings.Contains(form, `action="/admin/pools/`+pool+`"`) &&
			fields.Get(formPriceAction) == priceRemove && fields.Get(formRemovePriceFrom) == from.UTC().Format(time.RFC3339) {
			return fields
		}
	}
	t.Fatalf("no Remove for %s of %s", from, pool)
	return nil
}

// removePlanned presses Remove for the entry of from, and confirms.
func removePlanned(t *testing.T, s testServer, pool string, from time.Time) *httptest.ResponseRecorder {
	t.Helper()
	path := "/admin/pools/" + pool
	text, fields, code := askPool(t, s, path, removal(t, s, pool, from))
	if code != http.StatusOK || len(fields[fieldSeen]) == 0 {
		t.Fatalf("a planned price is removed without a question: %d\n%s", code, text)
	}
	return s.adminPost(t, path, "root", fields, true)
}

// TestPriceRemovalIsConfirmed: a planned price is not removed by the first
// click. The page says the day, the amount, what an hour costs then, what it
// does to the pool, and whether it can be planned again; one confirmed request
// makes one write.
func TestPriceRemovalIsConfirmed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, pool string
		change     func(s testServer, day time.Time)
		says       func(day time.Time) []string
		lacks      string
	}{
		{"the only price, which opens the pool", "pool-a", func(s testServer, day time.Time) {
			s.kube.gpuPools[0].Status.AppliedPricing, s.kube.gpuPools[0].Spec.Pricing = nil, nil
			plan(s, day, "2", "", true)
		}, func(day time.Time) []string {
			return []string{"2 cost units per GB-hour", "Price from then on: none.", "Pool SIM-A 80 GB stays closed on " + dayText(day) + ": " + noPriceText}
		}, "does not close by this"},
		{"another price stays", "pool-a", func(s testServer, day time.Time) { plan(s, day, "0", "", false) },
			func(time.Time) []string {
				return []string{"0 cost units per GB-hour", "Price from then on: 1 cost units per GB-hour.", "Pool SIM-A 80 GB does not close by this."}
			}, " closes on "},
		{"a planned price before it stays", "pool-a", func(s testServer, day time.Time) {
			plan(s, day.Add(-time.Minute), "3", "", false)
			plan(s, day, "2", "", false)
		}, func(time.Time) []string { return []string{"Price from then on: 3 cost units per GB-hour."} }, " closes on "},
		{"switched off", "pool-a", func(s testServer, day time.Time) {
			s.kube.gpuPools[0].Spec.Enabled = new(false)
			plan(s, day, "2", "", true)
		}, func(time.Time) []string { return []string{"Pool SIM-A 80 GB is not switched on."} }, " closes on "},
		{"made by hand", "pool-b", func(s testServer, day time.Time) {
			p := v1alpha1.PriceWeight{From: metav1.NewTime(day), CostPerGBHour: "2", CostPerCardHour: "7"}
			s.kube.gpuPools[1].Spec.Pricing = []v1alpha1.PriceWeight{p}
		}, func(time.Time) []string {
			return []string{"2 cost units per GB-hour, 7 cost units per card-hour", "Price from then on: none."}
		}, "close"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := scheduleSite(t, v1alpha1.PoolModeSliced)
			day := midnight(s, 1)
			tc.change(s, day)
			path, entries := "/admin/pools/"+tc.pool, len(s.kube.pool(tc.pool).Spec.Pricing)
			form := removal(t, s, tc.pool, day)
			if form.Has(fieldConfirm) {
				t.Fatal("the page confirms by itself")
			}
			rec := s.adminPost(t, path, "root", form, true)
			body := mainContent(rec.Body.String())
			text := textOf(body)
			if rec.Code != http.StatusOK || len(s.kube.writes) != 0 {
				t.Fatalf("%d, %d writes at the first click", rec.Code, len(s.kube.writes))
			}
			for _, want := range append(tc.says(day), "Remove the price from "+dayText(day), "It can be planned again until its day begins") {
				if !strings.Contains(text, want) {
					t.Errorf("lacks %q\n%s", want, text)
				}
			}
			if strings.Contains(text, tc.lacks) || !strings.Contains(body, "btn-danger") || !strings.Contains(body, `<a href="/admin/pools#pricing-`+tc.pool+`">Cancel</a>`) {
				t.Errorf("says %q, or no red button, or no way back\n%s", tc.lacks, body)
			}
			form.Set(fieldConfirm, confirmYes)
			if _, _, code := askPool(t, s, path, form); code != http.StatusOK || len(s.kube.writes) != 0 {
				t.Fatalf("confirm=yes alone: %d, %d writes", code, len(s.kube.writes))
			}
			fields := hiddenFields(body)
			if _, _, code := askPool(t, s, path, fields); code != http.StatusSeeOther || len(s.kube.writes) != 1 || len(s.kube.pool(tc.pool).Spec.Pricing) != entries-1 {
				t.Fatalf("confirmed: %d, %d writes, prices %+v", code, len(s.kube.writes), s.kube.pool(tc.pool).Spec.Pricing)
			}
			if _, _, code := askPool(t, s, path, fields); code == http.StatusSeeOther || len(s.kube.writes) != 1 {
				t.Errorf("pressed twice: %d, %d writes", code, len(s.kube.writes))
			}
		})
	}
}

// TestPriceRemovalLooksAgain: the entry confirmed is the entry removed. What
// changed since the page is asked again or refused, and nothing is written.
func TestPriceRemovalLooksAgain(t *testing.T) {
	t.Parallel()
	edit := func(s testServer, change func(p []v1alpha1.PriceWeight) []v1alpha1.PriceWeight) {
		gp := &s.kube.gpuPools[0]
		gp.Spec.Pricing = change(slices.Clone(gp.Spec.Pricing))
		gp.Generation, gp.ResourceVersion = 2, "8"
	}
	for _, tc := range []struct {
		name   string
		change func(s testServer)
		code   int
		says   string
	}{
		{"another amount", func(s testServer) {
			edit(s, func(p []v1alpha1.PriceWeight) []v1alpha1.PriceWeight { p[1].CostPerGBHour = "9"; return p })
		}, http.StatusConflict, changedTitle},
		{"gone", func(s testServer) {
			edit(s, func(p []v1alpha1.PriceWeight) []v1alpha1.PriceWeight { return p[:1] })
		}, http.StatusConflict, changedTitle},
		{"its day has begun", func(s testServer) { s.clk.Advance(24 * time.Hour) }, http.StatusUnprocessableEntity, "already applied"},
		{"in force by the API server's clock", func(s testServer) {
			gp := &s.kube.gpuPools[0]
			by := v1alpha1.AppliedPriceWeight{PriceWeight: gp.Spec.Pricing[1], EffectiveFrom: metav1.NewTime(s.clk.Now())}
			gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: []v1alpha1.AppliedPriceWeight{gp.Status.AppliedPricing[0], by}}
		}, http.StatusUnprocessableEntity, "already applied"},
		{"the price that stays", func(s testServer) { s.kube.gpuPools[0].Status.AppliedPricing[0].Currency = "EUR" }, http.StatusOK, "Changed: Price from then on: 1 EUR per GB-hour."},
		{"nothing", func(testServer) {}, http.StatusSeeOther, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := scheduleSite(t, v1alpha1.PoolModeSliced)
			plan(s, midnight(s, 1), "2", "", true)
			_, fields, code := askPool(t, s, openedPool, removal(t, s, "pool-a", midnight(s, 1)))
			if code != http.StatusOK || len(fields[fieldSeen]) == 0 {
				t.Fatalf("not asked: %d", code)
			}
			tc.change(s)
			text, _, code := askPool(t, s, openedPool, fields)
			if want := tc.code == http.StatusSeeOther; code != tc.code || !strings.Contains(text, tc.says) || (len(s.kube.writes) != 0) != want {
				t.Errorf("%d, %d writes, want %d with %q\n%s", code, len(s.kube.writes), tc.code, tc.says, text)
			}
		})
	}

	t.Run("not to be read", func(t *testing.T) {
		t.Parallel()
		s := scheduleSite(t, v1alpha1.PoolModeSliced)
		plan(s, midnight(s, 1), "2", "", true)
		form := removal(t, s, "pool-a", midnight(s, 1))
		s.srv.kube = &unreadKube{s.kube, "*v1alpha1.GPUPoolClass"}
		if text, _, code := askPool(t, s, openedPool, form); code != http.StatusOK || !strings.Contains(text, "Whether pool SIM-A 80 GB opens or closes by this cannot be read now.") {
			t.Errorf("%d, hidden\n%s", code, text)
		}
	})
	t.Run("not at midnight", func(t *testing.T) {
		t.Parallel()
		s := scheduleSite(t, v1alpha1.PoolModeSliced)
		at := midnight(s, 1).Add(time.Hour)
		plan(s, at, "2", "", true)
		if text, _, _ := askPool(t, s, openedPool, removal(t, s, "pool-a", at)); !strings.Contains(text, "It cannot be planned again on this page") {
			t.Errorf("promises another time\n%s", text)
		}
	})
}

// eur is a price in EUR per GB-hour, applied at from.
func eur(perGB string, from time.Time) v1alpha1.AppliedPriceWeight {
	return v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: metav1.NewTime(from), CostPerGBHour: perGB}, EffectiveFrom: metav1.NewTime(from), Currency: "EUR"}
}

// TestPriceShownIsThePriceBilled: opening a pool, and creating one with
// settings there, show what the bill charges, and never "cost units" for a
// currency that is only not known yet. The bill of an hour of 1 GiB is beside it.
func TestPriceShownIsThePriceBilled(t *testing.T) {
	t.Parallel()
	type list = []v1alpha1.AppliedPriceWeight
	h := func(s testServer, n int) time.Time {
		return s.clk.Now().Truncate(time.Hour).Add(time.Duration(n) * time.Hour)
	}
	unread := func(a v1alpha1.AppliedPriceWeight) v1alpha1.AppliedPriceWeight {
		a.Currency, a.CurrencyUnread = "", true
		return a
	}
	for _, tc := range []struct {
		name string
		set  func(s testServer, gp *v1alpha1.GPUPool)
		bill string // of 1 GiB for an hour; "": unpriced
		says []string
		not  string
	}{
		{"one list", func(s testServer, gp *v1alpha1.GPUPool) { gp.Status.AppliedPricing = list{eur("8", h(s, -2))} }, "8", []string{"Price now: 8 EUR per GB-hour."}, "clocks"},
		{"less by the server's clock", func(s testServer, gp *v1alpha1.GPUPool) {
			gp.Status.AppliedPricing = list{eur("1", h(s, -3)), eur("8", h(s, -2))}
			gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: list{eur("1", h(s, -3))}}
		}, "1", []string{"Price now: 1 EUR per GB-hour.", "Two clocks differed", "8 EUR per GB-hour by the clock of the controller", "1 EUR per GB-hour by the clock of the API server"}, "Price now: 8"},
		{"two clocks and an unread currency", func(s testServer, gp *v1alpha1.GPUPool) {
			gp.Status.AppliedPricing = list{eur("5", h(s, -2))}
			gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: list{eur("1", h(s, -2)), unread(eur("3", h(s, -1)))}}
		}, "1", []string{"Price now: 1 EUR per GB-hour.", "3 per GB-hour, in a currency not known yet, by the clock of the API server"}, "3 cost units"},
		{"by one clock only", func(s testServer, gp *v1alpha1.GPUPool) {
			gp.Status.AppliedPricing = list{eur("5", h(s, -2))}
			gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{}
		}, "", []string{"Price now: none.", "5 EUR per GB-hour by the clock of the controller", "none by the clock of the API server"}, "Price now: 5"},
		{"an unread currency, more than before", func(s testServer, gp *v1alpha1.GPUPool) {
			gp.Status.AppliedPricing = list{eur("1", h(s, -2)), unread(eur("3", h(s, -1)))}
		}, "1", []string{"Price now: 1 EUR per GB-hour.", "A newer price, 3 per GB-hour, in a currency not known yet"}, "3 cost units"},
		{"an unread currency, less than before", func(s testServer, gp *v1alpha1.GPUPool) {
			gp.Status.AppliedPricing = list{eur("4", h(s, -2)), unread(eur("3", h(s, -1)))}
		}, "3", []string{"Price now: 3 EUR per GB-hour."}, "3 cost units"},
		{"an unread currency, nothing before", func(s testServer, gp *v1alpha1.GPUPool) {
			gp.Status.AppliedPricing = list{unread(eur("3", h(s, -1)))}
		}, "", []string{"Price now: none.", "3 per GB-hour, in a currency not known yet"}, "3 cost units"},
		{"just written", func(s testServer, gp *v1alpha1.GPUPool) {
			gp.Status.AppliedPricing = nil
			gp.Spec.Pricing = []v1alpha1.PriceWeight{eur("3", h(s, 0)).PriceWeight}
		}, "", []string{"Price now: none. Once the controller has applied the settings: 3 EUR per GB-hour."}, "cost units"},
		{"just written, the currency of the site not to be read", func(s testServer, gp *v1alpha1.GPUPool) {
			gp.Status.AppliedPricing = nil
			gp.Spec.Pricing = []v1alpha1.PriceWeight{eur("3", h(s, 0)).PriceWeight}
			s.kube.params.Data[billing.ParamCurrency] = "no currency"
		}, "", []string{"Price now: none. Once the controller has applied the settings: none.", "3 per GB-hour, in a currency not known yet"}, "cost units"},
		{"planned, only in the settings", func(s testServer, gp *v1alpha1.GPUPool) {
			gp.Status.AppliedPricing = list{eur("1", h(s, -2))}
			gp.Spec.Pricing = []v1alpha1.PriceWeight{gp.Status.AppliedPricing[0].PriceWeight, eur("3", midnight(s, 2)).PriceWeight}
		}, "1", []string{"Price now: 1 EUR per GB-hour.", ": 3 EUR per GB-hour."}, "cost units"},
		{"a level by two clocks", func(s testServer, gp *v1alpha1.GPUPool) {
			node, server := eur("4", h(s, -2)), eur("2", h(s, -2))
			node.LevelFactors = []v1alpha1.LevelFactor{{Level: "gold", Factor: "0.1"}}
			gp.Status.AppliedPricing = list{node}
			gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: list{server}}
		}, "2", []string{"Price now: 2 EUR per GB-hour. Some service levels pay another price: gold 0.4 EUR per GB-hour."}, "Price now: 4"},
		{"two currencies", func(s testServer, gp *v1alpha1.GPUPool) {
			other := eur("2", h(s, -1))
			other.Currency = "USD"
			gp.Status.AppliedPricing = list{other}
			gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: list{eur("4", h(s, -2))}}
		}, "4", []string{"Price now: 4 EUR per GB-hour.", "Two currencies are not compared: the older price counts, unless one is 0."}, "Price now: 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			open := closedPoolSite(t)
			create := newPoolSite(t)
			there := openSettings(newPoolNamed, create.clk.Now())
			create.kube.gpuPools = []v1alpha1.GPUPool{*there}
			for way, s := range map[string]testServer{"opening": open, "creation": create} {
				s.kube.params.Data[billing.ParamCurrency] = "EUR"
				gp := &s.kube.gpuPools[0]
				tc.set(s, gp)
				var text string
				if way == "opening" {
					text, _, _ = askPool(t, s, openedPool, openForm())
				} else {
					text, _, _ = askNewPool(t, s, newPoolForm())
				}
				now := s.clk.Now()
				bill := billing.PoolTariff(gp).Estimate(pools.LeastHolding(gp.Spec.Mode), billing.Attrs{}, now, now.Add(time.Hour))
				if got := bill.Amounts["EUR"]; tc.bill == "" && bill.Unpriced == 0 || tc.bill != "" && (got == nil || got.RatString() != tc.bill) {
					t.Fatalf("%s: the bill is %+v, want %q", way, bill, tc.bill)
				}
				for _, want := range tc.says {
					if !strings.Contains(text, want) {
						t.Errorf("%s: lacks %q\n%s", way, want, text)
					}
				}
				if strings.Contains(text, tc.not) {
					t.Errorf("%s: says %q\n%s", way, tc.not, text)
				}
			}
		})
	}

	t.Run("whole cards, by the card and by the GB", func(t *testing.T) {
		t.Parallel()
		s := closedPoolSite(t)
		gp := &s.kube.gpuPools[0]
		gp.Spec.Mode = v1alpha1.PoolModeWholeCard
		card := eur("", h(s, -2))
		card.CostPerCardHour = "5"
		gp.Status.AppliedPricing = list{eur("8", h(s, -2))}
		gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: list{card}}
		text, _, _ := askPool(t, s, openedPool, openForm())
		for _, want := range []string{"Price now: the lower of two prices, for each reservation.", "8 EUR per GB-hour by the clock of the controller", "5 EUR per card-hour by the clock of the API server"} {
			if !strings.Contains(text, want) {
				t.Errorf("lacks %q\n%s", want, text)
			}
		}
	})
}
