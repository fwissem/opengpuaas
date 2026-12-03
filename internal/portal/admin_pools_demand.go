package portal

import (
	"strconv"
	"strings"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// demandText writes a pool's demand figures of the last 24 hours as the
// controller published them in status.demand; the portal computes nothing.
func demandText(d *v1alpha1.GPUPoolDemand) string {
	if d == nil {
		return "no figures from the controller yet."
	}
	var total int32
	parts := make([]string, 0, len(d.Refused24h))
	for _, r := range d.Refused24h {
		total += r.Count
		parts = append(parts, r.Reason+" "+strconv.Itoa(int(r.Count)))
	}
	refused := "none refused"
	if total > 0 {
		refused = strconv.Itoa(int(total)) + " refused (" + strings.Join(parts, ", ") + ")"
	}
	waiting := "none waiting now"
	if d.Waiting > 0 {
		waiting = strconv.Itoa(int(d.Waiting)) + " waiting now"
	}
	devices := " devices"
	if d.PeakInUse24h == 1 {
		devices = " device"
	}
	full := "never full"
	if d.FullSeconds24h > 0 {
		full = "full " + leftText(time.Duration(d.FullSeconds24h)*time.Second)
	}
	return refused + ", " + waiting + ", peak " + strconv.Itoa(int(d.PeakInUse24h)) + devices + " in use, " + full + "."
}
