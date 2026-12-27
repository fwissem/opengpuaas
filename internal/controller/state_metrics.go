package controller

import (
	"context"
	"fmt"
	"slices"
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
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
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
	metricTimeToReserved      = "opengpuaas_time_to_reserved_seconds"
	metricTeamQuotaLimit      = "opengpuaas_team_quota_limit_bytes"
	metricTeamQuotaUsed       = "opengpuaas_team_quota_used_bytes"
	metricTeamPoolOpen        = "opengpuaas_team_pool_open"
	metricNamespaceQuotaUsed  = "opengpuaas_namespace_quota_used_bytes"
	metricNamespacesByLevel   = "opengpuaas_namespaces_by_level"
	metricNamespaceCap        = "opengpuaas_namespace_cap_bytes"
	// The usage gauges, read from the Idle condition and status.usage.
	metricReservationsIdle      = "opengpuaas_reservations_idle"
	metricReservationsUnknown   = "opengpuaas_reservations_usage_unknown"
	metricReservationsOversized = "opengpuaas_reservations_oversized"
	// The idle release gauge (8b), read from the IdleReleaseScheduled condition.
	metricReservationsIdleReleaseScheduled = "opengpuaas_reservations_idle_release_scheduled"
	// The MIG mode gauges (decision 26), read from the GPUPools' status and
	// the DevicePublished condition.
	metricPoolMIGMode              = "opengpuaas_pool_mig_mode"
	metricPoolMIGModeMismatch      = "opengpuaas_pool_mig_mode_mismatch"
	metricReservationsNotPublished = "opengpuaas_reservations_device_not_published"
	// metricReservationsCardUnhealthy counts the reservations whose card the
	// driver reports unhealthy (condition CardHealthy False, Part B).
	metricReservationsCardUnhealthy = "opengpuaas_reservations_card_unhealthy"
	// metricPoolBeingRemoved is read from the GPUPoolClasses: 1 while one is
	// being deleted, no series otherwise.
	metricPoolBeingRemoved = "opengpuaas_pool_being_removed"
	// migModeUnknown labels a pool whose mode is not detected yet.
	migModeUnknown = "Unknown"

	metricAssignmentsByKind        = "opengpuaas_assignments_by_kind"
	metricLifetimeAwaitingApproval = "opengpuaas_lifetime_awaiting_approval"
	metricTeamLifetimeLimit        = "opengpuaas_team_lifetime_limit_bytes"
	metricTeamLifetimeUsed         = "opengpuaas_team_lifetime_used_bytes"

	// Values of the kind label of metricAssignmentsByKind: a Lifetime request
	// not active (awaiting, refused or over the limit) and an active one.
	kindLifetimeRequested = "Lifetime-requested"
	kindLifetimeActive    = string(v1alpha1.KindLifetime)

	// ExpiringWindow is how close to its end an assignment counts as
	// expiring (metricAssignmentsExpiring).
	ExpiringWindow = 3 * 24 * time.Hour

	// labelUnknown is the pool of an assignment for a pool not in --pools,
	// and the size of one whose memory is not a size its pool publishes.
	labelUnknown = "unknown"
	// phaseNone is the phase label of an assignment not reconciled yet.
	phaseNone = "None"
	// levelNone is the level label of a namespace with no service level, an
	// empty one or one that is not configured. It is not a label value, so
	// no configured level can share its series.
	levelNone = "<none>"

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
	// The team quota (step 6): bounded by the teams of the namespaces and
	// the GPUTeam objects, which cluster administrators set, times --pools;
	// no user, reservation or device is a label. Over quota is
	// used > limit in PromQL.
	teamQuotaLimitDesc = prometheus.NewDesc(metricTeamQuotaLimit,
		"The GPU memory a team may hold in a pool, in bytes: its GPUTeam's quota for the pool, "+
			"else the pool's teamQuota. No series: no limit.",
		[]string{"team", "pool"}, nil)
	teamQuotaUsedDesc = prometheus.NewDesc(metricTeamQuotaUsed,
		"The GPU memory a team holds in a pool, in bytes: the spec.memory of its reservations of the pool "+
			"whose claim exists, counted against the current team of each namespace.",
		[]string{"team", "pool"}, nil)
	teamPoolOpenDesc = prometheus.NewDesc(metricTeamPoolOpen,
		"1 when a pool is open to a team (a default pool not switched off for it, a pool of a level the team's "+
			"highest namespace level reaches, or granted), else 0. The pool and team switches (spec.enabled) are not folded in.",
		[]string{"team", "pool"}, nil)
	namespaceQuotaUsedDesc = prometheus.NewDesc(metricNamespaceQuotaUsed,
		"The GPU memory a namespace with a team holds in a pool, in bytes, as counted against its team. "+
			"Only namespaces that hold memory.",
		[]string{"namespace", "pool"}, nil)
	namespaceCapDesc = prometheus.NewDesc(metricNamespaceCap,
		"The cap a team's GPUTeam sets on one of its namespaces in a pool, in bytes. Only caps that are set.",
		[]string{"namespace", "pool"}, nil)
	// The reservation kinds (step 7k3): kinds and phases are fixed sets,
	// pools come from --pools.
	assignmentsByKindDesc = prometheus.NewDesc(metricAssignmentsByKind,
		"GPUReservations by kind (Timed; Lifetime-requested: a Lifetime request not active, awaiting a decision, "+
			"refused or over its team's lifetime limit; Lifetime: active, it never expires), pool and phase.",
		[]string{"kind", "pool", "phase"}, nil)
	lifetimeAwaitingDesc = prometheus.NewDesc(metricLifetimeAwaitingApproval,
		"Lifetime requests of a pool no administrator has decided on yet. Failed and deleted ones are not counted.",
		[]string{"pool"}, nil)
	teamLifetimeLimitDesc = prometheus.NewDesc(metricTeamLifetimeLimit,
		"The GPU memory a team's active Lifetime reservations may hold in a pool, in bytes: its GPUTeam's "+
			"lifetimeLimit for the pool, else the pool's, else 0. Counted inside the team quota.",
		[]string{"team", "pool"}, nil)
	teamLifetimeUsedDesc = prometheus.NewDesc(metricTeamLifetimeUsed,
		"The GPU memory a team's active Lifetime reservations hold in a pool, in bytes, counted as the team quota is.",
		[]string{"team", "pool"}, nil)

	// The service levels (step 7k1): bounded by the configured levels (at
	// most 8) plus <none>.
	namespacesByLevelDesc = prometheus.NewDesc(metricNamespacesByLevel,
		"Namespaces with a team, by service level: one series per configured level, and <none> for a namespace "+
			"with no level or one that is not configured, which gets no GPU.",
		[]string{"level"}, nil)

	// The usage of reservations (step 8): pools from --pools, teams as the
	// quota gauges have them, sizes the pools publish. Only reservations
	// with an Idle condition count: none without an activity source.
	idleDesc = prometheus.NewDesc(metricReservationsIdle,
		"GPUReservations of a pool and team whose GPU has had no activity for the idle threshold (condition Idle True).",
		[]string{"pool", "team"}, nil)
	unknownDesc = prometheus.NewDesc(metricReservationsUnknown,
		"GPUReservations of a pool whose usage cannot be measured now (condition Idle Unknown): never idle while so.",
		[]string{"pool"}, nil)
	oversizedDesc = prometheus.NewDesc(metricReservationsOversized,
		"GPUReservations of a pool and reserved size (one the pool publishes, or unknown) for which a smaller size would hold the peak memory used (status.usage.suggestedSize).",
		[]string{"pool", "size"}, nil)
	idleReleaseScheduledDesc = prometheus.NewDesc(metricReservationsIdleReleaseScheduled,
		"GPUReservations of a pool whose release for inactivity is scheduled (condition IdleReleaseScheduled True, status.usage.releaseAt): their users have been warned. One series per listed pool, 0 when none.",
		[]string{"pool"}, nil)

	// The MIG mode (decision 26): pools from --pools, modes the five values
	// of migModes.
	poolMIGModeDesc = prometheus.NewDesc(metricPoolMIGMode,
		"How the driver of a listed pool publishes capacity (status.migMode of its GPUPool): 1 for its mode, 0 for the others; "+
			"Unknown until detected.",
		[]string{"pool", "mode"}, nil)
	poolMIGMismatchDesc = prometheus.NewDesc(metricPoolMIGModeMismatch,
		"1 while the cluster's MIG mode and what the pool's driver publishes disagree (GPUPool condition MIGModeMismatch True): "+
			"new reservations on the pool wait; nothing running is touched.",
		[]string{"pool"}, nil)
	notPublishedDesc = prometheus.NewDesc(metricReservationsNotPublished,
		"GPUReservations of a pool whose device the driver no longer publishes (condition DevicePublished False): "+
			"kept and counted until deleted.",
		[]string{"pool"}, nil)
	cardUnhealthyDesc = prometheus.NewDesc(metricReservationsCardUnhealthy,
		"GPUReservations of a pool whose card the driver reports unhealthy or no longer publishes (condition CardHealthy False): "+
			"kept running and counted until deleted, not renewable.",
		[]string{"pool"}, nil)
	poolBeingRemovedDesc = prometheus.NewDesc(metricPoolBeingRemoved,
		"1 while the managed pool is being removed: its reservations end by themselves, or keep it for as long as they run. No series otherwise.",
		[]string{"pool"}, nil)
	onMaintenanceDesc = prometheus.NewDesc(metricReservationsOnMaintenanceCards,
		"GPUReservations of a pool still holding a card in maintenance past its date (condition Maintenance True), "+
			"by state: scheduled before the date, started from it. state=started above 0: a reservation still runs on a card in maintenance.",
		[]string{"pool", "state"}, nil)

	timeToReserved = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: metricTimeToReserved,
		Help: "Time from the creation of a GPUReservation to its Reserved condition becoming true, by pool, observed when the controller writes that transition.",
		// Seconds through a day: reserved at once, after waiting for
		// capacity or a quota, or after hours in the queue. The pool
		// histories count their waits in the same buckets.
		Buckets: v1alpha1.WaitBucketSeconds,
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
	// managed are those of pools with a GPUPoolClass (--managed-pools).
	managed []string
	// keys are the team label keys in force (TeamPublisher.Keys); while none
	// is known, only the namespaces of admitted assignments are labels.
	keys func() (teams.Keys, bool)
	// elected is closed once this replica leads; until then the collector
	// serves no series, as the other gauges are set by the leader only.
	elected <-chan struct{}
	// newPoolsDefault is the default of a listed pool without a GPUPool;
	// nil: true.
	newPoolsDefault func() bool
	// levels are the service levels in force, the values of the level
	// label; nil: none is configured.
	levels func() teams.Levels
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
	for _, d := range []*prometheus.Desc{assignmentsDesc, expiringDesc, expiredDesc,
		teamQuotaLimitDesc, teamQuotaUsedDesc, teamPoolOpenDesc, namespaceQuotaUsedDesc, namespaceCapDesc,
		assignmentsByKindDesc, lifetimeAwaitingDesc, teamLifetimeLimitDesc, teamLifetimeUsedDesc,
		namespacesByLevelDesc, idleDesc, unknownDesc, oversizedDesc, idleReleaseScheduledDesc,
		poolMIGModeDesc, poolMIGMismatchDesc, notPublishedDesc, cardUnhealthyDesc, onMaintenanceDesc, poolBeingRemovedDesc} {
		ch <- d
	}
}

