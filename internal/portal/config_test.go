package portal

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

func TestConfigValidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		change  func(*Config)
		wantErr string
	}{
		{name: "defaults", change: func(*Config) {}},
		{name: "IPv6 loopback", change: func(c *Config) { c.Listen = "[::1]:8080" }},
		{name: "other loopback IP", change: func(c *Config) { c.Listen = "127.0.0.2:9000" }},
		{name: "all interfaces refused", change: func(c *Config) { c.Listen = ":8080" }, wantErr: "not a loopback"},
		{name: "unspecified IP refused", change: func(c *Config) { c.Listen = "0.0.0.0:9000" }, wantErr: "not a loopback"},
		{name: "pod IP refused", change: func(c *Config) { c.Listen = "192.0.2.10:9000" }, wantErr: "not a loopback"},
		{name: "host name refused", change: func(c *Config) { c.Listen = "localhost:9000" }, wantErr: "not a loopback"},
		{name: "non-loopback allowed by flag with TLS", change: func(c *Config) {
			c.Listen, c.AllowNonLoopback, c.TLSCertFile, c.TLSKeyFile = ":9000", true, "tls.crt", "tls.key"
		}},
		{name: "non-loopback with the flag but no TLS refused", change: func(c *Config) { c.Listen, c.AllowNonLoopback = ":9000", true }, wantErr: "TLS certificate and key files must be set"},
		{name: "non-loopback with TLS but no flag refused", change: func(c *Config) { c.Listen, c.TLSCertFile, c.TLSKeyFile = ":9000", "tls.crt", "tls.key" }, wantErr: "--allow-non-loopback"},
		{name: "loopback with TLS", change: func(c *Config) { c.TLSCertFile, c.TLSKeyFile = "tls.crt", "tls.key" }},
		{name: "certificate without key", change: func(c *Config) { c.TLSCertFile = "tls.crt" }, wantErr: "given together"},
		{name: "key without certificate", change: func(c *Config) { c.TLSKeyFile = "tls.key" }, wantErr: "given together"},
		{name: "bad address", change: func(c *Config) { c.Listen = "127.0.0.1" }, wantErr: "listen address"},
		{name: "metrics on user listener", change: func(c *Config) { c.MetricsAddr = c.Listen }, wantErr: "metrics listener"},
		{name: "metrics on all interfaces, same port", change: func(c *Config) { c.MetricsAddr = ":8080" }, wantErr: "metrics listener"},
		{name: "metrics off loopback without TLS refused", change: func(c *Config) { c.MetricsAddr = ":8444" }, wantErr: "metrics TLS certificate and key files must be set"},
		{name: "metrics on a pod IP without TLS refused", change: func(c *Config) { c.MetricsAddr = "192.0.2.10:8444" }, wantErr: "not a loopback"},
		{name: "metrics off loopback with TLS", change: func(c *Config) {
			c.MetricsAddr, c.MetricsTLSCertFile, c.MetricsTLSKeyFile = ":8444", "metrics.crt", "metrics.key"
		}},
		{name: "metrics on loopback with TLS", change: func(c *Config) { c.MetricsTLSCertFile, c.MetricsTLSKeyFile = "metrics.crt", "metrics.key" }},
		{name: "metrics certificate without key", change: func(c *Config) { c.MetricsTLSCertFile = "metrics.crt" }, wantErr: "metrics TLS certificate and key files must be given together"},
		{name: "metrics key without certificate", change: func(c *Config) { c.MetricsTLSKeyFile = "metrics.key" }, wantErr: "given together"},
		{name: "metrics with TLS still not on the user port", change: func(c *Config) {
			c.Listen, c.AllowNonLoopback, c.TLSCertFile, c.TLSKeyFile = ":8443", true, "tls.crt", "tls.key"
			c.MetricsAddr, c.MetricsTLSCertFile, c.MetricsTLSKeyFile = ":8443", "metrics.crt", "metrics.key"
		}, wantErr: "metrics listener must not share the user listener's port"},
		{name: "probe on user port", change: func(c *Config) { c.ProbeAddr = ":8080" }, wantErr: "health probe listener"},
		{name: "probe and metrics share", change: func(c *Config) { c.MetricsAddr = "127.0.0.1:8081" }, wantErr: "must not share a port"},
		{name: "credential header aUtHoRiZaTiOn", change: func(c *Config) { c.UserHeader = "aUtHoRiZaTiOn" }, wantErr: "user header"},
		{name: "credential header Cookie", change: func(c *Config) { c.UserHeader = "Cookie" }, wantErr: "user header"},
		{name: "credential header proxy-authorization", change: func(c *Config) { c.UserHeader = "proxy-authorization" }, wantErr: "user header"},
		{name: "invalid user header", change: func(c *Config) { c.UserHeader = "X User" }, wantErr: "user header"},
		{name: "user header may be empty", change: func(c *Config) { c.UserHeader = "" }},
		{name: "empty token header", change: func(c *Config) { c.TokenHeader = "" }, wantErr: "token header"},
		{name: "token header is Authorization", change: func(c *Config) { c.TokenHeader = "authorization" }, wantErr: "--accept-bearer"},
		{name: "same headers", change: func(c *Config) { c.UserHeader = "x-forwarded-access-token" }, wantErr: "must differ"},
		{name: "zero identity TTL", change: func(c *Config) { c.IdentityCacheTTL = 0 }, wantErr: "identity cache TTL"},
		{name: "identity TTL above cap", change: func(c *Config) { c.IdentityCacheTTL = 6 * time.Minute }, wantErr: "identity cache TTL"},
		{name: "identity TTL at cap", change: func(c *Config) { c.IdentityCacheTTL = 5 * time.Minute }},
		{name: "SAR TTL above cap", change: func(c *Config) { c.SARCacheTTL = 5*time.Minute + time.Second }, wantErr: "SAR cache TTL"},
		{name: "request timeout not below write timeout", change: func(c *Config) { c.RequestTimeout = WriteTimeout }, wantErr: "write timeout"},
		{name: "request timeout above 25 s without managed pools", change: func(c *Config) { c.RequestTimeout = 26 * time.Second }},
		{name: "request timeout of 25 s with managed pools", change: func(c *Config) { c.RequestTimeout, c.ManagedPoolsSet = 25*time.Second, true }},
		{name: "request timeout above 25 s with managed pools", change: func(c *Config) { c.RequestTimeout, c.ManagedPoolsSet = 25*time.Second+1, true }, wantErr: "at most 25s"},
		{name: "bearer accepted", change: func(c *Config) { c.AcceptBearer = true }},
		{name: "no OAuth client", change: func(c *Config) { c.OAuthClient = "" }, wantErr: "--oauth-client"},
		{name: "no OAuth client with bearer", change: func(c *Config) { c.OAuthClient, c.AcceptBearer = "", true }},
		{name: "OAuth client with a space", change: func(c *Config) { c.OAuthClient = "a b" }, wantErr: "not a name"},
		{name: "no required scopes", change: func(c *Config) { c.RequiredScopes = nil }, wantErr: "required token scopes"}, {name: "bad required scope", change: func(c *Config) { c.RequiredScopes = []string{"user info"} }, wantErr: "not a scope"},
		{name: "invalid admin role", change: func(c *Config) { c.AdminClusterRole = "Not Valid" }, wantErr: "admin cluster role"},
		{name: "zero TTL", change: func(c *Config) { c.SARCacheTTL = 0 }, wantErr: "TTL"},
		{name: "zero concurrency", change: func(c *Config) { c.NamespaceConcurrency = 0 }, wantErr: "concurrency"},
		{name: "huge concurrency", change: func(c *Config) { c.NamespaceConcurrency = 1000 }, wantErr: "concurrency"},
		{name: "no pools", change: func(c *Config) { c.Pools = nil }},
		{name: "bad pool name", change: func(c *Config) { c.Pools = []string{"Not A Class"} }, wantErr: "not a DeviceClass name"},
		{name: "pool listed twice", change: func(c *Config) { c.Pools = []string{"a", "b", "a"} }, wantErr: "listed twice"},
		{name: "two pools", change: func(c *Config) { c.Pools = []string{"a", "b"} }},
		{name: "bad product attribute", change: func(c *Config) { c.ProductAttribute = "1 bad" }, wantErr: "product attribute"},
		{name: "bad card attribute", change: func(c *Config) { c.CardAttribute = "a/b/c" }, wantErr: "card attribute"},
		{name: "domain-qualified attribute", change: func(c *Config) { c.CardAttribute = "gpu.example.com/uuid" }},
		{name: "policy params without name", change: func(c *Config) { c.PolicyParams.Name = "" }, wantErr: "namespace and a name"},
		{name: "policy params without namespace", change: func(c *Config) { c.PolicyParams.Namespace = "" }, wantErr: "namespace and a name"},
		{name: "policy params bad namespace", change: func(c *Config) { c.PolicyParams.Namespace = "Not_Valid" }, wantErr: "policy parameters namespace"},
		{name: "policy params bad name", change: func(c *Config) { c.PolicyParams.Name = "a b" }, wantErr: "policy parameters name"},
		{name: "attribute domain too long", change: func(c *Config) {
			c.CardAttribute = strings.Repeat("a", 30) + "." + strings.Repeat("a", 30) + ".com/uuid"
		}, wantErr: "63 characters"},
		{name: "marking off", change: func(c *Config) { c.PolicyParams = types.NamespacedName{} }},
		{name: "negative timeout", change: func(c *Config) { c.RequestTimeout = -time.Second }, wantErr: "timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := testConfig()
			tt.change(&c)
			err := c.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to mention %q", err, tt.wantErr)
			}
		})
	}
}

// TestConfigMIGAttributes: the type and parent attributes (static MIG,
// decision 26) are attribute names when set, and reach the inventory; empty
// means the inventory's defaults.
func TestConfigMIGAttributes(t *testing.T) {
	t.Parallel()
	c := testConfig()
	c.TypeAttribute, c.ParentAttribute = "kind", "gpu.example.com/parent"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if o := NewInventory(nil, c, nil, nil).opts; o.TypeAttribute != "kind" || o.ParentAttribute != "gpu.example.com/parent" {
		t.Errorf("inventory options %+v, want the type and parent attributes", o)
	}
	for _, tt := range []struct {
		name string
		bad  func(*Config)
	}{
		{name: "type attribute an expression", bad: func(c *Config) { c.TypeAttribute = "x == x" }},
		{name: "parent attribute with two slashes", bad: func(c *Config) { c.ParentAttribute = "a/b/c" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := testConfig()
			tt.bad(&c)
			if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "attribute") {
				t.Errorf("type %q, parent %q: %v, want refused", c.TypeAttribute, c.ParentAttribute, err)
			}
		})
	}
}
