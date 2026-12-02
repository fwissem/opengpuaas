package controller

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Metrics of the assignments and quotas (docs/architecture.md, section 5,
// "Observability"). The gauges are computed when the endpoint is scraped,
// from the manager's cache: nothing is counted per reconcile, so they cannot
// drift from the objects. Their labels are bounded: phases are the fixed set
// of GPUReservationPhase, pools come from --pools, sizes from the sizes the
// pools publish, and namespaces are those with a team (the team label set,
// not empty) and those that still hold admitted assignments. Anything else is labelled labelUnknown.
const (
	metricAssignments         = "opengpuaas_assignments"
	metricAssignmentsExpiring = "opengpuaas_assignments_expiring"
	metricAssignmentsExpired  = "opengpuaas_assignments_expired"
	metricQuotaHard           = "opengpuaas_quota_hard_devices"
	metricQuotaUsed           = "opengpuaas_quota_used_devices"
	metricTimeToReserved      = "opengpuaas_time_to_reserved_seconds"

	// ExpiringWindow is how close to its end an assignment counts as
	// expiring (metricAssignmentsExpiring).
	ExpiringWindow = 3 * 24 * time.Hour

	// labelUnknown is the pool of an assignment for a pool not in --pools,
	// and the size of one whose memory is not a size its pool publishes.
	labelUnknown = "unknown"
	// phaseNone is the phase label of an assignment not reconciled yet.
	phaseNone = "None"

	// collectTimeout bounds the cache reads of one scrape.
	collectTimeout = 5 * time.Second
)

var (
	assignmentsDesc = prometheus.NewDesc(metricAssignments,
		"GPUReservations by phase, pool, size (one of the sizes the pool publishes, or unknown) and namespace. Phase None is an assignment not reconciled yet.",
		[]string{"phase", "pool", "size", "namespace"}, nil)
	expiringDesc = prometheus.NewDesc(metricAssignmentsExpiring,
		"GPUReservations of a pool and namespace that end within 3 days: status.expiresAt is after now and at most 72h away. Failed and deleted assignments are not counted.",
		[]string{"pool", "namespace"}, nil)
	expiredDesc = prometheus.NewDesc(metricAssignmentsExpired,
		"GPUReservations of a pool and namespace whose status.expiresAt has passed. Failed and deleted assignments are not counted.",
		[]string{"pool", "namespace"}, nil)
	quotaHardDesc = prometheus.NewDesc(metricQuotaHard,
		"The device limit of a pool in a namespace: the smallest hard limit of <pool>.deviceclass.resource.k8s.io/devices among the unscoped ResourceQuotas of the namespace.",
		[]string{"namespace", "pool"}, nil)
	quotaUsedDesc = prometheus.NewDesc(metricQuotaUsed,
		"The devices of a pool a namespace uses, as counted by the ResourceQuota whose limit opengpuaas_quota_hard_devices reports.",
		[]string{"namespace", "pool"}, nil)

	timeToReserved = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: metricTimeToReserved,
		Help: "Time from the creation of a GPUReservation to its Reserved condition becoming true, by pool, observed when the controller writes that transition.",
		// Seconds through a day: reserved at once, after waiting for
		// capacity or a quota, or after hours in the queue.
		Buckets: []float64{1, 2, 5, 10, 30, 60, 120, 300, 600, 1800, 3600, 7200, 14400, 28800, 86400},
	}, []string{"pool"})

	stateMetrics = &stateCollector{now: time.Now}
)

func init() {
	metrics.Registry.MustRegister(stateMetrics, timeToReserved)
}

// poolSizes are the sizes each pool published last (recordPool): the
// values of the size label.
var (
	poolSizesMu sync.RWMutex
	poolSizes   = map[string][]resource.Quantity{}
)

