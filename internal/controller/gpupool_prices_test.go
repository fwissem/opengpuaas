package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Unit tests of the order between the publisher's write of a price and the
// billing records written from it.

// poolServer is a pool as the API server holds it: a status patch lands only
// on the version it was based on, as under the optimistic lock.
type poolServer struct {
	client.Client // only Status is used
	pool          *v1alpha1.GPUPool
	// answer is what the patches get, without landing; nil: they land.
	answer error
	// late is the last patch that did not land.
	late *v1alpha1.GPUPool
}

func (s *poolServer) get(p *v1alpha1.GPUPool) error {
	s.pool.DeepCopyInto(p)
	return nil
}

func (s *poolServer) land(sent *v1alpha1.GPUPool) error {
	if sent.ResourceVersion != s.pool.ResourceVersion {
		return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("gpupools").GroupResource(), sent.Name, errors.New("changed"))
	}
	s.pool = sent.DeepCopy()
	s.pool.ResourceVersion += "+"
	return nil
}

func (s *poolServer) Status() client.SubResourceWriter { return poolServerStatus{s: s} }

type poolServerStatus struct {
	client.SubResourceWriter
	s *poolServer
}

func (w poolServerStatus) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
	sent, ok := obj.(*v1alpha1.GPUPool)
	if !ok {
		return errors.New("not a GPUPool")
	}
	if w.s.answer != nil {
		w.s.late = sent.DeepCopy()
		return w.s.answer
	}
	return w.s.land(sent)
}

// pass is one pass of p over the pool as the server has it.
func (s *poolServer) pass(p *SizesPublisher) error {
	obj := s.pool.DeepCopy()
	return p.writePricedStatus(context.Background(), obj, listedStatus(obj, nil))
}

// TestLivePricesWaitForAnUncertainPriceWrite: price B is dated and its write
// gets no answer: it may still land, dated before now. Until it cannot any
// more no billing record is written; then the record sees what is there. It
// cannot land once the pool changed since, because it landed, or because a
// later write of the publisher took its place. A refusal is an answer, and a
// write without a price is not waited for.
func TestLivePricesWaitForAnUncertainPriceWrite(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	gr := v1alpha1.GroupVersion.WithResource("gpupools").GroupResource()
	setup := func(answer error, prices ...v1alpha1.PriceWeight) (*poolServer, *SizesPublisher, *GPUReservationReconciler) {
		s := &poolServer{pool: gpuPool("pool-x", "", 3), answer: answer}
		s.pool.ResourceVersion, s.pool.Spec.Pricing = "7", prices
		p := &SizesPublisher{now: func() time.Time { return now }, writer: s}
		return s, p, &GPUReservationReconciler{sizesPublisher: p, apiReader: &poolView{get: s.get}}
	}
	price := v1alpha1.PriceWeight{From: metav1.NewTime(now.Add(-time.Hour)), CostPerGBHour: "3"}
	for name, answer := range map[string]error{
		"no answer in time":        context.DeadlineExceeded,
		"connection lost":          errors.New("connection reset by peer"),
		"timeout of the server":    apierrors.NewTimeoutError("timeout", 1),
		"internal error":           apierrors.NewInternalError(errors.New("storage")),
		"the server not available": apierrors.NewServiceUnavailable("starting"),
	} {
		for _, lands := range []bool{true, false} {
			s, p, r := setup(answer, price)
			if err := s.pass(p); err == nil {
				t.Fatalf("%s: the publisher does not retry", name)
			}
			if _, err := r.livePrices(ctx, "pool-x", now); err == nil {
				t.Errorf("%s: prices given while the write may still land", name)
			}
			old := s.late
			s.answer = nil
			if lands {
				if err := s.land(old); err != nil {
					t.Fatal(err)
				}
			} else if err := s.pass(p); err != nil { // the publisher's retry
				t.Fatal(err)
			} else if err := s.land(old); err == nil {
				t.Fatal("the old write landed after the new one")
			}
			tariff, err := r.livePrices(ctx, "pool-x", now)
			if err != nil {
				t.Fatalf("%s, landed %v: still waiting: %v", name, lands, err)
			}
			if w, _ := tariff.At(now, billing.Attrs{}); w.PerGBHour == nil || w.PerGBHour.String() != "3" {
				t.Errorf("%s, landed %v: price %+v, want 3", name, lands, w)
			}
		}
	}
	for name, tc := range map[string]struct {
		answer error
		prices []v1alpha1.PriceWeight
	}{
		"a conflict":             {apierrors.NewConflict(gr, "pool-x", errors.New("changed")), []v1alpha1.PriceWeight{price}},
		"a refusal":              {apierrors.NewForbidden(gr, "pool-x", errors.New("policy")), []v1alpha1.PriceWeight{price}},
		"a write without prices": {context.DeadlineExceeded, nil},
	} {
		s, p, r := setup(tc.answer, tc.prices...)
		if err := s.pass(p); err == nil {
			t.Fatalf("%s: written", name)
		}
		if _, err := r.livePrices(ctx, "pool-x", now); err != nil {
			t.Errorf("%s: %v, want no wait", name, err)
		}
	}
}

