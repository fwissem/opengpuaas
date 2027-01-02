package billing

import "testing"

func TestParseWeight(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want Weight
		ok   bool
		out  string // String of the parsed weight
	}{
		{"0", 0, true, "0"},
		{"0.5", 500_000, true, "0.5"},
		{"10", 10_000_000, true, "10"},
		{"1.25", 1_250_000, true, "1.25"},
		{"0.000001", 1, true, "0.000001"},
		{"1.100000", 1_100_000, true, "1.1"},
		{"999999999.999999", 999_999_999_999_999, true, "999999999.999999"},
		{"1000000000", 0, false, ""},
		{"0.0000001", 0, false, ""},
		{"01", 0, false, ""},
		{".5", 0, false, ""},
		{"5.", 0, false, ""},
		{"-1", 0, false, ""},
		{"+1", 0, false, ""},
		{"1e3", 0, false, ""},
		{"1,5", 0, false, ""},
		{" 1", 0, false, ""},
		{"", 0, false, ""},
	} {
		t.Run(tc.in, func(t *testing.T) {
			got, err := ParseWeight(tc.in)
			if (err == nil) != tc.ok {
				t.Fatalf("ParseWeight(%q) error = %v, want ok %v", tc.in, err, tc.ok)
			}
			if !tc.ok {
				return
			}
			if got != tc.want || got.String() != tc.out {
				t.Errorf("ParseWeight(%q) = %d (%q), want %d (%q)", tc.in, got, got.String(), tc.want, tc.out)
			}
		})
	}
}
