package operator

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Decode the public configuration strictly so an older API that silently
// discards notifications cannot pass these tests.
func notificationSettings(t *testing.T, hook, patch string) Settings {
	t.Helper()
	spec := customSpec()
	spec.MaintenanceWebhook.Secret = hook
	d := json.NewDecoder(strings.NewReader(patch))
	d.DisallowUnknownFields()
	if err := d.Decode(&spec); err != nil {
		t.Fatalf("decode notification configuration: %v", err)
	}
	return FromSpec(spec, Images{})
}

func renderNotifications(t *testing.T, hook, patch string) Rendered {
	t.Helper()
	s := notificationSettings(t, hook, patch)
	if err := s.Validate("opengpuaas-operator", "apps.example.com"); err != nil {
		t.Fatalf("valid notification configuration refused: %v", err)
	}
	r, err := Render(s)
	if err != nil {
		t.Fatalf("render notifications: %v", err)
	}
	return r
}

// Upgrading a maintenance-only installation must not opt it in to any
// reservation notices. An absent webhook must remain absent as well.
func TestNotificationDefaults(t *testing.T) {
	for _, hook := range []string{"", "chat-hook"} {
		legacy := renderNotifications(t, hook, `{}`)
		for _, patch := range []string{
			`{"notifications":{}}`,
			`{"notifications":{"events":[],"expiryNoticeHours":24}}`,
		} {
			if !reflect.DeepEqual(renderNotifications(t, hook, patch), legacy) {
				t.Errorf("explicit defaults changed rendered installation (webhook configured: %t)", hook != "")
			}
		}
	}
}

// A webhook is optional. The portal can still display local notices.
func TestReservationNotificationEvents(t *testing.T) {
	off := renderNotifications(t, "", `{}`)
	for _, event := range []string{"expiry_soon", "stop_time", "request_served", "idle_warning"} {
		patch := `{"notifications":{"events":["` + event + `"]}}`
		if reflect.DeepEqual(renderNotifications(t, "", patch), off) {
			t.Errorf("enabling %s had no effect on the installation", event)
		}
	}
}

func TestNotificationParameters(t *testing.T) {
	legacy := paramsData(notificationSettings(t, "chat-hook", `{}`))
	for _, key := range []string{"notificationEvents", "expiryNoticeHours"} {
		if _, ok := legacy[key]; ok {
			t.Errorf("legacy install unexpectedly renders %s", key)
		}
	}
	for _, patch := range []string{
		`{"notifications":{"events":["stop_time","expiry_soon"]}}`,
		`{"notifications":{"events":["expiry_soon","stop_time"]}}`,
	} {
		data := paramsData(notificationSettings(t, "", patch))
		if data["notificationEvents"] != "expiry_soon,stop_time" || data["expiryNoticeHours"] != "24" {
			t.Error("reservation notice parameters must preserve the selected set and default lead time")
		}
	}
}

func TestExpiryNoticeHours(t *testing.T) {
	render := func(hours string) Rendered {
		t.Helper()
		return renderNotifications(t, "chat-hook", `{"notifications":{"events":["expiry_soon"],"expiryNoticeHours":`+hours+`}}`)
	}
	implicit := renderNotifications(t, "chat-hook", `{"notifications":{"events":["expiry_soon"]}}`)
	if !reflect.DeepEqual(implicit, render("24")) {
		t.Error("omitted expiry notice lead time must default to 24 hours")
	}
	short, long := render("1"), render("168")
	if reflect.DeepEqual(short, implicit) || reflect.DeepEqual(long, implicit) || reflect.DeepEqual(short, long) {
		t.Error("expiry notice lead time must distinguish 1, 24 and 168 hours")
	}
}

func TestInvalidNotificationSettings(t *testing.T) {
	for _, patch := range []string{
		`{"notifications":{"events":["not_an_event"]}}`,
		`{"notifications":{"events":["stop_time","stop_time"]}}`,
		`{"notifications":{"events":["expiry_soon"],"expiryNoticeHours":0}}`,
		`{"notifications":{"events":["expiry_soon"],"expiryNoticeHours":169}}`,
	} {
		s := notificationSettings(t, "", patch)
		if err := s.Validate("opengpuaas-operator", "apps.example.com"); err == nil {
			t.Errorf("accepted invalid configuration %s", patch)
		}
	}
}
