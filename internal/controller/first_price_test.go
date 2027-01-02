package controller

import (
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestFirstPriceAgainstTheController: the portal dates the first price of a
// managed pool with the second of its save, by its own clock. Whichever of the
// three clocks is an hour off, no hour before the save is ever charged, and the
// price is charged once all of them passed its date. The status remembers a
// price that is gone from the settings, unless it never charged anything: by
// that the portal tells whether a price is the first.
func TestFirstPriceAgainstTheController(t *testing.T) {
	save := time.Date(2026, time.December, 30, 10, 20, 30, 0, time.UTC)
	at := func(h int) time.Time { return save.Add(time.Duration(h) * time.Hour) }
	for _, portal := range []time.Duration{0, time.Hour, -time.Hour} {
		for _, server := range []time.Duration{0, time.Hour, -time.Hour} {
			first := []v1alpha1.PriceWeight{{From: metav1.NewTime(save.Add(portal)), CostPerGBHour: "2"}}
			start := func(t *testing.T) *clockedPool {
				c := newClockedPool(t)
				c.server = server
				c.pass(at(-2))
				c.edit(first)
				c.pass(save)
				return c
			}
			remembered := func(c *clockedPool) bool {
				return len(c.s.pool.Status.AppliedPricing) > 0 || c.s.pool.Status.PricingByServerClock != nil
			}
			t.Run(fmt.Sprintf("portal %s, API server %s", portal, server), func(t *testing.T) {
				c := start(t)
				c.pass(at(3))
				check := func(when string) {
					t.Helper()
					if got := c.bill(aSlice, at(-2), save); got != 0 {
						t.Errorf("%s: %v is charged for the time before the save", when, got)
					}
					if got := c.bill(aSlice, at(3), at(4)); got != 2 {
						t.Errorf("%s: %v for an hour at the price, want 2", when, got)
					}
				}
				check("applied")
				c.edit(nil)
				c.pass(at(4))
				check("gone from the settings")
				if !remembered(c) {
					t.Error("the status forgot a price that was in force")
				}
			})
			t.Run(fmt.Sprintf("portal %s, API server %s, taken out at once", portal, server), func(t *testing.T) {
				c := start(t)
				c.edit(nil)
				c.pass(save.Add(time.Minute))
				if got := c.bill(aSlice, at(-2), at(5)); got != 0 && !remembered(c) {
					t.Errorf("%v is charged at a price the status does not know", got)
				}
				if got := c.bill(aSlice, at(-2), save); got != 0 {
					t.Errorf("%v is charged for the time before the save", got)
				}
			})
		}
	}
}
