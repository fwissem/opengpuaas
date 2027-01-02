package portal

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const noticePreview = "/admin/settings/notifications/confirm"
const noticeApply = "/admin/settings/notifications"
const noticeCanary = "notice-canary.invalid"

func noticeSettingsServer(t *testing.T, configured bool) (testServer, *fakeInstall) {
	t.Helper()
	s, f, _ := newMIGServer(t)
	s.kube.params.UID = "policy-uid"
	s.kube.params.Namespace = "test-install"
	s.srv.cfg.PolicyParams.Namespace = s.kube.params.Namespace
	obj := installObject(v1alpha1.MIGModeStatic, 3, 0)
	if configured {
		spec := obj.Object["spec"].(map[string]any)
		spec["maintenanceWebhook"] = map[string]any{"secret": "private-notice-ref"}
		spec["notifications"] = map[string]any{"events": []any{"expiry_soon", "stop_time"}, "expiryNoticeHours": int64(36)}
	}
	f.set(obj, nil)
	return s, f
}

func noticePrivate(t *testing.T, body string) {
	t.Helper()
	for _, bad := range []string{noticeCanary, "private-notice-ref", "hmac_key"} {
		if strings.Contains(body, bad) {
			t.Fatal("notification response exposed a private field")
		}
	}
}

func TestSettingsNotificationChecklist(t *testing.T) {
	for _, tc := range []struct {
		name, state, hours, result, reason string
		configured                         bool
	}{
		{"defaults", "Webhook not set", "24 hours", "No test result", "", false},
		{"configured pending", "Webhook set", "36 hours", "No test result", "", true},
		{"latest success", "Webhook set", "36 hours", "Test delivered", "NotificationTestSucceeded", true},
		{"latest failure", "Webhook set", "36 hours", "Test failed", "NotificationTestFailed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := noticeSettingsServer(t, tc.configured)
			if tc.reason != "" {
				event := func(reason string, age time.Duration) corev1.Event { return noticeEvent(s, reason, age) }
				old := "NotificationTestFailed"
				if tc.reason == old {
					old = "NotificationTestSucceeded"
				}
				s.kube.events = []corev1.Event{event(old, time.Hour), event(tc.reason, time.Minute)}
				if tc.reason == "NotificationTestFailed" {
					slices.Reverse(s.kube.events)
				}
			}
			rec := s.do("GET", routeAdminSettings, "root")
			if rec.Code != http.StatusOK {
				t.Fatalf("settings status %d", rec.Code)
			}
			body := rec.Body.String()
			noticePrivate(t, body)
			card := section(t, body, "notifications")
			for _, text := range []string{"Notifications", tc.state, tc.hours, tc.result} {
				if !strings.Contains(card, text) {
					t.Errorf("missing %q", text)
				}
			}
			for _, other := range []string{"Test delivered", "Test failed", "No test result"} {
				if other != tc.result && strings.Contains(card, other) {
					t.Error("wrong or ambiguous test result")
				}
			}
			if strings.Contains(strings.ToLower(card), "send test") || strings.Contains(card, "https://") || strings.Contains(card, "http://") {
				t.Error("unexpected outbound control or URL")
			}
			forms := formTag.FindAllStringSubmatch(card, -1)
			if len(forms) != 1 {
				t.Fatal("expected exactly one checklist form")
			}
			attrs, _ := tagAttrs(forms[0][1])
			if attrs["action"] != noticePreview || !strings.EqualFold(attrs["method"], "post") {
				t.Fatal("checklist must post to confirmation")
			}
			want := map[string]bool{"expiry_soon": tc.configured, "stop_time": tc.configured, "idle_warning": false, "request_served": false}
			for _, in := range inputTag.FindAllStringSubmatch(card, -1) {
				a, flags := tagAttrs(in[1])
				if a["type"] == "hidden" {
					continue
				}
				checked, ok := want[a["value"]]
				if !ok || a["name"] != "events" || a["type"] != "checkbox" || flags["checked"] != checked || flags["disabled"] {
					t.Error("unexpected or incorrect checklist control")
				}
				delete(want, a["value"])
			}
			if len(want) != 0 {
				t.Error("missing event checkboxes")
			}
			if _, p := f.calls(); len(p) != 0 {
				t.Error("view changed the install")
			}
		})
	}
}

func noticeSelection() url.Values { return url.Values{formVersion: {"7"}, "events": {"stop_time"}} }

