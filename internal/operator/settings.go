package operator

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// Defaults of the settings, equal to the values deploy/base carries and to
// the defaults of the DRAGPUPortal CRD (TestRenderBaseSettingsReproducesBase
// keeps them equal to the base).
const (
	DefaultNamespace          = "dra-gpu-portal"
	DefaultOptInLabel         = "gaas/enabled"
	DefaultMaxDuration        = 168 * time.Hour
	DefaultDefaultDuration    = 24 * time.Hour
	DefaultProductAttribute   = "model"
	DefaultCardAttribute      = "uuid"
	DefaultPositionAttribute  = "partition"
	DefaultPacking            = "least-remaining"
	DefaultSerializeTimeout   = 5 * time.Minute
	DefaultMoveInterval       = 5 * time.Minute
	DefaultSessionSecret      = "dra-gpu-portal-portal-session"
	DefaultOAuthClientSecret  = "dra-gpu-portal-portal-oauth-client"
	maxExpiryGrace            = 720 * time.Hour
	maxPools                  = 32
	defaultSerializePerPool   = true
	defaultPositionPreference = false
)

// Images are the default images of the operator, from the environment of its
// Deployment (the relatedImages of the ClusterServiceVersion).
type Images struct {
	Application   string
	OAuthProxy    string
	AllocationPod string
}

// Settings are the values the operator renders deploy/base with.
type Settings struct {
	Namespace             string
	ApplicationImage      string
	OAuthProxyImage       string
	AllocationPodImage    string
	RouteHost             string
	Pools                 []string
	ExtendedResourceNames []string
	ProductAttribute      string
	CardAttribute         string
	PositionAttribute     string
	OptInLabel            string
	MaxDuration           time.Duration
	DefaultDuration       time.Duration
	// ExpiryGrace nil leaves the controller's default (no argument).
	ExpiryGrace            *time.Duration
	Packing                string
	SerializePerPool       bool
	SerializeTimeout       time.Duration
	PositionPreference     bool
	MoveUnusedReservations bool
	MoveInterval           time.Duration
	SessionSecret          string
	OAuthClientSecret      string
	ControllerResources    *corev1.ResourceRequirements
	PortalResources        *corev1.ResourceRequirements
	ProxyResources         *corev1.ResourceRequirements
	NodeSelector           map[string]string
	Tolerations            []corev1.Toleration
	// PublicURL is https://<route host>, known once the Route has a host.
	PublicURL string
}

