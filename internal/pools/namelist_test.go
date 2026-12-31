package pools

import (
	"fmt"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
)

// manyNames are n names of the greatest length a DeviceClass may have.
func manyNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("%0253d", i)
	}
	return names
}

func TestNameList(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		names []string
		want  string
	}{
		{"none", nil, ""},
		{"one", []string{"a"}, "a"},
		{"all fit", []string{"a", "b", "c"}, "a, b, c"},
		{"one too long is left out, the next is not", []string{"a", strings.Repeat("x", maxListedNames), "b"}, "a, b, and 1 more"},
	} {
		if got := NameList(tc.names); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	names := manyNames(200)
	got := strings.Split(NameList(names), ", ")
	fit := len(got) - 1
	if fit < 10 || got[fit] != fmt.Sprintf("and %d more", len(names)-fit) {
		t.Fatalf("%d parts, the last %q", len(got), got[fit])
	}
	for i, name := range got[:fit] {
		if name != names[i] {
			t.Fatalf("name %d is %q, want it whole and in order", i, name)
		}
	}
}

// TestPoolBypassIsBounded: the status of a pool class takes 32,768 characters.
func TestPoolBypassIsBounded(t *testing.T) {
	t.Parallel()
	const driver = "gpu.nvidia.com"
	names := manyNames(200)
	open := BypassInput{Driver: driver}
	through := BypassInput{Driver: driver, Protected: names}
	for _, name := range names {
		open.Classes = append(open.Classes, class(name, "true"))
		through.Claims = append(through.Claims, resourcev1.ResourceClaim{Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{
			Requests: []resourcev1.DeviceRequest{{Name: "r", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: name}}},
		}}})
	}
	for name, in := range map[string]BypassInput{"unprotected classes": open, "claims through protected classes": through} {
		if got := PoolBypass(in); len(got) > 32768 || !strings.Contains(got, " more ") || !strings.Contains(got, names[0]) {
			t.Errorf("%s: %d characters: %.80s", name, len(got), got)
		}
	}
}
