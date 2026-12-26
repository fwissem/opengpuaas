package notify

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// TestHooks bridges the leader worker and the controller's local event recorder.
// Events returns an owned slice, the policy UID and readiness.
// Begin checks the observed UID and pins a result target. False denies
// dispatch. A nil callback with true permits delivery without reporting.
type TestHooks struct {
	Events func() ([]string, string, bool)
	Begin  func(context.Context, string) (func(context.Context, string), bool)
	// Claim atomically records an attempt for the observed policy UID.
	// Only true, nil permits sending. An empty marker requests disarm.
	Claim func(context.Context, string, string) (bool, error)
}

// SetTestHooks installs optional callbacks before starting the worker.
func (n *Notifier) SetTestHooks(h TestHooks) { n.testHooks = h }

// A worker-local comparison only. Never log, persist or transmit these digests.
type probeIdentity struct {
	policyUID string
	events    string
	files     [4]struct {
		present bool
		size    int
		digest  [sha256.Size]byte
	}
}

type probeSnapshot struct {
	id     probeIdentity
	cfg    *config
	absent bool
	marker string
}

// Kubernetes updates ..data before creating links for newly added keys.
// Read all four keys through that same generation, not the top-level links.
// Plain directories (including fixtures) have no ..data entry.
func (n *Notifier) readProbeSnapshot() (probeSnapshot, bool) {
	var snap probeSnapshot
	dir := n.dir
	projection := filepath.Join(dir, "..data")
	generation, statErr := os.Stat(projection)
	if statErr == nil {
		if !generation.IsDir() {
			return snap, false
		}
		dir = projection
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return snap, false
	}
	events, uid, ready := n.testHooks.Events()
	if !ready || uid == "" {
		return snap, false
	}
	for _, kind := range events {
		e := Event{Kind: kind}
		if !e.supported() || e.maintenance() {
			return snap, false
		}
	}
	slices.Sort(events)
	events = slices.Compact(events)
	snap.id.policyUID = uid
	snap.id.events = strings.Join(events, ",")
	files := make(map[string][]byte, 4)
	for i, key := range [...]string{keyURL, keyHMAC, keyBearerToken, keyCA} {
		data, present, err := readConfigKey(dir, key)
		if err != nil {
			return snap, false
		}
		if present {
			files[key] = data
			snap.id.files[i].present = true
			snap.id.files[i].size = len(data)
			snap.id.files[i].digest = sha256.Sum256(data)
		}
	}
	if generation != nil {
		now, err := os.Stat(projection)
		if err != nil || !os.SameFile(generation, now) {
			return snap, false
		}
	}
	c, err := parseConfig(func(key string) ([]byte, bool, error) {
		data, present := files[key]
		return data, present, nil
	})
	if c != nil && len(c.hmacKey) >= minHMACKey && len(events) > 0 {
		snap.marker = probeMarker(c.hmacKey, files, events)
	}
	snap.cfg = c
	snap.absent = errors.Is(err, errNotConfigured)
	return snap, true
}

// Defer unstable reads to the next worker refresh, including rotations
// in ordinary directories where the projection generation is unavailable.
func (n *Notifier) stableProbeSnapshot() (probeSnapshot, bool) {
	first, ok := n.readProbeSnapshot()
	if !ok {
		return probeSnapshot{}, false
	}
	second, ok := n.readProbeSnapshot()
	return second, ok && first.id == second.id
}

// probeMarker is private to the controller store. Frame each field so
// adjacent values cannot be confused and missing differs from present-empty.
// The key signs the marker but never enters its payload or the delivery ID.
func probeMarker(key []byte, files map[string][]byte, events []string) string {
	mac := hmac.New(sha256.New, key)
	frame := func(data []byte) {
		// readConfigKey bounds each value to maxFile.
		mac.Write(binary.BigEndian.AppendUint32(nil, uint32(len(data)))) //nolint:gosec // G115: bounded mounted keys or fixed event names
		mac.Write(data)
	}
	frame([]byte("opengpuaas/notification-test-marker/v1"))
	for _, name := range []string{keyURL, keyBearerToken, keyCA} {
		data, present := files[name]
		if !present {
			mac.Write([]byte{0})
			continue
		}
		mac.Write([]byte{1})
		frame(data)
	}
	mac.Write(binary.BigEndian.AppendUint32(nil, uint32(len(events)))) //nolint:gosec // G115: at most four distinct supported events
	for _, event := range events {
		frame([]byte(event))
	}
	return "v1:" + hex.EncodeToString(mac.Sum(nil))
}

