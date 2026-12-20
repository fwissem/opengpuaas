package portal

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/internal/pools"
)

// TestGBTextUsesTheInventoryUnit: a quantity that is not a whole number of
// GB is written as Inventory writes it ("9.5 GB"), never as the raw
// quantity ("9728Mi"), so that "used of limit" never mixes units.
func TestGBTextUsesTheInventoryUnit(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in   *resource.Quantity
		want string
	}{
		{nil, "no limit"},
		{ptrQty("80Gi"), "80 GB"},
		{ptrQty("9728Mi"), "9.5" + nbsp + "GB"},
		{ptrQty("1536Mi"), "1.5" + nbsp + "GB"},
		{ptrQty("10752Mi"), "10.5" + nbsp + "GB"},
		{ptrQty("10496Mi"), "10.25" + nbsp + "GB"},
		{ptrQty("-1536Mi"), "-1.5" + nbsp + "GB"},
	} {
		if got := gbText(c.in); got != c.want {
			t.Errorf("gbText(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func ptrQty(s string) *resource.Quantity { q := resource.MustParse(s); return &q }

// TestPoolChipNoDeviceIsNotFull: a pool that publishes no device (a card in
// MIG mode) reads "No device detected"; "Full" stays for devices all in use.
func TestPoolChipNoDeviceIsNotFull(t *testing.T) {
	t.Parallel()
	_, free, class, _ := poolWords(pools.Pool{}, PoolView{})
	if free != "No device detected" || class != "" {
		t.Errorf("no device: chip %q class %q, want %q with no alarm class", free, class, "No device detected")
	}
	_, free, _, _ = poolWords(pools.Pool{}, PoolView{Sizes: []SizeView{{Memory: "20Gi", Total: 2, Free: 0}}})
	if free != "Full" {
		t.Errorf("devices all in use: chip %q, want Full", free)
	}
}