// TestPriceWriteIsBounded: the write of a pool's status under the lock has a
// time limit, not under 10 s, since releases wait for the lock meanwhile.
func TestPriceWriteIsBounded(t *testing.T) {
	var left time.Duration
	w := deadlineWriter{left: &left}
	p := &SizesPublisher{now: time.Now, writer: w}
	if err := p.writePricedStatus(context.Background(), gpuPool("pool-x", "", 3), v1alpha1.GPUPoolStatus{Cards: 1}); err != nil {
		t.Fatal(err)
	}
	if left <= 0 || left > 10*time.Second || left < 9*time.Second {
		t.Errorf("time left for the write %s, want a limit of 10 s", left)
	}
}

type deadlineWriter struct {
	client.Client
	left *time.Duration
}

func (w deadlineWriter) Status() client.SubResourceWriter { return deadlineStatus{left: w.left} }

type deadlineStatus struct {
	client.SubResourceWriter
	left *time.Duration
}

func (w deadlineStatus) Patch(ctx context.Context, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
	if at, ok := ctx.Deadline(); ok {
		*w.left = time.Until(at)
	}
	return nil
}

// hookedStore runs during, then answers err, for each Put it stored.
type hookedStore struct {
	billing.Memory
	during func()
	err    error
}

func (s *hookedStore) Put(ctx context.Context, r billing.Record) (billing.Record, error) {
	out, err := s.Memory.Put(ctx, r)
	s.during()
	return out, errors.Join(err, s.err)
}

// TestScheduledPriceStaysOnceReadForARecord: a record reads the scheduled
// price B, in force; while it is being written the clock is set back before
// B's date and an administrator edits, or removes, B. The publisher's pass
// keeps B, during the write and after it, also when the write was stored but
// its answer was lost, so that the ledger never saw it. So too when the clock
// was set back before the look at the reservation, and only the stored end of
// the hold is after B's date: the close took B.
func TestScheduledPriceStaysOnceReadForARecord(t *testing.T) {
	ctx := context.Background()
	date := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	older := v1alpha1.PriceWeight{From: metav1.NewTime(date.Add(-time.Hour)), CostPerGBHour: "1"}
	scheduled := v1alpha1.PriceWeight{From: metav1.NewTime(date), CostPerGBHour: "2"}
	edited := v1alpha1.PriceWeight{From: metav1.NewTime(date), CostPerGBHour: "9"}
	start, end := date.Add(-time.Minute), date.Add(time.Minute)
	running := billing.Observation{Now: date.Add(time.Second), Holding: true, HeldSince: start}
	ended := billing.Observation{Now: date.Add(-30 * time.Second), HeldSince: end, HoldEndedAt: end, Released: true}
	pending := billing.Observation{Now: date.Add(-30 * time.Second),
		PendingCloses: []billing.Hold{{Start: start, End: end, Reason: v1alpha1.UsageCloseReleased}}}
	for _, tc := range []struct {
		name string
		spec []v1alpha1.PriceWeight
		o    billing.Observation
	}{
		{"edited, held", []v1alpha1.PriceWeight{older, edited}, running},
		{"removed, held", []v1alpha1.PriceWeight{older}, running},
		{"removed, ended after the date", []v1alpha1.PriceWeight{older}, ended},
		{"removed, a pending end after the date", []v1alpha1.PriceWeight{older}, pending},
	} {
		name, spec, o := tc.name, tc.spec, tc.o
		for _, lost := range []bool{false, true} {
			s := &poolServer{pool: gpuPool("pool-x", "", 3)}
			s.pool.ResourceVersion, s.pool.Spec.Pricing = "7", spec
			s.pool.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{
				{PriceWeight: older, EffectiveFrom: older.From}, {PriceWeight: scheduled, EffectiveFrom: scheduled.From}}
			o.AttrsKnown, o.Attrs, o.Tariff = true, billing.Attrs{Team: "red", Kind: v1alpha1.KindTimed}, billing.NewTariff(s.pool.Status.AppliedPricing)
			before := billing.Record{UID: "u", Pool: "pool-x", Memory: 1 << 30}
			if !o.Holding { // its hold is open in the record since before the date
				before, _ = billing.Next(before, billing.Observation{Now: start, Holding: true, HeldSince: start, AttrsKnown: true, Attrs: o.Attrs, Tariff: o.Tariff})
			}
			ledger := &billing.Ledger{}
			p := &SizesPublisher{now: func() time.Time { return date.Add(-time.Second) }, lastPrice: ledger.LastPrice, writer: s}
			passes := 0
			pass := func() {
				passes++
				if err := s.pass(p); err != nil {
					t.Error(err)
				}
				if w, _ := billing.NewTariff(s.pool.Status.AppliedPricing).At(date.Add(time.Minute), billing.Attrs{}); w.PerGBHour == nil || w.PerGBHour.String() != "2" {
					t.Errorf("%s, answer lost %v, pass %d: price %v, want 2 kept", name, lost, passes, w.PerGBHour)
				}
			}
			store := &hookedStore{during: pass}
			if lost {
				store.err = context.DeadlineExceeded
			}
			buf := &eventBuffer{}
			r := &GPUReservationReconciler{client: remakeClient{}, sizesPublisher: p, apiReader: &poolView{get: s.get}, recorder: buf, events: buf}
			rec, err := r.applyBilling(ctx, &billingBackend{store: store, ledger: ledger}, &v1alpha1.GPUReservation{}, before, o)
			if lost != (err != nil) || !lost && len(rec.Intervals) != 2 {
				t.Fatalf("%s, answer lost %v: record %+v, %v", name, lost, rec.Intervals, err)
			}
			pass()
		}
	}
}

