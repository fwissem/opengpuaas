package portal

import (
	"net/http"
	"strings"
	"testing"
)

func TestSettingsNotificationKustomizeInstructions(t *testing.T) {
	s := newAdminServer(t)
	rec := s.do("GET", routeAdminSettings, "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("settings status %d", rec.Code)
	}
	noticePrivate(t, rec.Body.String())
	card := section(t, rec.Body.String(), "notifications")
	for _, want := range []string{"Read-only", "Kustomize install", "notificationEvents:", "expiry_soon,stop_time,request_served,idle_warning", "expiryNoticeHours:", "24", "168", "signing key", "empty string"} {
		if !strings.Contains(card, want) {
			t.Errorf("missing instruction %q", want)
		}
	}
	if strings.Contains(card, "<form") {
		t.Error("read-only instructions contain a write form")
	}
}
