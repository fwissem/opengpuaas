package portal

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/poolguard"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// readyClass is the GPUPoolClass of a pool that the operator accepted, on
// every node.
func readyClass(name string) *v1alpha1.GPUPoolClass {
	return &v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1}, Status: v1alpha1.GPUPoolClassStatus{
		ObservedGeneration: 1, Accepted: &v1alpha1.PoolClassNodes{AllNodes: true},
		Conditions: []metav1.Condition{{Type: poolguard.ConditionAccepted, Status: metav1.ConditionTrue, Reason: "Accepted"}}}}
}

// TestClosedPoolWords: a pool that gives nothing is not offered, and the user
// and the administrator read why, each in few words.
func TestClosedPoolWords(t *testing.T) {
	t.Parallel()
	now := newFakeClock().Now()
	price := func(at time.Time) v1alpha1.AppliedPriceWeight {
		return v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: "1", From: metav1.NewTime(at)}, EffectiveFrom: metav1.NewTime(at)}
	}
	in := price(now.Add(-time.Hour))
	unread := in
	unread.CurrencyUnread = true
	later := time.Date(now.Year()+1, time.March, 2, 9, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name            string
		off, byHand     bool
		prices          []v1alpha1.AppliedPriceWeight
		class           func(*v1alpha1.GPUPoolClass)
		reason, message string
		user, admin     string
	}{
		{name: "open", prices: []v1alpha1.AppliedPriceWeight{in}, admin: "open, default pool"},
		{name: "made by hand, no price", byHand: true, admin: "open, default pool"},
		{name: "made by hand, off", byHand: true, off: true, reason: v1alpha1.ReasonPoolDisabled, message: "switched off by an administrator.", user: "Switched off", admin: "pool disabled"},
		{name: "off", off: true, reason: v1alpha1.ReasonPoolDisabled, message: "not switched on. Ask an administrator.", user: "Switched off", admin: "pool disabled"},
		{name: "no price", reason: v1alpha1.ReasonNoPriceInForce, message: "no price yet. Ask an administrator.", user: "No price yet", admin: "closed: no price is in force"},
		{name: "a price to come", prices: []v1alpha1.AppliedPriceWeight{price(later)}, reason: v1alpha1.ReasonNoPriceInForce,
			message: "no price yet. The first price starts on " + later.Format("2 Jan 2006, 15:04") + " UTC.", user: "No price yet", admin: "closed: no price is in force"},
		{name: "currency", prices: []v1alpha1.AppliedPriceWeight{unread}, reason: v1alpha1.ReasonCurrencyUnread,
			message: "the currency of its price is not known yet. Ask an administrator.", user: "Closed for now", admin: "closed: the currency of its price is not known yet"},
		{name: "not accepted", prices: []v1alpha1.AppliedPriceWeight{in}, class: func(c *v1alpha1.GPUPoolClass) { c.Generation = 2 },
			reason: v1alpha1.PoolReasonNotReady, message: "not ready yet. Ask an administrator.", user: "Not ready yet", admin: "closed: its cards are not accepted yet"},
		{name: "going", prices: []v1alpha1.AppliedPriceWeight{in}, class: func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = &metav1.Time{Time: now} },
			reason: v1alpha1.ReasonPoolBeingRemoved, message: "being removed. Choose another pool.", user: "Being removed", admin: "being removed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := testConfig()
			cfg.Pools = []string{"pool-a"}
			if !tt.byHand {
				cfg.ManagedPools = cfg.Pools
			}
			r := twoNodes("node-1")
			gp := gpuPool("pool-a", !tt.off, "20Gi")
			gp.Spec.Default, gp.Status.AppliedPricing = new(true), tt.prices
			class := readyClass("pool-a")
			if tt.class != nil {
				tt.class(class)
			}
			r.gpuPools, r.poolClasses = []v1alpha1.GPUPool{gp}, map[string]*v1alpha1.GPUPoolClass{"pool-a": class}
			v, err := NewInventory(r, cfg, quietLog(), newFakeClock().Now).View(context.Background(), false)
			if err != nil {
				t.Fatal(err)
			}
			st := v.standings("team-b", teams.Lookup(nil, "team-b"), nil, pools.AnyLevel)[0]
			if st.Reason != tt.reason || st.Message != tt.message || st.open() != (tt.reason == "") {
				t.Errorf("closed for %q: %q, want %q: %q", st.Reason, st.Message, tt.reason, tt.message)
			}
			if u, a := st.userAccessText(), st.accessText(); u != tt.user || a != tt.admin || reasonWord(st.Reason) != tt.user {
				t.Errorf("a user reads %q, on the form %q, an administrator %q; want %q, %q", u, reasonWord(st.Reason), a, tt.user, tt.admin)
			}
			// A team without access is told that, and nothing of a price.
			none := v.standings("team-b", teams.Lookup([]v1alpha1.GPUTeam{{Spec: v1alpha1.GPUTeamSpec{Team: "team-b", Enabled: true,
				Pools: []v1alpha1.TeamPool{{Pool: "pool-a", Access: v1alpha1.PoolAccessOff}}}}}, "team-b"), nil, pools.AnyLevel)[0]
			reason, user := v1alpha1.ReasonSwitchedOff, "Switched off for your team"
			if tt.reason != "" && tt.reason != v1alpha1.ReasonNoPriceInForce && tt.reason != v1alpha1.ReasonCurrencyUnread {
				reason, user = tt.reason, tt.user
			}
			if none.Reason != reason || none.userAccessText() != user || strings.Contains(none.Message, "price") {
				t.Errorf("without access: %q, %q, %q; want %q, %q", none.Reason, none.Message, none.userAccessText(), reason, user)
			}
			if cp, _ := v.catalog.Pool("pool-a"); cp.SwitchedOff() != tt.off {
				t.Errorf("switched off: %v, want %v", cp.SwitchedOff(), tt.off)
			}
		})
	}
}

// TestObserveClosedPool: Observe says that a pool has no price, and a closed
// pool by itself is no problem.
func TestObserveClosedPool(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.srv.cfg.ManagedPools = []string{"pool-a"}
	s.srv.inventory.managed = s.srv.cfg.ManagedPools
	s.invr.mu.Lock()
	s.invr.poolClasses = map[string]*v1alpha1.GPUPoolClass{"pool-a": readyClass("pool-a")}
	s.invr.mu.Unlock()
	containsAll(t, "no price", observe(t, s, "/admin/observe"), "is closed (no price yet): its free slices take no new reservation.")
	f := &problemFinder{in: problemsInput{Pools: []v1alpha1.GPUPool{{ObjectMeta: metav1.ObjectMeta{Name: "pool-a"}, Status: v1alpha1.GPUPoolStatus{
		Conditions: []metav1.Condition{{Type: v1alpha1.PoolConditionOpen, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonNoPriceInForce}}}}}}}
	f.pools()
	if len(f.rows) != 0 {
		t.Errorf("problems %+v", f.rows)
	}
}