// TestFuturePriceFollowsTheSpecAfterARead: a record written before the date
// of a scheduled price does not freeze it: it can still be edited or removed.
func TestFuturePriceFollowsTheSpecAfterARead(t *testing.T) {
	date := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	now := date.Add(-time.Hour)
	older := v1alpha1.PriceWeight{From: metav1.NewTime(date.Add(-2 * time.Hour)), CostPerGBHour: "1"}
	scheduled := v1alpha1.PriceWeight{From: metav1.NewTime(date), CostPerGBHour: "2"}
	edited := v1alpha1.PriceWeight{From: metav1.NewTime(date), CostPerGBHour: "9"}
	for want, spec := range map[string][]v1alpha1.PriceWeight{"9": {older, edited}, "1": {older}} {
		s := &poolServer{pool: gpuPool("pool-x", "", 3)}
		s.pool.ResourceVersion, s.pool.Spec.Pricing = "7", spec
		s.pool.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{
			{PriceWeight: older, EffectiveFrom: older.From}, {PriceWeight: scheduled, EffectiveFrom: scheduled.From}}
		p := &SizesPublisher{now: func() time.Time { return now }, writer: s}
		r := &GPUReservationReconciler{sizesPublisher: p, apiReader: &poolView{get: s.get}}
		if _, err := r.livePrices(context.Background(), "pool-x", now); err != nil {
			t.Fatal(err)
		}
		if err := s.pass(p); err != nil {
			t.Fatal(err)
		}
		if w, _ := billing.NewTariff(s.pool.Status.AppliedPricing).At(date, billing.Attrs{}); w.PerGBHour == nil || w.PerGBHour.String() != want {
			t.Errorf("price at the date %v, want %s as the spec says", w.PerGBHour, want)
		}
	}
}

// TestRepairAfterAClockAhead (decision 99, known limit (b)): a price first
// seen while the clock was ahead, and read for a record then, is dated in the
// future. A cluster administrator sets its effectiveFrom to the right time in
// the pool's status: the price is in force from then on, and later passes
// keep it.
func TestRepairAfterAClockAhead(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	clock := now.AddDate(0, 6, 0)
	s := &poolServer{pool: gpuPool("pool-x", "", 3)}
	s.pool.ResourceVersion = "7"
	s.pool.Spec.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(now.Add(-time.Hour)), CostPerGBHour: "3"}}
	p := &SizesPublisher{now: func() time.Time { return clock }, writer: s}
	r := &GPUReservationReconciler{sizesPublisher: p, apiReader: &poolView{get: s.get}}
	pass := func() {
		if err := s.pass(p); err != nil {
			t.Fatal(err)
		}
		if _, err := r.livePrices(context.Background(), "pool-x", clock); err != nil {
			t.Fatal(err)
		}
	}
	price := func() string {
		w, _ := billing.NewTariff(s.pool.Status.AppliedPricing).At(clock, billing.Attrs{})
		if w.PerGBHour == nil {
			return "none"
		}
		return w.PerGBHour.String()
	}
	pass()
	clock = now.Add(time.Minute) // the clock is corrected
	pass()
	if got := price(); got != "none" {
		t.Fatalf("price %s before the repair: the case is not the one of the limit", got)
	}
	s.pool.Status.AppliedPricing[0].EffectiveFrom = metav1.NewTime(clock)
	s.pool.ResourceVersion = "repaired"
	for range 2 {
		pass()
		if got := price(); got != "3" {
			t.Errorf("price %s after the repair, want 3", got)
		}
	}
}

