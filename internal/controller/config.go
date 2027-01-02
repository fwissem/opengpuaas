package controller

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/usage"
)

const (
	// Finalizer holds a deleted assignment until its claim is released.
	Finalizer = reservation.Finalizer

	// LabelPartOf marks every object the controller creates.
	LabelPartOf = reservation.LabelPartOf
	// PartOfValue is the value of LabelPartOf.
	PartOfValue = reservation.PartOfValue
	// LabelAssignment names the assignment an object belongs to.
	LabelAssignment = "opengpuaas.io/assignment"
	// LabelRole tells what an object is for.
	LabelRole = "opengpuaas.io/role"
	// RoleAllocation is the LabelRole value of allocation pods.
	RoleAllocation = "allocation"

	// RequestName is the name of the single device request of a claim.
	RequestName = "gpu"
	// SubRequestPreferred and SubRequestAny name the two alternatives of a
	// packed claim's request, in order: one device on the preferred card,
	// then one device on any card. An allocation result names the one used
	// as "gpu/preferred" or "gpu/any". With a position preference
	// (--position-preference), SubRequestPosition comes first: the device at
	// the preferred position of the preferred card ("gpu/position").
	SubRequestPosition  = "position"
	SubRequestPreferred = "preferred"
	SubRequestAny       = "any"
	// AnnotationPreferredCard records on a packed claim the card attribute
	// value of the card it prefers, for diagnosis and for checking a claim
	// found by name.
	AnnotationPreferredCard = "opengpuaas.io/preferred-card"
	// AnnotationPreferredPosition records, on a claim with the position
	// alternative, the position attribute value of the device it prefers.
	AnnotationPreferredPosition = "opengpuaas.io/preferred-position"
	// AnnotationCardMemory records, on a whole-card claim, the card memory
	// its selector names, as the inventory read it at creation: the claim is
	// later checked against it, not against the pool's cards of the moment.
	AnnotationCardMemory = "opengpuaas.io/card-memory"
	// AnnotationNodes on a claim of a managed pool of chosen nodes: the names
	// of the nodes the claim may get its card on, sorted, with a comma between
	// them. No annotation: every node. The policy chosen-node-claims holds the
	// allocation to it.
	AnnotationNodes = "opengpuaas.io/nodes"
	// annotationNodesHash takes the place of AnnotationNodes in the
	// controller's copy of a claim (trimClaim), where up to 256 long names per
	// claim would cost too much. No stored claim has it.
	annotationNodesHash = "opengpuaas.io/nodes-hash"

	// ReservationAPIGroup and ReservationResource identify a GPUReservation in
	// a claim's status.reservedFor.
	ReservationAPIGroup = "opengpuaas.io"
	ReservationResource = "gpureservations"

	// ControllerName names the controller, its logger and its event source.
	ControllerName = "gpureservation-controller"

	defaultUnschedulableAfter = 2 * time.Minute
	// DefaultSerializeTimeout is the default of --serialize-timeout.
	DefaultSerializeTimeout = 5 * time.Minute
	// DefaultExpiryGrace is the default of --expiry-grace: an expired
	// assignment is deleted three days after its expiry.
	DefaultExpiryGrace = 72 * time.Hour
	// MaxExpiryGrace bounds --expiry-grace.
	MaxExpiryGrace = 30 * 24 * time.Hour
	// DefaultReleaseStopDelay is the default of --release-stop-delay: the
	// pods still using a released reservation's claim are stopped 15
	// minutes after the release (decision 65).
	DefaultReleaseStopDelay = 15 * time.Minute
	// DefaultExpiryStopDelay is the default of --expiry-stop-delay: the pods
	// still using an expired reservation's claim are stopped a day after
	// its expiry, at the latest at its deletion (decision 65).
	DefaultExpiryStopDelay = 24 * time.Hour
	// MaxStopDelay bounds both stop delays.
	MaxStopDelay = MaxExpiryGrace
)

