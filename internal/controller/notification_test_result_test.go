package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/tools/reference"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/notify"
)

// The beginNotificationTest hook pins the
// policy ConfigMap UID before delivery. A failed check blocks dispatch
// when the configured object cannot be identified. No Secret or Event reader.
type probePolicyReader struct {
	t     *testing.T
	key   client.ObjectKey
	cm    *corev1.ConfigMap
	reads int
	fail  bool
}

var _ client.Reader = (*probePolicyReader)(nil)

func (r *probePolicyReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok || key != r.key {
		r.t.Fatal("only the configured policy ConfigMap may be read")
	}
	r.reads++
	if r.fail {
		return errors.New("private-cache-error")
	}
	r.cm.DeepCopyInto(cm)
	return nil
}

func (r *probePolicyReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	r.t.Fatal("test result reporting must not list objects")
	return nil
}

// Mirror the controller manager source and reference construction. Never
// render failed assertions with an event body or the ConfigMap data.
type probeEventRecorder struct {
	t      *testing.T
	scheme *runtime.Scheme
	events []corev1.Event
}

var _ record.EventRecorder = (*probeEventRecorder)(nil)

func (r *probeEventRecorder) Event(obj runtime.Object, kind, reason, message string) {
	ref, err := reference.GetReference(r.scheme, obj)
	if err != nil {
		r.t.Fatal("test result lacks a usable involved object")
	}
	r.events = append(r.events, corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: ref.Namespace},
		InvolvedObject: *ref, Source: corev1.EventSource{Component: ControllerName},
		Type: kind, Reason: reason, Message: message,
	})
}

func (r *probeEventRecorder) Eventf(obj runtime.Object, kind, reason, format string, args ...any) {
	r.Event(obj, kind, reason, fmt.Sprintf(format, args...))
}
func (r *probeEventRecorder) AnnotatedEventf(obj runtime.Object, annotations map[string]string, kind, reason, format string, args ...any) {
	if len(annotations) != 0 {
		r.t.Fatal("test event must not carry annotations")
	}
	r.Eventf(obj, kind, reason, format, args...)
}

func probePolicyFixture(t *testing.T) (*probePolicyReader, *probeEventRecorder) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal("cannot register core objects")
	}
	key := client.ObjectKey{Namespace: "custom-install-ns", Name: "custom-policy-name"}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "original-policy-uid", ResourceVersion: "42"},
		Data:       map[string]string{"private-config-key": "private-config-value"},
	}
	return &probePolicyReader{t: t, key: key, cm: cm}, &probeEventRecorder{t: t, scheme: scheme}
}

func TestNotificationTestResultPolicyEvent(t *testing.T) {
	for _, tc := range []struct{ result, kind, reason, message string }{
		{notify.ResultSent, corev1.EventTypeNormal, "NotificationTestSucceeded", "Notification test delivered."},
		{notify.ResultFailed, corev1.EventTypeWarning, "NotificationTestFailed", "Notification test failed."},
		{notify.ResultRefused, corev1.EventTypeWarning, "NotificationTestFailed", "Notification test failed."},
	} {
		t.Run(tc.result, func(t *testing.T) {
			reader, rec := probePolicyFixture(t)
			reader.cm.Data["notificationEvents"] = "stop_time"
			policy := notificationPolicy{key: reader.key, uid: string(reader.cm.UID), events: []string{"stop_time"}}
			finish, allowed := beginNotificationTest(t.Context(), reader, policy, rec)
			if !allowed || finish == nil || reader.reads == 0 || len(rec.events) != 0 {
				t.Fatal("pin the ConfigMap before reporting any result")
			}
			// Unrelated policy updates do not change the object identity.
			reader.cm.ResourceVersion = "43"
			finish(t.Context(), tc.result)
			if reader.reads < 2 || len(rec.events) != 1 {
				t.Fatal("revalidate identity and emit one terminal event")
			}
			event := rec.events[0]
			ref := event.InvolvedObject
			if event.Namespace != reader.key.Namespace || ref.Namespace != reader.key.Namespace || ref.Name != reader.key.Name || ref.Kind != "ConfigMap" || ref.APIVersion != "v1" || ref.UID != "original-policy-uid" || ref.FieldPath != "" {
				t.Error("test event must identify exactly the configured policy object")
			}
			if event.Source.Component != "gpureservation-controller" || event.Type != tc.kind || event.Reason != tc.reason || event.Message != tc.message {
				t.Error("test result must use the portal source, reason/type pair and fixed public message")
			}
		})
	}
}