// TestUncertainPriceWriteIsWaitedForUntilThePoolChanges: with no further pass
// of the publisher a write without an answer is waited for however long it
// takes (decision 99, known limit (e)): a day later it can still land, and a
// record closed before would be wrong for good. Any edit of the pool ends it.
func TestUncertainPriceWriteIsWaitedForUntilThePoolChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &poolServer{pool: gpuPool("pool-x", "", 3), answer: context.DeadlineExceeded}
		s.pool.ResourceVersion = "7"
		s.pool.Spec.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(time.Now().Add(-time.Hour)), CostPerGBHour: "3"}}
		p := &SizesPublisher{now: time.Now, writer: s}
		r := &GPUReservationReconciler{sizesPublisher: p, apiReader: &poolView{get: s.get}}
		if err := s.pass(p); err == nil {
			t.Fatal("written")
		}
		time.Sleep(24 * time.Hour)
		if _, err := r.livePrices(t.Context(), "pool-x", time.Now()); !errors.Is(err, errPricesUnread) {
			t.Errorf("a day later: %v, want the prices still waited for", err)
		}
		s.pool.Labels = map[string]string{"edited": "true"}
		s.pool.ResourceVersion = "8"
		if err := s.land(s.late); err == nil {
			t.Fatal("the old write landed on a changed pool")
		}
		if _, err := r.livePrices(t.Context(), "pool-x", time.Now()); err != nil {
			t.Errorf("after an edit of the pool: %v", err)
		}
	})
}

// namespaceReader is a client.Client that reads one namespace.
type namespaceReader struct {
	client.Client
	ns *corev1.Namespace
}

func (c namespaceReader) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	ns, ok := obj.(*corev1.Namespace)
	if _, team := obj.(*v1alpha1.GPUTeam); team { // no team has a GPUTeam
		return apierrors.NewNotFound(v1alpha1.GroupVersion.WithResource("gputeams").GroupResource(), "red")
	}
	if !ok {
		return errors.New("only the namespace is read")
	}
	c.ns.DeepCopyInto(ns)
	return nil
}

// TestReleaseDoesNotWaitForUnreadPrices: the reservation has a record that
// does not show this hold yet, and only the live prices cannot be read: the
// end is published at once (it is kept in status.pendingCloses), so no GPU is
// held for its billing.
func TestReleaseDoesNotWaitForUnreadPrices(t *testing.T) {
	ctx := context.Background()
	start := time.Now().Add(-time.Hour)
	store := &billing.Memory{}
	if _, err := store.Put(ctx, billing.Record{UID: "u", Pool: "pool-x", Memory: 20 << 30, Intervals: []billing.Interval{{
		Attrs: billing.Attrs{Team: "red", Kind: v1alpha1.KindTimed}, Start: start.Add(-2 * time.Hour), End: start.Add(-time.Hour),
		CloseReason: v1alpha1.UsageCloseAllocationLost}}}); err != nil {
		t.Fatal(err)
	}
	keys := &TeamPublisher{}
	settings := keys.Settings()
	settings.Keys = teams.Keys{Team: "team"}
	keys.settings.Store(&settings)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{"team": "red"}}}
	buf := &eventBuffer{}
	r := &GPUReservationReconciler{client: &poolView{Client: namespaceReader{ns: ns}, get: pricedPool()}, apiReader: &poolView{get: unreadPool},
		sizesPublisher: &SizesPublisher{}, teamPublisher: keys, recorder: buf, events: buf, billing: &atomic.Pointer[billingBackend]{}}
	r.billing.Store(&billingBackend{store: store, ledger: &billing.Ledger{}})
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns", UID: "u"},
		Spec: v1alpha1.GPUReservationSpec{Pool: "pool-x", Memory: sliceOf("20Gi")}}
	ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue, LastTransitionTime: metav1.NewTime(start)}}
	if _, err := r.bill(ctx, ga, ns); !errors.Is(err, errPricesUnread) {
		t.Fatalf("bill: %v, want the prices unread", err)
	}
	if wait := r.billBeforeRelease(ctx, ga); wait != 0 {
		t.Errorf("the release waits %s", wait)
	}
}
