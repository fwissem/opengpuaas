package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// OpenGPUaaSName is the only name a OpenGPUaaS may have: the resource is
// a cluster-wide singleton, enforced by the CRD.
const OpenGPUaaSName = "cluster"

// OpenGPUaaSSpec is the configuration of the application the operator
// installs. Each field maps to a value of the private Kustomize overlay; the
// operator renders deploy/base with these values.
// +kubebuilder:validation:XValidation:rule="!has(self.organisationLabel) || size(self.organisationLabel) == 0 || self.organisationLabel != ((!has(self.teamLabel) || size(self.teamLabel) == 0) ? 'opengpuaas.io/team' : self.teamLabel)",message="organisationLabel must differ from teamLabel"
// +kubebuilder:validation:XValidation:rule="!has(self.mig) || !has(self.mig.mode) || self.mig.mode != 'Dynamic' || (has(self.mig.technologyPreviewAcknowledged) && self.mig.technologyPreviewAcknowledged)",message="Dynamic MIG is a Technology Preview, not for production: set mig.technologyPreviewAcknowledged to true"
// +kubebuilder:validation:XValidation:rule="!has(self.protectedDeviceClasses) || !self.protectedDeviceClasses.exists(c, c in self.pools)",message="a DeviceClass cannot be both a pool and protected: list it in pools or in protectedDeviceClasses"
// +kubebuilder:validation:XValidation:rule="((!has(self.levelLabel) || size(self.levelLabel) == 0) ? 'opengpuaas.io/level' : self.levelLabel) != ((!has(self.teamLabel) || size(self.teamLabel) == 0) ? 'opengpuaas.io/team' : self.teamLabel) && (!has(self.organisationLabel) || ((!has(self.levelLabel) || size(self.levelLabel) == 0) ? 'opengpuaas.io/level' : self.levelLabel) != self.organisationLabel)",message="levelLabel must differ from teamLabel and organisationLabel"
type OpenGPUaaSSpec struct {
	// Namespace is the application's namespace. It cannot be changed after
	// creation and may not be a system namespace. It must not exist yet, or
	// carry the label opengpuaas.io/application-namespace=true set
	// by a cluster administrator, and hold no RoleBinding but the
	// operator's own, OpenShift's defaults and the adoption binding
	// opengpuaas-operator-adoption.
	// +optional
	// +kubebuilder:default=opengpuaas
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="namespace is immutable"
	Namespace string `json:"namespace,omitempty"`

	// Images are the images the application runs, each pinned by digest.
	// Empty fields take the operator's defaults (the relatedImages of its
	// ClusterServiceVersion).
	// +optional
	Images OpenGPUaaSImages `json:"images,omitempty"`

	// Route configures the portal's Route.
	// +optional
	Route OpenGPUaaSRoute `json:"route,omitempty"`

	// Pools are the DeviceClass names the controller offers, in order: the
	// pools whose DeviceClass is made by hand. Write [] for none.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +listType=set
	Pools []string `json:"pools"`

	// AcknowledgedDeviceClasses are DeviceClasses outside the pools that
	// the operator does not count as bypassing them: classes an
	// administrator knows cannot select a pool driver's devices although
	// no selector pins them to a driver (another vendor's class, for
	// instance). Without them, such a class stops the install
	// (PoolsAvailable, reason UnprotectedDeviceClasses). A class whose
	// selector pins it to a pool driver cannot be acknowledged: it is
	// still refused, and the condition names it. The acknowledged classes
	// in force are named in the condition too.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +listType=set
	AcknowledgedDeviceClasses []string `json:"acknowledgedDeviceClasses,omitempty"`

	// ProtectedDeviceClasses are DeviceClasses that are not pools and are
	// never offered, but through which no user may claim either (decision
	// 48): the broad classes a GPU driver or operator owns and recreates,
	// such as the GPU Operator's gpu.nvidia.com, mig.nvidia.com and
	// vfio.gpu.nvidia.com. The user-side write protection (claims, claim
	// templates and pod extended resources) covers them as it covers the
	// pools; the controller can neither claim through them nor offer them.
	// A claim or template whose every request asks admin access is let
	// through for them (docs/architecture.md, decision 48). They are not
	// pools: a class may not be in both lists.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +listType=set
	ProtectedDeviceClasses []string `json:"protectedDeviceClasses,omitempty"`

	// ExtendedResourceNames are the extended resource names the pools'
	// DeviceClasses publish (spec.extendedResourceName), refused in pod
	// resources by gpu-extended-resource-protection.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=253
	// +listType=set
	ExtendedResourceNames []string `json:"extendedResourceNames,omitempty"`

	// DevicePluginResourceNames are the resource names of a GPU device
	// plugin, refused in the pod resources of namespaces with a team by
	// gpu-extended-resource-protection (decision 55): on the GPU Operator's
	// classic route its device plugin would hand such a pod a card outside
	// the portal. A name ending in * is a prefix. Absent: nvidia.com/gpu,
	// nvidia.com/gpu.shared and nvidia.com/mig-*; [] turns the rule off.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=253
	// +listType=set
	DevicePluginResourceNames []string `json:"devicePluginResourceNames,omitempty"`

	// Attributes name the device attributes the controller and the portal read.
	// +optional
	Attributes OpenGPUaaSAttributes `json:"attributes,omitempty"`

	// TeamLabel is the namespace label key whose value is the team of the
	// namespace: a team is every namespace that carries the same value, and a
	// namespace gets GPUs only with a team (the label set, not empty). A
	// label key, with or without a prefix. The operator writes it into the policy
	// parameters, which the controller and the portal read live, and into the
	// literal variable teamLabel of the policies that take no parameters. A prefix of
	// kubernetes.io, k8s.io or openshift.io (or a subdomain of them) is
	// refused: the platform sets such labels on every namespace.
	// +optional
	// +kubebuilder:default="opengpuaas.io/team"
	// +kubebuilder:validation:MaxLength=317
	TeamLabel string `json:"teamLabel,omitempty"`

	// OrganisationLabel is the optional namespace label key that groups
	// teams into organisations, for display and reports only. Empty: no
	// organisations anywhere. It differs from the team label, and the
	// reserved prefixes of the team label are refused here too.
	// +optional
	// +kubebuilder:validation:MaxLength=317
	OrganisationLabel string `json:"organisationLabel,omitempty"`

	// NewPoolsDefault is the default of a GPUPool the controller creates for
	// a newly listed pool: true opens it to every team, false leaves it to be
	// granted team by team. The operator writes it into the policy
	// parameters, which the controller reads live.
	// +optional
	// +kubebuilder:default=true
	NewPoolsDefault *bool `json:"newPoolsDefault,omitempty"`

	// LevelLabel is the namespace label key whose value is the namespace's
	// GPU service level, one of levels. Set by a trusted party (the
	// namespace-creation platform, a project template with a constant, a
	// cluster administrator), never by the user. A label key, with or without
	// a prefix, different from teamLabel and organisationLabel (a rule of
	// this resource). The operator refuses (condition SpecValid false) a key
	// that is not a label key or uses a reserved prefix of teamLabel; the API
	// server does not check those. The operator writes it into the policy
	// parameters and into the literal variable levelLabel.
	// +optional
	// +kubebuilder:default="opengpuaas.io/level"
	// +kubebuilder:validation:MaxLength=317
	LevelLabel string `json:"levelLabel,omitempty"`

	// Levels are the service levels, lowest first: the first is where every
	// namespace starts and opens the default pools; each next one adds the
	// pools whose spec.level names it. The operator writes the names and
	// each level's Timed durations into the policy parameters.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:default={{name: "default", timedDefault: "72h", timedMaximum: "720h"},{name: "gold", timedDefault: "72h", timedMaximum: "720h"},{name: "premium", timedDefault: "72h", timedMaximum: "720h"}}
	Levels []ServiceLevel `json:"levels,omitempty"`

	// ExpiryGrace is how long after its expiry an assignment is deleted, from
	// 0 to 720h. Empty: the controller's default (72h).
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s') && duration(self) <= duration('720h')",message="expiryGrace must be from 0 to 720h"
	ExpiryGrace *metav1.Duration `json:"expiryGrace,omitempty"`

	// ReleaseStopDelay is how long after a release the pods still using the
	// reservation's claim are stopped, from 0 to 720h. Empty: the
	// controller's default (15m).
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s') && duration(self) <= duration('720h')",message="releaseStopDelay must be from 0 to 720h"
	ReleaseStopDelay *metav1.Duration `json:"releaseStopDelay,omitempty"`

	// ExpiryStopDelay is how long after its expiry the pods still using an
	// expired reservation's claim are stopped, from 0 to 720h; the
	// reservation itself stays, renewable, until expiryGrace has passed,
	// and a delay longer than expiryGrace stops them at the deletion.
	// Empty: the controller's default (24h).
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s') && duration(self) <= duration('720h')",message="expiryStopDelay must be from 0 to 720h"
	ExpiryStopDelay *metav1.Duration `json:"expiryStopDelay,omitempty"`

	// Idle sets when a reservation counts as idle.
	// +optional
	Idle OpenGPUaaSIdle `json:"idle,omitempty"`

	// Activity sets where the controller reads GPU usage, which the idle
	// flag and the release of idle reservations rest on.
	// +optional
	Activity OpenGPUaaSActivity `json:"activity,omitempty"`

	// Monitoring sets which Prometheus scrapes the controller and the
	// portal (decision 84).
	// +optional
	Monitoring OpenGPUaaSMonitoring `json:"monitoring,omitempty"`

	// MIG sets the cluster's MIG mode (decision 26): Static, the supported
	// default, or Dynamic, a Technology Preview accepted only with
	// technologyPreviewAcknowledged. The operator writes it into the policy
	// parameters (keys migMode and migTechnologyPreviewAcknowledged), which
	// the controller reads live. The setting never adds capacity: sizes and
	// fit come from what the driver publishes; a setting that disagrees with
	// the driver holds new reservations on its pools (MIGModeMismatch).
	// +optional
	MIG OpenGPUaaSMIG `json:"mig,omitempty"`

	// Billing sets how long billing records are kept.
	// +optional
	Billing OpenGPUaaSBilling `json:"billing,omitempty"`

	// Reservations sets the limit on new reservations.
	// +optional
	Reservations OpenGPUaaSReservations `json:"reservations,omitempty"`

	// Placement sets how the controller places requests on cards.
	// +optional
	Placement OpenGPUaaSPlacement `json:"placement,omitempty"`

	// Secrets name the two Secrets the administrator creates in the
	// application namespace before creating this resource.
	// +optional
	Secrets OpenGPUaaSSecrets `json:"secrets,omitempty"`

	// MaintenanceWebhook posts the maintenance warnings of the pools to a
	// webhook (decision 87). Off unless secret is set.
	// +optional
	MaintenanceWebhook OpenGPUaaSMaintenanceWebhook `json:"maintenanceWebhook,omitempty"`

	// Notifications enables reservation notices independently of maintenance.
	// +optional
	Notifications OpenGPUaaSNotifications `json:"notifications,omitempty"`

	// UnmanagedNodes configures the nodes outside OpenGPUaaS (feature F13).
	// +optional
	UnmanagedNodes OpenGPUaaSUnmanagedNodes `json:"unmanagedNodes,omitempty"`

	// OpenShiftAI configures the OpenShift AI option (decision 101).
	// +optional
	OpenShiftAI OpenGPUaaSOpenShiftAI `json:"openshiftAI,omitempty"`

	// Resources override the requests and limits of each component.
	// +optional
	Resources OpenGPUaaSResources `json:"resources,omitempty"`

	// NodePlacement applies to the three Deployments.
	// +optional
	NodePlacement OpenGPUaaSNodePlacement `json:"nodePlacement,omitempty"`

	// AllocationPod configures the short-lived allocation pod the
	// controller creates in a user namespace.
	// +optional
	AllocationPod OpenGPUaaSAllocationPod `json:"allocationPod,omitempty"`

	// Reviewed has no effect on the application. A cluster administrator
	// changes it (to a date, a ticket, a name) after reviewing a spec the
	// operator reports as untrusted (condition SpecUntrusted): any spec
	// change increases metadata.generation, and an annotation change does
	// not.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Reviewed string `json:"reviewed,omitempty"`
}