// migModes are the values of the mode label of metricPoolMIGMode.
var migModes = []string{v1alpha1.MIGModeNone, v1alpha1.MIGModeStatic, v1alpha1.MIGModeDynamic, v1alpha1.MIGModeMixed, migModeUnknown}

// collectMIG serves the MIG mode gauges of each listed pool from its
// GPUPool's status; a pool without a GPUPool (or a status) is Unknown and
// not mismatched.
func collectMIG(listed []string, gps []v1alpha1.GPUPool, ch chan<- prometheus.Metric) {
	for _, p := range listed {
		mode, mismatch := migModeUnknown, 0.0
		if i := slices.IndexFunc(gps, func(g v1alpha1.GPUPool) bool { return g.Name == p }); i >= 0 {
			if m := gps[i].Status.MIGMode; slices.Contains(migModes, m) {
				mode = m
			}
			if meta.IsStatusConditionTrue(gps[i].Status.Conditions, v1alpha1.ConditionMIGModeMismatch) {
				mismatch = 1
			}
		}
		for _, m := range migModes {
			v := 0.0
			if m == mode {
				v = 1
			}
			ch <- prometheus.MustNewConstMetric(poolMIGModeDesc, prometheus.GaugeValue, v, p, m)
		}
		ch <- prometheus.MustNewConstMetric(poolMIGMismatchDesc, prometheus.GaugeValue, mismatch, p)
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
	collectPoolsBeingRemoved(ctx, src, ch)
	if err := collectState(ctx, src, now, ch); err != nil {
		logf.Log.WithName("metrics").Error(err, "collect the assignment and quota metrics")
	}
}

// collectPoolsBeingRemoved serves the pools whose GPUPoolClass is being deleted.
// One that cannot be read has no series, and holds no other metric back.
func collectPoolsBeingRemoved(ctx context.Context, src *stateSource, ch chan<- prometheus.Metric) {
	for _, pool := range src.managed {
		var class v1alpha1.GPUPoolClass
		switch err := src.reader.Get(ctx, client.ObjectKey{Name: pool}, &class); {
		case client.IgnoreNotFound(err) != nil:
			logf.Log.WithName("metrics").Error(err, "read the GPUPoolClass for the metrics", "pool", pool)
		case err == nil && !class.DeletionTimestamp.IsZero():
			ch <- prometheus.MustNewConstMetric(poolBeingRemovedDesc, prometheus.GaugeValue, 1, pool)
		}
	}
}

func collectState(ctx context.Context, src *stateSource, now time.Time, ch chan<- prometheus.Metric) error {
	namespaces := map[string]bool{}
	var keys teams.Keys
	known := false
	if src.keys != nil {
		keys, known = src.keys()
	}
	var nsList corev1.NamespaceList
	if known {
		if err := src.reader.List(ctx, &nsList, client.HasLabels{keys.Team}); err != nil {
			return err
		}
		var levels teams.Levels
		if src.levels != nil {
			levels = src.levels()
		}
		byLevel := map[string]int{levelNone: 0}
		for _, l := range levels {
			byLevel[l] = 0
		}
		for _, ns := range nsList.Items {
			if keys.TeamOf(ns.Labels) == "" {
				continue
			}
			namespaces[ns.Name] = true
			level := keys.LevelOf(ns.Labels)
			if levels.Rank(level) == teams.NoRank {
				level = levelNone
			}
			byLevel[level]++
		}
		for l, n := range byLevel {
			ch <- prometheus.MustNewConstMetric(namespacesByLevelDesc, prometheus.GaugeValue, float64(n), l)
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
	// The card memories label whole cards; without them (the kind not served
	// is no objects, a failed list is returned after these gauges) whole
	// cards are labelled unknown.
	var gps v1alpha1.GPUPoolList
	gpsErr := src.reader.List(ctx, &gps)
	if meta.IsNoMatchError(gpsErr) {
		gpsErr = nil
	}
	cardMemory := pools.CardMemories(gps.Items)
	if gpsErr == nil {
		// A failed list says nothing about the modes: no series rather than Unknown.
		collectMIG(src.pools, gps.Items, ch)
	}
	notPublished, cardUnhealthy := make(map[string]int, len(src.pools)), make(map[string]int, len(src.pools))
	onMaintenance := make(map[[2]string]int, 2*len(src.pools))
	for _, p := range src.pools {
		notPublished[p], cardUnhealthy[p] = 0, 0
		onMaintenance[[2]string{p, maintenanceScheduled}], onMaintenance[[2]string{p, maintenanceStarted}] = 0, 0
	}

	counts := map[assignmentKey]int{}
	expiring, expired := map[poolNamespace]int{}, map[poolNamespace]int{}
	byKind := map[[3]string]int{}
	awaiting := make(map[string]int, len(src.pools))
	for _, p := range src.pools {
		awaiting[p] = 0
	}
	// The usage gauges, keyed by [pool, team] and [pool, size].
	idle, unknown, oversized := map[[2]string]int{}, map[string]int{}, map[[2]string]int{}
	scheduled := make(map[string]int, len(src.pools))
	for _, p := range src.pools {
		scheduled[p] = 0
	}
	for i := range gas.Items {
		ga := &gas.Items[i]
		if !namespaces[ga.Namespace] {
			continue
		}
		pool, size := labelUnknown, labelUnknown
		if offered[ga.Spec.Pool] {
			pool, size = ga.Spec.Pool, sizeLabel(ga.Spec.Pool, ga.Spec.SliceSize())
			// Whole cards: the card memory, one of the pool's published sizes.
			if _, whole := ga.Spec.WholeCards(); whole && cardMemory[ga.Spec.Pool] != nil {
				size = sizeLabel(ga.Spec.Pool, *cardMemory[ga.Spec.Pool])
			}
		}
		phase := string(ga.Status.Phase)
		if phase == "" {
			phase = phaseNone
		}
		counts[assignmentKey{phase, pool, size, ga.Namespace}]++
		kind := string(v1alpha1.KindTimed)
		switch {
		case reservation.LifetimeActive(ga):
			kind = kindLifetimeActive
		case ga.Spec.Kind == v1alpha1.KindLifetime:
			kind = kindLifetimeRequested
			if ga.Spec.Approval == nil && ga.DeletionTimestamp.IsZero() && ga.Status.Phase != v1alpha1.PhaseFailed {
				awaiting[pool]++
			}
		}
		byKind[[3]string{kind, pool, phase}]++
		if offered[ga.Spec.Pool] && meta.IsStatusConditionFalse(ga.Status.Conditions, v1alpha1.ConditionDevicePublished) {
			notPublished[ga.Spec.Pool]++
		}
		if offered[ga.Spec.Pool] && meta.IsStatusConditionFalse(ga.Status.Conditions, v1alpha1.ConditionCardHealthy) {
			cardUnhealthy[ga.Spec.Pool]++
		}
		// One being deleted is going: it is not "still running".
		if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionMaintenance); offered[ga.Spec.Pool] && c != nil &&
			c.Status == metav1.ConditionTrue && ga.DeletionTimestamp.IsZero() {
			state := maintenanceScheduled
			if c.Reason == v1alpha1.ReasonMaintenanceInProgress {
				state = maintenanceStarted
			}
			onMaintenance[[2]string{ga.Spec.Pool, state}]++
		}

		if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdle); c != nil && ga.DeletionTimestamp.IsZero() {
			k := [2]string{pool, ga.Status.Team}
			idle[k] += 0
			unknown[pool] += 0
			switch c.Status {
			case metav1.ConditionTrue:
				idle[k]++
			case metav1.ConditionUnknown:
				unknown[pool]++
			}
			if ga.Status.Usage != nil && ga.Status.Usage.SuggestedSize != nil {
				oversized[[2]string{pool, size}]++
			}
		}
		// Scheduled and not released yet: a released one is counted by
		// opengpuaas_reservations_idle_released_total once deleted.
		if ga.DeletionTimestamp.IsZero() && !isIdleReleased(ga) &&
			meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled) {
			scheduled[pool]++
		}

		// As applyExpiry: a failed assignment does not expire, and an active
		// Lifetime has no expiry.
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
	for k, n := range byKind {
		ch <- prometheus.MustNewConstMetric(assignmentsByKindDesc, prometheus.GaugeValue, float64(n), k[0], k[1], k[2])
	}
	for p, n := range awaiting {
		ch <- prometheus.MustNewConstMetric(lifetimeAwaitingDesc, prometheus.GaugeValue, float64(n), p)
	}
	for k, n := range idle {
		ch <- prometheus.MustNewConstMetric(idleDesc, prometheus.GaugeValue, float64(n), k[0], k[1])
	}
	for pool, n := range unknown {
		ch <- prometheus.MustNewConstMetric(unknownDesc, prometheus.GaugeValue, float64(n), pool)
	}
	for k, n := range oversized {
		ch <- prometheus.MustNewConstMetric(oversizedDesc, prometheus.GaugeValue, float64(n), k[0], k[1])
	}
	for pool, n := range scheduled {
		ch <- prometheus.MustNewConstMetric(idleReleaseScheduledDesc, prometheus.GaugeValue, float64(n), pool)
	}
	for p, n := range notPublished {
		ch <- prometheus.MustNewConstMetric(notPublishedDesc, prometheus.GaugeValue, float64(n), p)
	}
	for p, n := range cardUnhealthy {
		ch <- prometheus.MustNewConstMetric(cardUnhealthyDesc, prometheus.GaugeValue, float64(n), p)
	}
	for k, n := range onMaintenance {
		ch <- prometheus.MustNewConstMetric(onMaintenanceDesc, prometheus.GaugeValue, float64(n), k[0], k[1])
	}
	if gpsErr != nil {
		return fmt.Errorf("list GPUPools: %w", gpsErr)
	}
	if !known {
		return nil
	}
	return collectQuota(ctx, src, keys, nsList.Items, gas.Items, gps.Items, ch)
}

// collectQuota serves the team quota gauges from the cache, with the
// claim-based holdings the reconciler reads outside the pool's lock. nss
// are the namespaces with the team label, as collectState listed them, and
// gps the GPUPools.
func collectQuota(ctx context.Context, src *stateSource, keys teams.Keys, nss []corev1.Namespace,
	gas []v1alpha1.GPUReservation, gps []v1alpha1.GPUPool, ch chan<- prometheus.Metric) error {
	names := map[string]bool{}
	teamOf := map[string]string{}
	levelsOf := map[string][]string{} // the levels of each team's namespaces
	for _, ns := range nss {
		if t := keys.TeamOf(ns.Labels); t != "" {
			names[t] = true
			teamOf[ns.Name] = t
			levelsOf[t] = append(levelsOf[t], keys.LevelOf(ns.Labels))
		}
	}
	var gts v1alpha1.GPUTeamList
	if err := src.reader.List(ctx, &gts); err != nil {
		return err
	}
	teamOfNS := func(ns string) (string, error) { return teamOf[ns], nil }
	cardMemories := pools.ChargedCardMemories(gps)
	held, err := holdings(teamOfNS, "", gas, "", claimHeld(ctx, src.reader), cardMemories, false)
	if err != nil {
		return err
	}
	life, err := lifetimeHoldings(teamOfNS, gas, cardMemories, false)
	if err != nil {
		return err
	}
	var levels teams.Levels
	if src.levels != nil {
		levels = src.levels()
	}
	opts := pools.CatalogOptions{NewPoolsDefault: src.newPoolsDefault == nil || src.newPoolsDefault(), Levels: levels, Managed: src.managed}
	catalog := pools.NewCatalog(src.pools, gps, nil, opts)
	for _, gt := range gts.Items {
		names[gt.Spec.Team] = true
	}
	bytes := func(q resource.Quantity) float64 { return q.AsApproximateFloat64() }
	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}
	for team := range names {
		// The team's highest level, as its GPUTeam status reads it.
		for _, a := range catalog.TeamPools(teams.Lookup(gts.Items, team), teamRank(levels, levelsOf[team])) {
			used, _, by := quota.Usage(quota.Limits{Team: a.Limit, Caps: a.Caps}, held[a.Pool][team])
			if a.Limit != nil {
				gauge(teamQuotaLimitDesc, bytes(*a.Limit), team, a.Pool)
			}
			gauge(teamQuotaUsedDesc, bytes(used), team, a.Pool)
			lifeUsed, _, _ := quota.Usage(quota.Limits{}, life[a.Pool][team])
			gauge(teamLifetimeLimitDesc, bytes(a.LifetimeLimit), team, a.Pool)
			gauge(teamLifetimeUsedDesc, bytes(lifeUsed), team, a.Pool)
			open := 0.0
			if a.Open {
				open = 1
			}
			gauge(teamPoolOpenDesc, open, team, a.Pool)
			for _, n := range by {
				// A cap on a namespace outside the team is ignored; each
				// namespace is reported once, by its current team.
				if teamOf[n.Namespace] != team {
					continue
				}
				if !n.Used.IsZero() {
					gauge(namespaceQuotaUsedDesc, bytes(n.Used), n.Namespace, a.Pool)
				}
				if n.Cap != nil {
					gauge(namespaceCapDesc, bytes(*n.Cap), n.Namespace, a.Pool)
				}
			}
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
