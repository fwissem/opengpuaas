package pools

import (
	"testing"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

func TestHealthText(t *testing.T) {
	t.Parallel()
	for h, want := range map[inventory.Health]string{
		inventory.HealthOK:           "",
		inventory.HealthMemoryErrors: "memory errors",
		inventory.HealthOffBus:       "off the bus",
		inventory.HealthOther:        "a fault the driver reports",
		inventory.HealthGone:         "no longer published",
		"Something":                  "a fault the driver reports",
	} {
		if got := HealthText(h); got != want {
			t.Errorf("HealthText(%q) = %q, want %q", h, got, want)
		}
	}
}
