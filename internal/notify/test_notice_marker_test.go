package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestHooks.Claim func(context.Context, string, string) (bool, error) is the
// controller boundary. Only a successful atomic change authorizes dispatch.
// Empty means observed final opt-out: clear the marker, never dispatch.
// This fake models serialized compare-and-swap, including a lost reply.
type probeJournal struct {
	marker                 string
	calls, writes          int
	unavailable, lostReply bool
	afterCommit            func()
}

func (j *probeJournal) claim(ctx context.Context, _ string, next string) (bool, error) {
	j.calls++
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if j.unavailable {
		return false, errors.New("private-store-error")
	}
	if next == j.marker {
		return false, nil
	}
	j.marker = next
	j.writes++
	if fn := j.afterCommit; fn != nil {
		j.afterCommit = nil
		fn()
	}
	if j.lostReply {
		return false, errors.New("private-commit-error")
	}
	return next != "", nil
}

// Independent fixture encoding. Never persist or publish the input bytes,
// file fingerprints or an unkeyed hash. The receiver ID is independent.
func wantProbeMarker(t *testing.T, h *probeHarness) string {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(h.key))
	number := func(n int) {
		if n < 0 || n > maxFile {
			t.Fatal("oversized test input")
		}
		mac.Write(binary.BigEndian.AppendUint32(nil, uint32(n)))
	}
	frame := func(b []byte) { number(len(b)); mac.Write(b) }
	frame([]byte("opengpuaas/notification-test-marker/v1"))
	for _, key := range []string{keyURL, keyBearerToken, keyCA} {
		b, err := os.ReadFile(filepath.Join(h.n.dir, key))
		if errors.Is(err, os.ErrNotExist) {
			mac.Write([]byte{0})
			continue
		}
		if err != nil {
			t.Fatal("unreadable test fixture")
		}
		mac.Write([]byte{1})
		frame(b)
	}
	events := slices.Clone(h.events)
	slices.Sort(events)
	events = slices.Compact(events)
	number(len(events))
	for _, event := range events {
		frame([]byte(event))
	}
	return "v1:" + hex.EncodeToString(mac.Sum(nil))
}

func markerWorker(t *testing.T, j *probeJournal, key string, events ...string) *probeHarness {
	t.Helper()
	h := newProbeHarness(t, key)
	h.events = events
	h.n.testHooks.Claim = j.claim
	original := h.n.roundTripper
	h.n.roundTripper = func(c *config) http.RoundTripper {
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if j.marker == "" || j.marker != wantProbeMarker(t, h) {
				t.Fatal("dispatch without a matching durable marker")
			}
			if r.Header.Get("X-OpenGPUaaS-Delivery") == strings.TrimPrefix(j.marker, "v1:") {
				t.Fatal("delivery ID exposes the configuration marker")
			}
			return original(c).RoundTrip(r)
		})
	}
	t.Cleanup(func() {
		for _, private := range []string{h.key, "private-store-error", "private-commit-error", "private-query", "fixture-bearer-only", "private-hook-path", "v1:"} {
			if private != "" && strings.Contains(h.logs.String(), private) {
				t.Error("private configuration or store detail logged")
			}
		}
	})
	return h
}

func TestProbeMarkerRestartAndOfflineChanges(t *testing.T) {
	j := new(probeJournal)
	key := strings.Repeat("a", 32)
	first := markerWorker(t, j, key, "idle_warning", "expiry_soon")
	first.refresh(t, 1, ResultSent)
	if j.marker != wantProbeMarker(t, first) || j.writes != 1 {
		t.Fatal("expected one keyed durable marker")
	}
	markerWorker(t, j, key, "expiry_soon", "idle_warning").refresh(t, 0)
	markerWorker(t, j, key, "stop_time").refresh(t, 1, ResultSent)
	rotated := strings.Repeat("b", 32)
	markerWorker(t, j, rotated, "stop_time").refresh(t, 1, ResultSent)
	changed := markerWorker(t, j, rotated, "stop_time")
	writeSecret(t, changed.n.dir, map[string]string{keyURL: "https://receiver.invalid/changed-private-path"})
	changed.refresh(t, 1, ResultSent)
	if j.writes != 4 {
		t.Fatal("restart or offline changes did not produce the expected writes")
	}
}

func TestProbeMarkerLeaderHandoff(t *testing.T) {
	j := new(probeJournal)
	key := strings.Repeat("c", 32)
	old := markerWorker(t, j, key, "request_served")
	next := markerWorker(t, j, key, "request_served")
	// Model a new leader observing the commit before the first POST.
	j.afterCommit = func() { next.refresh(t, 0) }
	old.refresh(t, 1, ResultSent)
	next.refresh(t, 0)
	if j.writes != 1 {
		t.Fatal("only one leader may claim a configuration")
	}
}

