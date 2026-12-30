// Package portal is the portal's HTTP server: routes, middleware and the
// queries behind the pages.
package portal

import (
	"errors"
	"fmt"
	"net"
	"net/textproto"
	"regexp"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
)

// Defaults of the portal's settings.
const (
	DefaultListen               = "127.0.0.1:8080"
	DefaultProbeAddr            = ":8081"
	DefaultMetricsAddr          = "127.0.0.1:8082"
	DefaultAdminClusterRole     = "opengpuaas-admin"
	DefaultOAuthClient          = "opengpuaas"
	DefaultSARCacheTTL          = 30 * time.Second
	DefaultIdentityCacheTTL     = 60 * time.Second
	DefaultNamespaceConcurrency = 8
	DefaultRequestTimeout       = 15 * time.Second

	// MaxSARCacheTTL caps --sar-cache-ttl.
	MaxSARCacheTTL = 5 * time.Minute

	maxNamespaceConcurrency = 64
)

// Config is the portal's configuration, set from the command line.
type Config struct {
	// Listen is the address of the user listener, the one the oauth-proxy
	// forwards to. It must be a loopback address unless AllowNonLoopback is
	// set and TLSCertFile and TLSKeyFile are given: users' tokens travel to
	// it, so off the loopback interface they travel only over TLS (and the
	// deployment's NetworkPolicy admits only the proxy).
	Listen string
	// AllowNonLoopback lets Listen be any address, with TLS.
	AllowNonLoopback bool
	// TLSCertFile and TLSKeyFile, when set (both or neither), make the user
	// listener serve TLS 1.2 or later with this certificate pair, reloaded
	// when the files change.
	TLSCertFile string
	TLSKeyFile  string
	// ProbeAddr is the address of the health probe listener.
	ProbeAddr string
	// MetricsAddr is the address of the metrics listener, never the user
	// listener's port. It must be a loopback address unless
	// MetricsTLSCertFile and MetricsTLSKeyFile are given.
	MetricsAddr string
	// MetricsTLSCertFile and MetricsTLSKeyFile, when set (both or neither),
	// make the metrics listener serve TLS 1.2 or later with this pair,
	// reloaded when the files change, and require on every request a bearer
	// token allowed to get the non-resource URL /metrics (TokenReview and
	// SubjectAccessReview, package metricsauth). Without them the listener
	// serves plain HTTP without authentication, on loopback only.
	MetricsTLSCertFile string
	MetricsTLSKeyFile  string
	// TokenHeader carries the user's access token, which a TokenReview
	// turns into the identity.
	TokenHeader string
	// RequiredScopes is the exact scope set a scoped OpenShift token must
	// carry (order-insensitive); an unscoped token is accepted.
	RequiredScopes []string
	// AlsoAcceptedScopes is a second exact scope set that is accepted too;
	// empty: none.
	AlsoAcceptedScopes []string
	// AcceptBearer also takes the token from "Authorization: Bearer".
	AcceptBearer bool
	// OAuthClient is the only OAuth client whose tokens are accepted (their
	// OAuthAccessToken object must name it). Empty disables the check, which
	// is allowed only together with AcceptBearer (tests).
	OAuthClient string
	// UserHeader, when set and present on a request, must equal the token's
	// user; it is never the source of the identity. Empty disables the
	// comparison.
	UserHeader string
	// IdentityCacheTTL is how long a token's identity is reused, at most
	// auth.MaxIdentityCacheTTL.
	IdentityCacheTTL time.Duration
	// AdminClusterRole names the ClusterRole that grants the admin marker
	// permission (auth.AdminVerb on auth.AdminResource). The portal does not
	// read the role; the name is reported at start so the operator can check
	// the binding.
	AdminClusterRole string
	// SARCacheTTL is how long an access review's answer, and a user's
	// namespace list, are reused, at most MaxSARCacheTTL.
	SARCacheTTL time.Duration
	// NamespaceConcurrency bounds the access reviews run at once for one
	// namespace listing.
	NamespaceConcurrency int
	// RequestTimeout bounds the API calls made for one request. It must be
	// shorter than the listener's WriteTimeout.
	RequestTimeout time.Duration
	// ExpiryGrace is the controller's --expiry-grace, checked against the
	// controller's bounds. Since decision 65 the Release page computes the
	// stop date from ReleaseStopDelay instead.
	ExpiryGrace time.Duration
	// ReleaseStopDelay is the controller's --release-stop-delay: the Release
	// page computes from it when the controller stops the pods that still
	// use a released reservation (decision 65). Zero stops them at once.
	ReleaseStopDelay time.Duration
	// Pools are the DeviceClasses the portal shows, as the controller's
	// --pools: the allowlist of pools. Empty: there is no pool.
	Pools []string
	// ManagedPools are those of Pools that have a GPUPoolClass, as the
	// controller's --managed-pools: their cards are those of the nodes the
	// operator accepted. Needs get on gpupoolclasses.
	ManagedPools []string
	// ManagedPoolsSet tells that --managed-pools was given, also empty, as the
	// operator does: this installation can have managed pools. The portal then
	// has their pages.
	ManagedPoolsSet bool
	// ProductAttribute is the device attribute that holds the product name.
	// Empty means controller.DefaultProductAttribute.
	ProductAttribute string
	// CardAttribute is the device attribute that identifies the parent card.
	// Empty means controller.DefaultCardAttribute.
	CardAttribute string
	// TypeAttribute and ParentAttribute are the controller's (static MIG,
	// decision 26). Empty means the inventory's defaults.
	TypeAttribute, ParentAttribute string
	// DriverVersionAttribute and CUDAVersionAttribute are the controller's
	// (the pools' driver and CUDA versions, informational). Empty means the
	// inventory's defaults.
	DriverVersionAttribute, CUDAVersionAttribute string
	// PolicyParams is the parameter ConfigMap of gpureservation-policy, read
	// for the cards reserved for whole-card use (the portal never writes
	// it). The zero name turns the reading off.
	PolicyParams types.NamespacedName
	// PublicURL is the portal's external URL, the Route's
	// (https://host[:port]), from --public-url or else the environment
	// variable PublicURLEnv. A state-changing request is accepted only from
	// its origin (fromPublicOrigin). Missing or invalid (ParsePublicURL), it
	// does not stop the portal: writes answer 503 and pages say why, reads
	// keep working.
	PublicURL string
	// DocsURL is the https URL where the same user guide is published,
	// linked from the Help page. Empty: no link.
	DocsURL string
}

