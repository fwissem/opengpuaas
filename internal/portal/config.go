// Package portal is the portal's HTTP server: routes, middleware and the
// queries behind the pages.
package portal

import (
	"errors"
	"fmt"
	"net"
	"net/textproto"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

// Defaults of the portal's settings.
const (
	DefaultListen               = "127.0.0.1:8080"
	DefaultProbeAddr            = ":8081"
	DefaultMetricsAddr          = "127.0.0.1:8082"
	DefaultOptInLabel           = "gaas/enabled"
	DefaultAdminClusterRole     = "gaas-admin"
	DefaultOAuthClient          = "dra-gpu-portal"
	DefaultSARCacheTTL          = 30 * time.Second
	DefaultIdentityCacheTTL     = 60 * time.Second
	DefaultNamespaceConcurrency = 8
	DefaultRequestTimeout       = 15 * time.Second

	// MaxSARCacheTTL caps --sar-cache-ttl.
	MaxSARCacheTTL = 5 * time.Minute

	// OptInValue is the value the opt-in label must have.
	OptInValue = "true"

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
	// MetricsAddr is the address of the metrics listener.
	MetricsAddr string
	// OptInLabel is the namespace label that must be OptInValue.
	OptInLabel string
	// TokenHeader carries the user's access token, which a TokenReview
	// turns into the identity.
	TokenHeader string
	// RequiredScopes is the exact scope set a scoped OpenShift token must
	// carry (order-insensitive); an unscoped token is accepted.
	RequiredScopes []string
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
}

// DefaultConfig returns the configuration with every default.
func DefaultConfig() Config {
	return Config{
		Listen:               DefaultListen,
		ProbeAddr:            DefaultProbeAddr,
		MetricsAddr:          DefaultMetricsAddr,
		OptInLabel:           DefaultOptInLabel,
		TokenHeader:          auth.DefaultTokenHeader,
		RequiredScopes:       auth.ParseScopes(auth.DefaultRequiredScopes),
		UserHeader:           auth.DefaultUserHeader,
		IdentityCacheTTL:     DefaultIdentityCacheTTL,
		AdminClusterRole:     DefaultAdminClusterRole,
		OAuthClient:          DefaultOAuthClient,
		SARCacheTTL:          DefaultSARCacheTTL,
		NamespaceConcurrency: DefaultNamespaceConcurrency,
		RequestTimeout:       DefaultRequestTimeout,
	}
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
	if samePort(c.Listen, c.MetricsAddr) {
		errs = append(errs, errors.New("the metrics listener must not share the user listener's port"))
	}
	if samePort(c.Listen, c.ProbeAddr) {
		errs = append(errs, errors.New("the health probe listener must not share the user listener's port"))
	}
	if samePort(c.ProbeAddr, c.MetricsAddr) {
		errs = append(errs, errors.New("the health probe and metrics listeners must not share a port"))
	}
	if c.OptInLabel == "" {
		errs = append(errs, errors.New("opt-in label must be set"))
	} else if bad := validation.IsQualifiedName(c.OptInLabel); len(bad) > 0 {
		errs = append(errs, fmt.Errorf("opt-in label %q: %s", c.OptInLabel, strings.Join(bad, "; ")))
	}
	if !validHeaderName(c.TokenHeader) {
		errs = append(errs, fmt.Errorf("token header %q is not a header name", c.TokenHeader))
	}
	if c.UserHeader != "" {
		if !validHeaderName(c.UserHeader) {
			errs = append(errs, fmt.Errorf("user header %q is not a header name", c.UserHeader))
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
	for _, sc := range c.RequiredScopes {
		if sc == "" || strings.ContainsFunc(sc, func(r rune) bool { return r <= ' ' || r == ',' || r > '~' }) {
			errs = append(errs, fmt.Errorf("required token scope %q is not a scope", sc))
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