// FromSpec returns the settings of a DRAGPUPortal spec: empty fields take
// the defaults, images take those of the operator.
func FromSpec(spec v1alpha1.DRAGPUPortalSpec, images Images) Settings {
	s := Settings{
		Namespace:             or(spec.Namespace, DefaultNamespace),
		ApplicationImage:      or(spec.Images.Application, images.Application),
		OAuthProxyImage:       or(spec.Images.OAuthProxy, images.OAuthProxy),
		AllocationPodImage:    or(spec.Images.AllocationPod, images.AllocationPod),
		RouteHost:             spec.Route.Host,
		Pools:                 slices.Clone(spec.Pools),
		ExtendedResourceNames: slices.Clone(spec.ExtendedResourceNames),
		ProductAttribute:      or(spec.Attributes.Product, DefaultProductAttribute),
		CardAttribute:         or(spec.Attributes.Card, DefaultCardAttribute),
		PositionAttribute:     DefaultPositionAttribute,
		OptInLabel:            or(spec.OptInLabel, DefaultOptInLabel),
		MaxDuration:           DefaultMaxDuration,
		DefaultDuration:       DefaultDefaultDuration,
		Packing:               or(spec.Placement.Packing, DefaultPacking),
		SerializePerPool:      defaultSerializePerPool,
		SerializeTimeout:      DefaultSerializeTimeout,
		PositionPreference:    defaultPositionPreference,
		MoveInterval:          DefaultMoveInterval,
		SessionSecret:         or(spec.Secrets.Session, DefaultSessionSecret),
		OAuthClientSecret:     or(spec.Secrets.OAuthClient, DefaultOAuthClientSecret),
		ControllerResources:   spec.Resources.Controller,
		PortalResources:       spec.Resources.Portal,
		ProxyResources:        spec.Resources.Proxy,
		NodeSelector:          spec.NodePlacement.NodeSelector,
		Tolerations:           spec.NodePlacement.Tolerations,
	}
	if spec.Attributes.Position != nil {
		s.PositionAttribute = *spec.Attributes.Position
	}
	if spec.MaxDuration != nil {
		s.MaxDuration = spec.MaxDuration.Duration
	}
	if spec.DefaultDuration != nil {
		s.DefaultDuration = spec.DefaultDuration.Duration
	}
	if spec.ExpiryGrace != nil {
		g := spec.ExpiryGrace.Duration
		s.ExpiryGrace = &g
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
	if p.MoveUnusedReservations != nil {
		s.MoveUnusedReservations = *p.MoveUnusedReservations
	}
	if p.MoveInterval != nil {
		s.MoveInterval = p.MoveInterval.Duration
	}
	return s
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// digestRef is an image reference pinned by a sha256 digest.
var digestRef = regexp.MustCompile(`^[a-z0-9]([-a-z0-9._:]*[a-z0-9])?(/[a-zA-Z0-9]([-a-zA-Z0-9._]*[a-zA-Z0-9])?)+@sha256:[a-f0-9]{64}$`)

// attributeName is a DRA attribute name: an identifier, optionally
// qualified by a domain.
var attributeName = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// placeholderDigest is the digest the example overlay and the development
// bundle use where a site must put a real one.
const placeholderDigest = "sha256:" + "0000000000000000000000000000000000000000000000000000000000000000"

// Validate checks the settings before anything is applied. operatorNamespace
// is the operator's own namespace, which the application may not share.
func (s Settings) Validate(operatorNamespace string) error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if msgs := validation.IsDNS1123Label(s.Namespace); len(msgs) > 0 {
		add("namespace %q: %s", s.Namespace, strings.Join(msgs, "; "))
	}
	if isSystemNamespace(s.Namespace) {
		add("namespace %q is a system namespace", s.Namespace)
	}
	if operatorNamespace != "" && s.Namespace == operatorNamespace {
		add("namespace %q is the operator's own namespace; the application needs a namespace of its own", s.Namespace)
	}
	for name, ref := range map[string]string{
		"images.application": s.ApplicationImage, "images.oauthProxy": s.OAuthProxyImage, "images.allocationPod": s.AllocationPodImage,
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
	}
	if len(s.Pools) == 0 {
		add("pools: at least one pool is required")
	}
	if len(s.Pools) > maxPools {
		add("pools: at most %d pools", maxPools)
	}
	seen := map[string]bool{}
	for _, p := range s.Pools {
		if msgs := validation.IsDNS1123Subdomain(p); len(msgs) > 0 {
			add("pool %q is not a DNS subdomain: %s", p, strings.Join(msgs, "; "))
		}
		if seen[p] {
			add("pool %q is listed twice", p)
		}
		seen[p] = true
	}
	seen = map[string]bool{}
	for _, n := range s.ExtendedResourceNames {
		if msgs := validation.IsQualifiedName(n); len(msgs) > 0 || !strings.Contains(n, "/") {
			add("extendedResourceNames: %q is not a domain-qualified resource name", n)
		}
		if seen[n] {
			add("extendedResourceNames: %q is listed twice", n)
		}
		seen[n] = true
	}
	for name, v := range map[string]string{"attributes.product": s.ProductAttribute, "attributes.card": s.CardAttribute} {
		if !attributeName.MatchString(v) {
			add("%s %q is not a device attribute name", name, v)
		}
	}
	if s.PositionAttribute != "" && !attributeName.MatchString(s.PositionAttribute) {
		add("attributes.position %q is not a device attribute name", s.PositionAttribute)
	}
	if msgs := validation.IsQualifiedName(s.OptInLabel); len(msgs) > 0 {
		add("optInLabel %q is not a label key: %s", s.OptInLabel, strings.Join(msgs, "; "))
	}
	if s.MaxDuration <= 0 {
		add("maxDuration must be positive")
	}
	if s.DefaultDuration <= 0 || s.DefaultDuration > s.MaxDuration {
		add("defaultDuration must be positive and at most maxDuration")
	}
	if s.ExpiryGrace != nil && (*s.ExpiryGrace < 0 || *s.ExpiryGrace > maxExpiryGrace) {
		add("expiryGrace must be from 0 to %s", maxExpiryGrace)
	}
	if s.Packing != "least-remaining" && s.Packing != "none" {
		add("placement.packing %q must be least-remaining or none", s.Packing)
	}
	if s.SerializeTimeout <= 0 {
		add("placement.serializeTimeout must be positive")
	}
	if s.MoveInterval <= 0 {
		add("placement.moveInterval must be positive")
	}
	for name, v := range map[string]string{"secrets.session": s.SessionSecret, "secrets.oauthClient": s.OAuthClientSecret} {
		if msgs := validation.IsDNS1123Subdomain(v); len(msgs) > 0 {
			add("%s %q: %s", name, v, strings.Join(msgs, "; "))
		}
	}
	slices.SortFunc(errs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	return errors.Join(errs...)
}

// isSystemNamespace tells the namespaces the application may never use.
func isSystemNamespace(ns string) bool {
	return ns == "default" || ns == "openshift" || strings.HasPrefix(ns, "openshift-") || strings.HasPrefix(ns, "kube-")
}

// PolicySettings returns the settings the admission policies carry.
func (s Settings) PolicySettings() v1alpha1.DRAGPUPortalSettings {
	return v1alpha1.DRAGPUPortalSettings{Pools: slices.Clone(s.Pools), OptInLabel: s.OptInLabel, AllocationPodImage: s.AllocationPodImage}
}

// WithPolicySettings returns a copy whose policy settings are p.
func (s Settings) WithPolicySettings(p v1alpha1.DRAGPUPortalSettings) Settings {
	s.Pools = slices.Clone(p.Pools)
	s.OptInLabel = p.OptInLabel
	s.AllocationPodImage = p.AllocationPodImage
	return s
}

// TransitionalPolicySettings returns the settings the policies must carry
// while the Deployments move from the settings the policies carry now
// (carried, nil on a first install) to desired, so that no policy refuses
// the controller in between: every pool of either list (the controller may
// use both, the users' claims of both stay protected), and the opt-in label
// and allocation pod image the policies carry now, which change only once
// the Deployments carry the new values (a single literal cannot hold two).
func TransitionalPolicySettings(carried *v1alpha1.DRAGPUPortalSettings, desired v1alpha1.DRAGPUPortalSettings) v1alpha1.DRAGPUPortalSettings {
	if carried == nil {
		return desired
	}
	t := v1alpha1.DRAGPUPortalSettings{
		Pools:              slices.Clone(desired.Pools),
		OptInLabel:         carried.OptInLabel,
		AllocationPodImage: carried.AllocationPodImage,
	}
	for _, p := range carried.Pools {
		if !slices.Contains(t.Pools, p) {
			t.Pools = append(t.Pools, p)
		}
	}
	if t.OptInLabel == "" {
		t.OptInLabel = desired.OptInLabel
	}
	if t.AllocationPodImage == "" {
		t.AllocationPodImage = desired.AllocationPodImage
	}
	return t
}

// SamePolicySettings tells whether two policy settings are equal.
func SamePolicySettings(a, b v1alpha1.DRAGPUPortalSettings) bool {
	return slices.Equal(a.Pools, b.Pools) && a.OptInLabel == b.OptInLabel && a.AllocationPodImage == b.AllocationPodImage
}

// formatDuration writes a duration the way deploy/base does: 168h, 5m,
// 1h30m, never 168h0m0s.
func formatDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
