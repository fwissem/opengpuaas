package notify

import (
	"bytes"
	"encoding/json"
	"maps"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Cause is private input for deduplication, never routing or display data.
// Maintenance fields are deliberately populated to detect accidental reuse.
func reservationPayloadFixture(kind string) Event {
	return Event{
		Kind: kind, Team: "alpha", Pool: "Training GPUs",
		From:  time.Date(2026, time.December, 20, 10, 0, 0, 0, time.FixedZone("local", 2*60*60)),
		Cause: "fixture-private-reservation-uid/marker-1", PolicyUID: "policy-a",
		Card: "private-card", Node: "private-node", Reservations: 937,
		Teams: []string{"private-namespace", "private-user", "private-reservation"},
	}
}

func TestReservationPayloadAllowlist(t *testing.T) {
	t.Parallel()
	const when = "2026-12-20T08:00:00Z"
	opaque := regexp.MustCompile("^[0-9a-f]{64}$")
	seen := make(map[string]bool)
	for _, tc := range []struct{ kind, text string }{
		{"expiry_soon", "A reservation for team alpha in pool Training GPUs ends soon at " + when + "."},
		{"stop_time", "A reservation for team alpha in pool Training GPUs reached its stop time at " + when + "."},
		{"request_served", "A waiting request for team alpha in pool Training GPUs received a GPU at " + when + "."},
		{"idle_warning", "A reservation for team alpha in pool Training GPUs was flagged: no GPU use seen since " + when + "."},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			e := reservationPayloadFixture(tc.kind)
			id := e.ID()
			if !opaque.MatchString(id) || seen[id] {
				t.Fatal("delivery ID is not opaque and distinct per event")
			}
			seen[id] = true
			body, err := e.body()
			if err != nil || len(body) > 16<<10 {
				t.Fatal("valid event must fit the 16 KiB wire limit")
			}
			if !json.Valid(body) {
				t.Fatal("invalid reservation JSON")
			}
			dec := json.NewDecoder(bytes.NewReader(body))
			if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
				t.Fatal("expected JSON object")
			}
			got := make(map[string]any)
			for dec.More() {
				tok, err := dec.Token()
				key, ok := tok.(string)
				if !ok || err != nil {
					t.Fatal("invalid field name")
				}
				if _, duplicate := got[key]; duplicate {
					t.Fatal("duplicate field")
				}
				var value any
				if dec.Decode(&value) != nil {
					t.Fatal("invalid field value")
				}
				got[key] = value
			}
			want := map[string]any{"version": "v1", "id": id, "event": tc.kind, "team": "alpha", "pool": "Training GPUs", "when": when, "count": float64(1), "text": tc.text}
			if len(got) != len(want) {
				t.Fatal("reservation payload key set changed")
			}
			for key, value := range want {
				if got[key] != value {
					t.Errorf("unexpected or absent %s", key)
				}
			}
			retry := reservationPayloadFixture(tc.kind)
			retry.From = retry.From.UTC()
			again, err := retry.body()
			if err != nil || retry.ID() != id || !bytes.Equal(body, again) {
				t.Error("retry changed the signed body or delivery ID")
			}
			// Neither another reservation in the same second nor a new marker on
			// the same reservation may be suppressed as a retry.
			for _, cause := range []string{"fixture-other-reservation-uid/marker-1", "fixture-private-reservation-uid/marker-2"} {
				other := e
				other.Cause = cause
				next := other.ID()
				if !opaque.MatchString(next) || seen[next] {
					t.Fatal("distinct cause reused a delivery ID")
				}
				seen[next] = true
				raw, err := other.body()
				var fields map[string]any
				if err != nil || json.Unmarshal(raw, &fields) != nil || fields["id"] != next {
					t.Fatal("changed cause did not produce its own signed ID")
				}
				fields["id"] = id
				if !maps.Equal(fields, want) {
					t.Fatal("private cause affected public fields other than the ID")
				}
			}
		})
	}
}

func TestReservationPayloadRefusesUnsafeInput(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*Event){
		"missing cause": func(e *Event) { e.Cause = "" },
		"unknown kind":  func(e *Event) { e.Kind = "unregistered" },
		"budget":        func(e *Event) { e.Kind = "budget80" },
		"line break":    func(e *Event) { e.Pool = "pool\r\nnext" },
		"bidi":          func(e *Event) { e.Pool = "pool\u202eabc" },
		"mention":       func(e *Event) { e.Team = "@everyone" },
		"markup":        func(e *Event) { e.Pool = "<script>example</script>" },
		"oversized":     func(e *Event) { e.Pool = strings.Repeat("x", 16<<10) },
	} {
		t.Run(name, func(t *testing.T) {
			e := reservationPayloadFixture("expiry_soon")
			change(&e)
			if raw, err := e.body(); err == nil || len(raw) != 0 {
				t.Fatal("invalid input must not yield a sendable body")
			}
		})
	}
}

// Existing maintenance body goldens use e.ID() in their expected JSON.
// Pin the original IDs independently so an algorithm change cannot pass both.
func TestMaintenanceDeliveryIDCompatibility(t *testing.T) {
	t.Parallel()
	for kind, want := range map[string]string{
		EventScheduled: "e978cfa330f13464158d805383a1bde97feb74122f6327384226587d8b9a576a",
		EventStarted:   "43482abc37892f3f046845b5c5194ea5a52aca4d625afda22d6f3d4653d9f1dd",
		EventCleared:   "8ff6a2d740f38f03f39008867d95d4e49f71e8bd8dc49d8efb5e1ad5d679abe2",
	} {
		e := testEvent()
		e.Kind = kind
		if e.ID() != want {
			t.Errorf("%s maintenance delivery ID changed", kind)
		}
	}
}
