package operator

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/sysns"
	"github.com/fwissem/opengpuaas/internal/teams"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// Defaults of the settings, equal to the values deploy/base carries
// (TestRenderBaseSettingsReproducesBase keeps them equal to the base). Most
// are also the defaults of the OpenGPUaaS CRD.
const (
	DefaultExpiryNoticeHours  = 24
	DefaultNamespace          = "opengpuaas"
	DefaultTeamLabel          = teams.DefaultTeamKey
	DefaultLevelLabel         = teams.DefaultLevelKey
	DefaultTimedDefault       = 72 * time.Hour
	DefaultTimedMaximum       = 720 * time.Hour
	DefaultProductAttribute   = pools.DefaultProductAttribute
	DefaultCardAttribute      = "uuid"
	DefaultTypeAttribute      = "type"
	DefaultParentAttribute    = "parentUUID"
	DefaultPositionAttribute  = "partition"
	DefaultPacking            = "least-remaining"
	DefaultSerializeTimeout   = 5 * time.Minute
	DefaultSessionSecret      = "opengpuaas-portal-session"
	DefaultOAuthClientSecret  = "opengpuaas-portal-oauth-client"
	maxExpiryGrace            = 720 * time.Hour
	maxTimed                  = 8760 * time.Hour // the CRD's bound on a level's durations
	maxPools                  = pools.MaxPools
	maxAcknowledgedClasses    = 32 // the CRD's MaxItems
	defaultSerializePerPool   = true
	defaultPositionPreference = false
)

// The default version attributes (step 11d), the NVIDIA DRA driver's names.
const (
	DefaultDriverVersionAttribute = "driverVersion"
	DefaultCUDAVersionAttribute   = "cudaDriverVersion"
)

// DefaultPools are the pools deploy/base lists (the simulated driver's three);
// TestDefaultPoolsEqualBaseParams keeps them equal to params.yaml. The base
// spec and the bundle's sample CR read this list.
var DefaultPools = []string{"gpu-a.example.com", "gpu-b.example.com", "gpu-c.example.com"}

// DefaultDevicePluginResourceNames are the GPU Operator device plugin's
// names that gpu-extended-resource-protection refuses in namespaces with a
// team when spec.devicePluginResourceNames is absent (decision 55), as
// deploy/base writes them (TestRenderDefaultsEqualBase).
var DefaultDevicePluginResourceNames = []string{"nvidia.com/gpu", "nvidia.com/gpu.shared", "nvidia.com/mig-*"}

// Images are the default images of the operator, from the environment of its
// Deployment (the relatedImages of the ClusterServiceVersion).
type Images struct {
	Application string
	OAuthProxy  string
}