func TestProbeMarkerCrashBeforeDispatch(t *testing.T) {
	j := new(probeJournal)
	key := strings.Repeat("d", 32)
	h := markerWorker(t, j, key, "stop_time")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	j.afterCommit = cancel
	h.n.refresh(ctx)
	if j.writes != 1 || len(h.ids) != 0 || len(h.results) != 0 {
		t.Fatal("canceled worker must not send or record success")
	}
	markerWorker(t, j, key, "stop_time").refresh(t, 0)
}

func TestProbeMarkerWriteErrors(t *testing.T) {
	key := strings.Repeat("e", 32)
	j := &probeJournal{unavailable: true}
	h := markerWorker(t, j, key, "idle_warning")
	h.n.refresh(t.Context())
	if j.calls == 0 || j.writes != 0 || len(h.ids) != 0 || slices.Contains(h.results, ResultSent) {
		t.Fatal("store unavailable must fail closed")
	}
	j.unavailable = false
	h.n.refresh(t.Context())
	if j.writes != 1 || len(h.ids) != 1 || !slices.Contains(h.results, ResultSent) {
		t.Fatal("failed write poisoned local deduplication")
	}
	j.lostReply = true
	lost := markerWorker(t, j, key, "expiry_soon")
	lost.n.refresh(t.Context())
	if j.writes != 2 || len(lost.ids) != 0 || slices.Contains(lost.results, ResultSent) {
		t.Fatal("ambiguous commit must not authorize delivery")
	}
	j.lostReply = false
	markerWorker(t, j, key, "expiry_soon").refresh(t, 0)
	missing := markerWorker(t, j, key, "request_served")
	missing.n.testHooks.Claim = nil
	missing.n.refresh(t.Context())
	if len(missing.ids) != 0 || slices.Contains(missing.results, ResultSent) {
		t.Fatal("missing claim hook must never bypass persistence")
	}
}

func TestProbeMarkerSilentOptOutRearmsOnce(t *testing.T) {
	j := new(probeJournal)
	key := strings.Repeat("f", 32)
	markerWorker(t, j, key, "stop_time").refresh(t, 1, ResultSent)
	markerWorker(t, j, key).refresh(t, 0)
	if j.marker != "" || j.writes != 2 {
		t.Fatal("opt-out must clear the previous claim without sending")
	}
	markerWorker(t, j, key).refresh(t, 0)
	markerWorker(t, j, key, "stop_time").refresh(t, 1, ResultSent)
	markerWorker(t, j, key, "stop_time").refresh(t, 0)
	if j.writes != 3 {
		t.Fatal("re-enable must rearm once")
	}
}

func TestProbeMarkerOnlyClaimsValidSignedConfigurations(t *testing.T) {
	j := new(probeJournal)
	key := strings.Repeat("g", 32)
	markerWorker(t, j, key, "stop_time").refresh(t, 1, ResultSent)
	before := j.marker
	for _, bad := range []string{"", strings.Repeat("x", 31)} {
		markerWorker(t, j, bad, "idle_warning").refresh(t, 0, ResultRefused)
	}
	absent := markerWorker(t, j, key, "idle_warning")
	if os.Remove(filepath.Join(absent.n.dir, keyURL)) != nil {
		t.Fatal("cannot simulate missing webhook")
	}
	absent.refresh(t, 0)
	malformed := markerWorker(t, j, key, "idle_warning")
	writeSecret(t, malformed.n.dir, map[string]string{keyCA: "invalid-fixture"})
	malformed.refresh(t, 0, ResultRefused)
	if j.marker != before || j.writes != 1 {
		t.Fatal("invalid configuration must not displace a valid marker")
	}
}

func TestProbeMarkerTerminalFailureNoReplay(t *testing.T) {
	j := new(probeJournal)
	key := strings.Repeat("h", 32)
	h := markerWorker(t, j, key, "expiry_soon")
	h.fail = true
	h.refresh(t, 4, ResultFailed)
	markerWorker(t, j, key, "expiry_soon").refresh(t, 0)
	if j.writes != 1 {
		t.Fatal("retry sequence consumed multiple durable claims")
	}
}

