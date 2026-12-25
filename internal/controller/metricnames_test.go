package controller

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/fwissem/opengpuaas/internal/notify"
)

var descName = regexp.MustCompile(`fqName: "([^"]+)"`)

// TestMetricNames checks that MetricNames lists exactly the series of the
// metrics the controller registers, so that the dashboard check
// (internal/portal) sees every name and no other.
func TestMetricNames(t *testing.T) {
	collectors := []prometheus.Collector{poolDevices, cardRemainingRatio, placements, requestsRejected, queueLength,
		fullCardOnlyCards, expiryPodsStopped, expiryPodsForceStopped, expiryDeleted, idleReleased, reclaims, staleConsumersPruned, claimsOrphaned, refusedDeleted, poolInfo,
		cardsUnhealthy, cardHealthTransitions, cardsInMaintenance, stateMetrics,
		activitySourceUp, activitySourceInfo, activityPolls, activityDevicesUnmatched, nodesWithoutDevices, poolNodesWithDevicePluginGPUs,
		billingHoldNotRecorded, billingStoreUnwritable, billingLedgerReady, billingUpdateErrors, billingClockDifference,
		billingMetrics, billingRecordWrites, billingWriteFailures, billingRecordsRetired, billingOrphansClosed, billingSplitsExhausted,
		requestsRejectedByPool, requestsWaited, demandMetrics, waitlistMetrics, historyWrites, historyBytes, reconcileConflicts, requestsHeld, poolRequestsHeld,
		policyParamsPresent, unmanagedNodesReadFailures}
	collectors = append(collectors, notify.Collectors()...)
	var want []string
	for _, c := range collectors {
		ch := make(chan *prometheus.Desc, 64) // Describe blocks on a full channel
		c.Describe(ch)
		close(ch)
		for d := range ch {
			m := descName.FindStringSubmatch(d.String())
			if m == nil {
				t.Fatalf("no name in %s", d)
			}
			want = append(want, m[1])
		}
	}
	for _, s := range []string{"_bucket", "_sum", "_count"} {
		want = append(want, metricTimeToReserved+s, metricActivityPollDuration+s)
	}
	got := MetricNames()
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("MetricNames() = %v, want %v", got, want)
	}

	// Every opengpuaas_ family the registry serves is listed.
	for name, f := range gather(t) {
		if f.GetType() == dto.MetricType_HISTOGRAM {
			name += "_bucket"
		}
		if strings.HasPrefix(name, "opengpuaas_") && !slices.Contains(got, name) {
			t.Errorf("registered metric %s is not in MetricNames", name)
		}
	}
}
