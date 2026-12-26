package notify

import (
	"context"
	"strings"
	"testing"
)

// The cached event list and mounted files still match. Only a fresh policy
// check can observe the administrator opting out during the retry delay.
func TestProbeRetryStopsOnLiveOptOut(t *testing.T) {
	journal := new(probeJournal)
	h := markerWorker(t, journal, strings.Repeat("a", 32), "idle_warning")
	h.fail = true // The fake transport records each attempt and returns a retryable error.
	begin := h.n.testHooks.Begin
	refused := false
	h.n.testHooks.Begin = func(ctx context.Context, uid string) (func(context.Context, string), bool) {
		if uid != "policy-a" {
			t.Fatal("retry lost the original policy identity")
		}
		if len(h.ids) > 0 {
			refused = true
			return nil, false
		}
		return begin(ctx, uid)
	}
	h.n.refresh(t.Context())
	if !refused || len(h.ids) != 1 {
		t.Error("a live opt-out must stop retries despite unchanged cached settings")
	}
	if journal.calls != 1 || journal.writes != 1 || journal.marker != wantProbeMarker(t, h) {
		t.Error("a canceled retry must retain the single durable claim")
	}
	if len(h.results) != 0 || len(h.failures.list()) != 0 {
		t.Error("a canceled retry must not publish a stale result or pool warning")
	}
}
