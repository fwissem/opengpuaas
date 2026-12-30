package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/internal/portal"
)

// parse reads the flags, with a pool unless args name some.
func parse(t *testing.T, args ...string) portal.Config {
	t.Helper()
	return parseRaw(t, append([]string{"--pools", "gpu-pool"}, args...)...)
}

func parseRaw(t *testing.T, args ...string) portal.Config {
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
	cfg := parseRaw(t)
	want := portal.Config{
		Listen:               "127.0.0.1:8080",
		ProbeAddr:            ":8081",
		MetricsAddr:          "127.0.0.1:8082",
		UserHeader:           "X-Forwarded-User",
		TokenHeader:          "X-Forwarded-Access-Token",
		RequiredScopes:       []string{"user:info", "user:check-access", "role:opengpuaas-namespace-labeler:*"},
		IdentityCacheTTL:     60 * time.Second,
		AdminClusterRole:     "opengpuaas-admin",
		OAuthClient:          "opengpuaas",
		SARCacheTTL:          30 * time.Second,
		NamespaceConcurrency: 8,
		RequestTimeout:       15 * time.Second,
		ExpiryGrace:          72 * time.Hour,
		ReleaseStopDelay:     15 * time.Minute,
		ProductAttribute:     "productName",
		CardAttribute:        "parentUUID",
		PolicyParams:         types.NamespacedName{Namespace: "opengpuaas", Name: "opengpuaas-policy-params"},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("defaults = %+v, want %+v", cfg, want)
	}
	// The pools have no default: they are the allowlist. None is valid: the
	// portal starts, warns and offers nothing.
	if err := cfg.Validate(); err != nil || len(cfg.Pools) != 0 {
		t.Fatalf("defaults without pools: %v, %v", cfg.Pools, err)
	}
	cfg.Pools = []string{"gpu-pool"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults invalid: %v", err)
	}
}