// OpenGPUaaSIdle sets the idle flag of reservations and their release for
// inactivity.
type OpenGPUaaSIdle struct {
	// Threshold is how long a reservation's GPU must go without activity
	// for the reservation to be flagged idle (condition Idle), from 1m to
	// 720h. Empty: 4h. The operator writes it into the policy parameters
	// (key idleThreshold), which the controller reads live. The flag itself
	// releases nothing.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m') && duration(self) <= duration('720h')",message="idle.threshold must be from 1m to 720h"
	Threshold *metav1.Duration `json:"threshold,omitempty"`
	// Release switches the release of idle Timed reservations: On (the
	// default when empty) or Off. On, a Timed reservation whose GPU had no
	// activity for releaseDelay is released (Expired, then deleted, its pods
	// stopped), after a warning a lead before (a day, or half the delay when
	// shorter). An active Lifetime reservation is never released for
	// inactivity. The operator writes it into the policy parameters (key
	// idleRelease), which the controller reads live; Off withdraws every
	// scheduled release at once. Without an activity source nothing is
	// measured, so nothing is released.
	// +optional
	// +kubebuilder:validation:Enum=On;Off
	Release IdleRelease `json:"release,omitempty"`
	// ReleaseDelay is how long without GPU activity releases an idle Timed
	// reservation, from 2m to 720h; the threshold when that is longer.
	// Empty: 48h. Written into the policy parameters (key
	// idleReleaseDelay), read live.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('2m') && duration(self) <= duration('720h')",message="idle.releaseDelay must be from 2m to 720h"
	ReleaseDelay *metav1.Duration `json:"releaseDelay,omitempty"`
}

