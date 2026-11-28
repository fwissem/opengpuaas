package portal

import (
	"strings"
	"testing"
	"time"
)

func TestConfigValidate(t *testing.T) {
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
		{name: "non-loopback allowed by flag", change: func(c *Config) { c.Listen, c.AllowNonLoopback = ":9000", true }},
		{name: "bad address", change: func(c *Config) { c.Listen = "127.0.0.1" }, wantErr: "listen address"},
		{name: "metrics on user listener", change: func(c *Config) { c.MetricsAddr = c.Listen }, wantErr: "metrics listener"},
		{name: "metrics on all interfaces, same port", change: func(c *Config) { c.MetricsAddr = ":8080" }, wantErr: "metrics listener"},
		{name: "probe on user port", change: func(c *Config) { c.ProbeAddr = ":8080" }, wantErr: "health probe listener"},
		{name: "probe and metrics share", change: func(c *Config) { c.MetricsAddr = "127.0.0.1:8081" }, wantErr: "must not share a port"},
		{name: "empty opt-in label", change: func(c *Config) { c.OptInLabel = "" }, wantErr: "opt-in label"},
		{name: "invalid opt-in label", change: func(c *Config) { c.OptInLabel = "a b" }, wantErr: "opt-in label"},
		{name: "invalid user header", change: func(c *Config) { c.UserHeader = "X User" }, wantErr: "user header"},
		{name: "empty groups header", change: func(c *Config) { c.GroupsHeader = "" }, wantErr: "groups header"},
		{name: "same headers", change: func(c *Config) { c.GroupsHeader = "x-forwarded-user" }, wantErr: "must differ"},
		{name: "invalid admin role", change: func(c *Config) { c.AdminClusterRole = "Not Valid" }, wantErr: "admin cluster role"},
		{name: "zero TTL", change: func(c *Config) { c.SARCacheTTL = 0 }, wantErr: "TTL"},
		{name: "zero concurrency", change: func(c *Config) { c.NamespaceConcurrency = 0 }, wantErr: "concurrency"},
		{name: "huge concurrency", change: func(c *Config) { c.NamespaceConcurrency = 1000 }, wantErr: "concurrency"},
		{name: "negative timeout", change: func(c *Config) { c.RequestTimeout = -time.Second }, wantErr: "timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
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
