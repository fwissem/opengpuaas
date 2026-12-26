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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Proposed worker boundary: read the effective list at refresh, then report
// one terminal result to a controller callback, never a URL or error string.
// The mock transport replaces every network operation including retries.
type probeHarness struct {
	n        *Notifier
	logs     *syncBuffer
	failures *failures
	events   []string
	results  []string
	ids      []string
	key      string
	fail     bool
}

func newProbeHarness(t *testing.T, key string) *probeHarness {
	t.Helper()
	h := &probeHarness{key: key}
	h.n, h.logs, h.failures = noticeDeliveryFixture(t, key, func(r *http.Request) (*http.Response, error) {
		h.ids = append(h.ids, checkProbeRequest(t, r, h.key))
		if h.fail {
			return nil, errors.New("private-probe-error " + r.URL.RequestURI())
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})
	h.n.SetTestHooks(TestHooks{
		Claim:  new(probeJournal).claim,
		Events: func() ([]string, string, bool) { return slices.Clone(h.events), "policy-a", true },
		Begin: func(context.Context, string) (func(context.Context, string), bool) {
			return func(_ context.Context, result string) { h.results = append(h.results, result) }, true
		},
	})
	if !h.n.NeedLeaderElection() {
		t.Fatal("only the leader may send test notices")
	}
	return h
}

func checkProbeRequest(t *testing.T, r *http.Request, key string) string {
	t.Helper()
	defer r.Body.Close()
	if len(key) < 32 || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
		t.Fatal("unexpected or unsigned test request")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(body) > maxBody || !json.Valid(body) {
		t.Fatal("invalid test payload")
	}
	id := r.Header.Get("X-OpenGPUaaS-Delivery")
	if !regexp.MustCompile("^[0-9a-f]{64}$").MatchString(id) {
		t.Fatal("expected an opaque delivery ID")
	}
	// Reject extra, repeated and non-string fields even if a decoder would
	// silently overwrite them. No team, pool, Secret metadata or event list.
	want := map[string]string{"version": "v1", "id": id, "event": "test", "text": "OpenGPUaaS webhook test."}
	d := json.NewDecoder(bytes.NewReader(body))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		t.Fatal("expected one test object")
	}
	for d.More() {
		tok, err := d.Token()
		name, ok := tok.(string)
		if err != nil || !ok {
			t.Fatal("invalid test field")
		}
		expected, allowed := want[name]
		var value string
		if !allowed || d.Decode(&value) != nil || value != expected {
			t.Fatal("test payload violated its allowlist")
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Fatal("incomplete test payload")
	}
	signatures := r.Header.Values("X-OpenGPUaaS-Signature")
	if len(signatures) != 1 {
		t.Fatal("expected one test signature")
	}
	stamp, digest, ok := strings.Cut(signatures[0], ",v1=")
	ts, prefix := strings.CutPrefix(stamp, "t=")
	unix, parseErr := strconv.ParseInt(ts, 10, 64)
	given, decodeErr := hex.DecodeString(digest)
	age := time.Since(time.Unix(unix, 0))
	if !ok || !prefix || parseErr != nil || decodeErr != nil || age < -5*time.Minute || age > 5*time.Minute {
		t.Fatal("invalid signature envelope")
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	if !hmac.Equal(given, mac.Sum(nil)) {
		t.Fatal("test notice signature must cover the exact body including ID")
	}
	return id
}

func (h *probeHarness) refresh(t *testing.T, attempts int, results ...string) {
	t.Helper()
	// A periodic refresh must not repeat even a failed test.
	for range 3 {
		h.n.refresh(t.Context())
		if len(h.ids) != attempts || !slices.Equal(h.results, results) {
			t.Fatal("wrong number of attempts or terminal results after refresh")
		}
	}
	if len(h.failures.list()) != 0 {
		t.Fatal("test result was incorrectly reported as a pool warning")
	}
	for _, bad := range []string{"private-probe-error", "private-hook-path", "private-query", "fixture-bearer-only", "rotated-private-bearer", "changed-private-path", h.key} {
		if bad != "" && strings.Contains(h.logs.String(), bad) {
			t.Fatal("sensitive test detail reached diagnostics")
		}
	}
}

func TestSignedProbeChanges(t *testing.T) {
	h := newProbeHarness(t, strings.Repeat("a", 32))
	h.refresh(t, 0) // legacy maintenance only
	h.events = []string{"idle_warning"}
	h.refresh(t, 1, ResultSent)
	h.events = []string{"idle_warning", "expiry_soon"}
	h.refresh(t, 2, ResultSent, ResultSent)
	h.events = []string{"expiry_soon", "idle_warning"}
	h.refresh(t, 2, ResultSent, ResultSent)
	writeSecret(t, h.n.dir, map[string]string{keyHMAC: h.key}) // same bytes, new write
	h.refresh(t, 2, ResultSent, ResultSent)
	h.key = strings.Repeat("b", 32)
	writeSecret(t, h.n.dir, map[string]string{keyHMAC: h.key})
	h.refresh(t, 3, ResultSent, ResultSent, ResultSent)
	writeSecret(t, h.n.dir, map[string]string{keyBearerToken: "rotated-private-bearer"})
	h.refresh(t, 4, ResultSent, ResultSent, ResultSent, ResultSent)
	writeSecret(t, h.n.dir, map[string]string{keyURL: "https://receiver.invalid/changed-private-path"})
	h.refresh(t, 5, ResultSent, ResultSent, ResultSent, ResultSent, ResultSent)
	seen := map[string]bool{}
	for _, id := range h.ids {
		if seen[id] {
			t.Fatal("distinct configuration changes reused a delivery ID")
		}
		seen[id] = true
	}
}

func TestProbeNoUnsignedFallback(t *testing.T) {
	for _, key := range []string{"", strings.Repeat("x", 31)} {
		h := newProbeHarness(t, key)
		h.events = []string{"request_served"}
		h.refresh(t, 0, ResultRefused)
		h.key = strings.Repeat("k", 32)
		writeSecret(t, h.n.dir, map[string]string{keyHMAC: h.key})
		h.refresh(t, 1, ResultRefused, ResultSent)
		if os.Remove(filepath.Join(h.n.dir, keyHMAC)) != nil {
			t.Fatal("cannot simulate signing key removal")
		}
		h.key = ""
		h.refresh(t, 1, ResultRefused, ResultSent, ResultRefused)
	}
}

func TestProbeUnconfigured(t *testing.T) {
	h := newProbeHarness(t, strings.Repeat("x", 32))
	h.events = []string{"stop_time"}
	if os.Remove(filepath.Join(h.n.dir, keyURL)) != nil {
		t.Fatal("cannot simulate missing webhook")
	}
	h.refresh(t, 0)
}

func TestProbeFailureOnceAndRecovery(t *testing.T) {
	h := newProbeHarness(t, strings.Repeat("f", 32))
	h.events = []string{"stop_time"}
	h.fail = true
	h.refresh(t, 4, ResultFailed)
	for _, id := range h.ids[1:] {
		if id != h.ids[0] {
			t.Fatal("retry must retain one delivery ID")
		}
	}
	h.fail = false
	h.refresh(t, 4, ResultFailed)
	h.events = []string{"expiry_soon"}
	h.refresh(t, 5, ResultFailed, ResultSent)
	if h.ids[4] == h.ids[0] {
		t.Fatal("new test reused the failed test ID")
	}
}

func TestProbePinsOncePerChangeAndDropsStaleResult(t *testing.T) {
	h := newProbeHarness(t, strings.Repeat("x", 32))
	ready := false
	h.events = []string{"expiry_soon"}
	starts := 0
	h.n.SetTestHooks(TestHooks{
		Claim:  new(probeJournal).claim,
		Events: func() ([]string, string, bool) { return slices.Clone(h.events), "policy-a", ready },
		Begin: func(context.Context, string) (func(context.Context, string), bool) {
			starts++
			generation := starts
			return func(_ context.Context, result string) {
				if generation != 2 {
					t.Fatal("used a stale or shared callback")
				}
				h.results = append(h.results, result)
			}, true
		},
	})
	h.refresh(t, 0)
	if starts != 0 {
		t.Fatal("unread settings must not start a probe")
	}
	ready = true
	original := h.n.roundTripper
	h.n.roundTripper = func(c *config) http.RoundTripper {
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if starts != len(h.ids)+1 {
				t.Fatal("pin before the first request")
			}
			response, err := original(c).RoundTrip(r)
			h.events = []string{"idle_warning"}
			return response, err
		})
	}
	h.n.refresh(t.Context())
	if len(h.ids) != 1 || len(h.results) != 0 || starts != 1 {
		t.Fatal("configuration changed during delivery but result was reported")
	}
	h.refresh(t, 2, ResultSent)
	if starts != 2 {
		t.Fatal("unchanged refresh began another probe")
	}
}

func TestProbeMissingResultTargetDoesNotResend(t *testing.T) {
	h := newProbeHarness(t, strings.Repeat("k", 32))
	h.n.SetTestHooks(TestHooks{
		Claim:  new(probeJournal).claim,
		Events: func() ([]string, string, bool) { return []string{"stop_time"}, "policy-a", true },
		Begin:  func(context.Context, string) (func(context.Context, string), bool) { return nil, true },
	})
	h.refresh(t, 1)
}
