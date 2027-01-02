package controller

import (
	"context"
	"errors"
	"math/big"
	"slices"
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
// values. Each figure carries the month, the current or the previous one
// (UTC), and is that month's figure to date: a gauge, not a counter, since
// an open interval is counted up to the scrape and the record may close or
// split it at an earlier stored time, which corrects the figure downward.
// Read the figures by value, never with rate(). The labels are bounded:
// teams and organisations are namespace label values cluster administrators
// set, pools those the reservations of the two months held (--pools), the
// model the driver's product name, kind Timed or Lifetime, month two values.
// The level is in the record and the report only, not a label. With the
// organisation key off no series carries an organisation label at all. The
// amounts in money have a series of their own with the currency as a label:
// those the prices of the two months had, so few.
const (
	metricBillingReservedGBHours   = "opengpuaas_billing_reserved_gb_hours"
	metricBillingReservedCardHours = "opengpuaas_billing_reserved_card_hours"
	metricBillingCostUnits         = "opengpuaas_billing_cost_units"
	metricBillingAmount            = "opengpuaas_billing_amount"
	metricBillingUnpricedGBHours   = "opengpuaas_billing_unpriced_gb_hours"
	metricBillingUsedGPUHours      = "opengpuaas_billing_used_gpu_hours"
	metricBillingNamespaceGBHours  = "opengpuaas_billing_namespace_reserved_gb_hours"
	metricBillingNamespaceCost     = "opengpuaas_billing_namespace_cost_units"
	metricBillingOpenIntervals     = "opengpuaas_billing_open_intervals"
	metricBillingRecords           = "opengpuaas_billing_records"
	metricBillingNotCharged        = "opengpuaas_billing_not_charged_intervals"

	// Values of the state label of metricBillingRecords.
	recordsOpen  = "open"
	recordsEnded = "ended"

	// recordsCountTimeout bounds the count of the records, read last within
	// a scrape's collectTimeout; recordsCountEvery is how long a count is
	// served again before the next one, so that several scrapers do not each
	// list the records.
	recordsCountTimeout = 2 * time.Second
	recordsCountEvery   = 30 * time.Second

	// figureNote ends the help of every figure.
	figureNote = " Month-to-date, corrected downward when a record closes or splits earlier than the last scrape; read by value, never with rate(). Month: the current and the previous one (UTC)."
)

// billingTeamDescs are the descriptors of the series by team.
type billingTeamDescs struct{ gbHours, cardHours, cost, amount, unpriced, used *prometheus.Desc }

func newBillingTeamDescs(org bool) billingTeamDescs {
	labels := []string{"team", "pool", "model", "kind", "month"}
	if org {
		labels = []string{"team", "organisation", "pool", "model", "kind", "month"}
	}
	d := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc(name, help+figureNote, labels, nil)
	}
	return billingTeamDescs{
		gbHours: d(metricBillingReservedGBHours,
			"GPU memory reserved in the month, in GiB-hours, from the billing record: open intervals up to the scrape."),
		cardHours: d(metricBillingReservedCardHours,
			"Whole cards reserved in the month, in card-hours, from the billing record. Whole-card reservations only."),
		cost: d(metricBillingCostUnits,
			"Cost units of the month (never money), over the intervals that had a price without a currency. No series while none had."),
		amount: prometheus.NewDesc(metricBillingAmount,
			"Money of the month, in the currency of the label, over the intervals priced in it. No series while none was. Never add two currencies."+figureNote,
			append(slices.Clone(labels), "currency"), nil),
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
		"GPU memory reserved in the month by a namespace that has a team now, in GiB-hours, from the billing record. A namespace without a team has no series; the report keeps its figures."+figureNote,
		[]string{"namespace", "pool", "month"}, nil)
	billingNamespaceCostDesc = prometheus.NewDesc(metricBillingNamespaceCost,
		"Cost units of the month (never money) of a namespace that has a team now, over the intervals that had a price without a currency. Prices in a currency have no series by namespace: read "+metricBillingAmount+", or the report."+figureNote,
		[]string{"namespace", "pool", "month"}, nil)
	billingOpenIntervalsDesc = prometheus.NewDesc(metricBillingOpenIntervals,
		"Billing records with an open interval, by pool: reservations holding GPU memory or cards now.",
		[]string{"pool"}, nil)
	billingRecordsDesc = prometheus.NewDesc(metricBillingRecords,
		"GPUUsageRecord objects in the application namespace: not ended yet (state=open, the reservation lives) and ended (kept until the retention). Their sum is every record. Counted at most every 30 s.",
		[]string{"state"}, nil)
	billingNotChargedDesc = prometheus.NewDesc(metricBillingNotCharged,
		"Billed intervals of the month with more hours than the reservation can have held, by the API server's clock, or with an end before their start (the controller's clock was wrong). They are in no other figure and are not charged: an administrator settles them (Usage and billing page). Alert above 0. Month: the current and the previous one (UTC).",
		[]string{"month"}, nil)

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
	// measuresUsage: an activity source runs (--activity-source).
	measuresUsage bool
	// count counts the records not ended and ended (CRStore.Count).
	count func(context.Context) (open, ended int, err error)
}