// OpenGPUaaSActivity is the controller's GPU activity source (its
// --activity-source, --activity-url and --activity-namespace).
type OpenGPUaaSActivity struct {
	// Source is none (the default: nothing is measured, so nothing is
	// flagged idle or released) or prometheus: the NVIDIA DCGM exporter's
	// series, read through the Thanos querier with the controller's
	// ServiceAccount token and the service CA (read once at start: restart
	// the controller after it rotates). The token must be allowed to read
	// the metrics of the namespace below, and the operator does not create
	// that Role: a cluster administrator applies the file
	// deploy/components/activity-prometheus/activity-prometheus.yaml alone
	// (oc apply -f), with the Role's namespace set to the GPU operator's
	// namespace and the RoleBinding subject's namespace set to the
	// application namespace (spec.namespace). Without it every read is
	// refused and every reservation's usage stays unknown.
	// +optional
	// +kubebuilder:validation:Enum=none;prometheus
	Source ActivitySource `json:"source,omitempty"`
	// URL is the querier, https. Empty: the tenancy port of the Thanos
	// querier, https://thanos-querier.openshift-monitoring.svc:9092, which
	// lets the token read the one namespace below. The controller sends its
	// ServiceAccount token, which carries its cluster-wide rights, to this
	// host: name only the cluster's own querier. Only those who may escalate
	// ClusterRoles may change this object.
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https://[^\s?#@]+$`
	URL string `json:"url,omitempty"`
	// Namespace is the namespace of the DCGM exporter, the constant label
	// filter of every query. Empty: nvidia-gpu-operator.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Namespace string `json:"namespace,omitempty"`
}

