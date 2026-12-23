package billing

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestSeenDiscounts: the dates of a GPUTeam that is gone stay, up to an end at
// the time by which it surely went, and those of a new one count from its
// first, though the end is later: a clock was ahead.
func TestSeenDiscounts(t *testing.T) {
	h := discountHour
	var seen SeenDiscounts
	for _, step := range []struct {
		name string
		live []v1alpha1.AppliedTeamDiscount // nil: no GPUTeam
		end  float64                        // 0: not known
		want []string                       // "percent@hour"
	}{
		{"one there", []v1alpha1.AppliedTeamDiscount{off("20", h(1)), off("50", h(3)), off("90", h(9))}, 0, []string{"20@1", "50@3", "90@9"}},
		{"gone, nobody knows when", nil, 0, []string{"20@1", "50@3", "90@9"}},
		{"by 6 at the latest", nil, 6, []string{"20@1", "50@3", "0@6"}},
		{"later it ended no later", nil, 8, []string{"20@1", "50@3", "0@6"}},
		{"a new one without a discount yet", []v1alpha1.AppliedTeamDiscount{}, 8, []string{"20@1", "50@3", "0@6"}},
		{"its first date is before that end", []v1alpha1.AppliedTeamDiscount{off("10", h(5))}, 0, []string{"20@1", "50@3", "10@5"}},
		{"gone too", nil, 7, []string{"20@1", "50@3", "10@5", "0@7"}},
	} {
		tariff := &Tariff{}
		tariff.SetDiscounts("red", time.Time{}, step.live)
		seen.Complete(tariff, "red", step.live != nil, func() time.Time {
			if step.end == 0 {
				return time.Time{}
			}
			return h(step.end)
		})
		var got []string
		for _, d := range tariff.discounts["red"] {
			got = append(got, fmt.Sprintf("%s@%g", d.Percent, d.From.Sub(t0).Hours()))
		}
		if !slices.Equal(got, step.want) {
			t.Errorf("%s: %q, want %q", step.name, got, step.want)
		}
	}
}
