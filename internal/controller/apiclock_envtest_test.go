package controller

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

var (
	// nodeAhead is how far the clock of the node of the controller under test
	// is ahead (nodeNow).
	nodeAhead atomic.Int64
	// noDates takes the date off the API server's answers to it, as a proxy
	// can.
	noDates atomic.Bool
)

func nodeNow() time.Time { return time.Now().Add(time.Duration(nodeAhead.Load())) }

// readDatesUnless is readDates for an hc that has it, below which answers lose
// their date while off.
func readDatesUnless(hc *http.Client, off *atomic.Bool) {
	next := hc.Transport.(datedTransport).next
	hc.Transport = datedTransport{next: roundTrip(func(req *http.Request) (*http.Response, error) {
		resp, err := next.RoundTrip(req)
		if err == nil && off.Load() {
			resp.Header.Del("Date")
		}
		return resp, err
	})}
}

// TestBillingAPIServerDatesTurns: through the real API server, a controller
// whose node is hours off dates no start too early and no end too late, with
// one status write each, and charges no hour that was not held: these holds of
// seconds are shorter than the difference, so nothing is charged and all is
// flagged. With a right clock each is right. An ordinary editor of the
// namespace who forges or strips the reservation's metadata in between,
// managedFields included, changes none of it, and cannot write the status.
func TestBillingAPIServerDatesTurns(t *testing.T) {
	store := crStore(t)
	for _, ahead := range []time.Duration{0, -3 * time.Hour, 3 * time.Hour} {
		t.Run(ahead.String(), func(t *testing.T) {
			ns := newNamespace(t, true)
			bindClusterRole(t, ns, gpuReservationsEditRole, userSubject(aliceIdentity.UserName))
			waitForAccess(t, aliceIdentity.UserName, ns, "patch", v1alpha1.GroupVersion.Group, "gpureservations")
			alice := clientAs(t, aliceIdentity)
			nodeAhead.Store(int64(ahead))
			t.Cleanup(func() { nodeAhead.Store(0) })
			right := func(what string, at, from time.Time, off time.Duration) {
				t.Helper()
				if at.Before(from.Add(off-2*time.Second)) || at.After(time.Now().Add(off+time.Second)) {
					t.Errorf("%s dated %s, want from %s to now, and %s", what, at, from.UTC(), off)
				}
			}
			started := func(what string, at, from time.Time) {
				t.Helper()
				right(what, at, from, max(ahead, 0))
			}
			ended := func(what string, at, from time.Time) {
				t.Helper()
				right(what, at, from, min(ahead, 0))
			}

			before := time.Now()
			// A waiting request expires from creation even when the duration starts
			// at Reserved. Allow more than the injected three-hour clock skew, so
			// the test reaches both held stretches and can prove their billing.
			ga := reserve(t, createAssignment(t, ns, "dated", 6*time.Hour))
			start := transition(t, ga, v1alpha1.ConditionReserved)
			started("the start", start, before)
			waitForRecord(t, store, ga, "one open interval", intervals(1, true))
			edit := func() {
				t.Helper()
				was, err := getAssignment(testCtx(t), ga)
				if err != nil {
					t.Fatal(err)
				}
				const forged = `{"manager":"opengpuaas","operation":"Update","apiVersion":"opengpuaas.io/v1alpha1","time":"2099-01-01T00:00:00Z",` +
					`"fieldsType":"FieldsV1","fieldsV1":{"f:status":{}},"subresource":"status"}`
				for _, fields := range []string{forged, `{}`} {
					patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"by":"alice"},"managedFields":[`+fields+`]}}`))
					if err := alice.Patch(testCtx(t), ga.DeepCopy(), patch); err != nil {
						t.Fatalf("an editor's change of metadata: %v", err)
					}
				}
				err = alice.Status().Patch(testCtx(t), ga.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"status":{"undated":true}}`)))
				if !apierrors.IsForbidden(err) {
					t.Errorf("an editor's status write: %v, want it forbidden", err)
				}
				is, err := getAssignment(testCtx(t), ga)
				if err != nil {
					t.Fatal(err)
				}
				if is.Status.Undated || !transition(t, is, v1alpha1.ConditionReserved).Equal(transition(t, was, v1alpha1.ConditionReserved)) {
					t.Errorf("after the editor: status %+v", is.Status)
				}
			}
			edit()
			before = time.Now()
			lost, placed := loseAndPlaceAgain(t, ga)
			ended("the end", lost, before)
			started("the next start", placed, before)
			edit()
			waitForRecord(t, store, ga, "two intervals", intervals(2, true))

			before = time.Now()
			deleteAndRelease(t, ga)
			rec := waitForRecord(t, store, ga, "an ended record", func(r billing.Record) bool { return r.Ended() })
			iv := rec.Intervals
			if len(iv) != 2 || !iv[0].Start.Equal(start) || !iv[1].Start.Equal(placed) || rec.Impossible() != (ahead != 0) {
				t.Fatalf("intervals %+v, want from %s and from %s, impossible %v", iv, start, placed, ahead != 0)
			}
			if ahead == 0 {
				if !iv[0].End.Equal(lost) {
					t.Errorf("the first ends %s, want %s", iv[0].End, lost)
				}
				ended("the release", iv[1].End, before)
				return
			}
			for m := billing.MonthOf(before.AddDate(0, 0, -1)); !m.Start().After(before.AddDate(0, 0, 1)); m = billing.MonthOf(m.End()) {
				for _, row := range billing.Rows([]billing.Record{rec}, m, time.Now()) {
					if row.Seconds != 0 || !row.Impossible {
						t.Errorf("row %+v, want nothing charged and flagged", row)
					}
				}
			}
		})
	}
}

// TestBillingUndatedTurns: when the API server's answers have no date, the
// turns are marked on the reservation and on the record, nothing is charged,
// all of it is flagged, and the GPU is released all the same.
func TestBillingUndatedTurns(t *testing.T) {
	store := crStore(t)
	noDates.Store(true)
	t.Cleanup(func() { noDates.Store(false) })
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "undated", time.Hour))
	if !ga.Status.Undated {
		t.Errorf("status %+v, want the start undated", ga.Status)
	}
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))
	loseAndPlaceAgain(t, ga)
	waitForRecord(t, store, ga, "two intervals", intervals(2, true))
	deleteAndRelease(t, ga)
	rec := waitForRecord(t, store, ga, "an ended record", func(r billing.Record) bool { return r.Ended() })
	now, rows := time.Now(), 0
	for m := billing.MonthOf(now.AddDate(0, 0, -1)); !m.Start().After(now); m = billing.MonthOf(m.End()) {
		for _, row := range billing.Rows([]billing.Record{rec}, m, now) {
			if rows++; row.Seconds != 0 || !row.Impossible {
				t.Errorf("row %+v, want nothing charged and flagged", row)
			}
		}
	}
	if rows < 2 { // more when a month begins during the test
		t.Errorf("%d rows, want 2: %+v", rows, rec.Intervals)
	}
}

// deleteAndRelease deletes ga and waits until it is gone.
func deleteAndRelease(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	nextSecond()
	if err := k8sClient.Delete(testCtx(t), ga.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	waitForAssignmentGone(t, ga)
}
