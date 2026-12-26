package controller

import (
	"context"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/notify"
)

// notificationPolicy ties a normalized, immutable event selection to one
// installation. Unrelated policy edits do not change this identity.
type notificationPolicy struct {
	key    client.ObjectKey
	uid    string
	events []string
}

func (p notificationPolicy) live(ctx context.Context, reader client.Reader) (*corev1.ConfigMap, []string) {
	if ctx.Err() != nil || reader == nil || p.uid == "" || p.key.Name == "" || p.key.Namespace == "" {
		return nil, nil
	}
	var cm corev1.ConfigMap
	if err := reader.Get(ctx, p.key, &cm); err != nil || ctx.Err() != nil || cm.DeletionTimestamp != nil ||
		string(cm.UID) != p.uid || client.ObjectKeyFromObject(&cm) != p.key {
		return nil, nil
	}
	events, err := parseNotificationEvents(cm.Data["notificationEvents"])
	if err != nil {
		return nil, nil
	}
	return &cm, events
}

func (p notificationPolicy) current(ctx context.Context, reader client.Reader) (*corev1.ConfigMap, bool) {
	cm, events := p.live(ctx, reader)
	return cm, cm != nil && slices.Equal(events, p.events)
}

// reservationCheck reads, before every try of a reservation notice, the
// policy and then the reservation, both from the API server: a notice can
// wait for hours behind a receiver that is down. Unlike test notices these
// need only their own event to remain enabled. Nothing is sent on a state
// that cannot be read, nor for another installation's policy.
func reservationCheck(reader client.Reader, key client.ObjectKey) func(context.Context, notify.Event) notify.NoticeVerdict {
	return func(ctx context.Context, e notify.Event) notify.NoticeVerdict {
		policy := notificationPolicy{key: key, uid: e.PolicyUID}
		cm, events := policy.live(ctx, reader)
		if cm == nil {
			return notify.NoticeUnreadable
		}
		if !slices.Contains(events, e.Kind) {
			return notify.NoticeWithdrawn
		}
		var ga v1alpha1.GPUReservation
		switch err := reader.Get(ctx, client.ObjectKey{Namespace: e.Namespace, Name: e.Name}, &ga); {
		case apierrors.IsNotFound(err):
			return notify.NoticeWithdrawn
		case err != nil:
			return notify.NoticeUnreadable
		case !reservationNoticeStands(&ga, e, time.Now()):
			return notify.NoticeWithdrawn
		}
		return notify.NoticeStands
	}
}

func notificationTestHooks(tp *TeamPublisher, reader client.Reader, writer client.Writer, key client.ObjectKey, recorder record.EventRecorder) notify.TestHooks {
	// The single notifier worker calls Events for each snapshot read. Claim
	// and Begin consume the last observed selection. Capture a value copy
	// for the result callback, which may run after subsequent reads.
	var observed notificationPolicy
	return notify.TestHooks{
		Events: func() ([]string, string, bool) {
			s, ready := tp.inForce()
			observed = notificationPolicy{key: key, uid: s.notificationPolicyUID, events: s.NotificationEvents}
			return slices.Clone(observed.events), observed.uid, ready && observed.uid != ""
		},
		Claim: func(ctx context.Context, uid, tag string) (bool, error) {
			if uid != observed.uid {
				return false, errNotificationMarker
			}
			return claimNotificationMarker(ctx, reader, writer, observed, tag)
		},
		Begin: func(ctx context.Context, uid string) (func(context.Context, string), bool) {
			if uid != observed.uid {
				return nil, false
			}
			return beginNotificationTest(ctx, reader, observed, recorder)
		},
	}
}

// A missing recorder prevents reporting only. A stale policy prevents sending.
func beginNotificationTest(ctx context.Context, reader client.Reader, policy notificationPolicy, recorder record.EventRecorder) (func(context.Context, string), bool) {
	if _, ok := policy.current(ctx, reader); !ok || len(policy.events) == 0 {
		return nil, false
	}
	if recorder == nil {
		return nil, true
	}
	return func(ctx context.Context, result string) {
		var kind, reason, message string
		switch result {
		case notify.ResultSent:
			kind, reason, message = corev1.EventTypeNormal, "NotificationTestSucceeded", "Notification test delivered."
		case notify.ResultFailed, notify.ResultRefused:
			kind, reason, message = corev1.EventTypeWarning, "NotificationTestFailed", "Notification test failed."
		default:
			return
		}
		if current, ok := policy.current(ctx, reader); ok {
			recorder.Event(current, kind, reason, message)
		}
	}, true
}