// OpenGPUaaSMonitoring sets the monitoring stack that scrapes the
// application (decision 84).
type OpenGPUaaSMonitoring struct {
	// Mode is Platform (the default when empty: the platform Prometheus
	// scrapes with its own token, and the namespace carries the label
	// openshift.io/cluster-monitoring=true) or UserWorkload: the
	// user-workload Prometheus scrapes with the token Secret of the
	// ServiceAccount opengpuaas-metrics-scraper, whose only right is get on
	// /metrics (of any endpoint that authorizes it with a
	// SubjectAccessReview, the API server's included), and the operator
	// removes the platform label from the
	// namespace. UserWorkload needs user workload monitoring enabled by a
	// cluster administrator; until it is, MonitoringReady is False
	// (UserWorkloadMonitoringDisabled). The operator does not render the
	// alerts (deploy/components/alerts).
	// +optional
	// +kubebuilder:validation:Enum=Platform;UserWorkload
	Mode MonitoringMode `json:"mode,omitempty"`
}

// MonitoringMode is the monitoring stack that scrapes the application.
type MonitoringMode string

// The values of OpenGPUaaS spec.monitoring.mode.
const (
	MonitoringPlatform     MonitoringMode = "Platform"
	MonitoringUserWorkload MonitoringMode = "UserWorkload"
)

// ActivitySource is the controller's GPU activity source.
type ActivitySource string

// The values of OpenGPUaaS spec.activity.source. The simulated source of
// development clusters is not offered.
const (
	ActivitySourceNone       ActivitySource = "none"
	ActivitySourcePrometheus ActivitySource = "prometheus"
)

// MIG modes of the install setting and of the detection (decision 26).
const (
	MIGModeStatic  = "Static"
	MIGModeDynamic = "Dynamic"
	// MIGModeNone and MIGModeMixed are detected only: whole GPUs alone, or
	// both MIG signals at once (gated whatever the setting).
	MIGModeNone  = "None"
	MIGModeMixed = "Mixed"
)

// MIGTechnologyPreviewNote is the wording of Dynamic MIG on the install
// object's status (and the Settings page and docs).
const MIGTechnologyPreviewNote = "Dynamic MIG: Technology Preview, not for production; needs OpenShift 5.0 or Kubernetes 1.36 or later and the driver's alpha DynamicMIG gate"

// ConditionMIGModeMismatch is True on a GPUPool, and on the OpenGPUaaS, when
// the MIG mode the cluster is set to and what a pool's driver publishes
// disagree (or the driver publishes both): no new reservation on that pool;
// nothing running is touched.
const ConditionMIGModeMismatch = "MIGModeMismatch"

// Reasons of condition MIGModeMismatch.
const (
	// MIGReasonSettingStatic: the setting is Static, the driver dynamic.
	MIGReasonSettingStatic = "SettingStatic"
	// MIGReasonSettingDynamic: the setting is Dynamic, the driver static.
	MIGReasonSettingDynamic = "SettingDynamic"
	// MIGReasonMixed: the driver publishes static and dynamic MIG at once.
	MIGReasonMixed = "Mixed"
	// MIGReasonAligned (False): the setting and the driver agree, or the
	// driver publishes whole GPUs only.
	MIGReasonAligned = "Aligned"
)

// OpenGPUaaSMIG is the cluster's MIG mode.
type OpenGPUaaSMIG struct {
	// Mode is Static (pre-cut MIG slices, the layout fixed outside the
	// product) or Dynamic (slices cut on demand: Technology Preview).
	// +optional
	// +kubebuilder:default=Static
	// +kubebuilder:validation:Enum=Static;Dynamic
	Mode string `json:"mode,omitempty"`
	// TechnologyPreviewAcknowledged must be true for Dynamic: Dynamic MIG is
	// a Technology Preview, not for production.
	// +optional
	TechnologyPreviewAcknowledged bool `json:"technologyPreviewAcknowledged,omitempty"`
}