// Config is the controller's configuration, set from the command line.
type Config struct {
	// Pools are the DeviceClasses an assignment may name in spec.pool, in the
	// order the operator listed them. At least one is needed.
	Pools []string
	// ManagedPools are those of Pools that have a GPUPoolClass: a claim is
	// made in one only with its slot (poolSlots). Empty: the controller never
	// asks for a GPUPoolClass.
	ManagedPools []string
	// PoolCards are the cards of each managed pool, by name: every claim of the
	// pool names them (cardText). A managed pool that is not here is still
	// managed, and no claim is made in it.
	PoolCards map[string]PoolCards
	// ProductAttribute is the device attribute that holds the product name
	// (status.model). Empty means DefaultProductAttribute.
	ProductAttribute string
	// CardAttribute is the device attribute that identifies the parent card
	// (status.card). Empty means DefaultCardAttribute.
	CardAttribute string
	// TypeAttribute holds a device's type, "gpu" or "mig", and
	// ParentAttribute a MIG device's card (static MIG, decision 26). Empty
	// means inventory.DefaultTypeAttribute, inventory.DefaultParentAttribute.
	TypeAttribute, ParentAttribute string
	// DriverVersionAttribute and CUDAVersionAttribute hold a device's driver
	// and CUDA versions (GPUPool status.driverVersion, status.cudaVersion;
	// informational). Empty means inventory.DefaultDriverVersionAttribute,
	// inventory.DefaultCUDAVersionAttribute.
	DriverVersionAttribute, CUDAVersionAttribute string
	// AllocationPodImage is the image of the allocation pod.
	AllocationPodImage string
	// AllocationPodTolerationKeys are taint keys the allocation pod
	// tolerates, each with operator Exists, no value and no effect, so that
	// it tolerates every effect of the key (--allocation-pod-tolerations).
	// The claim's device is on one node, so the pod must be able to land on
	// a tainted GPU node. controller-restrictions-pods admits exactly these
	// keys (variable allocationPodTolerationKeys). Empty: no toleration.
	AllocationPodTolerationKeys []string
	// PolicyParams is the parameter ConfigMap of gpureservation-policy, from
	// which the controller reads the team label keys and the settings. The
	// zero name leaves the defaults.
	PolicyParams types.NamespacedName
	// UnschedulableAfter is how long an allocation pod may stay unschedulable
	// before the assignment reports it. Zero means two minutes.
	UnschedulableAfter time.Duration
	// Packing is how a claim steers the scheduler towards a card:
	// PackingLeastRemaining (the default when empty) or PackingNone.
	Packing string
	// SerializePerPool places the requests of a pool one at a time: a claim
	// is created only when no other claim of the pool is waiting for the
	// scheduler, so each placement sees the previous one. main sets it from
	// --serialize-per-pool, which defaults to true; the zero Config leaves it
	// off, as feature 5 behaved.
	SerializePerPool bool
	// SerializeTimeout caps how long one assignment holds its pool: an
	// assignment whose claim has waited for a reservation for longer no
	// longer counts as in flight, so a pool is never blocked for good.
	// Zero means DefaultSerializeTimeout.
	SerializeTimeout time.Duration
	// PositionAttribute is the device attribute that gives a device's
	// position on its card (the simulated driver's partition). Empty: no
	// position preference is possible.
	PositionAttribute string
	// PositionPreference makes a packed claim prefer, before its preferred
	// card, the device of that card that leaves the most larger shapes
	// available (the "position" alternative). Nil means the default: on
	// when PositionAttribute is set, off otherwise; Validate resolves it.
	PositionPreference *bool
	// ExpiryGrace is how long after its expiry an assignment is deleted,
	// once the pods that still use its claim are stopped (--expiry-grace).
	// Nil means DefaultExpiryGrace; zero deletes at expiry. Validate
	// resolves it and bounds it to [0, MaxExpiryGrace].
	ExpiryGrace *time.Duration
	// ReleaseStopDelay is how long after a release the pods still using
	// the claim are stopped (--release-stop-delay); ExpiryStopDelay how
	// long after an expiry, at the latest at the deletion
	// (--expiry-stop-delay). Nil means the default; Validate resolves them
	// and bounds them to [0, MaxStopDelay].
	ReleaseStopDelay *time.Duration
	ExpiryStopDelay  *time.Duration
	// Activity is how the controller measures GPU usage (--activity-*).
	Activity ActivityConfig
	// HistoryStep is the fine step of the usage histories
	// (--usage-history-step): zero means v1alpha1.HistoryFineStep; from
	// MinHistoryFineStep, dividing an hour. Shorter than 5 minutes only in
	// the development overlays, for the e2e suites.
	HistoryStep time.Duration
	// MaintenanceWebhookDir is where the administrator's maintenance
	// webhook Secret is mounted (--maintenance-webhook-dir, decision 87);
	// empty: no webhook.
	MaintenanceWebhookDir string
}

