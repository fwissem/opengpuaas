package e2e

// No build tag: make test-unit runs this pure helper's test without a
// cluster; the e2e build uses it in waitPoolBFree.

import (
	"slices"
	"strings"
	"testing"
)

// foreignHolders returns the holders of the second pool, as
// "namespace/claim=device", whose namespace is not one of the suite's:
// waiting does not free those, so the scenario fails at once.
func foreignHolders(held []string, suiteNamespaces map[string]bool) []string {
	var foreign []string
	for _, h := range held {
		ns, _, _ := strings.Cut(h, "/")
		if !suiteNamespaces[ns] {
			foreign = append(foreign, h)
		}
	}
	return foreign
}

func TestForeignHolders(t *testing.T) {
	suite := map[string]bool{"size-nocap-1a2b3c4d": true, "e2e-health-free-0f0f0f0f": true}
	tests := []struct {
		name     string
		held     []string
		expected []string
	}{
		{name: "pool free", held: nil, expected: nil},
		{
			name:     "only the suite's own holders",
			held:     []string{"size-nocap-1a2b3c4d/gpur-e2e-40-a=gpu-0-mig-0", "e2e-health-free-0f0f0f0f/gpur-x=gpu-0"},
			expected: nil,
		},
		{
			name:     "a demo assignment",
			held:     []string{"demo/gpur-notebook=gpu-0-mig-1", "size-nocap-1a2b3c4d/gpur-e2e-40-a=gpu-0-mig-0"},
			expected: []string{"demo/gpur-notebook=gpu-0-mig-1"},
		},
		{
			name:     "a namespace whose name only starts like a suite one",
			held:     []string{"size-nocap-1a2b3c4d-old/gpur-a=gpu-0"},
			expected: []string{"size-nocap-1a2b3c4d-old/gpur-a=gpu-0"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := foreignHolders(tt.held, suite)
			if !slices.Equal(got, tt.expected) {
				t.Errorf("foreignHolders(%v) = %v, want %v", tt.held, got, tt.expected)
			}
		})
	}
}
