package main

import (
	"flag"
	"io"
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
		GroupsHeader:         "X-Forwarded-Groups",
		AdminClusterRole:     "gaas-admin",
		SARCacheTTL:          30 * time.Second,
		NamespaceConcurrency: 8,
		RequestTimeout:       15 * time.Second,
	}
	if cfg != want {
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
	if err := cfg.Validate(); err != nil {
		t.Fatalf("non-loopback listen refused with the flag: %v", err)
	}
}
