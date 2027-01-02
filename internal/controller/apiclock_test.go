package controller

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
	"github.com/fwissem/opengpuaas/internal/usage"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestDatedTransport: which answers have a date, and that only the request
// that asked gets it.
func TestDatedTransport(t *testing.T) {
	for name, tc := range map[string]struct {
		took   time.Duration
		status int
		header map[string]string
		off    time.Duration // of the API server's clock
		dated  bool
	}{
		"read":                          {status: http.StatusOK, off: 3 * time.Hour, dated: true},
		"not found":                     {status: http.StatusNotFound, dated: true},
		"no date":                       {status: http.StatusOK, header: map[string]string{"Date": ""}},
		"not a date":                    {status: http.StatusOK, header: map[string]string{"Date": "today"}},
		"kept by a cache":               {status: http.StatusOK, header: map[string]string{"Age": "0"}},
		"of a gateway":                  {status: http.StatusBadGateway},
		"late":                          {took: slowAnswer, status: http.StatusOK, off: 3 * time.Hour},
		"late, just off":                {took: slowAnswer, status: http.StatusOK, off: -11 * time.Second},
		"late, this node's clock right": {took: 45 * time.Second, status: http.StatusOK, dated: true},
		"too late to tell":              {took: clockTolerance - slowAnswer, status: http.StatusOK},
		"just in time":                  {took: slowAnswer - time.Second, status: http.StatusOK, off: 3 * time.Hour, dated: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := time.Now().Add(tc.off).UTC().Truncate(time.Second)
				hc := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
					h := http.Header{"Date": {server.Format(http.TimeFormat)}}
					for k, v := range tc.header {
						h.Set(k, v)
					}
					time.Sleep(tc.took)
					return &http.Response{StatusCode: tc.status, Header: h, Body: http.NoBody}, nil
				})}
				readDates(hc)
				date := time.Now() // of an answer before, which a retry replaces
				for _, ctx := range []context.Context{context.WithValue(t.Context(), dateKey{}, &date), t.Context()} {
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example/", http.NoBody)
					if err != nil {
						t.Fatal(err)
					}
					resp, err := hc.Transport.RoundTrip(req)
					if err != nil {
						t.Fatal(err)
					}
					_ = resp.Body.Close()
				}
				if want := map[bool]time.Time{true: server}[tc.dated]; !date.Equal(want) {
					t.Errorf("date %s, want %s", date, want)
				}
			})
		})
	}
}

// TestTurnClock: this node's clock while it is within a minute of the API
// server's, to the nanosecond; else the later of the two for a start and the
// earlier for all else; one question per reconcile; not known without a date.
func TestTurnClock(t *testing.T) {
	for _, tc := range []struct {
		ahead      time.Duration
		noDate     bool
		start, end time.Duration // from this node's clock
	}{
		{0, false, 0, 0}, {59 * time.Second, false, 0, 0}, {-59 * time.Second, false, 0, 0},
		{61 * time.Second, false, 0, -61 * time.Second}, {-3 * time.Hour, false, 3 * time.Hour, 0}, {3 * time.Hour, true, 0, 0},
	} {
		synctest.Test(t, func(t *testing.T) {
			asked := 0
			r := &GPUReservationReconciler{serverTime: func(context.Context, client.ObjectKey) (time.Time, error) {
				if asked++; tc.noDate {
					return time.Time{}, nil
				}
				return time.Now().Add(-tc.ahead), nil
			}}
			c := r.newTurnClock(t.Context(), client.ObjectKey{})
			for range 2 {
				for starts, shift := range map[bool]time.Duration{true: tc.start, false: tc.end} {
					at, known, err := c.at(starts)
					if want := time.Now().Add(shift); !at.Equal(want) || known == tc.noDate || err != nil {
						t.Errorf("ahead %s, starts %v: %s, known %v, err %v; want %s", tc.ahead, starts, at, known, err, want)
					}
				}
				time.Sleep(20 * time.Second)
			}
			if asked != 1 {
				t.Errorf("asked %d times, want once", asked)
			}
		})
	}
}

