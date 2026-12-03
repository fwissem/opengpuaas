package controller

import (
	"context"
	"errors"
	"math/big"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The billing metrics (decision 16): computed at scrape time by the leader
// from its ledger, a copy of the record, so a restart rebuilds the same
// values. Each series carries the month, the current or the previous one
// (UTC); within its month a series only grows, as closed intervals never
// change and open ones grow with time. The labels are bounded: teams and
// organisations are namespace label values cluster administrators set,
// pools those the reservations of the two months held (--pools), the model
// the driver's product name, kind Timed or Lifetime, month two values. The
// level is in the record and the report only, not a label. With the
// organisation key off no series carries an organisation label at all.
const (
	metricBillingReservedGBHours   = "opengpuaas_billing_reserved_gb_hours_total"
	metricBillingReservedCardHours = "opengpuaas_billing_reserved_card_hours_total"
	metricBillingCostUnits         = "opengpuaas_billing_cost_units_total"
	metricBillingUnpricedGBHours   = "opengpuaas_billing_unpriced_gb_hours_total"
	metricBillingUsedGPUHours      = "opengpuaas_billing_used_gpu_hours_total"
	metricBillingNamespaceGBHours  = "opengpuaas_billing_namespace_reserved_gb_hours_total"
	metricBillingNamespaceCost     = "opengpuaas_billing_namespace_cost_units_total"
	metricBillingOpenIntervals     = "opengpuaas_billing_open_intervals"
	metricBillingRecords           = "opengpuaas_billing_records"
	metricBillingLedgerReady       = "opengpuaas_billing_ledger_ready"

	// Values of the state label of metricBillingRecords.
	recordsOpen  = "open"
	recordsEnded = "ended"
)

// billingTeamDescs are the descriptors of the series by team.
type billingTeamDescs struct{ gbHours, cardHours, cost, unpriced, used *prometheus.Desc }

func newBillingTeamDescs(org bool) billingTeamDescs {
	labels := []string{"team", "pool", "model", "kind", "month"}
	if org {
		labels = []string{"team", "organisation", "pool", "model", "kind", "month"}
	}
	d := func(name, help string) *prometheus.Desc { return prometheus.NewDesc(name, help, labels, nil) }
	return billingTeamDescs{
		gbHours: d(metricBillingReservedGBHours,
			"GPU memory reserved over the month, in GiB-hours, from the billing record: open intervals up to now. Month: the current and the previous one (UTC)."),
		cardHours: d(metricBillingReservedCardHours,
			"Whole cards reserved over the month, in card-hours, from the billing record. Whole-card reservations only."),
		cost: d(metricBillingCostUnits,
			"Cost units of the month (never money), over the intervals that had a price weight. No series while none had."),
		unpriced: d(metricBillingUnpricedGBHours,
			"The GiB-hours of the month that had no price weight: counted here, never as a cost of 0."),
		used: d(metricBillingUsedGPUHours,
			"GPU-hours of activity of the month's closed intervals, best effort (status.usage.gpuSeconds). Only with an activity source."),
	}
}

var (
	// The two descriptor sets share their names; the collector describes the
	// one with the organisation and serves the one the key in force picks.
	billingWithOrg = newBillingTeamDescs(true)
	billingNoOrg   = newBillingTeamDescs(false)

	billingNamespaceGBHoursDesc = prometheus.NewDesc(metricBillingNamespaceGBHours,
		"GPU memory reserved over the month by a namespace that has a team now, in GiB-hours, from the billing record. A namespace without a team has no series; the report keeps its figures.",
		[]string{"namespace", "pool", "month"}, nil)
	billingNamespaceCostDesc = prometheus.NewDesc(metricBillingNamespaceCost,
		"Cost units of the month of a namespace that has a team now, over the intervals that had a price weight.",
		[]string{"namespace", "pool", "month"}, nil)
	billingOpenIntervalsDesc = prometheus.NewDesc(metricBillingOpenIntervals,
		"Billing records with an open interval, by pool: reservations holding GPU memory or cards now.",
		[]string{"pool"}, nil)
	billingRecordsDesc = prometheus.NewDesc(metricBillingRecords,
		"GPUUsageRecord objects in the application namespace: not ended yet (state=open, the reservation lives) and ended (kept until the retention). Their sum is every record.",
		[]string{"state"}, nil)
	billingLedgerReadyDesc = prometheus.NewDesc(metricBillingLedgerReady,
		"1 once the leader has rebuilt its billing ledger from the records, else 0: no record is written and no billing figure served until then.",
		nil, nil)

	billingMetrics = &billingCollector{now: time.Now}
)

func init() {
	metrics.Registry.MustRegister(billingMetrics)
}

// billingSource is what the billing collector reads.
type billingSource struct {
	ledger *billing.Ledger
	// reader lists the namespaces with a team, for the namespace series.
	reader client.Reader
	keys   func() (teams.Keys, bool)
	// elected is closed once this replica leads; the ledger is the leader's.
	elected <-chan struct{}
	// pools have an open-intervals series each, 0 when none.
	pools []string
	// used: an activity source runs (--activity-source).
	used bool
	// count counts the records not ended and ended (CRStore.Count).
	count func(context.Context) (open, ended int, err error)
}

// billingCollector serves the billing metrics at scrape time.
type billingCollector struct {
	mu  sync.RWMutex
	src *billingSource
	now func() time.Time
}

func (c *billingCollector) setSource(src *billingSource) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.src = src
}

