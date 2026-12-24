package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/notify"
)

// noticeStateReader serves the policy ConfigMap and one reservation.
type noticeStateReader struct {
	client.Reader
	cm        corev1.ConfigMap
	policyErr error
	ga        *v1alpha1.GPUReservation // nil: gone
	gaErr     error
}

var noticePolicyKey = client.ObjectKey{Namespace: "install", Name: "params"}

func (r *noticeStateReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch obj := obj.(type) {
	case *corev1.ConfigMap:
		if r.policyErr != nil {
			return r.policyErr
		}
		r.cm.DeepCopyInto(obj)
		return nil
	case *v1alpha1.GPUReservation:
		if r.gaErr != nil {
			return r.gaErr
		}
		if r.ga == nil || client.ObjectKeyFromObject(r.ga) != key {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "gpureservations"}, key.Name)
		}
		r.ga.DeepCopyInto(obj)
		return nil
	}
	return errors.New("unexpected kind")
}

// TestReservationCheck: a notice is sent only while its event is on and it
// is still true of the reservation that caused it (M1). What cannot be read
// is neither (N4).
func TestReservationCheck(t *testing.T) {
	t.Parallel()
	now := time.Now().Truncate(time.Second)
	end, stop, idle := now.Add(time.Hour), now.Add(-time.Minute), now.Add(-3*time.Hour)
	reserved := func() *v1alpha1.GPUReservation {
		ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "one", UID: "uid-1"}}
		ga.Status.Phase = v1alpha1.PhaseReserved
		ga.Status.ExpiresAt = &metav1.Time{Time: end}
		ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionTrue}}
		ga.Status.Notified = []string{"served", marker("idle", idle), marker("expiry_soon", end)}
		return ga
	}
	expired := func() *v1alpha1.GPUReservation {
		ga := reserved()
		ga.Status.Phase = v1alpha1.PhaseExpired
		ga.Status.ExpiresAt = &metav1.Time{Time: now.Add(-time.Hour)}
		ga.Status.PodsStopAt = &metav1.Time{Time: stop}
		return ga
	}
	event := func(kind, key string, at time.Time) notify.Event {
		return notify.Event{Kind: kind, Namespace: "team", Name: "one", From: at.UTC(), PolicyUID: "policy", Cause: "uid-1\x00" + key}
	}
	warning := event("expiry_soon", marker("expiry_soon", end), end)
	stopped := event("stop_time", marker("stop_time", stop), stop)
	served := event("request_served", "served", now)
	inactive := event("idle_warning", marker("idle", idle), idle)
	const stands, withdrawn, unreadable = notify.NoticeStands, notify.NoticeWithdrawn, notify.NoticeUnreadable
	for _, tc := range []struct {
		name  string
		e     notify.Event
		state func(*noticeStateReader)
		want  notify.NoticeVerdict
	}{
		{"expiry ahead", warning, nil, stands},
		{"served", served, nil, stands},
		{"idle", inactive, nil, stands},
		{"stopped", stopped, func(r *noticeStateReader) { r.ga = expired() }, stands},
		{"renewed", warning, func(r *noticeStateReader) { r.ga.Status.ExpiresAt = &metav1.Time{Time: end.Add(time.Hour)} }, withdrawn},
		{"shortened", warning, func(r *noticeStateReader) { r.ga.Status.ExpiresAt = &metav1.Time{Time: end.Add(-time.Minute)} }, withdrawn},
		{"no end any more", warning, func(r *noticeStateReader) { r.ga.Status.ExpiresAt = nil }, withdrawn},
		{"date passed", event("expiry_soon", marker("expiry_soon", stop), stop), func(r *noticeStateReader) {
			r.ga.Status.ExpiresAt = &metav1.Time{Time: stop}
		}, withdrawn},
		{"expired already", warning, func(r *noticeStateReader) { r.ga.Status.Phase = v1alpha1.PhaseExpired }, withdrawn},
		{"renewed after the stop", stopped, nil, withdrawn},
		{"other stop time", stopped, func(r *noticeStateReader) {
			r.ga = expired()
			r.ga.Status.PodsStopAt = &metav1.Time{Time: stop.Add(time.Hour)}
		}, withdrawn},
		{"active again", inactive, func(r *noticeStateReader) { r.ga.Status.Conditions[0].Status = metav1.ConditionFalse }, withdrawn},
		{"idle not watched any more", inactive, func(r *noticeStateReader) { r.ga.Status.Conditions = nil }, withdrawn},
		{"idle not readable just now", inactive, func(r *noticeStateReader) { r.ga.Status.Conditions[0].Status = metav1.ConditionUnknown }, stands},
		{"idle again since later", inactive, func(r *noticeStateReader) {
			r.ga.Status.Notified = append(r.ga.Status.Notified, marker("idle", now))
		}, withdrawn},
		{"gone", served, func(r *noticeStateReader) { r.ga = nil }, withdrawn},
		{"another of the same name", served, func(r *noticeStateReader) { r.ga.UID = "uid-2" }, withdrawn},
		{"being deleted", served, func(r *noticeStateReader) { r.ga.DeletionTimestamp = &metav1.Time{Time: now} }, withdrawn},
		{"event switched off", warning, func(r *noticeStateReader) { r.cm.Data["notificationEvents"] = "stop_time" }, withdrawn},
		{"all events off", warning, func(r *noticeStateReader) { r.cm.Data["notificationEvents"] = "" }, withdrawn},
		{"policy of another installation", warning, func(r *noticeStateReader) { r.cm.UID = "other" }, unreadable},
		{"policy unreadable", warning, func(r *noticeStateReader) { r.policyErr = errors.New("down") }, unreadable},
		{"policy invalid", warning, func(r *noticeStateReader) { r.cm.Data["notificationEvents"] = "unknown,expiry_soon" }, unreadable},
		{"reservation unreadable", warning, func(r *noticeStateReader) { r.gaErr = errors.New("down") }, unreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := &noticeStateReader{ga: reserved()}
			r.cm.Namespace, r.cm.Name, r.cm.UID = noticePolicyKey.Namespace, noticePolicyKey.Name, "policy"
			r.cm.Data = map[string]string{"notificationEvents": "expiry_soon,idle_warning,request_served,stop_time"}
			if tc.state != nil {
				tc.state(r)
			}
			if got := reservationCheck(r, noticePolicyKey)(t.Context(), tc.e); got != tc.want {
				t.Errorf("verdict %d, want %d", got, tc.want)
			}
		})
	}
}

func marker(kind string, at time.Time) string { return kind + "@" + at.UTC().Format(time.RFC3339) }