// TestTurnTakesItsClock: with this node 3 hours behind, a start has the API
// server's time; an end, and a Lifetime that is activated, this node's.
func TestTurnTakesItsClock(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	r := &GPUReservationReconciler{nodeNow: func() time.Time { return now },
		serverTime: func(context.Context, client.ObjectKey) (time.Time, error) { return now.Add(3 * time.Hour), nil }}
	r.clock = r.newTurnClock(t.Context(), client.ObjectKey{})
	ga := &v1alpha1.GPUReservation{}
	for _, tc := range []struct {
		condType string
		status   metav1.ConditionStatus
		want     time.Duration
	}{
		{v1alpha1.ConditionReserved, metav1.ConditionTrue, 3 * time.Hour},
		{v1alpha1.ConditionLifetime, metav1.ConditionTrue, 0},
		{v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, 0},
		{v1alpha1.ConditionCardHealthy, metav1.ConditionTrue, 3 * time.Hour},
		{v1alpha1.ConditionReserved, metav1.ConditionFalse, 0},
	} {
		r.turn(ga, tc.condType, tc.status, "R", "")
		if at := transition(t, ga, tc.condType); !at.Equal(now.Add(tc.want)) {
			t.Errorf("%s %s at %s, want %s from this node's clock", tc.condType, tc.status, at, tc.want)
		}
	}
}

// TestTurnAsksOnlyForAHold: a condition that stays, or one that no hold begins
// or ends with, asks nothing.
func TestTurnAsksOnlyForAHold(t *testing.T) {
	asked := 0
	r := &GPUReservationReconciler{serverTime: func(context.Context, client.ObjectKey) (time.Time, error) {
		asked++
		return time.Now(), nil
	}}
	ga := &v1alpha1.GPUReservation{}
	for i, tc := range []struct {
		condType string
		status   metav1.ConditionStatus
		asks     int
	}{
		{v1alpha1.ConditionReserved, metav1.ConditionFalse, 0},
		{v1alpha1.ConditionReserved, metav1.ConditionTrue, 1},
		{v1alpha1.ConditionReserved, metav1.ConditionTrue, 0},
		{v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, 1},
		{v1alpha1.ConditionCardHealthy, metav1.ConditionTrue, 1},
		{v1alpha1.ConditionLifetime, metav1.ConditionFalse, 0},
		{v1alpha1.ConditionLifetime, metav1.ConditionTrue, 1},
		{v1alpha1.ConditionReserved, metav1.ConditionFalse, 1},
	} {
		before := asked
		r.clock = r.newTurnClock(t.Context(), client.ObjectKey{})
		r.turn(ga, tc.condType, tc.status, "R", "")
		if n := asked - before; n != tc.asks {
			t.Errorf("turn %d, %s %s: asked %d times, want %d", i, tc.condType, tc.status, n, tc.asks)
		}
	}
}

// TestNoTurnWithoutAnAnswer: a turn whose time the API server did not answer
// for is not written, nor is anything else of that reconcile, which is
// retried; the record is not written either.
func TestNoTurnWithoutAnAnswer(t *testing.T) {
	p := newBilledPath(t, [3]time.Duration{})
	api, errNoAnswer := p.api, errors.New("injected: no answer")
	r := *p.r
	r.serverTime = func(context.Context, client.ObjectKey) (time.Time, error) { return time.Time{}, errNoAnswer }
	r.clock = r.newTurnClock(t.Context(), client.ObjectKey{})
	r.events = &eventBuffer{target: r.recorder}
	ga := api.ga.DeepCopy()
	orig, version := ga.DeepCopy(), api.ga.ResourceVersion
	r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, "reserved")
	if _, err := r.finish(t.Context(), orig, ga, ctrl.Result{}, nil); !errors.Is(err, errNoAnswer) {
		t.Errorf("finish: %v, want the error of the read", err)
	}
	if api.ga.ResourceVersion != version || !r.events.dropped {
		t.Errorf("written: version %s, events dropped %v", api.ga.ResourceVersion, r.events.dropped)
	}
	if _, err := r.bill(t.Context(), ga, api.ns); !errors.Is(err, errNoAnswer) || api.record != nil {
		t.Errorf("bill: %v, record %v; want the error and no record", err, api.record)
	}
	r.clock = nil
	r.events = &eventBuffer{target: r.recorder}
	if _, err := r.finish(t.Context(), orig, ga, ctrl.Result{}, nil); err != nil || api.ga.ResourceVersion == version {
		t.Errorf("with an answer: %v, version %s", err, api.ga.ResourceVersion)
	}
}