// OpenGPUaaSMIGStatus is the MIG mode in force and what the pools' drivers
// publish, aggregated by the operator from the GPUPools' status.migMode.
// Informational: placement reads neither.
type OpenGPUaaSMIGStatus struct {
	// Mode is the setting applied: Static or Dynamic.
	Mode string `json:"mode"`
	// Detected is what the listed pools' drivers publish: None, Static,
	// Dynamic or Mixed (pools that disagree with each other), empty while
	// no pool has been read.
	Detected string `json:"detected"`
	// Note is, for Dynamic, the Technology Preview wording.
	// +optional
	Note string `json:"note,omitempty"`
}

// OpenGPUaaSBilling sets the billing records.
type OpenGPUaaSBilling struct {
	// RetentionMonths is how many months a billing record is kept after the
	// month of its last interval, from 2 to 120; records of reservations
	// that still hold GPUs are never deleted. Empty: 13. A lower value
	// deletes the older records for good. The operator writes it into the
	// policy parameters (key billingRetentionMonths).
	// +optional
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=120
	RetentionMonths *int32 `json:"retentionMonths,omitempty"`

	// PauseWhileCardUnhealthy, when true, closes the billing interval of a
	// reservation when its card turns unhealthy (close reason CardUnhealthy)
	// and opens a new one when it recovers, so the time on a sick card is
	// not billed; the reservation keeps its card and its end date (decision
	// 85). Of several whole cards only the sick ones are not billed (decision
	// 113). Omitted means true. Explicit false bills unhealthy time for holds
	// that have not paused. Enabling during a fault can pause at the fault
	// time or a later billing split. The operator writes it into the
	// policy parameters (key billingPauseWhileCardUnhealthy).
	// +optional
	PauseWhileCardUnhealthy *bool `json:"pauseWhileCardUnhealthy,omitempty"`

	// Currency is the currency of the pools' prices, an ISO 4217 code such as
	// EUR. Empty: the prices are cost units. It holds for the prices added or
	// edited from then on: those the controller has seen keep theirs, so a
	// change never renames an amount. The operator writes it into the policy
	// parameters (key billingCurrency).
	// +optional
	// +kubebuilder:validation:MaxLength=3
	// +kubebuilder:validation:Pattern=`^[A-Z]{3}$`
	Currency string `json:"currency,omitempty"`
}

// OpenGPUaaSReservations sets the limit on new reservations (decision 32).
type OpenGPUaaSReservations struct {
	// CreationsPerHour is how many GPUReservations a namespace may create
	// per rolling hour, from 0 to 1000; 0 is no limit. Empty: 30. The
	// controller refuses the one over the limit (Failed, OverCreationLimit),
	// whoever creates it; deleting reservations does not lower the count.
	// The operator writes it into the policy parameters (key
	// reservationCreationsPerHour).
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000
	CreationsPerHour *int32 `json:"creationsPerHour,omitempty"`

	// MinimumDuration is the shortest spec.duration a reservation may ask
	// for, from 1s to 24h and at most every level's timedMaximum. Empty:
	// the shorter of 10m and the smallest timedMaximum. gpureservation-policy
	// refuses a request or an extension below it (a shortening passes), and
	// so does the controller (decision 66). The operator writes it
	// into the policy parameters (key minimumDuration).
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1s') && duration(self) <= duration('24h')",message="minimumDuration must be from 1s to 24h"
	MinimumDuration *metav1.Duration `json:"minimumDuration,omitempty"`

	// DurationFrom is where a reservation's duration and its level's
	// maximum count from: Creation or Reserved (the default), the
	// first time it holds a GPU (status.reservedAt), so the time a request
	// waits does not shorten it (decision 85). A waiting request still
	// expires at its creation + duration; a reservation that held before
	// the switch keeps its end date. The operator writes it into the policy
	// parameters (key reservationDurationFrom).
	// +optional
	// +kubebuilder:validation:Enum=Creation;Reserved
	DurationFrom string `json:"durationFrom,omitempty"`
}

// IdleRelease switches the release of idle reservations.
type IdleRelease string

// The values of OpenGPUaaS spec.idle.release.
const (
	IdleReleaseOn  IdleRelease = "On"
	IdleReleaseOff IdleRelease = "Off"
)

// MaxServiceLevels bounds OpenGPUaaS spec.levels (the CRD's MaxItems) and the
// levels the parameters may name.
const MaxServiceLevels = 8

