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
	DefaultSARCacheTTL          = 30 * time.Second
	DefaultNamespaceConcurrency = 8
	DefaultRequestTimeout       = 15 * time.Second

	// OptInValue is the value the opt-in label must have.
	OptInValue = "true"

	maxNamespaceConcurrency = 64
)

// Config is the portal's configuration, set from the command line.
type Config struct {
	// Listen is the address of the user listener, the one the oauth-proxy
	// sidecar forwards to. It must be a loopback address unless
	// AllowNonLoopback is set.
	Listen string
	// AllowNonLoopback lets Listen be any address. The identity headers are
	// then trusted from anyone who can reach the listener.
	AllowNonLoopback bool
	// ProbeAddr is the address of the health probe listener.
	ProbeAddr string
	// MetricsAddr is the address of the metrics listener.
	MetricsAddr string
	// OptInLabel is the namespace label that must be OptInValue.
	OptInLabel string
	// UserHeader and GroupsHeader are the identity headers the proxy sets.
	UserHeader   string
	GroupsHeader string
	// AdminClusterRole names the ClusterRole that grants the admin marker
	// permission (auth.AdminResource). The portal does not read the role; the
	// name is reported at start so the operator can check the binding.
	AdminClusterRole string
	// SARCacheTTL is how long an access review's answer, and a user's
	// namespace list, are reused.
	SARCacheTTL time.Duration
	// NamespaceConcurrency bounds the access reviews run at once for one
	// namespace listing.
	NamespaceConcurrency int
	// RequestTimeout bounds the API calls made for one request.
	RequestTimeout time.Duration
}

// DefaultConfig returns the configuration with every default.
func DefaultConfig() Config {
	return Config{
		Listen:               DefaultListen,
		ProbeAddr:            DefaultProbeAddr,
		MetricsAddr:          DefaultMetricsAddr,
		OptInLabel:           DefaultOptInLabel,
		UserHeader:           auth.DefaultUserHeader,
		GroupsHeader:         auth.DefaultGroupsHeader,
		AdminClusterRole:     DefaultAdminClusterRole,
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
	if c.Listen != "" && !c.AllowNonLoopback && !IsLoopback(c.Listen) {
		errs = append(errs, fmt.Errorf("listen address %q is not a loopback IP address: the identity headers are trusted only from the sidecar on loopback (set --allow-non-loopback to override)", c.Listen))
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
	for name, h := range map[string]string{"user header": c.UserHeader, "groups header": c.GroupsHeader} {
		if !validHeaderName(h) {
			errs = append(errs, fmt.Errorf("%s %q is not a header name", name, h))
		}
	}
	if textproto.CanonicalMIMEHeaderKey(c.UserHeader) == textproto.CanonicalMIMEHeaderKey(c.GroupsHeader) {
		errs = append(errs, errors.New("user and groups headers must differ"))
	}
	if bad := validation.IsDNS1123Subdomain(c.AdminClusterRole); len(bad) > 0 {
		errs = append(errs, fmt.Errorf("admin cluster role %q: %s", c.AdminClusterRole, strings.Join(bad, "; ")))
	}
	if c.SARCacheTTL <= 0 {
		errs = append(errs, fmt.Errorf("SAR cache TTL must be positive, got %s", c.SARCacheTTL))
	}
	if c.NamespaceConcurrency < 1 || c.NamespaceConcurrency > maxNamespaceConcurrency {
		errs = append(errs, fmt.Errorf("namespace concurrency must be between 1 and %d, got %d", maxNamespaceConcurrency, c.NamespaceConcurrency))
	}
	if c.RequestTimeout <= 0 {
		errs = append(errs, fmt.Errorf("request timeout must be positive, got %s", c.RequestTimeout))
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