// ActivityConfig is the activity source of the usage figures and the Idle
// condition.
type ActivityConfig struct {
	// Source is ActivityNone (empty means none: no usage is measured, no
	// status.usage and no Idle condition), ActivityPrometheus or
	// ActivitySimulated.
	Source string
	// Interval is the time between two reads of the source, from
	// MinActivityInterval to MaxActivityInterval. Zero means
	// DefaultActivityInterval.
	Interval time.Duration
	// UUIDAttributes and InstanceAttribute name the device attributes that
	// carry the monitoring identity (usage.Attributes). Empty
	// UUIDAttributes means parentUUID,uuid.
	UUIDAttributes    []string
	InstanceAttribute string
	// URL, Namespace and CAFile are the Prometheus source's querier, the
	// DCGM exporter's namespace and the CA of the querier's certificate
	// (usage.PrometheusConfig). Empty URL and Namespace mean
	// usage.DefaultPrometheusURL and usage.DefaultPrometheusNamespace.
	URL, Namespace, CAFile string
}

// Activity sources (--activity-source).
const (
	ActivityNone       = "none"
	ActivityPrometheus = "prometheus"
	ActivitySimulated  = "simulated"
)

// Bounds and defaults of the activity configuration.
const (
	DefaultActivityInterval = time.Minute
	MinActivityInterval     = 10 * time.Second
	MaxActivityInterval     = 10 * time.Minute
	// DefaultActivityUUIDAttributes are the NVIDIA driver's: a MIG device
	// carries its card in parentUUID, a whole GPU its own uuid.
	DefaultActivityUUIDAttributes = "parentUUID,uuid"
)

// validate checks the activity configuration and fills in its defaults.
// The simulated source reads its ConfigMap in the application namespace,
// that of PolicyParams.
func (a *ActivityConfig) validate(params types.NamespacedName) []error {
	var errs []error
	switch a.Source {
	case "":
		a.Source = ActivityNone
	case ActivityNone:
	case ActivityPrometheus:
		a.URL = cmp.Or(a.URL, usage.DefaultPrometheusURL)
		a.Namespace = cmp.Or(a.Namespace, usage.DefaultPrometheusNamespace)
		if err := usage.ValidatePrometheus(a.URL, a.Namespace); err != nil {
			errs = append(errs, err)
		}
	case ActivitySimulated:
		if params.Namespace == "" {
			errs = append(errs, errors.New("activity source simulated needs --policy-params, whose namespace holds its ConfigMap"))
		}
	default:
		errs = append(errs, fmt.Errorf("activity source %q: want %s, %s or %s", a.Source, ActivityNone, ActivityPrometheus, ActivitySimulated))
	}
	if a.Interval == 0 {
		a.Interval = DefaultActivityInterval
	}
	if a.Interval < MinActivityInterval || a.Interval > MaxActivityInterval {
		errs = append(errs, fmt.Errorf("activity interval must be from %s to %s, got %s", MinActivityInterval, MaxActivityInterval, a.Interval))
	}
	if len(a.UUIDAttributes) == 0 {
		a.UUIDAttributes = SplitList(DefaultActivityUUIDAttributes)
	}
	names := slices.Clone(a.UUIDAttributes)
	if a.InstanceAttribute != "" {
		names = append(names, a.InstanceAttribute)
	}
	for _, n := range names {
		if err := validateAttributeName(n); err != nil {
			errs = append(errs, fmt.Errorf("activity attribute %q: %w", n, err))
		}
	}
	return errs
}