// ServiceLevel is one GPU service level and the Timed durations of its
// namespaces.
// +kubebuilder:validation:XValidation:rule="!has(self.timedDefault) || !has(self.timedMaximum) || duration(self.timedDefault) <= duration(self.timedMaximum)",message="timedDefault must be at most timedMaximum"
type ServiceLevel struct {
	// Name is the value of the level label.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`
	Name string `json:"name"`
	// TimedDefault is the duration the portal proposes for a Timed
	// reservation, from 1m to 8760h.
	// +optional
	// +kubebuilder:default="72h"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m') && duration(self) <= duration('8760h')",message="timedDefault must be between 1m and 8760h"
	TimedDefault *metav1.Duration `json:"timedDefault,omitempty"`
	// TimedMaximum is the longest a Timed reservation may run, counted as
	// durationFrom says, from 1m to 8760h. A lower value applies to new
	// requests and extensions only: running reservations keep their end date.
	// +optional
	// +kubebuilder:default="720h"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m') && duration(self) <= duration('8760h')",message="timedMaximum must be between 1m and 8760h"
	TimedMaximum *metav1.Duration `json:"timedMaximum,omitempty"`
}

// OpenGPUaaSImages are the application's images, by digest.
type OpenGPUaaSImages struct {
	// Application is the image of the controller, the portal and the
	// short-lived allocation pod (its /usr/local/bin/hold).
	// +optional
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([-a-zA-Z0-9._:]*[a-zA-Z0-9])?(/[a-z0-9]([-a-z0-9._]*[a-z0-9])?)+@sha256:[a-f0-9]{64}$`
	Application string `json:"application,omitempty"`
	// OAuthProxy is the image of the portal's login proxy.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([-a-zA-Z0-9._:]*[a-zA-Z0-9])?(/[a-z0-9]([-a-z0-9._]*[a-z0-9])?)+@sha256:[a-f0-9]{64}$`
	OAuthProxy string `json:"oauthProxy,omitempty"`
}

// OpenGPUaaSRoute configures the portal's Route.
type OpenGPUaaSRoute struct {
	// Host is the Route's host, which must be under the cluster ingress
	// domain (ingresses.config.openshift.io/cluster, spec.domain): it is
	// also the OAuth redirect URI. Empty: the router assigns one.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Host string `json:"host,omitempty"`
}

// OpenGPUaaSAttributes name device attributes of the DRA driver.
type OpenGPUaaSAttributes struct {
	// Product is the attribute holding the product name.
	// +optional
	// +kubebuilder:default=model
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z_][A-Za-z0-9_]{0,31})?$`
	Product string `json:"product,omitempty"`
	// Card is the attribute identifying the parent card.
	// +optional
	// +kubebuilder:default=uuid
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z_][A-Za-z0-9_]{0,31})?$`
	Card string `json:"card,omitempty"`
	// Type is the attribute holding a device's type: gpu for a whole card,
	// mig for a pre-cut MIG slice (static MIG).
	// +optional
	// +kubebuilder:default=type
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z_][A-Za-z0-9_]{0,31})?$`
	Type string `json:"type,omitempty"`
	// Parent is the attribute naming the card of a MIG device (static MIG).
	// +optional
	// +kubebuilder:default=parentUUID
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z_][A-Za-z0-9_]{0,31})?$`
	Parent string `json:"parent,omitempty"`
	// Position is the attribute giving a device's position on its card.
	// Unset: partition; empty: no position attribute.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z_][A-Za-z0-9_]{0,31})?$`
	Position *string `json:"position,omitempty"`
	// DriverVersion is the attribute holding a device's driver version,
	// shown per pool (informational).
	// +optional
	// +kubebuilder:default=driverVersion
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z_][A-Za-z0-9_]{0,31})?$`
	DriverVersion string `json:"driverVersion,omitempty"`
	// CUDAVersion is the attribute holding a device's CUDA version, shown
	// per pool (informational).
	// +optional
	// +kubebuilder:default=cudaDriverVersion
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z_][A-Za-z0-9_]{0,31})?$`
	CUDAVersion string `json:"cudaVersion,omitempty"`
}

// OpenGPUaaSPlacement mirrors the controller's placement arguments.
type OpenGPUaaSPlacement struct {
	// Packing is least-remaining or none.
	// +optional
	// +kubebuilder:default=least-remaining
	// +kubebuilder:validation:Enum=least-remaining;none
	Packing string `json:"packing,omitempty"`
	// SerializePerPool places the requests of a pool one at a time.
	// +optional
	SerializePerPool *bool `json:"serializePerPool,omitempty"`
	// SerializeTimeout is the longest time one request may hold its pool.
	// +optional
	SerializeTimeout *metav1.Duration `json:"serializeTimeout,omitempty"`
	// PositionPreference turns the position preference on.
	// +optional
	PositionPreference *bool `json:"positionPreference,omitempty"`
}

