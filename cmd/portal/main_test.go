package main

import (
	"flag"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/dra-gpu-portal/internal/portal"
)

func parse(t *testing.T, args ...string) portal.Config {
	t.Helper()
	fs := flag.NewFlagSet("portal", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfg, err := parseFlags(fs, args)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestFlagDefaults(t *testing.T) {
	cfg := parse(t)
	want := portal.Config{
		Listen:               "127.0.0.1:8080",
		ProbeAddr:            ":8081",
		MetricsAddr:          "127.0.0.1:8082",
		OptInLabel:           "gaas/enabled",
		UserHeader:           "X-Forwarded-User",
		TokenHeader:          "X-Forwarded-Access-Token",
		RequiredScopes:       []string{"user:info", "user:check-access"},
		IdentityCacheTTL:     60 * time.Second,
		AdminClusterRole:     "gaas-admin",
		OAuthClient:          "dra-gpu-portal",
		SARCacheTTL:          30 * time.Second,
		NamespaceConcurrency: 8,
		RequestTimeout:       15 * time.Second,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("defaults = %+v, want %+v", cfg, want)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults invalid: %v", err)
	}
}

func TestNonLoopbackListen(t *testing.T) {
	cfg := parse(t, "--listen", ":8080")
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "--allow-non-loopback") {
		t.Fatalf("non-loopback listen accepted without the flag: %v", err)
	}
	cfg = parse(t, "--listen", ":8080", "--allow-non-loopback")
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "TLS") {
		t.Fatalf("non-loopback listen accepted without TLS: %v", err)
	}
	cfg = parse(t, "--listen", ":8080", "--allow-non-loopback", "--tls-cert-file", "/tls/tls.crt", "--tls-key-file", "/tls/tls.key")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("non-loopback listen with the flag and TLS refused: %v", err)
	}
	if cfg.TLSCertFile != "/tls/tls.crt" || cfg.TLSKeyFile != "/tls/tls.key" {
		t.Fatalf("TLS files %q %q", cfg.TLSCertFile, cfg.TLSKeyFile)
	}
}

func TestIdentityFlags(t *testing.T) {
	cfg := parse(t, "--token-header", "X-Token", "--accept-bearer", "--user-header", "", "--identity-cache-ttl", "2m")
	if cfg.TokenHeader != "X-Token" || !cfg.AcceptBearer || cfg.UserHeader != "" || cfg.IdentityCacheTTL != 2*time.Minute {
		t.Fatalf("config = %+v", cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	fs := flag.NewFlagSet("portal", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if _, err := parseFlags(fs, []string{"--groups-header", "X"}); err == nil {
		t.Fatal("--groups-header still exists")
	}
	if long := parse(t, "--identity-cache-ttl", "10m"); long.Validate() == nil {
		t.Fatal("identity cache TTL above the cap accepted")
	}
}

func TestOAuthClientFlag(t *testing.T) {
	if cfg := parse(t, "--oauth-client", "other"); cfg.OAuthClient != "other" || cfg.Validate() != nil {
		t.Fatalf("--oauth-client=other: %+v, %v", cfg.OAuthClient, cfg.Validate())
	}
	cfg := parse(t, "--oauth-client", "")
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "--accept-bearer") {
		t.Fatalf("empty --oauth-client without --accept-bearer accepted: %v", err)
	}
	cfg = parse(t, "--oauth-client", "", "--accept-bearer")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("empty --oauth-client with --accept-bearer refused: %v", err)
	}
}