// Settings are the values the operator renders deploy/base with.
type Settings struct {
	Namespace        string
	ApplicationImage string
	OAuthProxyImage  string
	// AllocationPodImage is the application image (the allocation pod runs
	// its /usr/local/bin/hold), held apart because the policy literal may
	// carry the previous one while the Deployments change.
	AllocationPodImage string
	RouteHost          string
	Pools              []string
	// ManagedPools are the pools that have a GPUPoolClass, sorted: the
	// application works with them beside Pools, which an administrator lists.
	// One without a driver and a model has none that can be trusted.
	ManagedPools          []pools.ManagedPool
	ExtendedResourceNames []string
	ProductAttribute      string
	CardAttribute         string
	TypeAttribute         string
	ParentAttribute       string
	PositionAttribute     string
	TeamLabel             string
	OrganisationLabel     string
	// DriverVersionAttribute and CUDAVersionAttribute name the driver and
	// CUDA version attributes, shown per pool (informational).
	DriverVersionAttribute, CUDAVersionAttribute string
	// NewPoolsDefault is the default of a GPUPool the controller creates.
	NewPoolsDefault bool
	// LevelLabel is the level label key; Levels the service levels, lowest
	// first, and Reservation their Timed durations.
	LevelLabel  string
	Levels      teams.Levels
	Reservation reservation.Settings
	// ExpiryGrace nil leaves the controller's default (no argument).
	ExpiryGrace *time.Duration
	// ReleaseStopDelay and ExpiryStopDelay: nil leaves the controller's
	// defaults (no argument).
	ReleaseStopDelay, ExpiryStopDelay *time.Duration
	// BillingRetentionMonths is the params key billingRetentionMonths.
	BillingRetentionMonths int32
	// BillingCurrency is the params key billingCurrency; "": cost units.
	BillingCurrency string
	// CreationsPerHour is the params key reservationCreationsPerHour.
	CreationsPerHour int32
	// PauseWhileCardUnhealthy and DurationFrom are the params keys
	// billingPauseWhileCardUnhealthy and reservationDurationFrom (decision
	// 85), read live by the controller.
	PauseWhileCardUnhealthy bool
	DurationFrom            string
	// MinimumDuration is the params key minimumDuration (decision 66).
	MinimumDuration time.Duration
	// IdleThreshold is the params key idleThreshold, read live by the
	// controller.
	IdleThreshold time.Duration
	// IdleRelease and IdleReleaseDelay are the params keys idleRelease and
	// idleReleaseDelay, read live by the controller.
	IdleRelease      bool
	IdleReleaseDelay time.Duration
	// ActivitySource is the controller's --activity-source, none or
	// prometheus; with prometheus, ActivityURL and ActivityNamespace (the
	// defaults filled in) are its --activity-url and --activity-namespace.
	ActivitySource    v1alpha1.ActivitySource
	ActivityURL       string
	ActivityNamespace string
	// MonitoringMode is the stack that scrapes the application, Platform or
	// UserWorkload (decision 84).
	MonitoringMode v1alpha1.MonitoringMode
	// MIGMode (Static or Dynamic) and MIGAcknowledged are the params keys
	// migMode and migTechnologyPreviewAcknowledged, read live by the
	// controller (decision 26).
	MIGMode            string
	MIGAcknowledged    bool
	Packing            string
	SerializePerPool   bool
	SerializeTimeout   time.Duration
	PositionPreference bool
	SessionSecret      string
	OAuthClientSecret  string
	// PoolScope makes the login ask for the scope of PoolEditorRole. It is no
	// setting of the spec: askPoolScope decides it.
	PoolScope bool
	// MaintenanceWebhookSecret is spec.maintenanceWebhook.secret, mounted
	// into the controller (decision 87); empty: no webhook.
	MaintenanceWebhookSecret string

	// NotificationEvents and ExpiryNoticeHours select reservation notices.
	NotificationEvents []string
	ExpiryNoticeHours  int32
	// SwitchGPUStack is spec.unmanagedNodes.switchGPUStack, the params key
	// switchGPUStack read live by the controller (decision 90).
	SwitchGPUStack bool
	// OpenShiftAI is spec.openshiftAI.enabled (decision 101): the render
	// then holds the option's objects (PartOpenShiftAI).
	OpenShiftAI bool
	// OpenShiftAIProfiles is the params key openShiftAIProfiles, read live
	// by the controller (decision 102). It is no setting of the spec: the
	// option's stage moves it (switchProfiles).
	OpenShiftAIProfiles bool
	ControllerResources *corev1.ResourceRequirements
	PortalResources     *corev1.ResourceRequirements
	ProxyResources      *corev1.ResourceRequirements
	NodeSelector        map[string]string
	Tolerations         []corev1.Toleration
	// AllocationPodTolerationKeys are the taint keys the allocation pod
	// tolerates: --allocation-pod-tolerations and the policy literal
	// allocationPodTolerationKeys.
	AllocationPodTolerationKeys []string
	// AcknowledgedDeviceClasses are the DeviceClasses outside the pools
	// that the bypass check skips (spec.acknowledgedDeviceClasses).
	AcknowledgedDeviceClasses []string
	// ProtectedDeviceClasses are the DeviceClasses that are not pools but
	// that the users' write protection covers (spec.protectedDeviceClasses,
	// decision 48): the policy literal protectedDeviceClasses and the
	// parameter ConfigMap key of the same name.
	ProtectedDeviceClasses []string
	// DevicePluginResourceNames: the policy literal of the same name
	// (decision 55); a name ending in * is a prefix.
	DevicePluginResourceNames []string
	// PublicURL is https://<route host>, known once the Route has a host.
	PublicURL string
}