// setPublishedSizes records the sizes of a pool; nil forgets the pool.
func setPublishedSizes(pool string, sizes []resource.Quantity) {
	poolSizesMu.Lock()
	defer poolSizesMu.Unlock()
	if sizes == nil {
		delete(poolSizes, pool)
		return
	}
	poolSizes[pool] = sizes
}

// sizeLabel is the published size of the pool that equals memory, as the
// status of its GPUPool lists it, or labelUnknown.
func sizeLabel(pool string, memory resource.Quantity) string {
	poolSizesMu.RLock()
	defer poolSizesMu.RUnlock()
	for _, s := range poolSizes[pool] {
		if s.Cmp(memory) == 0 {
			return s.String()
		}
	}
	return labelUnknown
}

// initTimeToReserved starts the histogram of every pool at zero.
func initTimeToReserved(pools []string) {
	for _, p := range pools {
		timeToReserved.WithLabelValues(p)
	}
}

// observeTimeToReserved records the time an assignment of the pool took to
// be reserved.
func observeTimeToReserved(pool string, d time.Duration) {
	if d < 0 {
		d = 0
	}
	timeToReserved.WithLabelValues(pool).Observe(d.Seconds())
}

// stateSource is what the collector reads: the manager's cache, and the
// configuration that bounds the labels.
type stateSource struct {
	reader client.Reader
	pools  []string
	// keys are the team label keys in force (TeamPublisher.Keys); while none
	// is known, only the namespaces of admitted assignments are labels.
	keys func() (teams.Keys, bool)
	// elected is closed once this replica leads; until then the collector
	// serves no series, as the other gauges are set by the leader only.
	elected <-chan struct{}
}

// stateCollector computes the assignment and quota gauges at scrape time.
type stateCollector struct {
	mu  sync.RWMutex
	src *stateSource
	now func() time.Time
}

func (c *stateCollector) setSource(src *stateSource) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.src = src
}

// Describe implements prometheus.Collector.
func (c *stateCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{assignmentsDesc, expiringDesc, expiredDesc, quotaHardDesc, quotaUsedDesc} {
		ch <- d
	}
}

type assignmentKey struct{ phase, pool, size, namespace string }

type poolNamespace struct{ pool, namespace string }

// Collect implements prometheus.Collector. A failed cache read is logged and
// serves what was computed before it.
func (c *stateCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	src, now := c.src, c.now()
	c.mu.RUnlock()
	if src == nil || src.reader == nil {
		return
	}
	if src.elected != nil {
		select {
		case <-src.elected:
		default:
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), collectTimeout)
	defer cancel()
	if err := collectState(ctx, src, now, ch); err != nil {
		logf.Log.WithName("metrics").Error(err, "collect the assignment and quota metrics")
	}
}

