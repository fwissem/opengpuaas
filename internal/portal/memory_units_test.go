package portal

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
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
		{ptrQty("9728Mi"), "9.5 GB"},
		{ptrQty("1536Mi"), "1.5 GB"},
	} {
		if got := gbText(c.in); got != c.want {
			t.Errorf("gbText(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func ptrQty(s string) *resource.Quantity { q := resource.MustParse(s); return &q }
