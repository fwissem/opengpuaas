package portal

import (
	"errors"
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
// in the settings. A price that fits, 0 included, closes nothing: the change of
// the mode is asked alone.
func TestPoolSaveJudgesThePlannedPrices(t *testing.T) {
	t.Parallel()
	for _, applied := range []bool{true, false} {
		where := map[bool]string{true: "applied, ", false: "only in the settings, "}[applied]
		for _, tc := range []struct {
			name, perGB, perCard string
			closes               bool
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
				if code != http.StatusOK || len(s.kube.writes) != 0 || !strings.Contains(text, "must ask for a slice") {
					t.Fatalf("%d, %d writes without a question", code, len(s.kube.writes))
				}
				if !tc.closes {
					_, _, code := askPool(t, s, openedPool, fields)
					if before, after := slicePriced(t, s, day); strings.Contains(text, "closes") || code != http.StatusSeeOther || !before || !after {
						t.Errorf("%d, open and priced before %v, after %v\n%s", code, before, after, text)
					}
					return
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
	t.Run("the way back to whole cards", func(t *testing.T) {
		t.Parallel()
		s := scheduleSite(t, v1alpha1.PoolModeSliced) // open now, and closed from tomorrow unless it gives whole cards
		plan(s, midnight(s, 1), "", "5", true)
		if text, code := ask(t, s, formMode, "WholeCard"); code != http.StatusOK || strings.Contains(text, "Open") || strings.Contains(text, opensAtOnce) || !strings.Contains(text, "must ask for whole cards") {
			t.Errorf("%d, an open pool is asked as closed\n%s", code, text)
		}
	})
	t.Run("a currency not known, then no price", func(t *testing.T) {
		t.Parallel()
		s := scheduleSite(t, v1alpha1.PoolModeWholeCard)
		s.kube.gpuPools[0].Status.AppliedPricing, s.kube.gpuPools[0].Spec.Pricing = nil, nil
		s.kube.params.Data[billing.ParamCurrency] = "no currency"
		plan(s, midnight(s, 1), "", "5", false)
		text, code := ask(t, s, formMode, "Sliced")
		if want := "stays closed on " + dayText(midnight(s, 1)) + ": " + noPriceText; code != http.StatusOK || !strings.Contains(text, want) {
			t.Errorf("%d, lacks %q\n%s", code, want, text)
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
		{"the only price, its currency not known", "pool-a", func(s testServer, day time.Time) {
			s.kube.gpuPools[0].Status.AppliedPricing, s.kube.gpuPools[0].Spec.Pricing = nil, nil
			s.kube.params.Data[billing.ParamCurrency] = "no currency"
			plan(s, day, "2", "", false)
		}, func(day time.Time) []string {
			return []string{"2 per GB-hour, in a currency not known yet", "Pool SIM-A 80 GB stays closed on " + dayText(day) + ": " + noPriceText}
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
			return []string{"2 cost units per GB-hour, 7 cost units per card-hour", "Price from then on: none.", "Its cost per card-hour is not set on this page while the pool gives slices."}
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
			for _, want := range append(tc.says(day), "Remove the price from "+dayText(day), "It can be planned again until its day begins", "before a team's discount") {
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
		{"started by the controller's clock, which is ahead", func(s testServer) {
			s.kube.gpuPools[0].Status.AppliedPricing[1].EffectiveFrom = metav1.NewTime(midnight(s, 1).Add(time.Minute))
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
	t.Run("by the card only, from a pool of slices", func(t *testing.T) {
		t.Parallel()
		s := scheduleSite(t, v1alpha1.PoolModeSliced)
		plan(s, midnight(s, 1), "", "5", true)
		_, fields, _ := askPool(t, s, openedPool, removal(t, s, "pool-a", midnight(s, 1)))
		if text, _, _ := askPool(t, s, openedPool, removal(t, s, "pool-a", midnight(s, 1))); !strings.Contains(text, "It cannot be planned again on this page: it gives slices no price.") || strings.Contains(text, "It can be planned again") {
			t.Errorf("promises what is refused\n%s", text)
		}
		if _, _, code := askPool(t, s, openedPool, fields); code != http.StatusSeeOther {
			t.Fatalf("not removed: %d", code)
		}
		again := poolSave(s.kube.pool("pool-a").ResourceVersion, formPriceAction, priceAdd, formPriceFrom, midnight(s, 1).Format(time.DateOnly), formCostPerCardHour, "5")
		if _, _, code := askPool(t, s, openedPool, again); code != http.StatusUnprocessableEntity {
			t.Errorf("planned again: %d", code)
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

// TestPriceTheControllerStartedStays: a price first seen after its date is in force
// for good, also while the portal's clock is behind that date. The page offers no
// Remove for it, and a form sent all the same writes nothing. The bill of the hour
// after it is why: the price is charged with the entry gone from the settings.
func TestPriceTheControllerStartedStays(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		node, server time.Duration // from the date to when each list has it start; -1: no second list
		refused      bool
		bill         string // of 1 GiB, for the hour after both, the entry removed
	}{
		{"late in the list of the controller's node", time.Minute, -1, true, "8"},
		{"late in the list of the API server only", 0, time.Minute, true, "1"}, // the lower of two
		{"late in both", time.Minute, time.Minute, true, "8"},
		{"on its date", 0, -1, false, "1"},
		{"on its date in both", 0, 0, false, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := scheduleSite(t, v1alpha1.PoolModeSliced)
			day := midnight(s, 1)
			s.clk.Advance(day.Add(-20 * time.Minute).Sub(s.clk.Now()))
			plan(s, day, "8", "", true)
			gp := &s.kube.gpuPools[0]
			list := func(after time.Duration) []v1alpha1.AppliedPriceWeight {
				out := slices.Clone(gp.Status.AppliedPricing)
				out[1].EffectiveFrom = metav1.NewTime(day.Add(after))
				return out
			}
			if tc.server >= 0 {
				gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: list(tc.server)}
			}
			gp.Status.AppliedPricing = list(tc.node)

			removed := gp.DeepCopy()
			removed.Spec.Pricing = removed.Spec.Pricing[:1]
			at := day.Add(time.Minute)
			bill := billing.PoolTariff(siteUnit{"", true}.applied(removed, s.clk.Now())).Estimate(billing.Holding{Memory: 1 << 30}, billing.Attrs{}, at, at.Add(time.Hour))
			if got := bill.Amounts[""]; got == nil || got.RatString() != tc.bill {
				t.Fatalf("the bill without the entry is %+v, want %s", bill, tc.bill)
			}

			offered := strings.Contains(s.do("GET", routeAdminPools, "root").Body.String(), `name="removePriceFrom" value="`+day.Format(time.RFC3339)+`"`)
			if offered == tc.refused {
				t.Errorf("Remove is offered: %v", offered)
			}
			form := unconfirmed(poolSave("7", formPriceAction, priceRemove, formRemovePriceFrom, day.Format(time.RFC3339)))
			text, fields, code := askPool(t, s, openedPool, form)
			if !tc.refused {
				if code != http.StatusOK || !strings.Contains(text, "a price that has started by its clock stays") {
					t.Fatalf("%d, or the removal is promised\n%s", code, text)
				}
				if text, _, code := askPool(t, s, openedPool, fields); code != http.StatusSeeOther || len(s.kube.writes) != 1 {
					t.Errorf("not removed: %d, %d writes\n%s", code, len(s.kube.writes), text)
				}
				return
			}
			if code != http.StatusUnprocessableEntity || !strings.Contains(text, "already applied") {
				t.Errorf("%d\n%s", code, text)
			}
			after := s.kube.pool("pool-a")
			if len(s.kube.writes) != 0 || len(after.Spec.Pricing) != 2 || len(after.Annotations) != len(gp.Annotations) {
				t.Errorf("%d writes, prices %+v, annotations %v", len(s.kube.writes), after.Spec.Pricing, after.Annotations)
			}
		})
	}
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
		{"one list", func(s testServer, gp *v1alpha1.GPUPool) { gp.Status.AppliedPricing = list{eur("8", h(s, -2))} }, "8", []string{"Price now: 8 EUR per GB-hour.", "Prices are before a team's discount."}, "clocks"},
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
		}, "1", []string{"Price now: 1 EUR per GB-hour.", "A newer price, 3 per GB-hour, in a currency not known yet, costs an hour only where it is less than the price before."}, "3 cost units"},
		{"two unread currencies in a row", func(s testServer, gp *v1alpha1.GPUPool) {
			gp.Status.AppliedPricing = list{eur("5", h(s, -3)), unread(eur("1", h(s, -2))), unread(eur("3", h(s, -1)))}
		}, "1", []string{"Price now: 1 EUR per GB-hour.", "costs an hour only where it is less than the price before."}, "before, 5"},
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

	t.Run("whole cards, by the GB and by the card, neither currency known", func(t *testing.T) {
		t.Parallel()
		s := closedPoolSite(t)
		gp := &s.kube.gpuPools[0]
		gp.Spec.Mode = v1alpha1.PoolModeWholeCard
		card := eur("", h(s, -1))
		card.CostPerCardHour = "5"
		gp.Status.AppliedPricing = list{unread(eur("8", h(s, -2))), unread(card)}
		text, _, _ := askPool(t, s, openedPool, openForm())
		if !strings.Contains(text, "Price now: none. The price, 5 per card-hour, in a currency not known yet, counts once its currency is known.") {
			t.Errorf("a price that the bill has not\n%s", text)
		}
	})
	t.Run("whole cards, by the card since the price by the GB", func(t *testing.T) {
		t.Parallel()
		s := closedPoolSite(t)
		gp := &s.kube.gpuPools[0]
		gp.Spec.Mode = v1alpha1.PoolModeWholeCard
		card := func(cost string, hour int) v1alpha1.AppliedPriceWeight {
			a := eur("", h(s, hour))
			a.CostPerCardHour = cost
			return a
		}
		gp.Status.AppliedPricing = list{eur("8", h(s, -3)), card("5", -2), unread(card("3", -1))}
		if text, _, _ := askPool(t, s, openedPool, openForm()); !strings.Contains(text, "Price now: 3 EUR per card-hour.") {
			t.Errorf("a price that ended is one of two\n%s", text)
		}
	})
	// Which price a card pays depends on its memory, so every price that can win is
	// said, with its currency: opening a pool, and creating one over settings.
	t.Run("whole cards, by the GB, then by the card in an unread currency", func(t *testing.T) {
		t.Parallel()
		card := func(cost string, at time.Time) v1alpha1.AppliedPriceWeight {
			a := eur("", at)
			a.CostPerCardHour = cost
			return unread(a)
		}
		for _, tc := range []struct {
			perGB, between, bill, says string // bill: of a card of 80 GiB, for an hour
		}{
			{"0.01", "", "0.80", "Price now: the lower of two prices, for each reservation: 0.01 EUR per GB-hour, or 6 per card-hour counted in EUR while its currency is not known."},
			{"0.05", "", "4.00", "Price now: the lower of two prices, for each reservation: 0.05 EUR per GB-hour, or 6 per card-hour counted in EUR while its currency is not known."},
			{"0.10", "", "6.00", "Price now: the lower of two prices, for each reservation: 0.10 EUR per GB-hour, or 6 per card-hour counted in EUR while its currency is not known."},
			{"0.10", "0.02", "1.60", "Price now: the lowest of 3 prices, for each reservation: 0.10 EUR per GB-hour, or 0.02 per GB-hour counted in EUR while its currency is not known, or 6 per card-hour counted in EUR while its currency is not known."},
		} {
			open, create := closedPoolSite(t), newPoolSite(t)
			create.kube.gpuPools = []v1alpha1.GPUPool{*openSettings(newPoolNamed, create.clk.Now())}
			for way, s := range map[string]testServer{"opening": open, "creation": create} {
				ask := func() (string, url.Values, int) {
					if way == "opening" {
						return askPool(t, s, openedPool, openForm())
					}
					return askNewPool(t, s, newPoolForm())
				}
				again := func(form url.Values) (string, url.Values, int) {
					if way == "opening" {
						return askPool(t, s, openedPool, form)
					}
					return askNewPool(t, s, form)
				}
				s.kube.params.Data[billing.ParamCurrency] = "no currency"
				gp := &s.kube.gpuPools[0]
				gp.Spec.Mode = v1alpha1.PoolModeWholeCard
				gp.Status.AppliedPricing = list{eur("0.03", h(s, -3)), card("6", h(s, -1))}
				if tc.between != "" {
					gp.Status.AppliedPricing = slices.Insert(gp.Status.AppliedPricing, 1, unread(eur(tc.between, h(s, -2))))
				}
				_, seen, _ := ask()
				gp.Status.AppliedPricing[0].CostPerGBHour = tc.perGB

				bill := billing.PoolTariff(gp).Estimate(billing.Holding{Memory: 80 << 30, Cards: 1}, billing.Attrs{}, s.clk.Now(), s.clk.Now().Add(time.Hour))
				if got := bill.Amounts["EUR"]; got == nil || got.FloatString(2) != tc.bill {
					t.Fatalf("%s: the bill is %+v, want %s", way, bill, tc.bill)
				}
				if text, _, _ := ask(); !strings.Contains(text, tc.says) {
					t.Errorf("%s: lacks %q\n%s", way, tc.says, text)
				}
				if text, _, code := again(seen); code != http.StatusOK || len(s.kube.writes) != 0 || !strings.Contains(text, "Changed: "+tc.says) {
					t.Errorf("%s: another earlier price: %d, %d writes, want it asked again\n%s", way, code, len(s.kube.writes), text)
				}
			}
		}
	})
	t.Run("whole cards, two clocks, a pending price in one list", func(t *testing.T) {
		t.Parallel()
		s := closedPoolSite(t)
		gp := &s.kube.gpuPools[0]
		gp.Spec.Mode = v1alpha1.PoolModeWholeCard
		card, other := eur("", h(s, -1)), eur("2", h(s, -2))
		card.CostPerCardHour, other.Currency = "5", "USD"
		gp.Status.AppliedPricing = list{eur("8", h(s, -3)), unread(card)}
		gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: list{other}}
		text, _, _ := askPool(t, s, openedPool, openForm())
		for _, want := range []string{"the lowest of 8 EUR per GB-hour since " + dayText(h(s, -3)) + ", or 5 per card-hour counted in EUR while its currency is not known since " + dayText(h(s, -1)) + ", by the clock of the controller",
			"2 USD per GB-hour since " + dayText(h(s, -2)) + " by the clock of the API server", "Two currencies are not compared"} {
			if !strings.Contains(text, want) {
				t.Errorf("lacks %q\n%s", want, text)
			}
		}
	})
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

// TestNoWayToUnbilledSlices: while a reservation of the pool holds a slice, or
// that cannot be read, no save leaves it to a price that gives slices none: not
// a price added, not a change of the mode, not the removal of a price.
func TestNoWayToUnbilledSlices(t *testing.T) {
	t.Parallel()
	const (
		stillRun = "slices reserved before still run in this pool"
		unread   = "whether slices still run in this pool cannot be read now"
	)
	held := func(change func(*v1alpha1.GPUReservation)) func(testServer) {
		return func(s testServer) {
			ga := reservedAssignment("team-b", "old", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(90*time.Hour))
			if change != nil {
				change(ga)
			}
			s.kube.put(ga)
		}
	}
	slice := held(nil)
	placed := held(func(ga *v1alpha1.GPUReservation) { ga.Status.Phase, ga.Status.Device = v1alpha1.PhasePending, "" })
	free := map[string]func(testServer){
		"nothing runs":    func(testServer) {},
		"whole cards run": held(func(ga *v1alpha1.GPUReservation) { ga.Spec.Memory, ga.Spec.Cards = nil, new(int32(1)) }),
		"a slice waits": held(func(ga *v1alpha1.GPUReservation) {
			ga.Status.Phase, ga.Status.Device, ga.Status.ClaimName = v1alpha1.PhasePending, "", ""
		}),
		"a slice of another one": held(func(ga *v1alpha1.GPUReservation) { ga.Spec.Pool = "pool-b" }),
	}
	unreadable := func(s testServer) { s.kube.reservationsListErr = errors.New("etcdserver: request timed out") }
	add := func(kv ...string) func(testServer) url.Values {
		return func(s testServer) url.Values {
			return unconfirmed(poolSave("7", append([]string{formPriceAction, priceAdd, formPriceFrom, midnight(s, 1).Format(time.DateOnly)}, kv...)...))
		}
	}
	mode := func(to string) func(testServer) url.Values {
		return func(testServer) url.Values { return openForm(formMode, to) }
	}
	for _, tc := range []struct {
		name string
		mode v1alpha1.PoolMode
		plan func(s testServer)
		form func(s testServer) url.Values
		code int // when nothing is in the way
		says func(s testServer) string
	}{
		{"a price by the card only", v1alpha1.PoolModeWholeCard, nil, add(formCostPerCardHour, "5"), http.StatusSeeOther,
			func(testServer) string {
				return "a cost per card-hour gives them no price: enter a cost per GB-hour too. Whole cards keep the cost per card-hour."
			}},
		{"to whole cards, a price planned", v1alpha1.PoolModeSliced, func(s testServer) { plan(s, midnight(s, 2), "", "5", false) }, mode("WholeCard"), http.StatusOK,
			func(s testServer) string {
				return "the price from " + dayText(midnight(s, 2)) + " has no cost per GB-hour, so it gives them none: correct that price first. Remove it, and add it again with a cost per GB-hour too."
			}},
		{"to whole cards, a price in force", v1alpha1.PoolModeSliced, func(s testServer) { plan(s, midnight(s, 0), "", "5", true) }, mode("WholeCard"), http.StatusOK,
			func(s testServer) string {
				return "the price from " + dayText(midnight(s, 0)) + " has no cost per GB-hour, so it gives them none: correct that price first. It is in force, so add a price with a cost per GB-hour from a later day. The mode can be changed once that one is in force."
			}},
		{"to slices, a price planned", v1alpha1.PoolModeWholeCard, func(s testServer) { plan(s, midnight(s, 2), "", "5", true) }, mode("Sliced"), http.StatusOK,
			func(s testServer) string {
				return "the price from " + dayText(midnight(s, 2)) + " has no cost per GB-hour"
			}},
		{"the price that ends one by the card is removed", v1alpha1.PoolModeWholeCard, func(s testServer) {
			plan(s, midnight(s, 1), "", "5", true)
			plan(s, midnight(s, 2), "2", "5", true)
		}, func(s testServer) url.Values {
			return unconfirmed(poolSave("7", formPriceAction, priceRemove, formRemovePriceFrom, midnight(s, 2).Format(time.RFC3339)))
		}, http.StatusOK, func(s testServer) string {
			return "the price from " + dayText(midnight(s, 1)) + " has no cost per GB-hour, so it gives them none. This price ends that: remove the price from " + dayText(midnight(s, 1)) + " first, then this one."
		}},
	} {
		for _, managed := range []bool{true, false} {
			ask := func(t *testing.T, change func(testServer), wantCode int, want string) {
				t.Helper()
				t.Parallel()
				s := scheduleSite(t, tc.mode)
				if !managed {
					s.srv.cfg.ManagedPools = nil
				}
				if tc.plan != nil {
					tc.plan(s)
				}
				change(s)
				form := tc.form(s)
				text, _, code := askPool(t, s, openedPool, form)
				if want != "" {
					want += ", and " + tc.says(s)
				}
				if code != wantCode || !strings.Contains(text, want) || (len(s.kube.writes) != 0) != (code == http.StatusSeeOther) {
					t.Errorf("%d, %d writes, want %d with %q\n%s", code, len(s.kube.writes), wantCode, want, text)
				}
			}
			of := tc.name + map[bool]string{true: ", managed, ", false: ", made by hand, "}[managed]
			t.Run(of+"a slice runs", func(t *testing.T) { ask(t, slice, http.StatusUnprocessableEntity, stillRun) })
			t.Run(of+"a slice is being placed", func(t *testing.T) { ask(t, placed, http.StatusUnprocessableEntity, stillRun) })
			t.Run(of+"not to be read", func(t *testing.T) { ask(t, unreadable, http.StatusUnprocessableEntity, unread) })
			for name, change := range free {
				t.Run(of+name, func(t *testing.T) { ask(t, change, tc.code, "") })
			}
		}
	}

	t.Run("with both costs", func(t *testing.T) {
		t.Parallel()
		s := scheduleSite(t, v1alpha1.PoolModeWholeCard)
		slice(s)
		day := midnight(s, 1)
		if text, _, code := askPool(t, s, openedPool, add(formCostPerCardHour, "5", formCostPerGBHour, "2")(s)); code != http.StatusSeeOther {
			t.Fatalf("%d\n%s", code, text)
		}
		gp := siteUnit{known: true}.applied(s.kube.pool("pool-a"), s.clk.Now())
		for _, h := range []struct {
			held billing.Holding
			cost string
		}{{billing.Holding{Memory: 20 << 30}, "40"}, {billing.Holding{Memory: 80 << 30, Cards: 1}, "5"}} {
			got := billing.PoolTariff(gp).Estimate(h.held, billing.Attrs{}, day, day.Add(time.Hour))
			if got.Unpriced != 0 || got.Amounts[""].RatString() != h.cost {
				t.Errorf("%+v costs %+v, want %s", h.held, got, h.cost)
			}
		}
	})
	kinds := map[bool]string{true: ", managed", false: ", made by hand"}
	remove := func(s testServer, day int) url.Values {
		return unconfirmed(poolSave(s.kube.pool("pool-a").ResourceVersion, formPriceAction, priceRemove, formRemovePriceFrom, midnight(s, day).Format(time.RFC3339)))
	}
	unpriced := func(s testServer, day int) string {
		return "from " + dayText(midnight(s, day)) + " on their hours have no price: they are not billed until a price with a cost per GB-hour starts."
	}
	for managed, kind := range kinds {
		site := func(t *testing.T, mode v1alpha1.PoolMode, change func(testServer)) testServer {
			t.Helper()
			t.Parallel()
			s := scheduleSite(t, mode)
			if !managed {
				s.srv.cfg.ManagedPools = nil
			}
			change(s)
			return s
		}
		// A slice that gets its device after the save has no price either.
		for _, name := range []string{"nothing runs", "a slice waits"} {
			t.Run("by the card only, a pool of slices, "+name+kind, func(t *testing.T) {
				s := site(t, v1alpha1.PoolModeSliced, free[name])
				if text, _, code := askPool(t, s, openedPool, add(formCostPerCardHour, "5")(s)); code != http.StatusUnprocessableEntity || len(s.kube.writes) != 0 ||
					!strings.Contains(text, "this pool gives slices, which have no price by the card-hour: enter a cost per GB-hour, or 0 for free use.") {
					t.Errorf("%d, %d writes\n%s", code, len(s.kube.writes), text)
				}
			})
		}
		// The price by the card is in force and cannot be removed, so the one that
		// ends it can be: a typing error in it would be billed for a day.
		for _, mode := range []v1alpha1.PoolMode{v1alpha1.PoolModeWholeCard, v1alpha1.PoolModeSliced} {
			t.Run("a typing error in the price that ends one in force, "+string(mode)+kind, func(t *testing.T) {
				s := site(t, mode, slice)
				plan(s, midnight(s, 0), "", "5", true)
				day := midnight(s, 1)
				save := func(cost string) {
					t.Helper()
					form := add(formCostPerGBHour, cost)(s)
					form.Set(formVersion, s.kube.pool("pool-a").ResourceVersion)
					if text, _, code := askPool(t, s, openedPool, form); code != http.StatusSeeOther {
						t.Fatalf("%s: %d\n%s", cost, code, text)
					}
				}
				save("200")
				text, fields, code := askPool(t, s, openedPool, remove(s, 1))
				if code != http.StatusOK || !strings.Contains(text, "Slices reserved before still run in this pool, and "+unpriced(s, 1)) {
					t.Fatalf("%d\n%s", code, text)
				}
				if _, _, code := askPool(t, s, openedPool, fields); code != http.StatusSeeOther {
					t.Fatalf("not removed: %d", code)
				}
				save("2")
				gp := siteUnit{known: true}.applied(s.kube.pool("pool-a"), s.clk.Now())
				got := billing.PoolTariff(gp).Estimate(billing.Holding{Memory: 20 << 30}, billing.Attrs{}, day, day.Add(time.Hour))
				if got.Unpriced != 0 || got.Amounts[""] == nil || got.Amounts[""].RatString() != "40" {
					t.Errorf("a slice costs %+v, want 40", got)
				}
			})
		}
		// No price is left at all: the page says it of the slices too, and asks.
		for name, tc := range map[string]struct {
			runs func(testServer)
			says string
		}{
			"a slice runs":   {slice, "Slices reserved before still run in this pool, and "},
			"not to be read": {unreadable, "Whether slices still run in this pool cannot be read now, and "},
			"nothing runs":   {free["nothing runs"], ""},
		} {
			t.Run("the only price is removed, "+name+kind, func(t *testing.T) {
				s := site(t, v1alpha1.PoolModeSliced, tc.runs)
				s.kube.gpuPools[0].Spec.Pricing, s.kube.gpuPools[0].Status.AppliedPricing = nil, nil
				plan(s, midnight(s, 1), "2", "", true)
				text, _, code := askPool(t, s, openedPool, remove(s, 1))
				if says := strings.Contains(text, "their hours have no price"); code != http.StatusOK || says != (tc.says != "") || says && !strings.Contains(text, tc.says+unpriced(s, 1)) {
					t.Errorf("%d, want %q\n%s", code, tc.says, text)
				}
			})
		}
		// The way out that the refusal names.
		t.Run("the planned price by the card first, then the one that ends it"+kind, func(t *testing.T) {
			s := site(t, v1alpha1.PoolModeWholeCard, slice)
			plan(s, midnight(s, 1), "", "5", true)
			plan(s, midnight(s, 2), "2", "5", true)
			for _, day := range []int{1, 2} {
				text, fields, code := askPool(t, s, openedPool, remove(s, day))
				if code != http.StatusOK || strings.Contains(text, "their hours have no price") {
					t.Fatalf("day %d: %d\n%s", day, code, text)
				}
				if _, _, code := askPool(t, s, openedPool, fields); code != http.StatusSeeOther {
					t.Fatalf("day %d: not removed: %d", day, code)
				}
			}
		})
		t.Run("of two planned prices by the card the later one first"+kind, func(t *testing.T) {
			s := site(t, v1alpha1.PoolModeWholeCard, slice)
			plan(s, midnight(s, 1), "", "5", true)
			plan(s, midnight(s, 2), "", "6", true)
			if text, _, code := askPool(t, s, openedPool, remove(s, 2)); code != http.StatusOK {
				t.Errorf("%d, but it gives slices no price\n%s", code, text)
			}
		})
		// What the undo of a removed price promises, the form must take.
		for name, tc := range map[string]struct {
			runs func(testServer)
			undo string
		}{
			"a slice runs": {slice, "It can be planned again until its day begins, but only with a cost per GB-hour too while slices run in this pool."},
			"nothing runs": {free["nothing runs"], "It can be planned again until its day begins: add a price for the same day."},
		} {
			t.Run("the undo of a removed price by the card only, "+name+kind, func(t *testing.T) {
				s := site(t, v1alpha1.PoolModeWholeCard, tc.runs)
				plan(s, midnight(s, 1), "", "5", true)
				if text, _, code := askPool(t, s, openedPool, remove(s, 1)); code != http.StatusOK || !strings.Contains(text, tc.undo) {
					t.Errorf("%d, lacks %q\n%s", code, tc.undo, text)
				}
			})
		}
	}
	t.Run("slices that never had a price", func(t *testing.T) {
		t.Parallel()
		s := scheduleSite(t, v1alpha1.PoolModeSliced)
		s.kube.gpuPools[0].Spec.Pricing, s.kube.gpuPools[0].Status.AppliedPricing = nil, nil
		slice(s)
		if text, _, code := askPool(t, s, openedPool, openForm(formMode, "WholeCard")); code != http.StatusOK {
			t.Errorf("refused for a price that is not there: %d\n%s", code, text)
		}
	})
}