func TestInventoryFlags(t *testing.T) {
	cfg := parse(t, "--pools", "pool-a, pool-b,,", "--product-attribute", "model", "--card-attribute", "uuid", "--policy-params", "ns/params")
	if !reflect.DeepEqual(cfg.Pools, []string{"pool-a", "pool-b"}) || cfg.ProductAttribute != "model" || cfg.CardAttribute != "uuid" ||
		cfg.PolicyParams != (types.NamespacedName{Namespace: "ns", Name: "params"}) {
		t.Fatalf("config = %+v", cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg := parse(t, "--pools", "a", "--policy-params", ""); cfg.PolicyParams.Name != "" || cfg.Validate() != nil {
		t.Fatalf("empty --policy-params: %+v", cfg.PolicyParams)
	}
	fs := flag.NewFlagSet("portal", flag.ContinueOnError)
	var shown strings.Builder
	fs.SetOutput(&shown)
	if _, err := parseFlags(fs, []string{"--policy-params", "no-slash"}); err == nil {
		t.Fatal("a policy parameter name without a namespace accepted")
	} else if !strings.Contains(shown.String(), err.Error()) {
		// main exits 2 right after; the operator reads this line in the pod log.
		t.Fatalf("the error is returned but not shown: output %q, error %q", shown.String(), err)
	} else if out := shown.String(); !strings.Contains(out, `invalid value "no-slash" for flag -policy-params`) || !strings.Contains(out, "Usage of portal") {
		// The text of the flag package's own errors: the flag, then the usage.
		t.Fatalf("not shown as a flag error: %q", out)
	}
	for _, args := range [][]string{{"--pools", "Bad_Name"}, {"--pools", "a,a"}, {"--pools", "a", "--card-attribute", "x y"}} {
		if cfg := parse(t, args...); cfg.Validate() == nil {
			t.Errorf("%v accepted", args)
		}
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

func TestMetricsFlags(t *testing.T) {
	cfg := parse(t, "--metrics-bind-address", ":8444")
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "metrics TLS") {
		t.Fatalf("non-loopback metrics accepted without TLS: %v", err)
	}
	cfg = parse(t, "--metrics-bind-address", ":8444", "--metrics-tls-cert-file", "/m/tls.crt", "--metrics-tls-key-file", "/m/tls.key")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("non-loopback metrics with TLS refused: %v", err)
	}
	if cfg.MetricsAddr != ":8444" || cfg.MetricsTLSCertFile != "/m/tls.crt" || cfg.MetricsTLSKeyFile != "/m/tls.key" {
		t.Fatalf("metrics settings %q %q %q", cfg.MetricsAddr, cfg.MetricsTLSCertFile, cfg.MetricsTLSKeyFile)
	}
	// Local use: plain on loopback, the default.
	if cfg := parse(t, "--metrics-bind-address", "127.0.0.1:9090"); cfg.Validate() != nil || cfg.MetricsTLSCertFile != "" {
		t.Fatalf("loopback metrics without TLS refused: %+v", cfg)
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

// TestDurationFlagsAreGone (replaces TestDurationFlags): the Timed default
// and maximum are per service level, in the policy parameters (7k2); a
// Deployment that still passes --default-duration or --max-duration fails
// at start.
func TestDurationFlagsAreGone(t *testing.T) {
	for _, f := range []string{"--default-duration", "--max-duration"} {
		fs := flag.NewFlagSet("portal", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		if _, err := parseFlags(fs, []string{"--pools", "gpu-pool", f, "24h"}); err == nil {
			t.Errorf("%s accepted", f)
		}
	}
}

// TestNamespaceFlagIsGone: only the quota fence used --namespace, and the fence
// is gone (step 6c); a Deployment that still passes it fails at start.
func TestNamespaceFlagIsGone(t *testing.T) {
	fs := flag.NewFlagSet("portal", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if _, err := parseFlags(fs, []string{"--pools", "gpu-pool", "--namespace", "gpu-portal"}); err == nil {
		t.Fatal("--namespace accepted")
	}
}

func TestPublicURLFlagAndEnv(t *testing.T) {
	env := func(v string) func(string) string {
		return func(name string) string {
			if name != portal.PublicURLEnv {
				t.Errorf("read the environment variable %s, want %s", name, portal.PublicURLEnv)
			}
			return v
		}
	}
	if cfg := parse(t); cfg.PublicURL != "" {
		t.Errorf("--public-url default %q, want empty", cfg.PublicURL)
	}
	flagValue := parse(t, "--public-url", "https://portal.apps.example.com").PublicURL
	for _, tt := range []struct{ flag, env, want string }{
		{flagValue, "https://other.apps.example.com", "https://portal.apps.example.com"},
		{"", "https://other.apps.example.com", "https://other.apps.example.com"},
		{"  ", " https://other.apps.example.com\n", "https://other.apps.example.com"},
		{"https://portal.apps.example.com", "", "https://portal.apps.example.com"},
		{"", "", ""},
	} {
		if got := publicURL(tt.flag, env(tt.env)); got != tt.want {
			t.Errorf("publicURL(%q, env %q) = %q, want %q", tt.flag, tt.env, got, tt.want)
		}
	}
	// An invalid value does not make the configuration invalid: the portal
	// starts with writes disabled.
	cfg := parse(t, "--public-url", "http://portal.apps.example.com")
	if err := cfg.Validate(); err != nil {
		t.Errorf("an invalid public URL stops the portal: %v", err)
	}
	if _, err := portal.ParsePublicURL(cfg.PublicURL); err == nil {
		t.Error("http public URL accepted")
	}
}

func TestDocsURLFlag(t *testing.T) {
	if got := parse(t).DocsURL; got != "" {
		t.Errorf("default docs URL = %q", got)
	}
	cfg := parse(t, "--docs-url", "https://docs.example.com/guide")
	if err := cfg.Validate(); err != nil || cfg.DocsURL != "https://docs.example.com/guide" {
		t.Errorf("https docs URL: %q, %v", cfg.DocsURL, err)
	}
	for _, bad := range []string{"http://docs.example.com", "https://user:pw@docs.example.com"} {
		cfg := parse(t, "--docs-url", bad)
		if cfg.Validate() == nil {
			t.Errorf("--docs-url %q accepted", bad)
		}
	}
}

// The version attributes default to empty, the inventory's defaults
// (driverVersion, cudaDriverVersion), as the controller's flags do.
func TestVersionAttributeFlags(t *testing.T) {
	if cfg := parse(t); cfg.DriverVersionAttribute != "" || cfg.CUDAVersionAttribute != "" {
		t.Errorf("defaults = %q, %q", cfg.DriverVersionAttribute, cfg.CUDAVersionAttribute)
	}
	cfg := parse(t, "--driver-version-attribute", "drv", "--cuda-version-attribute", "cuda")
	if err := cfg.Validate(); err != nil || cfg.DriverVersionAttribute != "drv" || cfg.CUDAVersionAttribute != "cuda" {
		t.Errorf("set = %q, %q, %v", cfg.DriverVersionAttribute, cfg.CUDAVersionAttribute, err)
	}
	if cfg := parse(t, "--cuda-version-attribute", "x y"); cfg.Validate() == nil {
		t.Error("an invalid CUDA version attribute name is accepted")
	}
}

func TestWatchCertificate(t *testing.T) {
	failed := errors.New("inotify: too many watches")
	live := context.Background()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		startErr error
		wantErr  bool
	}{
		// The watcher stops while the portal runs: the portal must exit.
		{"fails while running", live, failed, true},
		// The portal is stopping: the watcher's error is not a failure.
		{"fails on shutdown", cancelled, failed, false},
		{"stops cleanly", cancelled, nil, false},
	} {
		errs := make(chan error, 1)
		watchCertificate(tc.ctx, "metrics TLS", func(context.Context) error { return tc.startErr }, errs)
		select {
		case err := <-errs:
			if !tc.wantErr {
				t.Errorf("%s: reported %v", tc.name, err)
			} else if !errors.Is(err, failed) || !strings.Contains(err.Error(), "metrics TLS certificate") {
				t.Errorf("%s: error %v", tc.name, err)
			}
		default:
			if tc.wantErr {
				t.Errorf("%s: failure not reported", tc.name)
			}
		}
	}
}

func TestExpiryGraceFlag(t *testing.T) {
	cfg := parse(t, "--pools", "a", "--expiry-grace", "24h")
	if cfg.ExpiryGrace != 24*time.Hour {
		t.Fatalf("--expiry-grace = %s", cfg.ExpiryGrace)
	}
	cfg = parse(t, "--pools", "a", "--expiry-grace", "721h")
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "expiry grace") {
		t.Fatalf("an expiry grace over the controller's bound was accepted: %v", err)
	}
}

// TestReleaseStopDelayFlag (decision 65): the portal takes the controller's
// --release-stop-delay, within the controller's bounds.
func TestReleaseStopDelayFlag(t *testing.T) {
	cfg := parse(t, "--pools", "a", "--release-stop-delay", "20m")
	if cfg.ReleaseStopDelay != 20*time.Minute {
		t.Fatalf("--release-stop-delay = %s", cfg.ReleaseStopDelay)
	}
	for _, bad := range []string{"721h", "-1m"} {
		cfg = parse(t, "--pools", "a", "--release-stop-delay", bad)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "release stop delay") {
			t.Errorf("--release-stop-delay %s was accepted: %v", bad, err)
		}
	}
}

// TestFlagManagedPools: the managed pools are a list of their own; without the
// flag there are none.
func TestFlagManagedPools(t *testing.T) {
	if got := parse(t).ManagedPools; len(got) != 0 {
		t.Errorf("managed pools %v without the flag, want none", got)
	}
	if got := parse(t, "--managed-pools", "gpu-pool").ManagedPools; !slices.Equal(got, []string{"gpu-pool"}) {
		t.Errorf("managed pools %v, want gpu-pool", got)
	}
	if got := parseRaw(t, "--pools", "a,b", "--managed-pools", "a=gpu.nvidia.com/NVIDIA A100-SXM4-80GB,b").ManagedPools; !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("managed pools %v, want a and b without the cards", got)
	}
	fs := flag.NewFlagSet("portal", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if _, err := parseFlags(fs, []string{"--managed-pools", "a=gpu.nvidia.com"}); err == nil || !strings.Contains(err.Error(), "-managed-pools") {
		t.Errorf("a pool with a driver and no model: %v, want an error that names the flag", err)
	}
	cfg := parse(t, "--managed-pools", "other")
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "--managed-pools") {
		t.Errorf("a managed pool that is not among --pools: %v, want an error that names the flag", err)
	}
}

// TestManagedPoolsGivenEmptyOrAbsent: the argument without a pool tells that
// this installation can have managed pools; without the argument it cannot.
func TestManagedPoolsGivenEmptyOrAbsent(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want bool
	}{
		{"absent", nil, false},
		{"empty", []string{"--managed-pools="}, true},
		{"with a pool", []string{"--managed-pools", "gpu-pool"}, true},
	} {
		if got := parse(t, tt.args...).ManagedPoolsSet; got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}