// PositionPreferenceOn reports whether the position preference is on, the
// default applied: on when PositionAttribute is set.
func (c *Config) PositionPreferenceOn() bool {
	if c.PositionPreference == nil {
		return c.PositionAttribute != ""
	}
	return *c.PositionPreference
}

// Default device attribute names, as the NVIDIA DRA driver publishes them.
const (
	DefaultProductAttribute = "productName"
	DefaultCardAttribute    = "parentUUID"
)

// Packing modes (--packing).
const (
	// PackingLeastRemaining prefers, among the cards that can take the
	// request, the one with the least remaining capacity, and lets the
	// scheduler fall back to any card.
	PackingLeastRemaining = "least-remaining"
	// PackingNone leaves the choice of the card to the scheduler.
	PackingNone = "none"
)

// ParseTolerationKeys splits the comma-separated taint keys of
// --allocation-pod-tolerations, dropping blanks.
func ParseTolerationKeys(s string) []string { return SplitList(s) }

// ParsePools splits a comma-separated list of pools, dropping blanks.
func ParsePools(s string) []string { return SplitList(s) }

// SplitList splits a comma-separated list, trimming the entries and dropping
// blanks; nil when none is left.
func SplitList(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// attributeIdentifier is a DRA attribute name without its domain: a C
// identifier of at most 32 characters.
var attributeIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,31}$`)

// validateAttributeName checks a device attribute name as DRA defines it:
// an optional DNS subdomain and "/", then a C identifier of at most 32
// characters.
func validateAttributeName(name string) error {
	ident := name
	if domain, id, ok := strings.Cut(name, "/"); ok {
		if bad := validation.IsDNS1123Subdomain(domain); len(bad) > 0 {
			return fmt.Errorf("domain %q: %s", domain, strings.Join(bad, "; "))
		}
		ident = id
	}
	if !attributeIdentifier.MatchString(ident) {
		return fmt.Errorf("%q is not a C identifier of at most 32 characters", ident)
	}
	return nil
}

// offersPool reports whether pool is one of the configured pools.
func (c *Config) offersPool(pool string) bool {
	return slices.Contains(c.Pools, pool)
}

// Validate checks the configuration and fills in defaults. No pool at all is
// valid, as in the portal: the last one was removed (pools.WarnWithoutPools).
func (c *Config) Validate() error {
	var errs []error
	seen := map[string]bool{}
	for _, p := range c.Pools {
		// A DeviceClass name is a DNS subdomain, as spec.pool's pattern requires.
		bad := validation.IsDNS1123Subdomain(p)
		switch {
		case len(bad) > 0:
			errs = append(errs, fmt.Errorf("pool %q is not a DeviceClass name: %s", p, strings.Join(bad, "; ")))
		case seen[p]:
			errs = append(errs, fmt.Errorf("pool %s is listed twice", p))
		}
		seen[p] = true
	}
	for _, p := range c.ManagedPools {
		if !seen[p] {
			errs = append(errs, fmt.Errorf("managed pool %s is not one of the pools", p))
		}
	}
	for p := range c.PoolCards {
		if !slices.Contains(c.ManagedPools, p) {
			errs = append(errs, fmt.Errorf("pool %s has a driver and a model but is not managed", p))
		}
	}
	if c.ProductAttribute == "" {
		c.ProductAttribute = DefaultProductAttribute
	}
	if c.CardAttribute == "" {
		c.CardAttribute = DefaultCardAttribute
	}
	c.TypeAttribute = cmp.Or(c.TypeAttribute, inventory.DefaultTypeAttribute)
	c.ParentAttribute = cmp.Or(c.ParentAttribute, inventory.DefaultParentAttribute)
	c.DriverVersionAttribute = cmp.Or(c.DriverVersionAttribute, inventory.DefaultDriverVersionAttribute)
	c.CUDAVersionAttribute = cmp.Or(c.CUDAVersionAttribute, inventory.DefaultCUDAVersionAttribute)
	// The card attribute is written into the claim's CEL selector, so it
	// must be a valid attribute name, not an expression.
	for flag, name := range map[string]string{"product attribute": c.ProductAttribute, "card attribute": c.CardAttribute,
		"type attribute": c.TypeAttribute, "parent attribute": c.ParentAttribute,
		"driver version attribute": c.DriverVersionAttribute, "cuda version attribute": c.CUDAVersionAttribute} {
		if err := validateAttributeName(name); err != nil {
			errs = append(errs, fmt.Errorf("%s %q: %w", flag, name, err))
		}
	}
	if c.AllocationPodImage == "" {
		errs = append(errs, errors.New("allocation pod image must be set"))
	}
	if err := pools.ValidateTolerationKeys(c.AllocationPodTolerationKeys); err != nil {
		errs = append(errs, fmt.Errorf("allocation pod tolerations: %w", err))
	}
	if c.UnschedulableAfter < 0 {
		errs = append(errs, fmt.Errorf("unschedulable delay must not be negative, got %s", c.UnschedulableAfter))
	}
	if c.UnschedulableAfter == 0 {
		c.UnschedulableAfter = defaultUnschedulableAfter
	}
	if c.SerializeTimeout < 0 {
		errs = append(errs, fmt.Errorf("serialize timeout must not be negative, got %s", c.SerializeTimeout))
	}
	if c.SerializeTimeout == 0 {
		c.SerializeTimeout = DefaultSerializeTimeout
	}
	if c.PositionAttribute != "" {
		// Written into the claim's CEL selector, as the card attribute.
		if err := validateAttributeName(c.PositionAttribute); err != nil {
			errs = append(errs, fmt.Errorf("position attribute %q: %w", c.PositionAttribute, err))
		}
	}
	grace := DefaultExpiryGrace
	if c.ExpiryGrace != nil {
		grace = *c.ExpiryGrace
	}
	if err := ValidateExpiryGrace(grace); err != nil {
		errs = append(errs, err)
	}
	c.ExpiryGrace = &grace
	c.ReleaseStopDelay = resolveStopDelay(&errs, "release stop delay", c.ReleaseStopDelay, DefaultReleaseStopDelay)
	c.ExpiryStopDelay = resolveStopDelay(&errs, "expiry stop delay", c.ExpiryStopDelay, DefaultExpiryStopDelay)
	on := c.PositionPreferenceOn()
	if on && c.PositionAttribute == "" {
		errs = append(errs, errors.New("position preference needs a position attribute"))
	}
	c.PositionPreference = &on
	errs = append(errs, c.Activity.validate(c.PolicyParams)...)
	if c.HistoryStep == 0 {
		c.HistoryStep = v1alpha1.HistoryFineStep
	}
	if c.HistoryStep < v1alpha1.MinHistoryFineStep || c.HistoryStep > v1alpha1.HistoryFineStep || time.Hour%c.HistoryStep != 0 {
		errs = append(errs, fmt.Errorf("usage history step must be from %s to %s and divide an hour, got %s",
			v1alpha1.MinHistoryFineStep, v1alpha1.HistoryFineStep, c.HistoryStep))
	}
	switch c.Packing {
	case "":
		c.Packing = PackingLeastRemaining
	case PackingLeastRemaining, PackingNone:
	default:
		errs = append(errs, fmt.Errorf("packing %q: want %s or %s", c.Packing, PackingLeastRemaining, PackingNone))
	}
	return errors.Join(errs...)
}

// resolveStopDelay returns d, or def when d is nil, adding an error to errs
// when it is out of bounds (ValidateStopDelay).
func resolveStopDelay(errs *[]error, name string, d *time.Duration, def time.Duration) *time.Duration {
	v := def
	if d != nil {
		v = *d
	}
	if err := ValidateStopDelay(name, v); err != nil {
		*errs = append(*errs, err)
	}
	return &v
}

// ValidateStopDelay checks a stop delay (--release-stop-delay,
// --expiry-stop-delay): from zero (stop at once) to MaxStopDelay.
func ValidateStopDelay(name string, d time.Duration) error {
	if d < 0 || d > MaxStopDelay {
		return fmt.Errorf("%s must be between 0 and %s, got %s", name, MaxStopDelay, d)
	}
	return nil
}

// ValidateExpiryGrace checks --expiry-grace: from zero (delete at expiry)
// to MaxExpiryGrace.
func ValidateExpiryGrace(d time.Duration) error {
	if d < 0 || d > MaxExpiryGrace {
		return fmt.Errorf("expiry grace must be between 0 and %s, got %s", MaxExpiryGrace, d)
	}
	return nil
}

// The stop grace period (F4): the longest grace period the controller gives
// a pod it stops at a stop date, whatever the pod's own
// terminationGracePeriodSeconds. Read live from the parameter ConfigMap.
// MinStopGracePeriod is the variable minStopGracePeriodSeconds of the policy
// controller-restrictions-pods, which admits no shorter forced stop.
const (
	ParamStopGracePeriod   = "stopGracePeriod"
	DefaultStopGracePeriod = 10 * time.Minute
	MinStopGracePeriod     = time.Minute
	MaxStopGracePeriod     = 720 * time.Hour
)

// ParseStopGracePeriod reads stopGracePeriod: absent or empty is the default.
func ParseStopGracePeriod(v string) (time.Duration, error) {
	if v == "" {
		return DefaultStopGracePeriod, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < MinStopGracePeriod || d > MaxStopGracePeriod {
		return 0, fmt.Errorf("%s is %q, want a duration from %s to %s", ParamStopGracePeriod, v, MinStopGracePeriod, MaxStopGracePeriod)
	}
	return d, nil
}

// CacheOptions limits the manager's caches to the objects the controller
// creates: allocation pods and claims labelled as part of the portal. The
// controller falls back to an uncached read where an object it owns may have
// lost its label. The GPUReservations and the claims, which namespace users
// write, are cached without what the controller does not read
// (trimReservation, trimClaim; F3, F8).
func CacheOptions(params types.NamespacedName, poolNames []string) cache.Options {
	byObject := map[client.Object]cache.ByObject{
		&corev1.Pod{}: {Label: labels.SelectorFromSet(labels.Set{LabelRole: RoleAllocation})},
		&resourcev1.ResourceClaim{}: {Label: labels.SelectorFromSet(labels.Set{LabelPartOf: PartOfValue}),
			Transform: trimClaim(poolNames)},
		&v1alpha1.GPUReservation{}: {Transform: trimReservation},
		// The reservation quotas only (decision 70): the ClusterRole lists
		// and watches resourcequotas by that name only.
		&corev1.ResourceQuota{}: {Field: fields.OneTermEqualSelector("metadata.name", ReservationQuotaName)},
		// The metadata of the nodes outside OpenGPUaaS only (F13), which the
		// publisher watches; other Node reads go to the API server.
		unmanagedNodeMetadata(): {Label: labels.SelectorFromSet(labels.Set{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse})},
	}
	if params.Name != "" {
		// The one parameter ConfigMap, for the team publisher: the controller's
		// Role allows list and watch on that name only.
		byObject[&corev1.ConfigMap{}] = cache.ByObject{Namespaces: map[string]cache.Config{
			params.Namespace: {FieldSelector: fields.OneTermEqualSelector("metadata.name", params.Name)},
		}}
	}
	return cache.Options{ByObject: byObject}
}

// ClientOptions keeps the usage histories out of the manager's cache: a Get
// through the manager's client would otherwise start a cluster-wide informer
// for the kind, which the controller's RBAC (no list, no watch) could not
// even sync. The controller reads them by name with the API reader and
// writes them directly (decision 38, F3, F8).
func ClientOptions() client.Options {
	return client.Options{Cache: &client.CacheOptions{
		DisableFor: []client.Object{&v1alpha1.GPUUsageHistory{}, &v1alpha1.GPUPoolHistory{}},
	}}
}

// maxKeptAnnotation bounds the value of an annotation the cache keeps: a
// longer one is no value the controller writes or accepts.
const maxKeptAnnotation = 4096

// kept returns the entries of keys whose value has at most
// maxKeptAnnotation bytes, nil when none is left.
func kept(in map[string]string, keys ...string) map[string]string {
	var out map[string]string
	for _, k := range keys {
		if v, ok := in[k]; ok && len(v) <= maxKeptAnnotation {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = v
		}
	}
	return out
}

// trimReservation drops from a cached GPUReservation what a namespace user
// may fill and the controller never reads: the managedFields, the labels,
// the owner references and every annotation but the reclaim mark (F3). The
// controller writes a reservation by merge patches of its own changes only,
// never by update, so what is dropped here is never written back.
func trimReservation(obj any) (any, error) {
	if ga, ok := obj.(*v1alpha1.GPUReservation); ok {
		ga.ManagedFields, ga.Labels, ga.OwnerReferences = nil, nil, nil
		ga.Annotations = kept(ga.Annotations, v1alpha1.AnnotationReclaim)
	}
	return obj, nil
}

// readChangedPredicate passes every event of a GPUReservation but an update
// that changed nothing the controller reads (audit C-5). The cache keeps only
// what it reads (trimReservation), so a change of the labels, the owner
// references or an annotation other than the reclaim mark arrives as the same
// object with a new resourceVersion: reconciling it would repeat the pod reads
// of its claim (stalePodUIDs) for nothing, as often as a tenant writes. A
// resync (same version) passes.
func readChangedPredicate() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		o, ook := e.ObjectOld.(*v1alpha1.GPUReservation)
		n, nok := e.ObjectNew.(*v1alpha1.GPUReservation)
		if !ook || !nok || o.ResourceVersion == n.ResourceVersion {
			return true
		}
		o, n = o.DeepCopy(), n.DeepCopy()
		o.ResourceVersion, n.ResourceVersion = "", ""
		return !equality.Semantic.DeepEqual(o, n)
	}}
}

// trimClaim drops from a cached claim what the controller does not read
// (F8). A claim of a listed pool, which only the controller can write
// (gpu-claim-write-protection), keeps its spec, status and labels, and its
// own annotations. Any other claim carrying the label is cut down to its
// identity, its controller reference and the controller's labels: it names no
// pool, so no mapper requeues anything for it, and it costs a few hundred bytes
// whatever its creator put in it. It is the controller's own, of a pool that
// has left the settings, and is then read from the API server before anything
// is decided on it (reconcileActive, release); or somebody's, labelled before
// the install or by whoever may update claim-label-protection. The controller
// only creates and deletes claims and patches the status of its own, so nothing
// dropped is written back.
func trimClaim(poolNames []string) toolscache.TransformFunc {
	return func(obj any) (any, error) {
		c, ok := obj.(*resourcev1.ResourceClaim)
		if !ok {
			return obj, nil
		}
		c.ManagedFields = nil
		// Before the names go, and again the same on a claim already cut down:
		// the cache may give one twice.
		nodes := claimNodesHash(c)
		c.Annotations = kept(c.Annotations, AnnotationPreferredCard, AnnotationPreferredPosition, AnnotationCardMemory)
		if nodes != "" && slices.Contains(poolNames, claimClass(c)) {
			metav1.SetMetaDataAnnotation(&c.ObjectMeta, annotationNodesHash, nodes)
		}
		if slices.Contains(poolNames, claimClass(c)) {
			return c, nil
		}
		ref := metav1.GetControllerOfNoCopy(c)
		c.Spec, c.Status, c.Finalizers, c.OwnerReferences = resourcev1.ResourceClaimSpec{}, resourcev1.ResourceClaimStatus{}, nil, nil
		if ref != nil {
			c.OwnerReferences = []metav1.OwnerReference{*ref}
		}
		c.Labels = kept(c.Labels, LabelPartOf, LabelAssignment, LabelRole)
		return c, nil
	}
}
