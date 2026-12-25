package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// All requests terminate at the injected RoundTripper. The directory is a
// temporary fixture so the retry test can simulate a projected key removal.
func noticeDeliveryFixture(t *testing.T, key string, trip roundTripFunc) (*Notifier, *syncBuffer, *failures) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		keyURL:         "https://receiver.invalid/private-hook-path?route=private-query",
		keyBearerToken: "fixture-bearer-only",
	}
	if key != "" {
		files[keyHMAC] = key
	}
	writeSecret(t, dir, files)
	logs := new(syncBuffer)
	failed := new(failures)
	n := newTestNotifier(dir, logs, failed)
	n.SetReservationCheck(allowPolicyA)
	n.roundTripper = func(*config) http.RoundTripper { return trip }
	return n, logs, failed
}

func allowPolicyA(_ context.Context, e Event) NoticeVerdict {
	if e.PolicyUID != "policy-a" {
		return NoticeUnreadable
	}
	return NoticeStands
}

func TestReservationDeliveryUnconfigured(t *testing.T) {
	n, _, failed := noticeDeliveryFixture(t, "", func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		t.Fatal("unconfigured webhook reached the transport")
		return nil, nil
	})
	if os.Remove(filepath.Join(n.dir, keyURL)) != nil {
		t.Fatal("cannot simulate absent webhook")
	}
	if got := n.deliver(t.Context(), reservationPayloadFixture("expiry_soon")); got != ResultNotConfigured || len(failed.list()) != 0 {
		t.Error("an unconfigured webhook must stay silent")
	}
}

func TestReservationDeliveryRequiresSigningKey(t *testing.T) {
	for _, kind := range []string{"expiry_soon", "stop_time", "request_served", "idle_warning"} {
		t.Run(kind, func(t *testing.T) {
			for _, key := range []string{"", strings.Repeat("x", 31)} {
				attempts := 0
				n, _, _ := noticeDeliveryFixture(t, key, func(r *http.Request) (*http.Response, error) {
					attempts++
					_ = r.Body.Close()
					return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
				})
				if got := n.deliver(t.Context(), reservationPayloadFixture(kind)); got != ResultRefused || attempts != 0 {
					t.Error("missing or short signing key must refuse before transport")
				}
			}
		})
	}
}

// Verify independently of sign(), including the delivery ID in the signed bytes.
func verifyNoticeRequest(t *testing.T, r *http.Request, e Event, key string) {
	t.Helper()
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	want, encodeErr := e.body()
	if err != nil || encodeErr != nil || len(body) > maxBody || !bytes.Equal(body, want) || r.Method != http.MethodPost {
		t.Fatal("unexpected notification request")
	}
	var envelope struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.ID == "" || envelope.ID != e.ID() || r.Header.Get("X-OpenGPUaaS-Delivery") != envelope.ID {
		t.Fatal("delivery ID must match the JSON body and event")
	}
	sig := r.Header.Values("X-OpenGPUaaS-Signature")
	if len(sig) != 1 {
		t.Fatal("expected exactly one signature")
	}
	stamp, digest, ok := strings.Cut(sig[0], ",v1=")
	ts, prefix := strings.CutPrefix(stamp, "t=")
	seconds, parseErr := strconv.ParseInt(ts, 10, 64)
	given, decodeErr := hex.DecodeString(digest)
	if !ok || !prefix || parseErr != nil || seconds <= 0 || decodeErr != nil {
		t.Fatal("invalid notification signature format")
	}
	valid := func(data []byte) bool {
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(ts + "."))
		mac.Write(data)
		return hmac.Equal(given, mac.Sum(nil))
	}
	if !valid(body) || valid(bytes.Replace(body, []byte(envelope.ID), []byte("altered-id"), 1)) {
		t.Fatal("signature must cover the exact request including the delivery ID")
	}
}

func TestReservationDeliverySigned(t *testing.T) {
	key := strings.Repeat("a", 32)
	for _, kind := range []string{"expiry_soon", "stop_time", "request_served", "idle_warning"} {
		t.Run(kind, func(t *testing.T) {
			e := reservationPayloadFixture(kind)
			attempts := 0
			n, _, failed := noticeDeliveryFixture(t, key, func(r *http.Request) (*http.Response, error) {
				attempts++
				verifyNoticeRequest(t, r, e, key)
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
			})
			if got := n.deliver(t.Context(), e); got != ResultSent || attempts != 1 || len(failed.list()) != 0 {
				t.Error("expected a single successful signed delivery")
			}
		})
	}
}