func collectState(ctx context.Context, src *stateSource, now time.Time, ch chan<- prometheus.Metric) error {
	namespaces := map[string]bool{}
	var keys teams.Keys
	known := false
	if src.keys != nil {
		keys, known = src.keys()
	}
	if known {
		var nsList corev1.NamespaceList
		if err := src.reader.List(ctx, &nsList, client.HasLabels{keys.Team}); err != nil {
			return err
		}
		for _, ns := range nsList.Items {
			if keys.TeamOf(ns.Labels) != "" {
				namespaces[ns.Name] = true
			}
		}
	}
	var gas v1alpha1.GPUReservationList
	if err := src.reader.List(ctx, &gas); err != nil {
		return err
	}
	// An admitted assignment keeps its namespace counted after the namespace
	// lost its team; a refused one outside the namespaces with a team is left
	// out, which keeps the namespace label to the namespaces of the portal.
	for i := range gas.Items {
		if controllerutil.ContainsFinalizer(&gas.Items[i], Finalizer) {
			namespaces[gas.Items[i].Namespace] = true
		}
	}
	offered := map[string]bool{}
	for _, p := range src.pools {
		offered[p] = true
	}

	counts := map[assignmentKey]int{}
	expiring, expired := map[poolNamespace]int{}, map[poolNamespace]int{}
	for i := range gas.Items {
		ga := &gas.Items[i]
		if !namespaces[ga.Namespace] {
			continue
		}
		pool, size := labelUnknown, labelUnknown
		if offered[ga.Spec.Pool] {
			pool, size = ga.Spec.Pool, sizeLabel(ga.Spec.Pool, ga.Spec.Memory)
		}
		phase := string(ga.Status.Phase)
		if phase == "" {
			phase = phaseNone
		}
		counts[assignmentKey{phase, pool, size, ga.Namespace}]++

		// As applyExpiry: a failed assignment does not expire.
		if ga.Status.ExpiresAt == nil || !ga.DeletionTimestamp.IsZero() || ga.Status.Phase == v1alpha1.PhaseFailed {
			continue
		}
		k := poolNamespace{pool, ga.Namespace}
		expiring[k] += 0
		expired[k] += 0
		switch end := ga.Status.ExpiresAt.Time; {
		case !now.Before(end):
			expired[k]++
		case end.Sub(now) <= ExpiringWindow:
			expiring[k]++
		}
	}
	for k, n := range counts {
		ch <- prometheus.MustNewConstMetric(assignmentsDesc, prometheus.GaugeValue, float64(n), k.phase, k.pool, k.size, k.namespace)
	}
	for k, n := range expiring {
		ch <- prometheus.MustNewConstMetric(expiringDesc, prometheus.GaugeValue, float64(n), k.pool, k.namespace)
	}
	for k, n := range expired {
		ch <- prometheus.MustNewConstMetric(expiredDesc, prometheus.GaugeValue, float64(n), k.pool, k.namespace)
	}

	var quotas corev1.ResourceQuotaList
	if err := src.reader.List(ctx, &quotas); err != nil {
		return err
	}
	type usage struct {
		hard resource.Quantity
		used *resource.Quantity
	}
	limits := map[poolNamespace]*usage{}
	for i := range quotas.Items {
		q := &quotas.Items[i]
		// Quotas with scopes never charge claims (exhaustedQuota).
		if !namespaces[q.Namespace] || len(q.Spec.Scopes) > 0 || q.Spec.ScopeSelector != nil {
			continue
		}
		for _, pool := range src.pools {
			name := quotaResource(pool)
			hard, ok := q.Status.Hard[name]
			if !ok {
				if hard, ok = q.Spec.Hard[name]; !ok {
					continue
				}
			}
			k := poolNamespace{pool, q.Namespace}
			// The smallest limit binds.
			if u := limits[k]; u != nil && u.hard.Cmp(hard) <= 0 {
				continue
			}
			u := &usage{hard: hard}
			if used, ok := q.Status.Used[name]; ok {
				u.used = &used
			}
			limits[k] = u
		}
	}
	for k, u := range limits {
		ch <- prometheus.MustNewConstMetric(quotaHardDesc, prometheus.GaugeValue, u.hard.AsApproximateFloat64(), k.namespace, k.pool)
		if u.used != nil {
			ch <- prometheus.MustNewConstMetric(quotaUsedDesc, prometheus.GaugeValue, u.used.AsApproximateFloat64(), k.namespace, k.pool)
		}
	}
	return nil
}

// reservedAfter returns how long after its creation the assignment became
// reserved, when this reconcile is the one that makes it reserved: its
// Reserved condition was not true before (wasReserved) and is true now. A
// reconcile of an assignment already reserved, after a restart too, finds
// the condition true and observes nothing; the observation itself is applied
// only once the status is written (count). The time is the condition's
// lastTransitionTime minus the creation time.
func reservedAfter(ga *v1alpha1.GPUReservation, wasReserved bool) (time.Duration, bool) {
	if wasReserved {
		return 0, false
	}
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if c == nil || c.Status != metav1.ConditionTrue {
		return 0, false
	}
	return c.LastTransitionTime.Sub(ga.CreationTimestamp.Time), true
}