// A valid configuration always consults the durable store, including after
// an uncertain write. Only invalid-configuration reports are deduplicated
// in memory. They must never displace a valid durable claim.
func (n *Notifier) observeProbe(ctx context.Context, s probeSnapshot) bool {
	if ctx.Err() != nil || n.testHooks.Claim == nil {
		return false
	}
	if s.id.events == "" {
		n.lastProbe = nil
		// Recheck every refresh so a failed disarm cannot poison the cache.
		_, _ = n.testHooks.Claim(ctx, s.id.policyUID, "")
		return false
	}
	if s.absent {
		n.lastProbe = nil
		return false
	}
	if s.cfg == nil || len(s.cfg.hmacKey) < minHMACKey {
		if n.lastProbe != nil && *n.lastProbe == s.id {
			return false
		}
		id := s.id
		n.lastProbe = &id
		return true
	}
	n.lastProbe = nil
	if s.marker == "" {
		return false
	}
	claimed, err := n.testHooks.Claim(ctx, s.id.policyUID, s.marker)
	return err == nil && claimed && ctx.Err() == nil
}

func (n *Notifier) refreshProbe(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	snap, ok := n.stableProbeSnapshot()
	if !ok {
		configured.Set(0)
		return
	}
	if snap.cfg == nil {
		configured.Set(0)
	} else {
		configured.Set(1)
	}
	if !n.observeProbe(ctx, snap) {
		return
	}
	finish, allowed := n.testHooks.Begin(ctx, snap.id.policyUID)
	if !allowed {
		return
	}
	// The claim and cache read may span a Secret rotation or administrator edit.
	// A stale or canceled attempt never rolls back its durable claim.
	current, ok := n.stableProbeSnapshot()
	if !ok || current.id != snap.id || ctx.Err() != nil {
		n.lastProbe = nil // No request attempted yet.
		return
	}
	result := n.sendProbe(ctx, current)
	if result == "" || ctx.Err() != nil {
		return
	}
	// Never attribute the previous configuration's result to a new one.
	current, ok = n.stableProbeSnapshot()
	if !ok || current.id != snap.id || ctx.Err() != nil {
		return
	}
	deliveries.WithLabelValues("test", result).Inc()
	if finish != nil {
		finish(ctx, result)
	}
}

// A test has no pool and never enters the maintenance failure path.
// The random delivery ID is unrelated to the configuration fingerprint.
func (n *Notifier) sendProbe(ctx context.Context, snap probeSnapshot) string {
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return ResultFailed
	}
	id := hex.EncodeToString(nonce[:])
	body, err := json.Marshal(struct {
		Version string `json:"version"`
		ID      string `json:"id"`
		Event   string `json:"event"`
		Text    string `json:"text"`
	}{Version: "v1", ID: id, Event: "test", Text: "OpenGPUaaS webhook test."})
	if err != nil || len(body) > maxBody {
		return ResultRefused
	}
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return ""
		}
		if snap.cfg == nil || len(snap.cfg.hmacKey) < minHMACKey {
			return ResultRefused
		}
		out, _, _ := n.post(ctx, snap.cfg, id, body)
		switch {
		case out == outcomeSent:
			return ResultSent
		case out == outcomeRefused:
			return ResultRefused
		case out != outcomeRetry || attempt >= len(n.waits):
			return ResultFailed
		}
		timer := time.NewTimer(n.waits[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return ""
		case <-timer.C:
		}
		next, ok := n.stableProbeSnapshot()
		if !ok || next.id != snap.id {
			return ""
		}
		// The cache may lag an opt-out. Recheck live permission while
		// keeping the original result target, claim and delivery ID.
		if _, allowed := n.testHooks.Begin(ctx, snap.id.policyUID); !allowed {
			return ""
		}
		snap = next
	}
}
