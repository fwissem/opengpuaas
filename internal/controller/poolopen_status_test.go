package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	poolcatalog "github.com/fwissem/opengpuaas/internal/pools"
)

// noTeams is a reader that has no answer for the GPUTeams.
type noTeams struct{ client.Reader }

func (r noTeams) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*v1alpha1.GPUTeamList); ok {
		return errNoAnswer
	}
	return r.Reader.List(ctx, list, opts...)
}

// TestPoolOpenCondition: the settings of a managed pool say whether it gives
// GPUs, with every reason why not, from the prices written with it; the
// condition is no word on a pool made by hand.
func TestPoolOpenCondition(t *testing.T) {
	const pool = slotModelPool
	later := openingNow.Add(24 * time.Hour)
	granted := &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: "t"}, Spec: v1alpha1.GPUTeamSpec{Team: "t", Enabled: true,
		Pools: []v1alpha1.TeamPool{{Pool: pool, Access: v1alpha1.PoolAccessOn}}}}
	changed := func(change func(*v1alpha1.GPUPool)) *v1alpha1.GPUPool {
		gp := openSettings(pool)
		change(gp)
		return gp
	}
	going := acceptedClass(pool, 1)
	going.DeletionTimestamp, going.Finalizers = &metav1.Time{Time: openingNow}, []string{"x"}
	was := metav1.Condition{Type: v1alpha1.PoolConditionOpen, Status: metav1.ConditionFalse, Reason: v1alpha1.PoolReasonNobodyHasAccess, Message: "as it was"}
	for _, tt := range []struct {
		name    string
		gp      *v1alpha1.GPUPool
		class   *v1alpha1.GPUPoolClass // nil: accepted
		noClass bool
		team    *v1alpha1.GPUTeam
		unread  bool
		hand    bool
		reason  string // "": no condition
		says    string
	}{
		{name: "open", gp: openSettings(pool), reason: v1alpha1.PoolReasonOpen},
		{name: "a first price just seen", gp: changed(func(gp *v1alpha1.GPUPool) { gp.Status.AppliedPricing = nil }), reason: v1alpha1.PoolReasonOpen},
		{name: "everything missing", gp: &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: pool}},
			class: &v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: pool}}, reason: v1alpha1.ReasonPoolDisabled,
			says: "The pool is not switched on. No price is in force; for free use, the price is 0. No team has access. Its cards are not accepted yet."},
		{name: "a price to come", gp: changed(func(gp *v1alpha1.GPUPool) {
			gp.Spec.Pricing, gp.Status.AppliedPricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(later), CostPerGBHour: "1"}}, nil
		}), reason: v1alpha1.ReasonNoPriceInForce,
			says: "No price is in force; for free use, the price is 0. The first price starts on 29 Dec 2026, 00:00 UTC."},
		{name: "nobody has access", gp: changed(func(gp *v1alpha1.GPUPool) { gp.Spec.Default = nil }), reason: v1alpha1.PoolReasonNobodyHasAccess, says: "No team has access."},
		{name: "one team has", gp: changed(func(gp *v1alpha1.GPUPool) { gp.Spec.Default = nil }), team: granted, reason: v1alpha1.PoolReasonOpen},
		{name: "being removed", gp: openSettings(pool), class: going, reason: v1alpha1.ReasonPoolBeingRemoved, says: "The pool is being removed."},
		{name: "its class is gone", gp: openSettings(pool), noClass: true, reason: v1alpha1.ReasonPoolBeingRemoved,
			says: "The pool is being removed. Its cards are not accepted yet."},
		{name: "teams not read", gp: changed(func(gp *v1alpha1.GPUPool) { gp.Status.Conditions = []metav1.Condition{was} }), unread: true, reason: was.Reason, says: was.Message},
		{name: "teams not read, never said", gp: openSettings(pool), unread: true},
		{name: "made by hand", gp: changed(func(gp *v1alpha1.GPUPool) { gp.Status.Conditions = []metav1.Condition{was} }), hand: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var m memCluster
			m.put(&resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: pool}, Spec: resourcev1.DeviceClassSpec{Selectors: celSelectors(`device.driver == "d"`)}})
			if tt.class == nil {
				tt.class = acceptedClass(pool, 1)
			}
			if !tt.noClass {
				m.put(tt.class)
			}
			if tt.team != nil {
				m.put(tt.team)
			}
			s := &poolServer{pool: tt.gp.DeepCopy()}
			p := &SizesPublisher{reader: &m, writer: s, pools: []string{pool}, managed: []string{pool}, now: func() time.Time { return openingNow }}
			if tt.hand {
				p.managed = nil
			}
			if tt.unread {
				p.reader = noTeams{&m}
			}
			invs, _, err := p.inventories(t.Context(), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.readTeams(t.Context()); (err != nil) != tt.unread {
				t.Fatal(err)
			}
			if err := p.syncGPUPools(t.Context(), []v1alpha1.GPUPool{*tt.gp}, invs, nil); err != nil {
				t.Fatal(err)
			}
			c := meta.FindStatusCondition(s.pool.Status.Conditions, v1alpha1.PoolConditionOpen)
			switch {
			case tt.reason == "" && c != nil:
				t.Errorf("told %+v, want nothing", c)
			case tt.reason != "" && (c == nil || c.Reason != tt.reason || c.Message != tt.says || (c.Status == metav1.ConditionTrue) != (tt.reason == v1alpha1.PoolReasonOpen)):
				t.Errorf("told %+v, want %s: %s", c, tt.reason, tt.says)
			}
		})
	}
}

