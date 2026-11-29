package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DRAGPUPortalName is the only name a DRAGPUPortal may have: the resource is
// a cluster-wide singleton, enforced by the CRD.
const DRAGPUPortalName = "cluster"

// DRAGPUPortalSpec is the configuration of the application the operator
// installs. Each field maps to a value of the private Kustomize overlay; the
// operator renders deploy/base with these values.
type DRAGPUPortalSpec struct {
	// Namespace is the application's namespace. It cannot be changed after
	// creation and may not be a system namespace. It must not exist yet, or
	// carry the label gaas.dra-gpu-portal.io/application-namespace=true set
	// by a cluster administrator, and hold no RoleBinding but the
	// operator's own and OpenShift's defaults.
	// +optional
	// +kubebuilder:default=dra-gpu-portal
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="namespace is immutable"
	Namespace string `json:"namespace,omitempty"`

	// Images are the images the application runs, each pinned by digest.
	// Empty fields take the operator's defaults (the relatedImages of its
	// ClusterServiceVersion).
	// +optional
	Images DRAGPUPortalImages `json:"images,omitempty"`

	// Route configures the portal's Route.
	// +optional
	Route DRAGPUPortalRoute `json:"route,omitempty"`

	// Pools are the DeviceClass names the controller offers, in order.
	// +kubebuilder:validation:MinItems=1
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

	// ExtendedResourceNames are the extended resource names the pools'
	// DeviceClasses publish (spec.extendedResourceName), refused in pod
	// resources by gpu-extended-resource-protection.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=253
	// +listType=set
	ExtendedResourceNames []string `json:"extendedResourceNames,omitempty"`

	// Attributes name the device attributes the controller and the portal read.
	// +optional
	Attributes DRAGPUPortalAttributes `json:"attributes,omitempty"`

	// OptInLabel is the namespace label key that must be "true" for a
	// namespace to request GPUs.
	// +optional
	// +kubebuilder:default="gaas/enabled"
	// +kubebuilder:validation:MaxLength=317
	OptInLabel string `json:"optInLabel,omitempty"`

	// MaxDuration is the longest duration an assignment may request.
	// +optional
	// +kubebuilder:default="168h"
	MaxDuration *metav1.Duration `json:"maxDuration,omitempty"`

	// DefaultDuration is the duration the portal proposes.
	// +optional
	// +kubebuilder:default="24h"
	DefaultDuration *metav1.Duration `json:"defaultDuration,omitempty"`

	// ExpiryGrace is how long after its expiry an assignment is deleted, from
	// 0 to 720h. Empty: the controller's default (72h).
	// +optional
	ExpiryGrace *metav1.Duration `json:"expiryGrace,omitempty"`

	// Placement sets how the controller places requests on cards.
	// +optional
	Placement DRAGPUPortalPlacement `json:"placement,omitempty"`

	// Secrets name the two Secrets the administrator creates in the
	// application namespace before creating this resource.
	// +optional
	Secrets DRAGPUPortalSecrets `json:"secrets,omitempty"`

	// Resources override the requests and limits of each component.
	// +optional
	Resources DRAGPUPortalResources `json:"resources,omitempty"`

	// NodePlacement applies to the three Deployments.
	// +optional
	NodePlacement DRAGPUPortalNodePlacement `json:"nodePlacement,omitempty"`

	// AllocationPod configures the short-lived allocation pod the
	// controller creates in a user namespace.
	// +optional
	AllocationPod DRAGPUPortalAllocationPod `json:"allocationPod,omitempty"`

	// Reviewed has no effect on the application. A cluster administrator
	// changes it (to a date, a ticket, a name) after reviewing a spec the
	// operator reports as untrusted (condition SpecUntrusted): any spec
	// change increases metadata.generation, and an annotation change does
	// not.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Reviewed string `json:"reviewed,omitempty"`
}

// DRAGPUPortalImages are the application's images, by digest.
type DRAGPUPortalImages struct {
	// Application is the image of the controller and the portal.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[^@\s]+@sha256:[a-f0-9]{64}$`
	Application string `json:"application,omitempty"`
	// OAuthProxy is the image of the portal's login proxy.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[^@\s]+@sha256:[a-f0-9]{64}$`
	OAuthProxy string `json:"oauthProxy,omitempty"`
	// AllocationPod is the image of the short-lived allocation pod.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[^@\s]+@sha256:[a-f0-9]{64}$`
	AllocationPod string `json:"allocationPod,omitempty"`
}

// DRAGPUPortalRoute configures the portal's Route.
type DRAGPUPortalRoute struct {
	// Host is the Route's host, which must be under the cluster ingress
	// domain (ingresses.config.openshift.io/cluster, spec.domain): it is
	// also the OAuth redirect URI. Empty: the router assigns one.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Host string `json:"host,omitempty"`
}

// DRAGPUPortalAttributes name device attributes of the DRA driver.
type DRAGPUPortalAttributes struct {
	// Product is the attribute holding the product name.
	// +optional
	// +kubebuilder:default=model
	// +kubebuilder:validation:MaxLength=128
	Product string `json:"product,omitempty"`
	// Card is the attribute identifying the parent card.
	// +optional
	// +kubebuilder:default=uuid
	// +kubebuilder:validation:MaxLength=128
	Card string `json:"card,omitempty"`
	// Position is the attribute giving a device's position on its card.
	// Unset: partition; empty: no position attribute.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	Position *string `json:"position,omitempty"`
}

