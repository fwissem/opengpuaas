package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/fwissem/opengpuaas/internal/demand"
)

// The demand figures for capacity planning (docs/architecture.md, section 5,
// "Demand figures"). Pools are the configured ones, reasons the fixed set of
// refusalReasons, windows demand.Windows. The time from creation to Reserved
// is metricTimeToReserved.
const (
	metricRequestsRejectedByPool = "opengpuaas_requests_rejected_by_pool_total"
	metricRequestsWaited         = "opengpuaas_requests_waited_total"
	metricRequestsWaiting        = "opengpuaas_requests_waiting"
	metricPoolInUsePeak          = "opengpuaas_pool_devices_in_use_peak"
	metricPoolFullSeconds        = "opengpuaas_pool_full_seconds_total"
)

var (
	requestsRejectedByPool = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricRequestsRejectedByPool,
		Help: "Requests of a GPU pool refused or held back by the controller for another reason than capacity, by reason, counted when the reason is first reported. Waits for capacity are " + metricRequestsWaited + ".",
	}, []string{"pool", "reason"})
	requestsWaited = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricRequestsWaited,
		Help: "Requests of a GPU pool that started to wait for capacity (reason NoCapacity: no free device of their size).",
	}, []string{"pool"})

	requestsWaitingDesc = prometheus.NewDesc(metricRequestsWaiting,
		"Requests of a GPU pool waiting for capacity (reason NoCapacity or Queued) at the controller's last look at the pool.",
		[]string{"pool"}, nil)
	poolInUsePeakDesc = prometheus.NewDesc(metricPoolInUsePeak,
		"The most devices of a GPU pool held by reservations at one time over the window (1h, 24h, 7d), counted by the minute "+
			"in the leader controller's memory: a restart starts from nothing.",
		[]string{"pool", "window"}, nil)
	poolFullSecondsDesc = prometheus.NewDesc(metricPoolFullSeconds,
		"Seconds a GPU pool had no free device of any size it offers, since the leader controller started.",
		[]string{"pool"}, nil)

	demandMetrics = &demandCollector{tracker: demandFigures.Load}
)

func init() {
	metrics.Registry.MustRegister(requestsRejectedByPool, requestsWaited, demandMetrics)
}

// demandCollector serves the figures of the pools the tracker has sampled:
// none before the first sample, none on a replica that is not the leader.
type demandCollector struct {
	tracker func() *demand.Tracker
}

// Describe implements prometheus.Collector.
func (c *demandCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- requestsWaitingDesc
	ch <- poolInUsePeakDesc
	ch <- poolFullSecondsDesc
}

// Collect implements prometheus.Collector.
func (c *demandCollector) Collect(ch chan<- prometheus.Metric) {
	t := c.tracker()
	for _, p := range t.Pools() {
		g, ok := t.Gauges(p)
		if !ok {
			continue
		}
		ch <- prometheus.MustNewConstMetric(requestsWaitingDesc, prometheus.GaugeValue, float64(g.Waiting), p)
		for i, w := range demand.Windows() {
			ch <- prometheus.MustNewConstMetric(poolInUsePeakDesc, prometheus.GaugeValue, float64(g.Peak[i]), p, w.Name)
		}
		ch <- prometheus.MustNewConstMetric(poolFullSecondsDesc, prometheus.CounterValue, g.FullSecondsTotal, p)
	}
}