// TestWakeAtPrice: a price that begins or ends makes no event, so the
// publisher wakes for it, if no maintenance comes before.
func TestWakeAtPrice(t *testing.T) {
	at := func(d time.Duration) metav1.Time { return metav1.NewTime(openingNow.Add(d)) }
	start := priced(priceFrom(openingNow.Add(3*time.Minute), "1", ""))
	end := priced(priceFrom(openingNow.Add(-time.Hour), "1", ""), priceFrom(openingNow.Add(4*time.Minute), "", "1"))
	both := start.DeepCopy()
	both.Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "c", From: at(2 * time.Minute)}}
	after := start.DeepCopy()
	after.Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "c", From: at(5 * time.Minute)}}
	for _, tt := range []struct {
		name string
		gp   *v1alpha1.GPUPool
		hand bool
		want time.Duration
	}{
		{name: "begins", gp: start, want: 3*time.Minute + time.Second},
		{name: "ends", gp: end, want: 4*time.Minute + time.Second},
		{name: "a maintenance before", gp: both, want: 2*time.Minute + time.Second},
		{name: "a maintenance after", gp: after, want: 3*time.Minute + time.Second},
		{name: "goes on", gp: openSettings(slotModelPool)},
		{name: "made by hand", gp: start, hand: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got time.Duration
			p := &SizesPublisher{managed: []string{slotModelPool}, now: func() time.Time { return openingNow }, resync: 10 * time.Minute,
				armGrace: func(d time.Duration, _ func()) func() { got = d; return func() {} }}
			if tt.hand {
				p.managed = nil
			}
			p.wakeAtDates([]v1alpha1.GPUPool{*tt.gp})
			if got != tt.want {
				t.Errorf("wakes in %s, want %s", got, tt.want)
			}
		})
	}
}

// TestPoolState: what a pool is told ready by.
func TestPoolState(t *testing.T) {
	edited := acceptedClass(slotModelPool, 2, "n1")
	edited.Status.ObservedGeneration = 1
	going := acceptedClass(slotModelPool, 1, "n1")
	going.DeletionTimestamp, going.Finalizers = &metav1.Time{Time: openingNow}, []string{"x"}
	for _, tt := range []struct {
		name  string
		class *v1alpha1.GPUPoolClass
		want  poolcatalog.ClassState
		nodes []string
	}{
		{"accepted", acceptedClass(slotModelPool, 1, "n1"), poolcatalog.ClassState{Ready: true}, []string{"n1"}},
		{"an edit not judged", edited, poolcatalog.ClassState{}, []string{"n1"}},
		{"never accepted", &v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: slotModelPool}}, poolcatalog.ClassState{}, nil},
		{"being removed", going, poolcatalog.ClassState{Removed: true, Ready: true}, []string{"n1"}},
		{"gone", nil, poolcatalog.ClassState{Removed: true}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var m memCluster
			if tt.class != nil {
				m.put(tt.class)
			}
			nodes, state, err := PoolState(t.Context(), &m, slotModelPool)
			if err != nil || state != tt.want || nodes == nil || len(nodes) != len(tt.nodes) || slices.ContainsFunc(tt.nodes, func(n string) bool { return !nodes[n] }) {
				t.Errorf("nodes %v, %+v, %v; want %v, %+v", nodes, state, err, tt.nodes, tt.want)
			}
		})
	}
}