func TestSettingsNotificationUntick(t *testing.T) {
	s, f := noticeSettingsServer(t, true)
	rec := s.adminPost(t, noticePreview, "root", noticeSelection(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status %d", rec.Code)
	}
	body := rec.Body.String()
	noticePrivate(t, body)
	if !regexp.MustCompile("(?i)turn off|disable|stop sending").MatchString(body) || !strings.Contains(body, "expiry_soon") {
		t.Error("confirmation does not identify the removed event")
	}
	if _, p := f.calls(); len(p) != 0 {
		t.Fatal("preview wrote the install")
	}
	forms := pageForms(body)
	if len(forms) != 1 || forms[0].Action != noticeApply || forms[0].Fields.Get(formVersion) != "7" || !slices.Equal(forms[0].Fields["events"], []string{"stop_time"}) || forms[0].Fields.Get("confirm") != confirmYes {
		t.Fatal("incorrect confirmation fields")
	}
	form := noticeSelection()
	form.Set("confirm", confirmYes)
	result := s.adminPost(t, noticeApply, "root", form, true)
	noticePrivate(t, result.Body.String())
	if result.Code != http.StatusSeeOther {
		t.Fatalf("apply status %d", result.Code)
	}
	_, p := f.calls()
	if len(p) != 1 || p[0].token != tokenRoot {
		t.Fatal("want one administrator-scoped patch")
	}
	var patch map[string]any
	if json.Unmarshal([]byte(p[0].body), &patch) != nil {
		t.Fatal("invalid patch")
	}
	var paths []string
	leaves("", patch, &paths)
	slices.Sort(paths)
	if !slices.Equal(paths, []string{"/metadata/annotations/opengpuaas.io/trail", "/metadata/resourceVersion", "/spec/notifications/events"}) {
		t.Fatal("patch exceeds allowed fields or lacks version or trail")
	}
	var got struct {
		Metadata struct{ ResourceVersion string }
		Spec     struct{ Notifications struct{ Events []string } }
	}
	if json.Unmarshal([]byte(p[0].body), &got) != nil || got.Metadata.ResourceVersion != "7" || !slices.Equal(got.Spec.Notifications.Events, []string{"stop_time"}) {
		t.Error("wrong version or selection")
	}
}

func TestSettingsNotificationRefusals(t *testing.T) {
	for _, path := range []string{noticePreview, noticeApply} {
		for _, tc := range []struct {
			name   string
			status int
		}{
			{"ordinary user", 404}, {"no csrf", 403}, {"foreign origin", 403}, {"lost patch", 403}, {"lost escalate", 403},
			{"missing fence", 503}, {"stale", 409}, {"hours", 422}, {"secret", 422}, {"unsupported", 422}, {"duplicate", 422}, {"no confirmation", 422},
		} {
			if path == noticePreview && tc.name == "no confirmation" {
				continue
			}
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				s, f := noticeSettingsServer(t, true)
				form := noticeSelection()
				if path == noticeApply && tc.name != "no confirmation" {
					form.Set("confirm", confirmYes)
				}
				user := "root"
				var extra []string
				if path == noticeApply && strings.HasPrefix(tc.name, "lost ") {
					if s.adminPost(t, noticePreview, user, noticeSelection(), true).Code != http.StatusOK {
						t.Fatal("preview failed before revocation")
					}
				}
				switch tc.name {
				case "ordinary user":
					user = "alice"
				case "foreign origin":
					extra = []string{"Origin", "https://foreign.invalid"}
				case "lost patch":
					s.sar.mu.Lock()
					s.sar.named = nil
					s.sar.mu.Unlock()
				case "lost escalate":
					s.sar.revoke(rule{"group:portal-admins", "escalate", "rbac.authorization.k8s.io", "clusterroles", "", ""})
				case "missing fence":
					s.kube.writeProtectionMissing = true
				case "stale":
					form.Set(formVersion, "6")
				case "hours":
					form.Set("expiryNoticeHours", "10")
				case "secret":
					form.Set("secret", "private-notice-ref")
				case "unsupported":
					form.Add("events", "unknown")
				case "duplicate":
					form.Add("events", "stop_time")
				}
				before, _ := f.calls()
				rec := s.adminPost(t, path, user, form, tc.name != "no csrf", extra...)
				noticePrivate(t, rec.Body.String())
				if rec.Code != tc.status {
					t.Errorf("status %d, want %d", rec.Code, tc.status)
				}
				gets, p := f.calls()
				if len(p) != 0 {
					t.Error("refusal wrote install")
				}
				if (tc.status == 403 || tc.status == 404) && len(gets) != len(before) {
					t.Error("unauthorized install read")
				}
			})
		}
	}
}