// OpenGPUaaSSecrets name the Secrets of the login proxy.
type OpenGPUaaSSecrets struct {
	// Session names the Secret with the key session_secret.
	// +optional
	// +kubebuilder:default=opengpuaas-portal-session
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Session string `json:"session,omitempty"`
	// OAuthClient names the Secret with the key client_secret, which the
	// operator writes into the OAuthClient opengpuaas.
	// +optional
	// +kubebuilder:default=opengpuaas-portal-oauth-client
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	OAuthClient string `json:"oauthClient,omitempty"`
}

// OpenGPUaaSNotifications selects reservation notices. With no webhook the
// notices remain local. Webhook delivery requires a signing key.
type OpenGPUaaSNotifications struct {
	// Events defaults to an empty set. Maintenance notices are unaffected.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=4
	// +kubebuilder:validation:items:Enum=expiry_soon;stop_time;request_served;idle_warning
	Events []string `json:"events,omitempty"`

	// ExpiryNoticeHours is the lead time for expiry_soon. Defaults to 24.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=168
	ExpiryNoticeHours *int32 `json:"expiryNoticeHours,omitempty"`
}

// OpenGPUaaSMaintenanceWebhook names the Secret of the maintenance webhook,
// which the administrator creates in the application namespace with the
// keys url (https, required), hmac_key (optional, at least 32 bytes: the
// body is signed), bearer_token (optional) and ca.crt (optional PEM, else
// the system roots). The operator mounts it read-only and optional into the
// controller, which reads it at each send and never reads it through the
// API; a missing Secret sends nothing. The leader controller then posts one
// JSON per change of a card's maintenance (scheduled, started, cleared)
// with the pool, card, node, date, a reservation count and team names,
// never namespaces or users.
type OpenGPUaaSMaintenanceWebhook struct {
	// Secret names the Secret; empty (the default): no webhook.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*)?$`
	Secret string `json:"secret,omitempty"`
}

// OpenGPUaaSUnmanagedNodes configures the nodes labelled
// opengpuaas.io/managed=false (F13).
type OpenGPUaaSUnmanagedNodes struct {
	// SwitchGPUStack lets the controller switch the GPU stack of such a node
	// once no reservation is left on it, on the classic route: the DRA
	// driver's kubelet plugin off (label opengpuaas.io/gpu-stack=whole, which
	// its DaemonSet's node affinity must exclude), MIG off
	// (nvidia.com/mig.config=all-disabled, the layout saved) and the device
	// plugin on; and back, in the reverse order, when the label goes and no
	// pod uses a device-plugin GPU there (decision 90). The operator writes it
	// into the policy parameters (key switchGPUStack), which the controller
	// reads live. False (the default): the phases are only published.
	// +optional
	SwitchGPUStack bool `json:"switchGPUStack,omitempty"`
}

// OpenGPUaaSOpenShiftAI configures the OpenShift AI option.
type OpenGPUaaSOpenShiftAI struct {
	// Enabled lets a workbench or a model server of OpenShift AI that names a
	// reservation's hardware profile get its GPU: the operator then installs
	// a helper with its webhook and three admission policies, once it finds
	// OpenShift AI 3.5 or later. False (the default): none of these objects
	// exists. The condition OpenShiftAIReady reports the option, which never
	// holds the rest of the application. Turned off, running workloads keep
	// their GPU until their reservation ends.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
}

// OpenGPUaaSResources override the requests and limits per component.
type OpenGPUaaSResources struct {
	// +optional
	Controller *corev1.ResourceRequirements `json:"controller,omitempty"`
	// +optional
	Portal *corev1.ResourceRequirements `json:"portal,omitempty"`
	// +optional
	Proxy *corev1.ResourceRequirements `json:"proxy,omitempty"`
}

// OpenGPUaaSNodePlacement places the application's pods.
type OpenGPUaaSNodePlacement struct {
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// +optional
	// +listType=atomic
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
}

// OpenGPUaaSAllocationPod configures the allocation pod.
type OpenGPUaaSAllocationPod struct {
	// TolerationKeys are the taint keys of the GPU nodes the allocation pod
	// tolerates, such as nvidia.com/gpu: each becomes a toleration with
	// operator Exists, no value and no effect (every effect of the key).
	// The claim's device is on one node, so on tainted GPU nodes no claim
	// is allocated without them. The operator writes them into the
	// controller's --allocation-pod-tolerations and into the policy
	// controller-restrictions-pods, which admits no other toleration. Keys
	// under node.kubernetes.io/ and node-role.kubernetes.io/ are refused.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(k, !k.startsWith('node.kubernetes.io/') && !k.startsWith('node-role.kubernetes.io/'))",message="the platform's taint keys (node.kubernetes.io/, node-role.kubernetes.io/) cannot be tolerated"
	// +kubebuilder:validation:items:MaxLength=317
	// +kubebuilder:validation:items:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`
	// +listType=set
	TolerationKeys []string `json:"tolerationKeys,omitempty"`
}