// TestRecordTheLedgerLacks: an end that waits for the store is kept when the
// ledger does not have the record: rebuilt while this node's clock was in
// another month, it lacks it. Dropped, the open interval ran on to a later
// end.
func TestRecordTheLedgerLacks(t *testing.T) {
	p := newBilledPath(t, [3]time.Duration{})
	p.give(atStart, 0)
	p.api.noRecords = true
	p.lose(atEnd, 2*time.Hour)
	be := p.r.backend()
	if err := be.ledger.Rebuild(t.Context(), &billing.Memory{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	p.step(after, time.Hour, nil)
	if n := len(p.api.ga.Status.PendingCloses); n != 1 {
		t.Fatalf("%d pending closes, want the end kept", n)
	}
	p.api.noRecords = false
	p.step(after, time.Hour, nil)
	p.end(after, 100*time.Hour)
	rec, _, err := be.store.Get(t.Context(), types.UID("u"))
	if err != nil || len(rec.Intervals) != 1 || rec.Intervals[0].End.Sub(rec.Intervals[0].Start) != 2*time.Hour {
		t.Errorf("err %v, intervals %+v, want 2 hours", err, rec.Intervals)
	}
}

// TestDurationByThisNodesClock: a duration that begins with the hold, and the
// idle time of a first poll, are counted by this node's clock, which the
// expiry and the idle release go by, whatever clock dates the hold.
func TestDurationByThisNodesClock(t *testing.T) {
	for _, ahead := range []time.Duration{0, 3 * time.Hour, -3 * time.Hour} {
		synctest.Test(t, func(t *testing.T) {
			p := newBilledPath(t, [3]time.Duration{})
			s := *p.r.teamPublisher.settings.Load()
			s.DurationFromReserved = true
			p.r.teamPublisher.settings.Store(&s)
			p.r.serverTime = func(context.Context, client.ObjectKey) (time.Time, error) { return time.Now().Add(-ahead), nil }
			p.r.clock = p.r.newTurnClock(t.Context(), client.ObjectKey{})
			ga := p.api.ga.DeepCopy()
			ga.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
			ga.Status.Phase = v1alpha1.PhaseReserved
			orig := ga.DeepCopy()
			p.r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, "reserved")
			p.r.startDuration(orig, ga, 24*time.Hour, nil, nil)
			now := time.Now()
			if at := transition(t, ga, v1alpha1.ConditionReserved); !at.Equal(now.Add(max(-ahead, 0))) {
				t.Errorf("ahead %s: reserved at %s, want the later of the two times", ahead, at)
			}
			if st := ga.Status; st.ReservedAt == nil || !st.ReservedAt.Time.Equal(now) || !st.ExpiresAt.Time.Equal(now.Add(2*time.Hour)) {
				t.Errorf("ahead %s: reserved at %v, expires %v, want in 2 hours of this node's clock, %s", ahead, st.ReservedAt, st.ExpiresAt, now)
			}
		})
	}
}

// TestUndatedIsOfOneHold: a hold with right dates after one without is charged
// again; one that ends with the deletion, at a time nobody knows, is not.
func TestUndatedIsOfOneHold(t *testing.T) {
	p := newBilledPath(t, [3]time.Duration{})
	p.api.dates = undatedStart
	p.give(atStart, 0)
	p.lose(atEnd, 2*time.Hour)
	p.give(after, time.Hour)
	p.api.dates = undatedAfter
	p.end(after, 3*time.Hour)
	rec, _, err := p.r.backend().store.Get(t.Context(), "u")
	if err != nil || len(rec.Intervals) != 2 || !rec.Intervals[0].Undated || !rec.Intervals[1].Undated {
		t.Errorf("err %v, intervals %+v, want both undated", err, rec.Intervals)
	}

	p = newBilledPath(t, [3]time.Duration{})
	p.api.dates = undatedStart
	p.give(atStart, 0)
	p.lose(atEnd, 2*time.Hour)
	p.give(after, time.Hour)
	p.end(after, 3*time.Hour)
	rec, _, err = p.r.backend().store.Get(t.Context(), "u")
	if err != nil || len(rec.Intervals) != 2 || !rec.Intervals[0].Undated || rec.Intervals[1].Undated {
		t.Errorf("err %v, intervals %+v, want the first undated only", err, rec.Intervals)
	}
}

// TestIdleByThisNodesClock: the first poll after a start can look back hours,
// for another reservation. A hold of 10 minutes is idle for 10 minutes then,
// though this node's clock is 3 hours ahead of the time the hold has. Behind
// it, the hold is idle from now: later than it was, never sooner.
func TestIdleByThisNodesClock(t *testing.T) {
	for ahead, want := range map[time.Duration]time.Duration{3 * time.Hour: 10 * time.Minute, -3 * time.Hour: 0} {
		t.Run(ahead.String(), func(t *testing.T) { idleByThisNodesClock(t, ahead, want, false, nil) })
	}
	// Nothing says how far the start is off: now has no date, or the start had
	// none. Then the hold is idle from now too.
	t.Run("no date now", func(t *testing.T) {
		idleByThisNodesClock(t, 3*time.Hour, 0, false, func() (time.Time, error) { return time.Time{}, nil })
	})
	t.Run("no answer now", func(t *testing.T) {
		idleByThisNodesClock(t, 3*time.Hour, 0, false, func() (time.Time, error) { return time.Time{}, errors.New("injected") })
	})
	t.Run("no date at the start", func(t *testing.T) {
		idleByThisNodesClock(t, 3*time.Hour, 0, true, func() (time.Time, error) { return time.Now(), nil })
	})
}

// idleByThisNodesClock: the start of the holds is ahead too early by this
// node's clock; server answers for the time, nil: ahead behind it.
func idleByThisNodesClock(t *testing.T, ahead, want time.Duration, undated bool, server func() (time.Time, error)) {
	t.Helper()
	now := time.Now()
	device := func(name string) resourcev1.Device {
		return resourcev1.Device{Name: name, Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{testCardAttribute: {StringValue: ptrTo("GPU-" + name)}}}
	}
	reader := &pollReader{slices: []resourcev1.ResourceSlice{{Spec: resourcev1.ResourceSliceSpec{Driver: "d",
		Pool: resourcev1.ResourcePool{Name: "n", Generation: 1}, Devices: []resourcev1.Device{device("old"), device("new")}}}}}
	readings := map[usage.Device]usage.Reading{}
	for name, start := range map[string]time.Time{"old": now.Add(-20 * time.Hour), "new": now.Add(-10 * time.Minute)} {
		ga := v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "idle", Name: name, UID: types.UID(name)},
			Status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved, Conditions: []metav1.Condition{{Type: v1alpha1.ConditionReserved,
				Status: metav1.ConditionTrue, LastTransitionTime: metav1.NewTime(start.Add(-ahead))}}}}
		ga.Status.Undated = undated && name == "new"
		if name == "old" {
			ga.Status.Usage = &v1alpha1.GPUReservationUsage{SampledAt: &metav1.Time{Time: now.Add(-5 * time.Hour)}}
		}
		reader.gas = append(reader.gas, ga)
		reader.claims = append(reader.claims, resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "idle", Name: ClaimName(name)},
			Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
				Results: []resourcev1.DeviceRequestAllocationResult{{Request: RequestName, Driver: "d", Pool: "n", Device: name}}}}}})
		readings[usage.Device{UUID: "GPU-" + name}] = usage.Reading{}
	}
	src := &fakeSource{}
	src.set(readings, nil)
	p := newUsagePoller(reader, src, usage.Attributes{UUID: []string{testCardAttribute}}, time.Minute,
		func() usage.Settings { return usage.Settings{Threshold: time.Hour} }, make(chan event.GenericEvent, 16))
	p.now = func() time.Time { return now }
	r := &GPUReservationReconciler{serverTime: func(context.Context, client.ObjectKey) (time.Time, error) {
		if server != nil {
			return server()
		}
		return now.Add(-ahead), nil
	}, nodeNow: func() time.Time { return now }}
	p.clock = r.newTurnClock
	if err := p.poll(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	if f, _ := p.get("old"); f.ObservedSeconds < 4*3600 {
		t.Errorf("the other one, measured before: %+v, want its 5 hours", f)
	}
	f, _ := p.get("new")
	if idle := now.Sub(f.IdleSince); f.SampledAt.IsZero() || (idle-want).Abs() > time.Minute {
		t.Errorf("idle for %s, want %s: %+v", idle, want, f)
	}
}