// DRAGPUPortalPlacement mirrors the controller's placement arguments.
type DRAGPUPortalPlacement struct {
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
	// MoveUnusedReservations lets the controller move unused reservations
	// to fuller cards. The ConfigMap key of the same name stays the
	// administrator's override.
	// +optional
	MoveUnusedReservations *bool `json:"moveUnusedReservations,omitempty"`
	// MoveInterval is the shortest time between two moves of a pool.
	// +optional
	MoveInterval *metav1.Duration `json:"moveInterval,omitempty"`
}

// DRAGPUPortalSecrets name the Secrets of the login proxy.
type DRAGPUPortalSecrets struct {
	// Session names the Secret with the key session_secret.
	// +optional
	// +kubebuilder:default=dra-gpu-portal-portal-session
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Session string `json:"session,omitempty"`
	// OAuthClient names the Secret with the key client_secret, which the
	// operator writes into the OAuthClient dra-gpu-portal.
	// +optional
	// +kubebuilder:default=dra-gpu-portal-portal-oauth-client
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	OAuthClient string `json:"oauthClient,omitempty"`
}

// DRAGPUPortalResources override the requests and limits per component.
type DRAGPUPortalResources struct {
	// +optional
	Controller *corev1.ResourceRequirements `json:"controller,omitempty"`
	// +optional
	Portal *corev1.ResourceRequirements `json:"portal,omitempty"`
	// +optional
	Proxy *corev1.ResourceRequirements `json:"proxy,omitempty"`
}

// DRAGPUPortalNodePlacement places the application's pods.
type DRAGPUPortalNodePlacement struct {
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// +optional
	// +listType=atomic
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
}

// DRAGPUPortalAllocationPod configures the allocation pod.
type DRAGPUPortalAllocationPod struct {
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

// DRAGPUPortalSettings are the settings the admission policies currently
// carry, recorded so that a change is applied in a safe order.
type DRAGPUPortalSettings struct {
	// +optional
	// +listType=atomic
	Pools []string `json:"pools,omitempty"`
	// +optional
	OptInLabel string `json:"optInLabel,omitempty"`
	// +optional
	AllocationPodImage string `json:"allocationPodImage,omitempty"`
	// +optional
	// +listType=atomic
	AllocationPodTolerationKeys []string `json:"allocationPodTolerationKeys,omitempty"`
}

// DRAGPUPortalStatus is the observed state of the application.
type DRAGPUPortalStatus struct {
	// ObservedGeneration is the generation of the spec last reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Conditions report each part: WriteProtectionReady, SpecUntrusted,
	// SpecValid, PermissionsReady, NamespaceReady, PoliciesReady,
	// PoliciesTypeChecked, RBACReady, ConfigurationReady, NetworkReady,
	// MonitoringReady, RouteReady, RouteAdmitted, OAuthClientReady,
	// DeploymentsReady, PoolsAvailable, Ready, and Deleting during removal.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Namespace is the namespace the application was installed into.
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// PolicySettings are the settings the admission policies carry.
	// +optional
	PolicySettings *DRAGPUPortalSettings `json:"policySettings,omitempty"`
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
	// RemainingAssignments is the number of GPUAssignments that block the
	// removal of the application.
	// +optional
	RemainingAssignments int32 `json:"remainingAssignments,omitempty"`
	// AppliedSpec is the last spec that passed validation. While the
	// current spec is invalid, the operator keeps repairing drift with it.
	// +optional
	AppliedSpec *DRAGPUPortalSpec `json:"appliedSpec,omitempty"`
	// UnexpectedRoleBindings are the RoleBindings of the application
	// namespace that the operator did not render and that are not one of
	// OpenShift's default bindings; the operator does not install into the
	// namespace while any exists.
	// +optional
	// +listType=atomic
	UnexpectedRoleBindings []string `json:"unexpectedRoleBindings,omitempty"`
	// UnexpectedServiceAccountUse lists, in an application namespace that
	// existed before the operator took it, the ServiceAccounts with the
	// application's names that the operator did not create
	// (ServiceAccount/<name>) and, before the operator's first install
	// there, every Pod, Deployment, ReplicaSet, StatefulSet, DaemonSet, Job,
	// CronJob and DeploymentConfig it did not create (<Kind>/<name>); the
	// operator does not install into the namespace while any exists.
	// +optional
	// +listType=atomic
	UnexpectedServiceAccountUse []string `json:"unexpectedServiceAccountUse,omitempty"`
	// UntrustedGeneration reports the generation up to which the spec is
	// untrusted, because it may have been written while the write
	// protection was missing or loosened (the record itself is kept on the
	// policy dragpuportal-write-protection, which only cluster
	// administrators and the operator may write). The operator installs,
	// changes and removes nothing until metadata.generation is greater.
	// +optional
	UntrustedGeneration int64 `json:"untrustedGeneration,omitempty"`
}

// DRAGPUPortal configures the DRA GPU Portal application on the cluster. The
// operator reconciles the one instance, named cluster.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'cluster'",message="there is one DRAGPUPortal, named cluster"
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=`.status.namespace`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Host",type=string,JSONPath=`.status.routeHost`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type DRAGPUPortal struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DRAGPUPortalSpec   `json:"spec"`
	Status DRAGPUPortalStatus `json:"status,omitempty"`
}

// DRAGPUPortalList is a list of DRAGPUPortal.
// +kubebuilder:object:root=true
type DRAGPUPortalList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DRAGPUPortal `json:"items"`
}
