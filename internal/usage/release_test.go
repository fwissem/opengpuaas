package usage

import "testing"

func TestReleaseAsked(t *testing.T) {
	for in, want := range map[string]bool{"On": true, "on": true, "Off": false, "": false, "true": false} {
		if got := ReleaseAsked(in); got != want {
			t.Errorf("ReleaseAsked(%q) = %v, want %v", in, got, want)
		}
	}
}