func TestNotificationTestResultRejectsStaleOrUnsafeInput(t *testing.T) {
	for _, name := range []string{"missing-uid", "read-failed", "recreated", "lost-uid", "unreadable", "canceled", "unknown", "unconfigured", "dropped"} {
		t.Run(name, func(t *testing.T) {
			reader, rec := probePolicyFixture(t)
			if name == "missing-uid" {
				reader.cm.UID = ""
			}
			reader.fail = name == "read-failed"
			reader.cm.Data["notificationEvents"] = "stop_time"
			policy := notificationPolicy{key: reader.key, uid: string(reader.cm.UID), events: []string{"stop_time"}}
			finish, allowed := beginNotificationTest(t.Context(), reader, policy, rec)
			if name == "missing-uid" || name == "read-failed" {
				if allowed || finish != nil || len(rec.events) != 0 {
					t.Fatal("cannot bind result without a policy UID")
				}
				return
			}
			if !allowed || finish == nil {
				t.Fatal("valid policy object not pinned")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := notify.ResultSent
			switch name {
			case "recreated":
				reader.cm.UID = "replacement-policy-uid"
			case "lost-uid":
				reader.cm.UID = ""
			case "unreadable":
				reader.fail = true
			case "canceled":
				cancel()
			case "unknown":
				result = "private-transport-error"
			case "unconfigured":
				result = notify.ResultNotConfigured
			case "dropped":
				result = notify.ResultDropped
			}
			finish(ctx, result)
			if len(rec.events) != 0 {
				t.Error("invalid or stale test result must not produce an event")
			}
		})
	}
}

func TestNotificationTestNeverUsesPoolFailure(t *testing.T) {
	reader, rec := probePolicyFixture(t)
	webhookFailed(reader, rec)(t.Context(), notify.Event{Kind: "test", Pool: "unrelated-pool"}, "private-failure-detail")
	if reader.reads != 0 || len(rec.events) != 0 {
		t.Error("test event must not enter the pool warning path")
	}
}

func TestNotificationHooksUseCurrentPublisherAndPolicy(t *testing.T) {
	reader, rec := probePolicyFixture(t)
	tp := new(TeamPublisher)
	hooks := notificationTestHooks(tp, reader, nil, reader.key, rec)
	if _, _, ready := hooks.Events(); ready {
		t.Fatal("no effective settings yet")
	}
	reader.cm.Data["notificationEvents"] = "expiry_soon"
	tp.settings.Store(&Settings{notificationPolicyUID: string(reader.cm.UID), NotificationEvents: []string{"expiry_soon"}})
	events, uid, ready := hooks.Events()
	if !ready || uid != string(reader.cm.UID) || len(events) != 1 || events[0] != "expiry_soon" {
		t.Fatal("effective events not visible")
	}
	events[0] = "changed"
	if again, _, _ := hooks.Events(); again[0] != "expiry_soon" {
		t.Fatal("events alias the publisher")
	}
	first, ok := hooks.Begin(t.Context(), uid)
	if !ok || first == nil {
		t.Fatal("missing initial test callback")
	}
	reader.cm.UID = "new-policy-uid"
	first(t.Context(), notify.ResultFailed)
	if len(rec.events) != 0 {
		t.Fatal("reported stale result on a replacement policy")
	}
	tp.settings.Store(&Settings{notificationPolicyUID: string(reader.cm.UID), NotificationEvents: []string{"expiry_soon"}})
	_, uid, _ = hooks.Events()
	second, ok := hooks.Begin(t.Context(), uid)
	if !ok || second == nil {
		t.Fatal("missing new test callback")
	}
	second(t.Context(), notify.ResultSent)
	if len(rec.events) != 1 || rec.events[0].InvolvedObject.UID != reader.cm.UID {
		t.Fatal("new probe did not pin the new policy")
	}
	tp.settings.Store(&Settings{notificationPolicyUID: string(reader.cm.UID)})
	if events, _, ready := hooks.Events(); !ready || len(events) != 0 {
		t.Fatal("empty list must differ from unread settings")
	}
}
