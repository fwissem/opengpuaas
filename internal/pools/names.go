package pools

import (
	"fmt"
	"math"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// MemoryLabel writes a memory quantity as people say it: binary GiB written
// "GB", a whole number from 10 GiB up (rounded half up), one decimal below,
// without a trailing ".0". 80Gi is "80 GB", 4864Mi is "4.8 GB", 40192Mi is
// "39 GB". The exact quantity belongs in the details of a page.
func MemoryLabel(q resource.Quantity) string {
	g := float64(q.Value()) / (1 << 30)
	if tenths := math.Floor(g*10 + 0.5); g < 10 && tenths < 100 {
		return strings.TrimSuffix(fmt.Sprintf("%.1f", tenths/10), ".0") + " GB"
	}
	return fmt.Sprintf("%.0f GB", math.Floor(g+0.5))
}

// Title is the name shown for a pool: the display name, else the model with
// the memory every card has, else the model alone (the cards differ, or none
// has a size), else the pool's own name. cardMemory is nil or zero when the
// cards differ.
func Title(displayName, name, model string, cardMemory *resource.Quantity) string {
	switch {
	case displayName != "":
		return displayName
	case model == "":
		return name
	case cardMemory != nil && !cardMemory.IsZero():
		return model + " " + MemoryLabel(*cardMemory)
	}
	return model
}

// HealthText says why a card is unhealthy, in words, for the pages and the
// messages ("unhealthy: memory errors"); "" for a healthy card.
func HealthText(h inventory.Health) string {
	switch h {
	case inventory.HealthOK:
		return ""
	case inventory.HealthMemoryErrors:
		return "memory errors"
	case inventory.HealthOffBus:
		return "off the bus"
	case inventory.HealthGone:
		return "no longer published"
	}
	return "a fault the driver reports"
}
