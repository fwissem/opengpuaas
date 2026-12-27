package notify

import "testing"

// The existing scheduled fixture is covered by TestWebhookPayloadMinimal.
// Keep the two remaining maintenance payloads byte-compatible with 0.2.
func TestLegacyMaintenancePayloads(t *testing.T) {
	for _, tc := range []struct {
		kind, event, text string
	}{
		{EventStarted, "started", "Card GPU-1234 of pool gpu-a.example.com (node worker-1) has been in maintenance since 2026-12-20T08:00:00Z; 3 reservations of teams alpha, beta still run on it."},
		{EventCleared, "cleared", "Card GPU-1234 of pool gpu-a.example.com (node worker-1) is no longer in maintenance from 2026-12-20T08:00:00Z: the entry was removed."},
	} {
		t.Run(tc.event, func(t *testing.T) {
			e := testEvent()
			e.Kind = tc.kind
			got, err := e.body()
			if err != nil {
				t.Fatal(err)
			}
			want := `{"version":"v1","id":"` + e.ID() + `","event":"` + tc.event + `","pool":"gpu-a.example.com","card":"GPU-1234","node":"worker-1",` +
				`"from":"2026-12-20T08:00:00Z","reservations":3,"teams":["alpha","beta"],"text":"` + tc.text + `"}`
			if string(got) != want {
				t.Error("maintenance payload changed from the 0.2 contract")
			}
		})
	}
}