// DefaultConfig returns the configuration with every default.
func DefaultConfig() Config {
	return Config{
		Listen:               DefaultListen,
		ProbeAddr:            DefaultProbeAddr,
		MetricsAddr:          DefaultMetricsAddr,
		TokenHeader:          auth.DefaultTokenHeader,
		RequiredScopes:       auth.ParseScopes(auth.DefaultRequiredScopes),
		UserHeader:           auth.DefaultUserHeader,
		IdentityCacheTTL:     DefaultIdentityCacheTTL,
		AdminClusterRole:     DefaultAdminClusterRole,
		OAuthClient:          DefaultOAuthClient,
		SARCacheTTL:          DefaultSARCacheTTL,
		NamespaceConcurrency: DefaultNamespaceConcurrency,
		RequestTimeout:       DefaultRequestTimeout,
		ExpiryGrace:          controller.DefaultExpiryGrace,
		ReleaseStopDelay:     controller.DefaultReleaseStopDelay,
		ProductAttribute:     controller.DefaultProductAttribute,
		CardAttribute:        controller.DefaultCardAttribute,
		PolicyParams:         mustPolicyParams(controller.DefaultPolicyParams),
	}
}

func mustPolicyParams(s string) types.NamespacedName {
	n, err := controller.ParsePolicyParams(s)
	if err != nil {
		panic(err) // the controller's own default
	}
	return n
}

