package portal

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func TestDemandText(t *testing.T) {
	tests := []struct {
		name string
		in   *v1alpha1.GPUPoolDemand
		want string
	}{
		{"no block", nil, "no figures from the controller yet."},
		{"quiet", &v1alpha1.GPUPoolDemand{}, "none refused, none waiting now, peak 0 devices in use, never full."},
		{"busy", &v1alpha1.GPUPoolDemand{
			Refused24h: []v1alpha1.DemandReasonCount{
				{Reason: v1alpha1.ReasonOverQuota, Count: 2}, {Reason: v1alpha1.ReasonPoolNotOpen, Count: 1},
			},
			Waiting: 1, PeakInUse24h: 4, FullSeconds24h: 6*3600 + 5*60 + 7,
		}, "3 refused (OverQuota 2, PoolNotOpen 1), 1 waiting now, peak 4 devices in use, full 6 h 5 min."},
		{"one device, under a minute full", &v1alpha1.GPUPoolDemand{PeakInUse24h: 1, FullSeconds24h: 20},
			"none refused, none waiting now, peak 1 device in use, full less than 1 min."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := demandText(tt.in); got != tt.want {
				t.Errorf("demandText = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestAdminPoolsPageShowsTheDemandRow: each pool's card carries one Demand
// line from its GPUPool's status.demand, with "last 24 h" and the link to
// the guide; the pools table gains no column.
func TestAdminPoolsPageShowsTheDemandRow(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuPools[0].Status.Demand = &v1alpha1.GPUPoolDemand{
		Refused24h: []v1alpha1.DemandReasonCount{{Reason: v1alpha1.ReasonOverQuota, Count: 2}},
		Waiting:    1, PeakInUse24h: 3, FullSeconds24h: 3600,
	}
	body := s.do("GET", "/admin/pools", "root").Body.String()
	a := poolSection(body, s.kube.gpuPools[0].Name)
	for _, want := range []string{
		`Demand, last 24 h`,
		`2 refused (OverQuota 2), 1 waiting now, peak 3 devices in use, full 1 h.`,
		`<a href="/admin/guide#demand-figures">How this works</a>`,
	} {
		if !strings.Contains(a, want) {
			t.Errorf("the card of %s lacks %q:\n%s", s.kube.gpuPools[0].Name, want, a)
		}
	}
	if b := poolSection(body, s.kube.gpuPools[1].Name); !strings.Contains(b, "no figures from the controller yet.") {
		t.Errorf("the card of a pool without status.demand does not say so:\n%s", b)
	}

	// Figures kept for less than a day say since when, as a local time.
	since := s.clk.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	s.kube.gpuPools[1].Status.Demand = &v1alpha1.GPUPoolDemand{Since: metav1.NewTime(since)}
	b := poolSection(s.do("GET", "/admin/pools", "root").Body.String(), s.kube.gpuPools[1].Name)
	if !strings.Contains(b, `Demand, since <time datetime="`+since.Format(time.RFC3339)+`"`) || strings.Contains(b, "last 24 h") {
		t.Errorf("the card of a pool whose figures start 2 h ago does not say since when:\n%s", b)
	}
	_, table, _ := strings.Cut(body, `id="pool-list"`)
	table, _, _ = strings.Cut(table, "</table>")
	if strings.Contains(table, "Demand") {
		t.Error("the pools table has a Demand column")
	}
}
