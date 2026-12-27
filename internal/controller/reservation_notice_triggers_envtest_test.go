package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// These tests hold the three places that make a notice happen at the right
// moment (M4). Markers are stored without a webhook too, so none is needed.

func setNoticeEvents(t *testing.T, events string, hours string) {
	t.Helper()
	setReadSetting(t, "notificationEvents", events, func(s Settings) bool {
		want, err := parseNotificationEvents(events)
		return err == nil && slices.Equal(s.NotificationEvents, want)
	}, true, events == "")
	want, err := parseExpiryNoticeHours(hours)
	if err != nil {
		t.Fatal(err)
	}
	setReadSetting(t, "expiryNoticeHours", hours, func(s Settings) bool { return s.ExpiryNoticeHours == want }, true, want == defaultExpiryNoticeHours)
}

func hasMarker(g *v1alpha1.GPUReservation, kind string, at *metav1.Time) bool {
	return at != nil && slices.Contains(g.Status.Notified, marker(kind, at.Time))
}

// TestReservationNoticeAtPodStop: stopping the pods of an expired
// reservation records the stop_time notice with the published stop date.
func TestReservationNoticeAtPodStop(t *testing.T) {
	testReconciler.setExpiryGrace(time.Hour)
	testReconciler.setStopDelays(DefaultReleaseStopDelay, 3*time.Second)
	t.Cleanup(func() {
		testReconciler.setExpiryGrace(DefaultExpiryGrace)
		testReconciler.setStopDelays(DefaultReleaseStopDelay, DefaultExpiryStopDelay)
	})
	setNoticeEvents(t, "stop_time", "24")
	ctx := testCtx(t)
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "notice-stop", time.Hour)
	t.Cleanup(func() { releaseAssignment(t, ga) })
	reserve(t, ga)
	user := createPod(t, consumerPod(ns, "user", ClaimName(ga.Name)))
	t.Cleanup(func() {
		// The kubelet's part: the pod ends and its entry goes, so the release can finish.
		_ = client.IgnoreNotFound(clientAs(t, nodeIdentity).Delete(context.Background(), user, client.GracePeriodSeconds(0)))
		removeEntry(t, ga, user.UID)
	})
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID))
	})
	waitForAssignment(t, ga, "the pod listed", func(g *v1alpha1.GPUReservation) bool { return slices.Contains(g.Status.Consumers, user.Name) })
	if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: time.Second} }); err != nil {
		t.Fatal(err)
	}
	expired := waitForAssignment(t, ga, "Expired with a stop date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.PodsStopAt != nil
	})
	if hasMarker(expired, "stop_time", expired.Status.PodsStopAt) && time.Now().Before(expired.Status.PodsStopAt.Time) {
		t.Error("the notice is recorded before the stop")
	}
	waitForAssignment(t, ga, "the stop notice recorded", func(g *v1alpha1.GPUReservation) bool {
		return hasMarker(g, "stop_time", g.Status.PodsStopAt)
	})
}

// TestReservationNoticeWakesAtTheWindow: nothing happens to the reservation
// between its start and the start of the warning time, so the controller
// has to wake itself for it.
func TestReservationNoticeWakesAtTheWindow(t *testing.T) {
	setNoticeEvents(t, "expiry_soon", "1")
	const ahead = 8 * time.Second
	ga := createAssignment(t, newNamespace(t, true), "notice-window", time.Hour+ahead)
	t.Cleanup(func() { releaseAssignment(t, ga) })
	reserved := reserve(t, ga)
	if reserved.Status.ExpiresAt == nil {
		t.Fatal("no end published")
	}
	opens := reserved.Status.ExpiresAt.Add(-time.Hour)
	if len(reserved.Status.Notified) != 0 && time.Now().Before(opens) {
		t.Fatalf("notices %v before the warning time", reserved.Status.Notified)
	}
	eventually(t, time.Until(opens)+waitTimeout, "the warning recorded once its time starts", func(ctx context.Context) (bool, string) {
		g, err := getAssignment(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return hasMarker(g, "expiry_soon", g.Status.ExpiresAt), "no marker"
	})
}

// TestReservationNoticeSettingsRevisit: switching the event on, or a longer
// warning time, reaches the reservations already inside the warning time.
func TestReservationNoticeSettingsRevisit(t *testing.T) {
	for _, tc := range []struct{ name, events, hours, key, value string }{
		{"event switched on", "", "24", "notificationEvents", "expiry_soon"},
		{"longer warning time", "expiry_soon", "1", "expiryNoticeHours", "24"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setNoticeEvents(t, tc.events, tc.hours)
			ga := createAssignment(t, newNamespace(t, true), "notice-revisit", 3*time.Hour)
			t.Cleanup(func() { releaseAssignment(t, ga) })
			reserve(t, ga)
			consistently(t, 2*time.Second, "no notice before the change", func(ctx context.Context) string {
				g, err := getAssignment(ctx, ga)
				if err != nil {
					return err.Error()
				}
				if len(g.Status.Notified) != 0 {
					return "a notice is recorded"
				}
				return ""
			})
			if err := patchParams(testCtx(t), adminClient, map[string]any{tc.key: tc.value}); err != nil {
				t.Fatal(err)
			}
			waitForAssignment(t, ga, "the warning recorded after the change", func(g *v1alpha1.GPUReservation) bool {
				return hasMarker(g, "expiry_soon", g.Status.ExpiresAt)
			})
		})
	}
}