func TestProbeMarkerChangeDuringClaim(t *testing.T) {
	j := new(probeJournal)
	key := strings.Repeat("i", 32)
	h := markerWorker(t, j, key, "request_served")
	j.afterCommit = func() { h.events = []string{"stop_time"} }
	h.n.refresh(t.Context())
	if j.writes != 1 || len(h.ids) != 0 || len(h.results) != 0 {
		t.Fatal("obsolete configuration must not be sent after a store delay")
	}
	h.refresh(t, 1, ResultSent)
	if j.writes != 2 {
		t.Fatal("the current configuration must have its own claim")
	}
}

func TestProbePolicyIdentity(t *testing.T) {
	for _, phase := range []string{"missing", "disarm", "claim", "denied", "delivery"} {
		t.Run(phase, func(t *testing.T) {
			j := new(probeJournal)
			h := markerWorker(t, j, strings.Repeat("a", 32), "stop_time")
			uid := "policy-a"
			if phase == "missing" || phase == "disarm" {
				uid = ""
			}
			if phase == "disarm" {
				h.events = nil
			}
			hooks := &h.n.testHooks
			hooks.Events = func() ([]string, string, bool) { return append([]string(nil), h.events...), uid, true }
			hooks.Claim = func(ctx context.Context, got, tag string) (bool, error) {
				if got != "policy-a" || uid == "" {
					t.Fatal("claim without observed policy identity")
				}
				return j.claim(ctx, got, tag)
			}
			if phase == "claim" {
				j.afterCommit = func() { uid = "policy-b" }
			}
			begin := hooks.Begin
			hooks.Begin = func(ctx context.Context, got string) (func(context.Context, string), bool) {
				if got != "policy-a" {
					t.Fatal("wrong policy pinned")
				}
				if phase == "denied" {
					return nil, false
				}
				return begin(ctx, got)
			}
			if phase == "delivery" {
				orig := h.n.roundTripper
				h.n.roundTripper = func(c *config) http.RoundTripper {
					return roundTripFunc(func(r *http.Request) (*http.Response, error) {
						resp, err := orig(c).RoundTrip(r)
						uid = "policy-b"
						return resp, err
					})
				}
			}
			h.n.refresh(t.Context())
			if len(h.results) != 0 || len(h.ids) != map[string]int{"delivery": 1}[phase] {
				t.Fatal("stale dispatch or result")
			}
			if uid != "" && j.writes != 1 {
				t.Fatal("expected claim before dispatch decision")
			}
		})
	}
}

func TestProbeMarkerPrivacy(t *testing.T) {
	for _, mode := range []string{"success", "transport", "store"} {
		t.Run(mode, func(t *testing.T) {
			h := markerWorker(t, new(probeJournal), strings.Repeat("x", 32), "stop_time")
			marker := wantProbeMarker(t, h)
			check := func(s string) {
				t.Helper()
				for _, private := range []string{marker, strings.TrimPrefix(marker, "v1:"), "policy-a"} {
					if strings.Contains(s, private) {
						t.Fatal("private marker or policy identity escaped")
					}
				}
			}
			orig := h.n.roundTripper
			h.n.roundTripper = func(c *config) http.RoundTripper {
				return roundTripFunc(func(r *http.Request) (*http.Response, error) {
					check(r.URL.String())
					for name, values := range r.Header {
						check(name)
						for _, value := range values {
							check(value)
						}
					}
					body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
					r.Body.Close()
					if err != nil || len(body) > maxBody {
						t.Fatal("unexpected body")
					}
					check(string(body))
					r.Body = io.NopCloser(bytes.NewReader(body))
					return orig(c).RoundTrip(r)
				})
			}
			switch mode {
			case "store":
				h.n.testHooks.Claim = func(_ context.Context, uid, tag string) (bool, error) {
					return true, errors.New(uid + " " + tag)
				}
				h.refresh(t, 0)
			case "transport":
				h.fail = true
				h.refresh(t, 4, ResultFailed)
			default:
				h.refresh(t, 1, ResultSent)
			}
			check(h.logs.String())
			for _, result := range h.results {
				check(result)
			}
		})
	}
}

func TestProbeMarkerRetryDisarm(t *testing.T) {
	j := new(probeJournal)
	key := strings.Repeat("z", 32)
	markerWorker(t, j, key, "stop_time").refresh(t, 1, ResultSent)
	h := markerWorker(t, j, key)
	j.unavailable = true
	h.refresh(t, 0)
	if j.marker == "" || j.writes != 1 {
		t.Fatal("failed disarm changed durable state")
	}
	j.unavailable = false
	h.refresh(t, 0)
	if j.marker != "" || j.writes != 2 {
		t.Fatal("refresh must retry failed disarm")
	}
	markerWorker(t, j, key, "stop_time").refresh(t, 1, ResultSent)
}