func TestReservationDeliveryKeyRemovedBeforeRetry(t *testing.T) {
	key := strings.Repeat("b", 32)
	e := reservationPayloadFixture("idle_warning")
	attempts := 0
	var n *Notifier
	n, _, _ = noticeDeliveryFixture(t, key, func(r *http.Request) (*http.Response, error) {
		attempts++
		verifyNoticeRequest(t, r, e, key)
		if os.Remove(filepath.Join(n.dir, keyHMAC)) != nil {
			t.Fatal("cannot simulate key removal")
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	})
	if got := n.deliver(t.Context(), e); got != ResultRefused || attempts != 1 {
		t.Error("retry must refuse after key removal")
	}
}

func TestReservationDeliveryFailurePrivacy(t *testing.T) {
	key := strings.Repeat("c", 32)
	e := reservationPayloadFixture("stop_time")
	e.PoolRef = "private-class-name"
	public := e
	public.PoolRef = ""
	before, err := public.body()
	after, withRefErr := e.body()
	if err != nil || withRefErr != nil || !bytes.Equal(before, after) || bytes.Contains(after, []byte(e.PoolRef)) {
		t.Fatal("local pool reference changed the public body or delivery ID")
	}
	attempts := 0
	n, logs, failed := noticeDeliveryFixture(t, key, func(r *http.Request) (*http.Response, error) {
		attempts++
		verifyNoticeRequest(t, r, e, key)
		return nil, errors.New("private-transport-detail " + r.URL.RequestURI())
	})
	n.failed = func(ctx context.Context, event Event, reason string) {
		if !reflect.DeepEqual(event, Event{Kind: e.Kind, Pool: e.PoolRef}) {
			t.Error("failure callback needs only event kind and local pool identity")
		}
		failed.add(ctx, event, reason)
	}
	if got := n.deliver(t.Context(), e); got != ResultFailed || attempts != 4 {
		t.Error("expected one initial attempt and three bounded retries")
	}
	reasons := failed.list()
	if len(reasons) != 1 {
		t.Error("expected one terminal failure notification")
	}
	report := logs.String() + strings.Join(reasons, " ")
	for _, bad := range []string{"private-hook-path", "private-query", "private-transport-detail", "fixture-bearer-only", key, e.PoolRef, e.Cause, e.Card, e.Node, e.Teams[0], e.Teams[1], e.Teams[2]} {
		if strings.Contains(report, bad) {
			t.Error("private data reached a log or failure reason")
		}
	}
}

func TestMaintenanceDeliveryStillAllowsUnsigned(t *testing.T) {
	for _, kind := range []string{EventScheduled, EventStarted, EventCleared} {
		t.Run(kind, func(t *testing.T) {
			e := testEvent()
			e.Kind = kind
			attempts := 0
			n, _, failed := noticeDeliveryFixture(t, "", func(r *http.Request) (*http.Response, error) {
				attempts++
				defer r.Body.Close()
				body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
				want, encodeErr := e.body()
				if err != nil || encodeErr != nil || !bytes.Equal(body, want) || r.Header.Get("X-OpenGPUaaS-Delivery") != e.ID() || len(r.Header.Values("X-OpenGPUaaS-Signature")) != 0 {
					t.Error("legacy unsigned maintenance contract changed")
				}
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
			})
			if got := n.deliver(t.Context(), e); got != ResultSent || attempts != 1 || len(failed.list()) != 0 {
				t.Error("unsigned maintenance must still succeed")
			}
		})
	}
}

func TestReservationDeliveryNeedsLivePolicy(t *testing.T) {
	attempts := 0
	n, _, failed := noticeDeliveryFixture(t, strings.Repeat("x", 32), func(r *http.Request) (*http.Response, error) {
		attempts++
		r.Body.Close()
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})
	n.SetReservationCheck(nil)
	if got := n.deliver(t.Context(), reservationPayloadFixture("expiry_soon")); got != ResultDropped || attempts != 0 || len(failed.list()) != 0 {
		t.Fatal("a missing check must suppress reservation delivery")
	}
}

func TestReservationDeliveryLiveOptOut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before int
	}{{"queued", 0}, {"retry", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			attempts, checks := 0, 0
			n, _, failed := noticeDeliveryFixture(t, strings.Repeat("x", 32), func(r *http.Request) (*http.Response, error) {
				attempts++
				r.Body.Close()
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			})
			n.SetReservationCheck(func(_ context.Context, e Event) NoticeVerdict {
				checks++
				if e.PolicyUID != "policy-a" || e.Kind != "idle_warning" {
					t.Fatal("wrong policy or event")
				}
				if attempts < tc.before {
					return NoticeStands
				}
				return NoticeWithdrawn
			})
			before := counter(t, "idle_warning", ResultWithdrawn)
			n.Enqueue(reservationPayloadFixture("idle_warning"))
			e, ok := n.nextQueued(0)
			if !ok {
				t.Fatal("the notice was not queued")
			}
			if got := n.deliver(t.Context(), e); got != ResultWithdrawn || counter(t, "idle_warning", ResultWithdrawn) != before+1 || attempts != tc.before || checks != tc.before+1 || len(failed.list()) != 0 {
				t.Fatal("an opt-out must stop queued and retry delivery, counted and without a warning")
			}
		})
	}
}
