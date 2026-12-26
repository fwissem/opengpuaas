package notify

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReservationNoticeAcceptsRoutingNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ team, pool string }{
		{"data_science", "Training GPUs"},
		{"team_1", "A100 / training"},
		{"team-two", "A100, slices"},
		{"team.three", "R&D pool"},
		{"team_2.alpha-beta", "A100 80 GB (2+1) / R&D, slices"},
		{"team-a", "Team's A100"},
		{"team-a", "Team\u2019s A100"},
		{"team-a", "Prod: A100"},
		{"team-a", "A100 #2"},
		{"team-a", "A100 [prod]"},
		{"team-a", "A100 [prod] (2+1)"},
		{"team-a", "A100 \u2013 prod \u2014 slices"},
	} {
		for _, kind := range []string{"expiry_soon", "stop_time", "request_served", "idle_warning"} {
			e := reservationPayloadFixture(kind)
			e.Team, e.Pool = tc.team, tc.pool
			body, err := e.body()
			if err != nil {
				t.Errorf("valid routing names refused for %s: %v", kind, err)
				continue
			}
			var decoded reservationPayload
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Fatal("notice was not JSON")
			}
			if decoded.Team != e.Team || decoded.Pool != e.Pool || decoded.Event != kind || decoded.ID != e.ID() {
				t.Error("routing identity or delivery identity changed")
			}
			if !strings.Contains(decoded.Text, "for team "+e.Team+" in pool "+e.Pool+" ") {
				t.Error("plain sentence changed the routing names")
			}
			if strings.Contains(string(body), e.Cause) || len(body) > maxBody {
				t.Error("notice exposed private cause or exceeded its body bound")
			}
		}
	}
}

func TestReservationNoticeNamesStillRefuseInjection(t *testing.T) {
	t.Parallel()
	unsafe := []struct{ name, label string }{
		{"direct mention", "@everyone"},
		{"channel mention", "<!channel>"},
		{"angle brackets", "<script>run</script>"},
		{"markdown link", "[pool](https://example.invalid)"},
		{"markdown code", "`pool`"},
		{"markdown image", "![pool](x)"},
		{"encoded mention", "&#64;everyone"},
		{"percent encoded mention", "%40everyone"},
		{"line break", "pool\r\nnext"},
		{"tab", "pool\tcopy"},
		{"zero width", "pool\u200bcopy"},
		{"bidi control", "pool\u202ecopy"},
		{"escape", "pool\x1bcopy"},
		{"invalid UTF-8", "pool\xffcopy"},
		{"JSON quote", `pool","event":"test`},
		{"backslash", `pool\mention`},
		{"link", "https://example.invalid"},
		{"markdown link after text", "pool [here](example.invalid)"},
		{"markdown emphasis", "**pool**"},
	}
	for _, tc := range unsafe {
		t.Run(tc.name, func(t *testing.T) {
			for _, team := range []bool{false, true} {
				e := reservationPayloadFixture("expiry_soon")
				if team {
					e.Team = tc.label
				} else {
					e.Pool = tc.label
				}
				body, err := e.body()
				if err == nil || len(body) != 0 {
					t.Fatalf("unsafe label yielded a sendable notice, team=%v", team)
				}
				// The administrator must learn which name to change, and the
				// name itself must not reach the log or the event.
				want := "pool name"
				if team {
					want = "team name"
				}
				if !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), tc.label) {
					t.Errorf("error %q, want it to say the %s without repeating it", err, want)
				}
			}
		})
	}
}
