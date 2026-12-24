package controller

import (
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// setCardBTaint makes the full devices of pool b carry memory errors, or
// none, by their names; the pool is healthy again when the test ends.
func setCardBTaint(t *testing.T, sick ...string) {
	t.Helper()
	bad := map[string]bool{}
	for _, name := range sick {
		bad[name] = true
	}
	var s resourcev1.ResourceSlice
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if err := k8sClient.Get(testCtx(t), client.ObjectKey{Name: testDriverB + "-" + testSlicePool}, &s); err != nil {
			return err
		}
		for i := range s.Spec.Devices {
			d := &s.Spec.Devices[i]
			d.Taints = nil
			if bad[d.Name] {
				d.Taints = []resourcev1.DeviceTaint{{Key: testDriverB + "/unhealthy", Value: "memoryErrors", Effect: resourcev1.DeviceTaintEffectNoSchedule}}
			}
		}
		return k8sClient.Update(testCtx(t), &s)
	})
	if err != nil {
		t.Fatalf("set the taints of pool b: %v", err)
	}
	if len(sick) > 0 && !slicesCarryTaints(&s) {
		t.Skip("DRA device taints are not served by this API server")
	}
}

// TestBillingOneOfTwoCardsPaused: with the API server and the controller, one
// of two cards that fails pauses alone: the record has an interval of two
// cards, one of one card, and one of two cards again, without a gap, and the
// fields of the pause survive the API server.
func TestBillingOneOfTwoCardsPaused(t *testing.T) {
	setReadSetting(t, billing.ParamPauseWhileCardUnhealthy, "true", func(s Settings) bool { return s.PauseWhileCardUnhealthy }, true)
	store := crStore(t)
	wholeCardPoolB(t)
	ga := createAssignment(t, newNamespace(t, true), "one-of-two", time.Hour, cardsOnPoolB(2))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	t.Cleanup(func() { setCardBTaint(t) })
	reserved := reserveCards(t, ga, "gpu-0-full", "gpu-1-full")
	start := transition(t, reserved, v1alpha1.ConditionReserved)
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))

	nextSecond()
	setCardBTaint(t, "gpu-1-full")
	sick := waitForAssignment(t, ga, "one card paused", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionCardHealthy, metav1.ConditionFalse, v1alpha1.ReasonCardMemoryErrors) && g.Status.BillingPausedAt != nil
	})
	states := []v1alpha1.CardState{{Device: "gpu-0-full", Card: testCardB}, {Device: "gpu-1-full", Card: testCardB1, Unhealthy: true, BillingPaused: true}}
	if got := sick.Status.CardStates; len(got) != 2 || got[0] != states[0] || got[1] != states[1] {
		t.Errorf("card states %+v, want %+v", got, states)
	}
	if sick.Status.BilledSince == nil || !sick.Status.BilledSince.Equal(sick.Status.BillingPausedAt) {
		t.Errorf("billedSince %v, want at the pause, %v", sick.Status.BilledSince, sick.Status.BillingPausedAt)
	}
	waitForRecord(t, store, ga, "a second interval", intervals(2, true))

	nextSecond()
	setCardBTaint(t)
	waitForAssignment(t, ga, "CardHealthy True (Recovered)", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionCardHealthy, metav1.ConditionTrue, v1alpha1.ReasonCardRecovered)
	})
	waitForRecord(t, store, ga, "a third interval", intervals(3, true))
	nextSecond()
	releaseAssignment(t, ga)
	rec := waitForRecord(t, store, ga, "closed at the release", intervals(3, false))
	at := start
	for i, want := range []struct {
		paused int32
		reason v1alpha1.UsageCloseReason
	}{{0, v1alpha1.UsageCloseCardUnhealthy}, {1, v1alpha1.UsageCloseCardRecovered}, {0, v1alpha1.UsageCloseReleased}} {
		iv := rec.Intervals[i]
		if !iv.Start.Equal(at) || iv.PausedCards != want.paused || iv.CloseReason != want.reason {
			t.Errorf("interval %d %+v, want from %s, %d paused, %s", i, iv, at, want.paused, want.reason)
		}
		at = iv.End
	}
}

// TestPausedCardsBounds: the API server refuses a number of paused cards that
// would bill nothing or less, and more card states than cards.
func TestPausedCardsBounds(t *testing.T) {
	for _, n := range []int32{-1, v1alpha1.MaxWholeCards} {
		rec := newUsageRecord("paused-cards-bounds")
		rec.Spec.Intervals[1].PausedCards = n
		if err := adminClient.Create(testCtx(t), rec); !apierrors.IsInvalid(err) {
			t.Errorf("a record with %d paused cards: %v, want invalid", n, err)
			_ = adminClient.Delete(testCtx(t), rec)
		}
	}
	ga := createAssignment(t, newNamespace(t, false), "states-bounds", time.Hour)
	for name, change := range map[string]func(*v1alpha1.GPUReservationStatus){
		"nine card states": func(s *v1alpha1.GPUReservationStatus) {
			s.CardStates = make([]v1alpha1.CardState, v1alpha1.MaxWholeCards+1)
		},
		"eight paused cards": func(s *v1alpha1.GPUReservationStatus) {
			now := metav1.Now()
			s.PendingCloses = []v1alpha1.PendingClose{{Start: now, End: now, Reason: "CardUnhealthy", PausedCards: v1alpha1.MaxWholeCards}}
		},
	} {
		err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			var cur v1alpha1.GPUReservation
			if err := k8sClient.Get(testCtx(t), client.ObjectKeyFromObject(ga), &cur); err != nil {
				return err
			}
			change(&cur.Status)
			return k8sClient.Status().Update(testCtx(t), &cur)
		})
		if !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v, want invalid", name, err)
		}
	}
}
