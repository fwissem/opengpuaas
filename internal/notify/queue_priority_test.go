package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
)

func TestNotificationRefreshLogsConfigurationChangesWithHooks(t *testing.T) {
	dir := t.TempDir()
	var logs syncBuffer
	var failed failures
	n := newTestNotifier(dir, &logs, &failed)
	n.SetTestHooks(TestHooks{
		Events: func() ([]string, string, bool) { return nil, "policy-a", true },
		Begin: func(context.Context, string) (func(context.Context, string), bool) {
			t.Error("no enabled event should begin a probe")
			return nil, false
		},
		Claim: func(context.Context, string, string) (bool, error) { return false, nil },
	})
	writeSecret(t, dir, map[string]string{
		keyURL:  "http://receiver.invalid/" + secretPath + "?route=" + secretQuery,
		keyHMAC: secretKey, keyBearerToken: secretToken,
	})
	n.refresh(t.Context())
	n.refresh(t.Context())
	if got := strings.Count(logs.String(), "configuration refused"); got != 1 || !strings.Contains(logs.String(), "url: want https") {
		t.Errorf("invalid configuration diagnostic: count %d, want one with its reason", got)
	}
	if gaugeValue(t, configured) != 0 {
		t.Error("invalid configuration reported as configured")
	}
	if err := os.Remove(filepath.Join(dir, keyURL)); err != nil {
		t.Fatal(err)
	}
	n.refresh(t.Context())
	n.refresh(t.Context())
	if got := strings.Count(logs.String(), "not configured"); got != 1 {
		t.Errorf("missing configuration diagnostic: count %d, want one", got)
	}
	writeSecret(t, dir, map[string]string{keyURL: "https://receiver.invalid/" + secretPath + "?route=" + secretQuery})
	n.refresh(t.Context())
	n.refresh(t.Context())
	if got := strings.Count(logs.String(), "maintenance webhook configured"); got != 1 || gaugeValue(t, configured) != 1 {
		t.Errorf("valid configuration diagnostic: count %d, want one and configured gauge", got)
	}
	for _, secret := range []string{"receiver.invalid", secretPath, secretQuery, secretKey, secretToken} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("configuration diagnostic exposed a secret")
		}
	}
}

func TestNotificationQueueReservesMaintenanceCapacity(t *testing.T) {
	n := New(t.TempDir(), logr.Discard(), nil)
	reservation := reservationPayloadFixture("expiry_soon")
	maintenance := testEvent()
	beforeNotice := counter(t, reservation.Kind, ResultDropped)
	beforeMaintenance := counter(t, maintenance.Kind, ResultDropped)
	for i := range queueSize {
		n.Enqueue(noticeOf(fmt.Sprintf("team-%d", i%8), fmt.Sprintf("uid-%d", i), reservation.Kind, reservation.From))
	}
	if got := counter(t, reservation.Kind, ResultDropped) - beforeNotice; got != queueSize/4 {
		t.Errorf("reservation burst dropped %.0f, want %d reserved slots", got, queueSize/4)
	}
	for range queueSize / 4 {
		n.Enqueue(maintenance)
	}
	if got := counter(t, maintenance.Kind, ResultDropped) - beforeMaintenance; got != 0 {
		t.Errorf("maintenance could not use its reserved capacity: %.0f dropped", got)
	}
	if got := gaugeValue(t, queueLength); got != queueSize {
		t.Errorf("queue length %v, want total bound %d", got, queueSize)
	}
	n.Enqueue(maintenance)
	if got := counter(t, maintenance.Kind, ResultDropped) - beforeMaintenance; got != 1 {
		t.Errorf("full queue dropped %.0f maintenance events, want exactly one", got)
	}
}

func TestNotificationQueuePrioritizesMaintenanceButServesReservations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const each = 12
		order := make(chan string, 2*each)
		n, _, _ := noticeDeliveryFixture(t, secretKey, func(r *http.Request) (*http.Response, error) {
			var body struct {
				Event string `json:"event"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error("delivery payload could not be decoded")
			}
			_ = r.Body.Close()
			order <- body.Event
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
		})
		for i := range each {
			n.Enqueue(noticeOf("alpha", fmt.Sprintf("uid-%d", i), "expiry_soon", time.Now()))
		}
		for range each {
			n.Enqueue(testEvent())
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- n.Start(ctx) }()
		synctest.Wait()
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		close(order)
		got := make([]string, 0, each*2)
		for kind := range order {
			got = append(got, kind)
		}
		if len(got) != each*2 {
			t.Fatalf("delivered %d events, want %d", len(got), each*2)
		}
		if got[0] != EventScheduled {
			t.Error("maintenance waited behind a queued reservation burst")
		}
		for i := 0; i < 4; i++ {
			if got[i] != EventScheduled {
				t.Error("queued maintenance lost its priority")
			}
		}
		if got[4] != "expiry_soon" {
			t.Error("reservation was not served after the bounded maintenance burst")
		}
		remainingNotices, remainingMaintenance := each, each
		consecutive := 0
		for _, kind := range got {
			switch kind {
			case EventScheduled:
				remainingMaintenance--
				consecutive++
				if remainingNotices > 0 && consecutive > 4 {
					t.Error("maintenance starved queued reservation notices")
				}
			case "expiry_soon":
				remainingNotices--
				consecutive = 0
			}
		}
		if remainingNotices != 0 || remainingMaintenance != 0 {
			t.Error("a queue was not fully served")
		}
		if gaugeValue(t, queueLength) != 0 {
			t.Error("drained queue length did not return to zero")
		}
	})
}