// TestNoSplitWithoutATime: a new price splits a hold that goes on only at a
// known time. Without one it waits, and is looked at again soon: split at this
// node's wrong time, days ahead, the first part ran past the real end, which a
// record written after that time no longer shows.
func TestNoSplitWithoutATime(t *testing.T) {
	const day = 24 * time.Hour
	p := newBilledPath(t, [3]time.Duration{0, 4 * day, 0})
	p.give(atStart, 0)
	p.api.dates = undatedEnd
	p.price(atEnd, time.Hour)
	if n := len(p.api.record.Spec.Intervals); n != 1 {
		t.Errorf("%d intervals after a price at an unknown time, want 1", n)
	}
	p.run(atEnd, func() {
		wait, err := p.r.bill(context.Background(), p.api.ga.DeepCopy(), p.api.ns)
		if err != nil || wait != undatedRetry {
			t.Errorf("bill: %s, %v; want another look after %s", wait, err, undatedRetry)
		}
	})
	p.api.noRecords = true
	p.lose(atEnd, time.Hour)
	p.api.noRecords = false
	p.step(after, 9*day, nil)
	p.end(after, time.Minute)
	if charged, held, flagged := checkBilledPath(t, p); charged > held || !flagged {
		t.Errorf("%.2f h charged, %.2f held, flagged %v", charged, held, flagged)
	}
}

// TestFaultBeforeASplitIsFlagged: a fault that turns now, dated before the
// last split of its hold, is dated by a wrong clock: hours are missing, and
// the bill says so. Only a pause switched on later begins at the split.
func TestFaultBeforeASplitIsFlagged(t *testing.T) {
	p := newBilledPath(t, [3]time.Duration{0, 0, -150 * time.Minute})
	p.give(atStart, 0)
	p.api.ns.Labels = map[string]string{teams.DefaultTeamKey: "blue", teams.DefaultLevelKey: "low"}
	p.step(atEnd, 2*time.Hour, nil)
	p.health(after, time.Hour, "memoryErrors", cardWhole, true)
	p.release(after, time.Hour)
	p.end(after, time.Minute)
	if charged, held, flagged := checkBilledPath(t, p); charged > held || !flagged {
		t.Errorf("%.2f h charged, %.2f held, flagged %v; want it flagged", charged, held, flagged)
	}
}