// attributeIdentifier is a DRA attribute name without its domain: a C
// identifier of at most 32 characters.
var attributeIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,31}$`)

// validateAttributeName checks a device attribute name as DRA defines it:
// an optional DNS subdomain and "/", then a C identifier.
func validateAttributeName(name string) error {
	ident := name
	if domain, id, ok := strings.Cut(name, "/"); ok {
		if bad := validation.IsDNS1123Subdomain(domain); len(bad) > 0 {
			return fmt.Errorf("domain %q: %s", domain, strings.Join(bad, "; "))
		}
		if len(domain) > 63 {
			return fmt.Errorf("domain %q is longer than 63 characters", domain)
		}
		ident = id
	}
	if !attributeIdentifier.MatchString(ident) {
		return fmt.Errorf("%q is not a C identifier of at most 32 characters", ident)
	}
	return nil
}

// Validate checks the configuration.
func (c *Config) Validate() error {
	var errs []error
	addrs := map[string]string{"listen": c.Listen, "health probe": c.ProbeAddr, "metrics": c.MetricsAddr}
	for name, a := range addrs {
		if _, _, err := net.SplitHostPort(a); err != nil {
			errs = append(errs, fmt.Errorf("%s address %q: %w", name, a, err))
		}
	}
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		errs = append(errs, errors.New("the TLS certificate and key files must be given together"))
	}
	if c.Listen != "" && !IsLoopback(c.Listen) {
		if !c.AllowNonLoopback {
			errs = append(errs, fmt.Errorf("listen address %q is not a loopback IP address: users' tokens must stay inside the pod unless --allow-non-loopback is set, with TLS", c.Listen))
		}
		if c.TLSCertFile == "" || c.TLSKeyFile == "" {
			errs = append(errs, fmt.Errorf("listen address %q is not a loopback IP address: users' tokens travel to it, so the TLS certificate and key files must be set", c.Listen))
		}
	}
	if (c.MetricsTLSCertFile == "") != (c.MetricsTLSKeyFile == "") {
		errs = append(errs, errors.New("the metrics TLS certificate and key files must be given together"))
	}
	if c.MetricsAddr != "" && !IsLoopback(c.MetricsAddr) && (c.MetricsTLSCertFile == "" || c.MetricsTLSKeyFile == "") {
		errs = append(errs, fmt.Errorf("metrics address %q is not a loopback IP address: off the loopback interface /metrics is served only over TLS with authentication, so the metrics TLS certificate and key files must be set", c.MetricsAddr))
	}
	if samePort(c.Listen, c.MetricsAddr) {
		errs = append(errs, errors.New("the metrics listener must not share the user listener's port"))
	}
	if samePort(c.Listen, c.ProbeAddr) {
		errs = append(errs, errors.New("the health probe listener must not share the user listener's port"))
	}
	if samePort(c.ProbeAddr, c.MetricsAddr) {
		errs = append(errs, errors.New("the health probe and metrics listeners must not share a port"))
	}
	if !validHeaderName(c.TokenHeader) {
		errs = append(errs, fmt.Errorf("token header %q is not a header name", c.TokenHeader))
	}
	if c.UserHeader != "" {
		if !validHeaderName(c.UserHeader) {
			errs = append(errs, fmt.Errorf("user header %q is not a header name", c.UserHeader))
		}
		switch textproto.CanonicalMIMEHeaderKey(c.UserHeader) {
		case "Authorization", "Proxy-Authorization", "Cookie":
			errs = append(errs, errors.New("the user header must not carry credentials"))
		}
		if textproto.CanonicalMIMEHeaderKey(c.UserHeader) == textproto.CanonicalMIMEHeaderKey(c.TokenHeader) {
			errs = append(errs, errors.New("user and token headers must differ"))
		}
	}
	if textproto.CanonicalMIMEHeaderKey(c.TokenHeader) == "Authorization" {
		errs = append(errs, errors.New("the token header must not be Authorization; use --accept-bearer"))
	}
	if c.OAuthClient == "" && !c.AcceptBearer {
		errs = append(errs, errors.New("the OAuth client must be set; an empty --oauth-client is allowed only together with --accept-bearer"))
	}
	if strings.ContainsFunc(c.OAuthClient, func(r rune) bool { return r <= ' ' || r > '~' }) {
		errs = append(errs, fmt.Errorf("OAuth client %q is not a name", c.OAuthClient))
	}
	if len(c.RequiredScopes) == 0 {
		errs = append(errs, errors.New("required token scopes must be set"))
	}
	for _, sc := range slices.Concat(c.RequiredScopes, c.AlsoAcceptedScopes) {
		if sc == "" || strings.ContainsFunc(sc, func(r rune) bool { return r <= ' ' || r == ',' || r > '~' }) {
			errs = append(errs, fmt.Errorf("token scope %q is not a scope", sc))
		}
	}
	if c.IdentityCacheTTL <= 0 || c.IdentityCacheTTL > auth.MaxIdentityCacheTTL {
		errs = append(errs, fmt.Errorf("identity cache TTL must be positive and at most %s, got %s", auth.MaxIdentityCacheTTL, c.IdentityCacheTTL))
	}
	if bad := validation.IsDNS1123Subdomain(c.AdminClusterRole); len(bad) > 0 {
		errs = append(errs, fmt.Errorf("admin cluster role %q: %s", c.AdminClusterRole, strings.Join(bad, "; ")))
	}
	if c.SARCacheTTL <= 0 || c.SARCacheTTL > MaxSARCacheTTL {
		errs = append(errs, fmt.Errorf("SAR cache TTL must be positive and at most %s, got %s", MaxSARCacheTTL, c.SARCacheTTL))
	}
	if c.NamespaceConcurrency < 1 || c.NamespaceConcurrency > maxNamespaceConcurrency {
		errs = append(errs, fmt.Errorf("namespace concurrency must be between 1 and %d, got %d", maxNamespaceConcurrency, c.NamespaceConcurrency))
	}
	if c.RequestTimeout <= 0 || c.RequestTimeout >= WriteTimeout {
		errs = append(errs, fmt.Errorf("request timeout must be positive and shorter than the write timeout (%s), got %s", WriteTimeout, c.RequestTimeout))
	}
	// A pool write whose answer was lost is read back on top of the request's
	// time, and the page must still go out.
	if limit := WriteTimeout - poolReadBackTimeout; c.ManagedPoolsSet && c.RequestTimeout > limit {
		errs = append(errs, fmt.Errorf("request timeout must be at most %s where there can be managed pools (--managed-pools), got %s", limit, c.RequestTimeout))
	}
	if err := controller.ValidateExpiryGrace(c.ExpiryGrace); err != nil {
		errs = append(errs, err)
	}
	if err := controller.ValidateStopDelay("release stop delay", c.ReleaseStopDelay); err != nil {
		errs = append(errs, err)
	}
	for _, p := range c.ManagedPools {
		if !slices.Contains(c.Pools, p) {
			errs = append(errs, fmt.Errorf("managed pool %q is not one of the pools (--managed-pools, --pools)", p))
		}
	}
	for i, p := range c.Pools {
		if bad := validation.IsDNS1123Subdomain(p); len(bad) > 0 {
			errs = append(errs, fmt.Errorf("pool %q is not a DeviceClass name: %s", p, strings.Join(bad, "; ")))
		} else if slices.Contains(c.Pools[:i], p) {
			errs = append(errs, fmt.Errorf("pool %s is listed twice", p))
		}
	}
	if ns, name := c.PolicyParams.Namespace, c.PolicyParams.Name; ns != "" || name != "" {
		if ns == "" || name == "" {
			errs = append(errs, errors.New("the policy parameters need a namespace and a name, or neither"))
		}
		if ns != "" {
			if bad := validation.IsDNS1123Label(ns); len(bad) > 0 {
				errs = append(errs, fmt.Errorf("policy parameters namespace %q: %s", ns, strings.Join(bad, "; ")))
			}
		}
		if name != "" {
			if bad := validation.IsDNS1123Subdomain(name); len(bad) > 0 {
				errs = append(errs, fmt.Errorf("policy parameters name %q: %s", name, strings.Join(bad, "; ")))
			}
		}
	}
	if _, err := ParseDocsURL(c.DocsURL); err != nil {
		errs = append(errs, err)
	}
	for flagName, name := range map[string]string{"product attribute": c.ProductAttribute, "card attribute": c.CardAttribute} {
		if err := validateAttributeName(name); err != nil {
			errs = append(errs, fmt.Errorf("%s %q: %w", flagName, name, err))
		}
	}
	for flagName, name := range map[string]string{"type attribute": c.TypeAttribute, "parent attribute": c.ParentAttribute,
		"driver version attribute": c.DriverVersionAttribute, "cuda version attribute": c.CUDAVersionAttribute} {
		if err := validateAttributeName(name); name != "" && err != nil {
			errs = append(errs, fmt.Errorf("%s %q: %w", flagName, name, err))
		}
	}
	return errors.Join(errs...)
}

// IsLoopback reports whether addr is host:port with a literal loopback IP
// address as host. A host name, even localhost, is refused: what it resolves
// to is not the portal's to decide.
func IsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// samePort reports whether two listen addresses would collide: same port and
// hosts equal or one of them unspecified.
func samePort(a, b string) bool {
	ha, pa, errA := net.SplitHostPort(a)
	hb, pb, errB := net.SplitHostPort(b)
	if errA != nil || errB != nil || pa != pb || pa == "0" {
		return false
	}
	return ha == hb || unspecified(ha) || unspecified(hb)
}

func unspecified(host string) bool {
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

// validHeaderName reports whether s is a non-empty HTTP token.
func validHeaderName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r > 0x7e || r <= ' ' || strings.ContainsRune(`"(),/:;<=>?@[\]{}`, r) {
			return false
		}
	}
	return true
}