func noticeEvent(s testServer, reason string, age time.Duration) corev1.Event {
	cm := s.kube.params
	typ := corev1.EventTypeNormal
	if reason == "NotificationTestFailed" {
		typ = corev1.EventTypeWarning
	}
	return corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: cm.Namespace, Name: reason},
		InvolvedObject: corev1.ObjectReference{APIVersion: "v1", Kind: "ConfigMap", Namespace: cm.Namespace, Name: cm.Name, UID: cm.UID},
		LastTimestamp:  metav1.NewTime(s.clk.Now().Add(-age)), Source: corev1.EventSource{Component: "gpureservation-controller"},
		Type: typ, Reason: reason, Message: "https://" + noticeCanary + "/test"}
}

func TestSettingsNotificationIdentity(t *testing.T) {
	for _, name := range []string{"uid", "namespace", "ref namespace", "component", "type", "name", "kind", "version", "tie", "series", "truncated"} {
		t.Run(name, func(t *testing.T) {
			s, _ := noticeSettingsServer(t, true)
			good := noticeEvent(s, "NotificationTestSucceeded", time.Hour)
			other := noticeEvent(s, "NotificationTestFailed", time.Minute)
			want := "Test delivered"
			switch name {
			case "uid":
				other.InvolvedObject.UID = "stale"
			case "namespace":
				other.Namespace = "foreign"
			case "ref namespace":
				other.InvolvedObject.Namespace = "foreign"
			case "component":
				other.Source.Component = "other"
			case "type":
				other.Type = corev1.EventTypeNormal
			case "name":
				other.InvolvedObject.Name = "other"
			case "kind":
				other.InvolvedObject.Kind = "Secret"
			case "version":
				other.InvolvedObject.APIVersion = "v2"
			case "tie":
				other.LastTimestamp = good.LastTimestamp
				want = "unavailable"
			case "series":
				good.Series = &corev1.EventSeries{LastObservedTime: metav1.NewMicroTime(s.clk.Now())}
			case "truncated":
				s.kube.events = make([]corev1.Event, 300)
				for i := range s.kube.events {
					s.kube.events[i] = good
				}
				want = "unavailable"
			}
			s.kube.events = append(s.kube.events, good, other)
			body := s.do("GET", routeAdminSettings, "root").Body.String()
			noticePrivate(t, body)
			card := section(t, body, "notifications")
			if !strings.Contains(card, want) || strings.Contains(card, "Test failed") {
				t.Fatal("unreliable result shown")
			}
		})
	}
}

func TestSettingsNotificationEnable(t *testing.T) {
	s, f := noticeSettingsServer(t, false)
	form := noticeSelection()
	rec := s.adminPost(t, noticePreview, "root", form, true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Turn on") || !strings.Contains(rec.Body.String(), "stop_time") {
		t.Fatal("missing confirmation for enabling")
	}
	if _, p := f.calls(); len(p) > 0 {
		t.Fatal("preview enabled notices")
	}
	if rec := s.adminPost(t, noticeApply, "root", form, true); rec.Code != 422 {
		t.Fatal("missing confirmation accepted")
	}
	if _, p := f.calls(); len(p) > 0 {
		t.Fatal("enabled without confirmation")
	}
}

func TestSettingsNotificationFinalOptOut(t *testing.T) {
	s, f := noticeSettingsServer(t, true)
	form := url.Values{formVersion: {"7"}}
	preview := s.adminPost(t, noticePreview, "root", form, true)
	if preview.Code != 200 || !strings.Contains(preview.Body.String(), "expiry_soon") || !strings.Contains(preview.Body.String(), "stop_time") {
		t.Fatal("missing full opt-out confirmation")
	}
	if _, p := f.calls(); len(p) != 0 {
		t.Fatal("confirmation wrote install")
	}
	form.Set(fieldConfirm, confirmYes)
	if rec := s.adminPost(t, noticeApply, "root", form, true); rec.Code != http.StatusSeeOther {
		t.Fatalf("opt-out status %d", rec.Code)
	}
	_, p := f.calls()
	if len(p) != 1 {
		t.Fatal("expected one patch")
	}
	var got struct {
		Spec struct{ Notifications struct{ Events []string } }
	}
	if json.Unmarshal([]byte(p[0].body), &got) != nil || got.Spec.Notifications.Events == nil || len(got.Spec.Notifications.Events) != 0 {
		t.Fatal("opt-out must explicitly save an empty list")
	}
}

func TestSettingsNotificationFailurePrivate(t *testing.T) {
	s, f := noticeSettingsServer(t, true)
	f.patchErr = errors.New("https://" + noticeCanary + "/test")
	form := noticeSelection()
	form.Set(fieldConfirm, confirmYes)
	rec := s.adminPost(t, noticeApply, "root", form, true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("failure status %d", rec.Code)
	}
	noticePrivate(t, rec.Body.String())
	noticePrivate(t, s.logs.String())
}