// OpenGPUaaSSettings are the settings the admission policies currently
// carry, recorded so that a change is applied in a safe order.
type OpenGPUaaSSettings struct {
	// +optional
	// +listType=atomic
	Pools []string `json:"pools,omitempty"`
	// +optional
	TeamLabel string `json:"teamLabel,omitempty"`
	// +optional
	AllocationPodImage string `json:"allocationPodImage,omitempty"`
	// +optional
	// +listType=atomic
	AllocationPodTolerationKeys []string `json:"allocationPodTolerationKeys,omitempty"`
	// +optional
	// +listType=atomic
	ProtectedDeviceClasses []string `json:"protectedDeviceClasses,omitempty"`
	// ManagedPools are those of Pools that have a GPUPoolClass.
	// +optional
	// +listType=atomic
	ManagedPools []string `json:"managedPools,omitempty"`
}

// OpenGPUaaSStatus is the observed state of the application.
type OpenGPUaaSStatus struct {
	// ObservedGeneration is the generation of the spec last reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Conditions report each part: WriteProtectionReady, SpecUntrusted,
	// SpecValid, PermissionsReady, NamespaceReady, PoliciesReady,
	// PoliciesTypeChecked, RBACReady, ConfigurationReady, NetworkReady,
	// MonitoringReady, RouteReady, RouteAdmitted, OAuthClientReady,
	// DeploymentsReady, PoolsAvailable, MIGModeMismatch, Ready,
	// OpenShiftAIReady while that option is on, and Deleting during removal.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Namespace is the namespace the application was installed into.
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// PolicySettings are the settings the admission policies carry.
	// +optional
	PolicySettings *OpenGPUaaSSettings `json:"policySettings,omitempty"`
	// ObservedPools are the pools the running Deployments offer.
	// +optional
	// +listType=atomic
	ObservedPools []string `json:"observedPools,omitempty"`
	// MissingPools are pools that have no DeviceClass.
	// +optional
	// +listType=atomic
	MissingPools []string `json:"missingPools,omitempty"`
	// RouteHost is the portal's host.
	// +optional
	RouteHost string `json:"routeHost,omitempty"`
	// RemainingAssignments is the number of GPUReservations that block the
	// removal of the application.
	// +optional
	RemainingAssignments int32 `json:"remainingAssignments,omitempty"`
	// AppliedSpec is the last spec that passed validation. While the
	// current spec is invalid, the operator keeps repairing drift with it.
	// +optional
	AppliedSpec *OpenGPUaaSSpec `json:"appliedSpec,omitempty"`
	// UnexpectedRoleBindings are the RoleBindings of the application
	// namespace other than these, each with its expected role and subjects:
	// a binding the operator renders for the spec in either monitoring mode,
	// an OpenShift default binding, and the adoption binding
	// opengpuaas-operator-adoption, which gives only the operator's
	// ServiceAccount the local Role of the same name. The operator does not
	// install into the namespace while any is listed.
	// +optional
	// +listType=atomic
	UnexpectedRoleBindings []string `json:"unexpectedRoleBindings,omitempty"`
	// UnexpectedServiceAccountUse lists, in an application namespace that
	// existed before the operator took it, the ServiceAccounts with the
	// application's names that lack the operator's label
	// (ServiceAccount/<name>). Before the operator's first install there it
	// lists every ServiceAccount with such a name and every Pod,
	// ReplicationController, Deployment, ReplicaSet, StatefulSet, DaemonSet,
	// Job, CronJob and DeploymentConfig (<Kind>/<name>), whoever created it.
	// The operator does not install into the namespace while any is listed.
	// +optional
	// +listType=atomic
	UnexpectedServiceAccountUse []string `json:"unexpectedServiceAccountUse,omitempty"`
	// MIG is the MIG mode in force and what the pools' drivers publish.
	// +optional
	MIG *OpenGPUaaSMIGStatus `json:"mig,omitempty"`
	// UntrustedGeneration reports the generation up to which the spec is
	// untrusted, because it may have been written while the write
	// protection was missing or loosened (the record itself is kept on the
	// policy opengpuaas-write-protection, which only cluster
	// administrators and the operator may write). The operator installs,
	// changes and removes nothing until metadata.generation is greater.
	// +optional
	UntrustedGeneration int64 `json:"untrustedGeneration,omitempty"`
}

// OpenGPUaaS configures the OpenGPUaaS application on the cluster. The
// operator reconciles the one instance, named cluster.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=opengpuaas
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'cluster'",message="there is one OpenGPUaaS, named cluster"
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=`.status.namespace`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Host",type=string,JSONPath=`.status.routeHost`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type OpenGPUaaS struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   OpenGPUaaSSpec   `json:"spec"`
	Status OpenGPUaaSStatus `json:"status,omitempty"`
}

// OpenGPUaaSList is a list of OpenGPUaaS.
// +kubebuilder:object:root=true
type OpenGPUaaSList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []OpenGPUaaS `json:"items"`
}
