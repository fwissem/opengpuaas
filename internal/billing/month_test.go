package billing

import (
	"testing"
	"time"
)

func TestParseMonth(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want Month
		ok   bool
	}{
		{"2026-12", Month{2026, time.December}, true},
		{"2027-01", Month{2027, time.January}, true},
		{"0001-09", Month{1, time.September}, true},
		{"2026-13", Month{}, false},
		{"2026-00", Month{}, false},
		{"2026-1", Month{}, false},
		{"26-12", Month{}, false},
		{"2026-12-01", Month{}, false},
		{" 2026-12", Month{}, false},
		{"2026/12", Month{}, false},
		{"", Month{}, false},
	} {
		t.Run(tc.in, func(t *testing.T) {
			got, err := ParseMonth(tc.in)
			if (err == nil) != tc.ok {
				t.Fatalf("ParseMonth(%q) error = %v, want ok %v", tc.in, err, tc.ok)
			}
			if tc.ok && got != tc.want {
				t.Errorf("ParseMonth(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestMonthBounds(t *testing.T) {
	// 1 Dec 00:30 in UTC+2 is still 30 Nov in UTC.
	m := MonthOf(time.Date(2026, time.December, 1, 0, 30, 0, 0, time.FixedZone("east", 2*3600)))
	if m != (Month{2026, time.November}) {
		t.Fatalf("MonthOf = %v, want 2026-11", m)
	}
	if got, want := m.Start(), time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC); !got.Equal(want) || got.Location() != time.UTC {
		t.Errorf("Start = %v, want %v", got, want)
	}
	if got, want := m.End(), time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("End = %v, want %v", got, want)
	}
	if got := (Month{2027, time.January}).Prev(); got != (Month{2026, time.December}) {
		t.Errorf("Prev of 2027-01 = %v", got)
	}
	if got := (Month{2026, time.December}).String(); got != "2026-12" {
		t.Errorf("String = %q", got)
	}
}

// TestParsePauseWhileCardUnhealthy (decision 85): absent is false, today's
// billing; anything but true or false is refused.
func TestParsePauseWhileCardUnhealthy(t *testing.T) {
	for in, want := range map[string]bool{"": false, "false": false, "true": true} {
		if got, err := ParsePauseWhileCardUnhealthy(in); err != nil || got != want {
			t.Errorf("%q: got %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"True", "yes", "on", "1", " true"} {
		if _, err := ParsePauseWhileCardUnhealthy(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
	if ParamPauseWhileCardUnhealthy != "billingPauseWhileCardUnhealthy" {
		t.Error("the key changed")
	}
}