// FromSpec returns the settings of a OpenGPUaaS spec: empty fields take
// the defaults, images take those of the operator.
func FromSpec(spec v1alpha1.OpenGPUaaSSpec, images Images) Settings {
	s := Settings{
		Namespace:                or(spec.Namespace, DefaultNamespace),
		ApplicationImage:         or(spec.Images.Application, images.Application),
		OAuthProxyImage:          or(spec.Images.OAuthProxy, images.OAuthProxy),
		AllocationPodImage:       or(spec.Images.Application, images.Application),
		RouteHost:                spec.Route.Host,
		Pools:                    slices.Clone(spec.Pools),
		ExtendedResourceNames:    slices.Clone(spec.ExtendedResourceNames),
		ProductAttribute:         or(spec.Attributes.Product, DefaultProductAttribute),
		CardAttribute:            or(spec.Attributes.Card, DefaultCardAttribute),
		TypeAttribute:            or(spec.Attributes.Type, DefaultTypeAttribute),
		ParentAttribute:          or(spec.Attributes.Parent, DefaultParentAttribute),
		PositionAttribute:        DefaultPositionAttribute,
		TeamLabel:                or(spec.TeamLabel, DefaultTeamLabel),
		OrganisationLabel:        spec.OrganisationLabel,
		NewPoolsDefault:          true,
		IdleThreshold:            usage.DefaultThreshold,
		IdleRelease:              spec.Idle.Release != v1alpha1.IdleReleaseOff,
		IdleReleaseDelay:         usage.DefaultReleaseDelay,
		ActivitySource:           v1alpha1.ActivitySource(or(string(spec.Activity.Source), string(v1alpha1.ActivitySourceNone))),
		ActivityURL:              or(spec.Activity.URL, usage.DefaultPrometheusURL),
		ActivityNamespace:        or(spec.Activity.Namespace, usage.DefaultPrometheusNamespace),
		MonitoringMode:           v1alpha1.MonitoringMode(or(string(spec.Monitoring.Mode), string(v1alpha1.MonitoringPlatform))),
		MIGMode:                  or(spec.MIG.Mode, v1alpha1.MIGModeStatic),
		MIGAcknowledged:          spec.MIG.TechnologyPreviewAcknowledged,
		Packing:                  or(spec.Placement.Packing, DefaultPacking),
		SerializePerPool:         defaultSerializePerPool,
		SerializeTimeout:         DefaultSerializeTimeout,
		PositionPreference:       defaultPositionPreference,
		SessionSecret:            or(spec.Secrets.Session, DefaultSessionSecret),
		OAuthClientSecret:        or(spec.Secrets.OAuthClient, DefaultOAuthClientSecret),
		MaintenanceWebhookSecret: spec.MaintenanceWebhook.Secret,
		NotificationEvents:       slices.Clone(spec.Notifications.Events),
		ExpiryNoticeHours:        DefaultExpiryNoticeHours,
		SwitchGPUStack:           spec.UnmanagedNodes.SwitchGPUStack,
		OpenShiftAI:              spec.OpenShiftAI.Enabled,
		ControllerResources:      spec.Resources.Controller,
		PortalResources:          spec.Resources.Portal,
		ProxyResources:           spec.Resources.Proxy,
		NodeSelector:             spec.NodePlacement.NodeSelector,
		Tolerations:              spec.NodePlacement.Tolerations,

		AllocationPodTolerationKeys: slices.Clone(spec.AllocationPod.TolerationKeys),
		AcknowledgedDeviceClasses:   slices.Clone(spec.AcknowledgedDeviceClasses),
		ProtectedDeviceClasses:      slices.Clone(spec.ProtectedDeviceClasses),
	}
	if spec.Attributes.Position != nil {
		s.PositionAttribute = *spec.Attributes.Position
	}
	// Absent takes the default; an explicit [] turns the rule off.
	s.DevicePluginResourceNames = slices.Clone(spec.DevicePluginResourceNames)
	if spec.DevicePluginResourceNames == nil {
		s.DevicePluginResourceNames = slices.Clone(DefaultDevicePluginResourceNames)
	}
	s.DriverVersionAttribute = or(spec.Attributes.DriverVersion, DefaultDriverVersionAttribute)
	s.CUDAVersionAttribute = or(spec.Attributes.CUDAVersion, DefaultCUDAVersionAttribute)
	s.LevelLabel = or(spec.LevelLabel, DefaultLevelLabel)
	levels := spec.Levels
	if len(levels) == 0 { // the CRD's default
		for _, name := range teams.DefaultLevels() {
			levels = append(levels, v1alpha1.ServiceLevel{Name: name})
		}
	}
	s.Reservation.Timed = make(map[string]reservation.Timed, len(levels))
	for _, l := range levels {
		t := reservation.Timed{Default: DefaultTimedDefault, Maximum: DefaultTimedMaximum}
		if l.TimedDefault != nil {
			t.Default = l.TimedDefault.Duration
		}
		if l.TimedMaximum != nil {
			t.Maximum = l.TimedMaximum.Duration
		}
		s.Levels = append(s.Levels, l.Name)
		s.Reservation.Timed[l.Name] = t
	}
	if spec.ExpiryGrace != nil {
		g := spec.ExpiryGrace.Duration
		s.ExpiryGrace = &g
	}
	if spec.ReleaseStopDelay != nil {
		s.ReleaseStopDelay = &spec.ReleaseStopDelay.Duration
	}
	if spec.ExpiryStopDelay != nil {
		s.ExpiryStopDelay = &spec.ExpiryStopDelay.Duration
	}
	if spec.NewPoolsDefault != nil {
		s.NewPoolsDefault = *spec.NewPoolsDefault
	}
	if spec.Idle.Threshold != nil {
		s.IdleThreshold = spec.Idle.Threshold.Duration
	}
	if spec.Idle.ReleaseDelay != nil {
		s.IdleReleaseDelay = spec.Idle.ReleaseDelay.Duration
	}
	s.BillingRetentionMonths = billing.DefaultRetentionMonths
	if spec.Billing.RetentionMonths != nil {
		s.BillingRetentionMonths = *spec.Billing.RetentionMonths
	}
	s.BillingCurrency = spec.Billing.Currency
	s.CreationsPerHour = reservation.DefaultCreationsPerHour
	if spec.Reservations.CreationsPerHour != nil {
		s.CreationsPerHour = *spec.Reservations.CreationsPerHour
	}
	if h := spec.Notifications.ExpiryNoticeHours; h != nil {
		s.ExpiryNoticeHours = *h
	}
	// A reordered set must not trigger a configuration change.
	slices.Sort(s.NotificationEvents)
	s.PauseWhileCardUnhealthy = spec.Billing.PauseWhileCardUnhealthy == nil || *spec.Billing.PauseWhileCardUnhealthy
	s.DurationFrom = cmp.Or(spec.Reservations.DurationFrom, reservation.DurationFromReserved)
	// Unset: the shorter of 10m and the smallest level maximum, as the
	// controller and the policy read an absent key; Validate then checks
	// only an explicit value against the maxima, by construction.
	maxima := make([]time.Duration, 0, len(s.Reservation.Timed))
	for _, t := range s.Reservation.Timed {
		maxima = append(maxima, t.Maximum)
	}
	s.MinimumDuration = reservation.DefaultMinimum(maxima...)
	if spec.Reservations.MinimumDuration != nil {
		s.MinimumDuration = spec.Reservations.MinimumDuration.Duration
	}
	p := spec.Placement
	if p.SerializePerPool != nil {
		s.SerializePerPool = *p.SerializePerPool
	}
	if p.SerializeTimeout != nil {
		s.SerializeTimeout = p.SerializeTimeout.Duration
	}
	if p.PositionPreference != nil {
		s.PositionPreference = *p.PositionPreference
	}
	return s
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// digestRef is an image reference pinned by a sha256 digest: the registry
// host (and port) is case-insensitive, the repository path lower case.
var digestRef = regexp.MustCompile(`^[a-zA-Z0-9]([-a-zA-Z0-9._:]*[a-zA-Z0-9])?(/[a-z0-9]([-a-z0-9._]*[a-z0-9])?)+@sha256:[a-f0-9]{64}$`)

// attributeName is a DRA attribute name: an identifier, optionally
// qualified by a domain. The identifier is at most 32 characters, the DRA
// limit (DeviceMaxIDLength).
var attributeName = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z_][A-Za-z0-9_]{0,31}$`)

// placeholderDigest is the digest the example overlay and the development
// bundle use where a site must put a real one.
const placeholderDigest = "sha256:" + "0000000000000000000000000000000000000000000000000000000000000000"

// uncountedGPUNames are the device-plugin names, quoted, that the GPU stack
// switch does not count pods by (inventory.GPUPods): a pod that holds one would
// not keep its node from coming back. A prefix is covered by a wider one.
func (s Settings) uncountedGPUNames() []string {
	var out []string
	for _, n := range s.DevicePluginResourceNames {
		if !inventory.IsDevicePluginGPU(corev1.ResourceName(n)) {
			out = append(out, strconv.Quote(n))
		}
	}
	return out
}

// Validate checks the settings before anything is applied. operatorNamespace
// is the operator's own namespace, which the application may not share.
// ingressDomain is spec.domain of ingresses.config.openshift.io/cluster
// ("" when it cannot be read): a route host must be under it, since it
// becomes the redirect URI of the OAuthClient.
func (s Settings) Validate(operatorNamespace, ingressDomain string) error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if msgs := validation.IsDNS1123Label(s.Namespace); len(msgs) > 0 {
		add("namespace %q: %s", s.Namespace, strings.Join(msgs, "; "))
	}
	if sysns.IsSystem(s.Namespace) {
		add("namespace %q is a system namespace", s.Namespace)
	}
	if operatorNamespace != "" && s.Namespace == operatorNamespace {
		add("namespace %q is the operator's own namespace; the application needs a namespace of its own", s.Namespace)
	}
	for name, ref := range map[string]string{
		"images.application": s.ApplicationImage, "images.oauthProxy": s.OAuthProxyImage,
	} {
		switch {
		case ref == "":
			add("%s is not set and the operator has no default", name)
		case !digestRef.MatchString(ref):
			add("%s %q is not an image reference pinned by digest (name@sha256:<64 hex>)", name, ref)
		case strings.HasSuffix(ref, placeholderDigest):
			add("%s %q carries the placeholder digest: set the digest of the image you install", name, ref)
		}
	}
	if s.RouteHost != "" {
		if msgs := validation.IsDNS1123Subdomain(s.RouteHost); len(msgs) > 0 {
			add("route.host %q: %s", s.RouteHost, strings.Join(msgs, "; "))
		}
		switch {
		case ingressDomain == "":
			add("route.host %q cannot be checked: the cluster ingress domain (ingresses.config.openshift.io/cluster, spec.domain) is unknown; leave route.host empty", s.RouteHost)
		case !strings.HasSuffix(s.RouteHost, "."+ingressDomain) || len(s.RouteHost) == len(ingressDomain)+1:
			add("route.host %q is not under the cluster ingress domain %s", s.RouteHost, ingressDomain)
		}
	}
	validateNameList(add, "pools", s.Pools, maxPools)
	validateNameList(add, "acknowledgedDeviceClasses", s.AcknowledgedDeviceClasses, maxAcknowledgedClasses)
	validateNameList(add, "protectedDeviceClasses", s.ProtectedDeviceClasses, maxAcknowledgedClasses)
	for _, c := range s.ProtectedDeviceClasses {
		if slices.Contains(s.Pools, c) {
			add("protectedDeviceClasses: %q is a pool: a protected class is never offered, list it in one of the two", c)
		}
	}
	seen := map[string]bool{}
	for _, n := range s.ExtendedResourceNames {
		if msgs := validation.IsQualifiedName(n); len(msgs) > 0 || !strings.Contains(n, "/") {
			add("extendedResourceNames: %q is not a domain-qualified resource name", n)
		}
		if seen[n] {
			add("extendedResourceNames: %q is listed twice", n)
		}
		seen[n] = true
	}
	seen = map[string]bool{}
	for _, n := range s.DevicePluginResourceNames {
		// A trailing * makes a prefix: the prefix completed by one letter
		// must be a domain-qualified name.
		name := n
		if p, ok := strings.CutSuffix(n, "*"); ok {
			name = p + "x"
		}
		if msgs := validation.IsQualifiedName(name); len(msgs) > 0 || !strings.Contains(name, "/") {
			add("devicePluginResourceNames: %q is not a domain-qualified resource name or such a prefix followed by *", n)
		}
		if seen[n] {
			add("devicePluginResourceNames: %q is listed twice", n)
		}
		seen[n] = true
	}
	if s.SwitchGPUStack && len(s.uncountedGPUNames()) > 0 {
		add("unmanagedNodes.switchGPUStack cannot be true while devicePluginResourceNames lists %s: "+
			"the switch counts only the pods that use nvidia.com/gpu, nvidia.com/gpu.shared or nvidia.com/mig-*, "+
			"so it could give a GPU in use to a team. Set switchGPUStack to false; a node in the middle of a switch then stays as it is. "+
			"To use the switch, first make the device plugin publish only names the switch counts, "+
			"end every pod that still holds a GPU under another name, and only then correct devicePluginResourceNames: "+
			"taking a name out of the list alone is not safe", strings.Join(s.uncountedGPUNames(), ", "))
	}
	if err := pools.ValidateTolerationKeys(s.AllocationPodTolerationKeys); err != nil {
		add("allocationPod.tolerationKeys: %v", err)
	}
	for name, v := range map[string]string{"attributes.product": s.ProductAttribute, "attributes.card": s.CardAttribute,
		"attributes.type": s.TypeAttribute, "attributes.parent": s.ParentAttribute,
		"attributes.driverVersion": s.DriverVersionAttribute, "attributes.cudaVersion": s.CUDAVersionAttribute} {
		if !attributeName.MatchString(v) {
			add("%s %q is not a device attribute name", name, v)
		}
	}
	if s.PositionAttribute != "" && !attributeName.MatchString(s.PositionAttribute) {
		add("attributes.position %q is not a device attribute name", s.PositionAttribute)
	}
	if _, err := teams.ParseKeys(s.TeamLabel, s.OrganisationLabel, s.LevelLabel); err != nil {
		add("teamLabel, organisationLabel, levelLabel: %v", err)
	}
	if _, err := teams.ParseLevels(strings.Join(s.Levels, ",")); err != nil {
		add("%v", err)
	}
	for _, l := range s.Levels {
		t := s.Reservation.Timed[l]
		for _, d := range []struct {
			name string
			v    time.Duration
		}{{"timedDefault", t.Default}, {"timedMaximum", t.Maximum}} {
			if d.v < time.Minute || d.v > maxTimed {
				add("levels[%s]: %s %s must be between 1m and 8760h", l, d.name, formatDuration(d.v))
			}
		}
		if t.Default > t.Maximum {
			add("levels[%s]: timedDefault %s must be at most timedMaximum %s", l, formatDuration(t.Default), formatDuration(t.Maximum))
		}
	}
	if s.ExpiryGrace != nil && (*s.ExpiryGrace < 0 || *s.ExpiryGrace > maxExpiryGrace) {
		add("expiryGrace must be from 0 to %s", maxExpiryGrace)
	}
	for _, d := range []struct {
		name string
		v    *time.Duration
	}{{"releaseStopDelay", s.ReleaseStopDelay}, {"expiryStopDelay", s.ExpiryStopDelay}} {
		if d.v != nil && (*d.v < 0 || *d.v > maxExpiryGrace) {
			add("%s must be from 0 to %s", d.name, maxExpiryGrace)
		}
	}
	if s.IdleThreshold < usage.MinThreshold || s.IdleThreshold > usage.MaxThreshold {
		add("idle.threshold must be from %s to %s", formatDuration(usage.MinThreshold), formatDuration(usage.MaxThreshold))
	}
	if s.IdleReleaseDelay < usage.MinReleaseDelay || s.IdleReleaseDelay > usage.MaxReleaseDelay {
		add("idle.releaseDelay must be from %s to %s", formatDuration(usage.MinReleaseDelay), formatDuration(usage.MaxReleaseDelay))
	}
	switch s.ActivitySource {
	case v1alpha1.ActivitySourceNone:
	case v1alpha1.ActivitySourcePrometheus:
		if err := usage.ValidatePrometheus(s.ActivityURL, s.ActivityNamespace); err != nil {
			add("activity: %v", err)
		}
	default:
		// The simulated source is for development clusters only (O17).
		add("activity.source %q must be none or prometheus", s.ActivitySource)
	}
	if s.MonitoringMode != v1alpha1.MonitoringPlatform && s.MonitoringMode != v1alpha1.MonitoringUserWorkload {
		add("monitoring.mode %q must be Platform or UserWorkload", s.MonitoringMode)
	}
	if s.BillingRetentionMonths < billing.MinRetentionMonths || s.BillingRetentionMonths > billing.MaxRetentionMonths {
		add("billing.retentionMonths must be from %d to %d", billing.MinRetentionMonths, billing.MaxRetentionMonths)
	}
	if _, err := billing.ParseCurrency(s.BillingCurrency); err != nil {
		add("billing.currency: %v", err)
	}
	if s.CreationsPerHour < 0 || s.CreationsPerHour > reservation.MaxCreationsPerHour {
		add("reservations.creationsPerHour must be from 0 (no limit) to %d", reservation.MaxCreationsPerHour)
	}
	if s.MinimumDuration < time.Second || s.MinimumDuration > reservation.MaxMinimumDuration {
		add("reservations.minimumDuration must be from 1s to %s", formatDuration(reservation.MaxMinimumDuration))
	}
	for _, l := range s.Levels {
		if m := s.Reservation.Timed[l].Maximum; m > 0 && s.MinimumDuration > m {
			add("reservations.minimumDuration %s is above the timedMaximum %s of level %s", formatDuration(s.MinimumDuration), formatDuration(m), l)
		}
	}
	switch s.MIGMode {
	case v1alpha1.MIGModeStatic:
	case v1alpha1.MIGModeDynamic:
		if !s.MIGAcknowledged {
			add("Dynamic MIG is a Technology Preview, not for production: set mig.technologyPreviewAcknowledged to true")
		}
	default:
		add("mig.mode %q: want Static or Dynamic", s.MIGMode)
	}
	if s.Packing != "least-remaining" && s.Packing != "none" {
		add("placement.packing %q must be least-remaining or none", s.Packing)
	}
	if s.SerializeTimeout <= 0 {
		add("placement.serializeTimeout must be positive")
	}
	for name, v := range map[string]string{"secrets.session": s.SessionSecret, "secrets.oauthClient": s.OAuthClientSecret} {
		if msgs := validation.IsDNS1123Subdomain(v); len(msgs) > 0 {
			add("%s %q: %s", name, v, strings.Join(msgs, "; "))
		}
	}
	if s.ExpiryNoticeHours < 1 || s.ExpiryNoticeHours > 168 {
		add("notifications.expiryNoticeHours must be between 1 and 168")
	}
	for i, event := range s.NotificationEvents {
		switch event {
		case "expiry_soon", "stop_time", "request_served", "idle_warning":
		default:
			add("notifications.events contains an unknown event %q", event)
		}
		if slices.Contains(s.NotificationEvents[:i], event) {
			add("notifications.events lists %q twice", event)
		}
	}
	if v := s.MaintenanceWebhookSecret; v != "" {
		if msgs := validation.IsDNS1123Subdomain(v); len(msgs) > 0 {
			add("maintenanceWebhook.secret %q: %s", v, strings.Join(msgs, "; "))
		}
	}
	slices.SortFunc(errs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	return errors.Join(errs...)
}

// validateNameList checks a list of DeviceClass names of the spec field
// field: at most max, each a DNS subdomain, none twice.
func validateNameList(add func(string, ...any), field string, names []string, maxNames int) {
	if len(names) > maxNames {
		add("%s: at most %d names", field, maxNames)
	}
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		if msgs := validation.IsDNS1123Subdomain(n); len(msgs) > 0 {
			add("%s: %q is not a DNS subdomain: %s", field, n, strings.Join(msgs, "; "))
		}
		if seen[n] {
			add("%s: %q is listed twice", field, n)
		}
		seen[n] = true
	}
}

// PolicySettings returns the settings the admission policies carry.
func (s Settings) PolicySettings() v1alpha1.OpenGPUaaSSettings {
	return v1alpha1.OpenGPUaaSSettings{
		Pools: s.allPools(), ManagedPools: s.managedPoolNames(), TeamLabel: s.TeamLabel, AllocationPodImage: s.AllocationPodImage,
		AllocationPodTolerationKeys: slices.Clone(s.AllocationPodTolerationKeys),
		ProtectedDeviceClasses:      slices.Clone(s.ProtectedDeviceClasses),
	}
}

// WithPolicySettings returns a copy whose policy settings are p. The managed
// pools have their names only: the policies need no more.
func (s Settings) WithPolicySettings(p v1alpha1.OpenGPUaaSSettings) Settings {
	s.Pools = slices.Clone(p.Pools)
	s.ManagedPools = nil
	for _, name := range p.ManagedPools {
		s.ManagedPools = append(s.ManagedPools, pools.ManagedPool{Name: name})
	}
	s.TeamLabel = p.TeamLabel
	s.AllocationPodImage = p.AllocationPodImage
	s.AllocationPodTolerationKeys = slices.Clone(p.AllocationPodTolerationKeys)
	s.ProtectedDeviceClasses = slices.Clone(p.ProtectedDeviceClasses)
	return s
}

// TransitionalPolicySettings returns the settings the policies must carry
// while the Deployments move from the settings the policies carry now
// (carried, nil on a first install) to desired, so that no policy refuses
// the controller in between: every pool of either list (the controller may
// use both, the users' claims of both stay protected), the allocation pod
// image the policies carry now, which changes only once the Deployments
// carry the new value (a single literal cannot hold two), and the
// allocation pod's toleration keys of both lists, so that the policy admits
// the pods of the old and the new controller. The team label is the desired
// one at once: no Deployment carries it (the controller and the portal read
// it from the parameter ConfigMap, applied in the same pass), so there is
// nothing to wait for; until the literals change, an allocation pod or claim
// in a namespace labelled only with the new key is refused and retried.
func TransitionalPolicySettings(carried *v1alpha1.OpenGPUaaSSettings, desired v1alpha1.OpenGPUaaSSettings) v1alpha1.OpenGPUaaSSettings {
	if carried == nil {
		return desired
	}
	t := v1alpha1.OpenGPUaaSSettings{
		Pools:              withMore(desired.Pools, carried.Pools),
		ManagedPools:       withMore(desired.ManagedPools, carried.ManagedPools),
		TeamLabel:          desired.TeamLabel,
		AllocationPodImage: carried.AllocationPodImage,
	}
	t.AllocationPodTolerationKeys = slices.Clone(desired.AllocationPodTolerationKeys)
	for _, k := range carried.AllocationPodTolerationKeys {
		if !slices.Contains(t.AllocationPodTolerationKeys, k) {
			t.AllocationPodTolerationKeys = append(t.AllocationPodTolerationKeys, k)
		}
	}
	// The protected classes of both lists: a removal loosens only at the
	// tightening, an addition protects at once.
	t.ProtectedDeviceClasses = slices.Clone(desired.ProtectedDeviceClasses)
	for _, c := range carried.ProtectedDeviceClasses {
		if !slices.Contains(t.ProtectedDeviceClasses, c) {
			t.ProtectedDeviceClasses = append(t.ProtectedDeviceClasses, c)
		}
	}
	return WithFallbacks(t, desired)
}

// WithFallbacks returns carried with the values the live policies did not
// yield (no valid team label or allocation pod image, and no list of pools
// that could be read: nil, not empty) taken from desired, so that a malformed or hand-edited policy never makes the
// operator write an empty literal. A pool made by hand is no managed one,
// whatever a policy says. TransitionalPolicySettings and the
// drift repair while the DeviceClass gate holds both render through it.
func WithFallbacks(carried, desired v1alpha1.OpenGPUaaSSettings) v1alpha1.OpenGPUaaSSettings {
	t := carried
	t.Pools = slices.Clone(carried.Pools)
	t.AllocationPodTolerationKeys = slices.Clone(carried.AllocationPodTolerationKeys)
	t.ProtectedDeviceClasses = slices.Clone(carried.ProtectedDeviceClasses)
	if t.Pools == nil {
		t.Pools = slices.Clone(desired.Pools)
	}
	t.ManagedPools = slices.Clone(carried.ManagedPools)
	if t.ManagedPools == nil {
		t.ManagedPools = slices.Clone(desired.ManagedPools)
	}
	t.ManagedPools = slices.DeleteFunc(t.ManagedPools, func(name string) bool {
		return slices.Contains(desired.Pools, name) && !slices.Contains(desired.ManagedPools, name)
	})
	if t.TeamLabel == "" {
		t.TeamLabel = desired.TeamLabel
	}
	if t.AllocationPodImage == "" {
		t.AllocationPodImage = desired.AllocationPodImage
	}
	return t
}

// CarriedPolicySettings returns the settings the live admission policies
// carry, read from their literal variables, or nil when none of the
// policies exists (a first install). Every pool and every toleration key of
// every policy counts, so that a policy left loosened by an interrupted
// change stays covered until the next tightening; Pools is empty and not nil
// when the lists could be read and are empty. The team label and the allocation pod image are
// those of the first policy, in render order, that carries a valid one.
// Values that are not well formed are ignored. The operator derives the
// transitional settings from these, never from its status, which records
// them only for people to read.
func CarriedPolicySettings(live []*unstructured.Unstructured) *v1alpha1.OpenGPUaaSSettings {
	if len(live) == 0 {
		return nil
	}
	c := &v1alpha1.OpenGPUaaSSettings{}
	for _, u := range live {
		vars, _, _ := unstructured.NestedSlice(u.Object, "spec", "variables")
		for _, v := range vars {
			m, _ := v.(map[string]any)
			name, _ := m["name"].(string)
			expr, _ := m["expression"].(string)
			values, ok := celStrings(expr)
			if !ok {
				continue
			}
			switch name {
			case "pools":
				if strings.HasPrefix(strings.TrimSpace(expr), "[") {
					if len(values) == 0 && c.Pools == nil {
						c.Pools = []string{}
					}
					for _, p := range values {
						if len(validation.IsDNS1123Subdomain(p)) == 0 && !slices.Contains(c.Pools, p) {
							c.Pools = append(c.Pools, p)
						}
					}
				}
			case "managedPools":
				if strings.HasPrefix(strings.TrimSpace(expr), "[") {
					c.ManagedPools = append([]string{}, values...) // not nil: it was read
				}
			case "protectedDeviceClasses":
				if strings.HasPrefix(strings.TrimSpace(expr), "[") {
					for _, p := range values {
						if len(validation.IsDNS1123Subdomain(p)) == 0 && !slices.Contains(c.ProtectedDeviceClasses, p) {
							c.ProtectedDeviceClasses = append(c.ProtectedDeviceClasses, p)
						}
					}
				}
			case "allocationPodTolerationKeys":
				if strings.HasPrefix(strings.TrimSpace(expr), "[") {
					for _, k := range values {
						// The rules of the spec field, platform prefixes included.
						if pools.ValidateTolerationKeys([]string{k}) == nil && !slices.Contains(c.AllocationPodTolerationKeys, k) {
							c.AllocationPodTolerationKeys = append(c.AllocationPodTolerationKeys, k)
						}
					}
				}
			case "teamLabel":
				if c.TeamLabel == "" && len(values) == 1 && len(validation.IsQualifiedName(values[0])) == 0 {
					c.TeamLabel = values[0]
				}
			case "allocationPodImage":
				if c.AllocationPodImage == "" && len(values) == 1 && digestRef.MatchString(values[0]) {
					c.AllocationPodImage = values[0]
				}
			}
		}
	}
	return c
}

// SamePolicySettings tells whether two policy settings are equal.
func SamePolicySettings(a, b v1alpha1.OpenGPUaaSSettings) bool {
	return slices.Equal(a.Pools, b.Pools) && slices.Equal(a.ManagedPools, b.ManagedPools) && a.TeamLabel == b.TeamLabel && a.AllocationPodImage == b.AllocationPodImage &&
		slices.Equal(a.AllocationPodTolerationKeys, b.AllocationPodTolerationKeys) &&
		slices.Equal(a.ProtectedDeviceClasses, b.ProtectedDeviceClasses)
}

// formatDuration writes a duration the way deploy/base does: 168h, 5m,
// 1h30m, never 168h0m0s.
func formatDuration(d time.Duration) string { return reservation.Format(d) }