// recordCount is the last count of the records, of src at at.
type recordCount struct {
	src         *billingSource
	at          time.Time
	open, ended int
}

// billingCollector serves the billing metrics at scrape time.
type billingCollector struct {
	mu  sync.RWMutex
	src *billingSource
	now func() time.Time

	// countMu serialises the counts of the records, so that concurrent
	// scrapes share one.
	countMu   sync.Mutex
	lastCount recordCount
}

func (c *billingCollector) setSource(src *billingSource) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.src = src
}

// Describe implements prometheus.Collector.
func (c *billingCollector) Describe(ch chan<- *prometheus.Desc) {
	d := billingWithOrg
	for _, desc := range []*prometheus.Desc{d.gbHours, d.cardHours, d.cost, d.amount, d.unpriced, d.used,
		billingNamespaceGBHoursDesc, billingNamespaceCostDesc, billingOpenIntervalsDesc, billingRecordsDesc, billingNotChargedDesc} {
		ch <- desc
	}
}

// Collect implements prometheus.Collector: nothing without billing, off the
// leader or until the ledger is rebuilt (opengpuaas_billing_ledger_ready
// tells). A failed read is logged and serves what was computed before it.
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
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), collectTimeout)
	defer cancel()
	err := collectBilling(ctx, src, now, ch)
	// The count lists the records on the API server: last, on its own
	// deadline, so that a slow API server delays no other series.
	if open, ended, cerr := c.records(ctx, src, now); cerr != nil {
		err = errors.Join(err, cerr)
	} else {
		ch <- prometheus.MustNewConstMetric(billingRecordsDesc, prometheus.GaugeValue, float64(open), recordsOpen)
		ch <- prometheus.MustNewConstMetric(billingRecordsDesc, prometheus.GaugeValue, float64(ended), recordsEnded)
	}
	if err != nil {
		logf.Log.WithName("metrics").Error(err, "collect the billing metrics")
	}
}

// records counts the records, or serves the last count of src when it is
// less than recordsCountEvery old.
func (c *billingCollector) records(ctx context.Context, src *billingSource, now time.Time) (open, ended int, err error) {
	c.countMu.Lock()
	defer c.countMu.Unlock()
	last := c.lastCount
	if last.src == src && !last.at.IsZero() && now.Sub(last.at) < recordsCountEvery {
		return last.open, last.ended, nil
	}
	ctx, cancel := context.WithTimeout(ctx, recordsCountTimeout)
	defer cancel()
	if open, ended, err = src.count(ctx); err != nil {
		return 0, 0, err
	}
	c.lastCount = recordCount{src: src, at: now, open: open, ended: ended}
	return open, ended, nil
}