// Describe implements prometheus.Collector.
func (c *billingCollector) Describe(ch chan<- *prometheus.Desc) {
	d := billingWithOrg
	for _, desc := range []*prometheus.Desc{d.gbHours, d.cardHours, d.cost, d.unpriced, d.used,
		billingNamespaceGBHoursDesc, billingNamespaceCostDesc, billingOpenIntervalsDesc, billingRecordsDesc, billingLedgerReadyDesc} {
		ch <- desc
	}
}

// Collect implements prometheus.Collector: nothing without billing or off the
// leader; only the ledger's readiness until it is rebuilt. A failed read is
// logged and serves what was computed before it.
func (c *billingCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	src, now := c.src, c.now()
	c.mu.RUnlock()
	if src == nil {
		return
	}
	select {
	case <-src.elected:
	default:
		return
	}
	if !src.ledger.Ready() {
		ch <- prometheus.MustNewConstMetric(billingLedgerReadyDesc, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(billingLedgerReadyDesc, prometheus.GaugeValue, 1)
	ctx, cancel := context.WithTimeout(context.Background(), collectTimeout)
	defer cancel()
	if err := collectBilling(ctx, src, now, ch); err != nil {
		logf.Log.WithName("metrics").Error(err, "collect the billing metrics")
	}
}

func collectBilling(ctx context.Context, src *billingSource, now time.Time, ch chan<- prometheus.Metric) error {
	counter := func(d *prometheus.Desc, v *big.Rat, labels ...string) {
		f, _ := v.Float64()
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, f, labels...)
	}
	gauge := func(d *prometheus.Desc, v int, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, float64(v), labels...)
	}

	open := map[string]int{}
	for _, p := range src.pools {
		open[p] = 0
	}
	for p, n := range src.ledger.Open() {
		open[p] = n
	}
	for p, n := range open {
		gauge(billingOpenIntervalsDesc, n, p)
	}
	var errs []error
	if notEnded, ended, err := src.count(ctx); err != nil {
		errs = append(errs, err)
	} else {
		gauge(billingRecordsDesc, notEnded, recordsOpen)
		gauge(billingRecordsDesc, ended, recordsEnded)
	}

	// Until the keys are known, whether an organisation label may be shown
	// is not: no figure is served.
	keys, known := src.keys()
	if !known {
		return errors.Join(errs...)
	}
	withOrg := keys.Org != ""
	d := billingNoOrg
	if withOrg {
		d = billingWithOrg
	}
	byTeam := func(k billing.Key) billing.Key {
		out := billing.Key{Team: k.Team, Pool: k.Pool, Model: k.Model, Kind: k.Kind}
		if withOrg {
			out.Organisation = k.Organisation
		}
		return out
	}
	for m, lines := range src.ledger.Totals(now, byTeam) {
		for _, l := range lines {
			labels := []string{l.Team}
			if withOrg {
				labels = append(labels, l.Organisation)
			}
			labels = append(labels, l.Pool, l.Model, l.Kind, m.String())
			counter(d.gbHours, l.GBHours(), labels...)
			counter(d.unpriced, l.UnpricedGBHours(), labels...)
			if l.CardSeconds.Sign() > 0 {
				counter(d.cardHours, l.CardHours(), labels...)
			}
			if l.Cost != nil {
				counter(d.cost, l.Cost, labels...)
			}
			if src.used {
				counter(d.used, big.NewRat(l.UsedGPUSeconds, 3600), labels...)
			}
		}
	}

	// The namespace series: only the namespaces that have a team now.
	var nss corev1.NamespaceList
	if err := src.reader.List(ctx, &nss, client.HasLabels{keys.Team}); err != nil {
		return errors.Join(append(errs, err)...)
	}
	teamed := map[string]bool{}
	for _, ns := range nss.Items {
		if keys.TeamOf(ns.Labels) != "" {
			teamed[ns.Name] = true
		}
	}
	byNamespace := func(k billing.Key) billing.Key { return billing.Key{Namespace: k.Namespace, Pool: k.Pool} }
	for m, lines := range src.ledger.Totals(now, byNamespace) {
		for _, l := range lines {
			if !teamed[l.Namespace] {
				continue
			}
			counter(billingNamespaceGBHoursDesc, l.GBHours(), l.Namespace, l.Pool, m.String())
			if l.Cost != nil {
				counter(billingNamespaceCostDesc, l.Cost, l.Namespace, l.Pool, m.String())
			}
		}
	}
	return errors.Join(errs...)
}