func collectBilling(ctx context.Context, src *billingSource, now time.Time, ch chan<- prometheus.Metric) error {
	gauge := func(d *prometheus.Desc, v *big.Rat, labels ...string) {
		f, _ := v.Float64()
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, f, labels...)
	}

	open := map[string]int{}
	for _, p := range src.pools {
		open[p] = 0
	}
	for p, n := range src.ledger.Open() {
		open[p] = n
	}
	for p, n := range open {
		ch <- prometheus.MustNewConstMetric(billingOpenIntervalsDesc, prometheus.GaugeValue, float64(n), p)
	}

	// Until the keys are known, whether an organisation label may be shown
	// is not: no figure is served.
	keys, known := src.keys()
	if !known {
		return nil
	}
	withOrg := keys.Org != ""
	d := billingNoOrg
	if withOrg {
		d = billingWithOrg
	}
	// One snapshot of the ledger for both groupings, so that a scrape's team
	// and namespace series agree.
	totals := src.ledger.Totals(now, func(k billing.Key) billing.Key {
		k.Level, k.Size = "", billing.Holding{} // no label tells them
		if !withOrg {
			k.Organisation = ""
		}
		return k
	})
	for m, lines := range totals {
		notCharged := 0
		for _, l := range lines {
			notCharged += l.NotCharged
		}
		ch <- prometheus.MustNewConstMetric(billingNotChargedDesc, prometheus.GaugeValue, float64(notCharged), m.String())
		for _, l := range fold(lines, func(k billing.Key) billing.Key { k.Namespace = ""; return k }) {
			labels := []string{l.Team}
			if withOrg {
				labels = append(labels, l.Organisation)
			}
			labels = append(labels, l.Pool, l.Model, l.Kind, m.String())
			gauge(d.gbHours, l.GBHours(), labels...)
			gauge(d.unpriced, l.UnpricedGBHours(), labels...)
			if l.CardSeconds.Sign() > 0 {
				gauge(d.cardHours, l.CardHours(), labels...)
			}
			if l.Cost != nil {
				gauge(d.cost, l.Cost, labels...)
			}
			for currency, amount := range l.Amounts {
				gauge(d.amount, amount, append(slices.Clone(labels), currency)...)
			}
			if src.measuresUsage {
				gauge(d.used, big.NewRat(l.UsedGPUSeconds, 3600), labels...)
			}
		}
	}

	// The namespace series: only the namespaces that have a team now.
	var nss corev1.NamespaceList
	if err := src.reader.List(ctx, &nss, client.HasLabels{keys.Team}); err != nil {
		return err
	}
	teamed := map[string]bool{}
	for _, ns := range nss.Items {
		if keys.TeamOf(ns.Labels) != "" {
			teamed[ns.Name] = true
		}
	}
	for m, lines := range totals {
		for _, l := range fold(lines, func(k billing.Key) billing.Key { return billing.Key{Namespace: k.Namespace, Pool: k.Pool} }) {
			if !teamed[l.Namespace] {
				continue
			}
			gauge(billingNamespaceGBHoursDesc, l.GBHours(), l.Namespace, l.Pool, m.String())
			if l.Cost != nil {
				gauge(billingNamespaceCostDesc, l.Cost, l.Namespace, l.Pool, m.String())
			}
		}
	}
	return nil
}

// fold sums lines into one line per key under group.
func fold(lines []billing.Line, group func(billing.Key) billing.Key) []billing.Line {
	byKey := map[billing.Key]*billing.Line{}
	for _, l := range lines {
		k := group(l.Key)
		sum := byKey[k]
		if sum == nil {
			n := billing.NewLine(k)
			sum = &n
			byKey[k] = sum
		}
		sum.Add(l)
	}
	out := make([]billing.Line, 0, len(byKey))
	for _, l := range byKey {
		out = append(out, *l)
	}
	return out
}
