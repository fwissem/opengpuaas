package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// Test configuration of the controller under test.
const (
	testDeviceClass  = "gpu.example.com"
	testDriver       = "gpu.example.com"
	otherDeviceClass = "other.example.com"
	otherDriver      = "drv.example.com"
	testOptInLabel   = "gaas/enabled"
	testMaxDuration  = 168 * time.Hour
	testImage        = "registry.example.com/ubi-micro:test"
)

var k8sClient client.Client

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	env := &envtest.Environment{
		BinaryAssetsDirectory: os.Getenv("KUBEBUILDER_ASSETS"),
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "deploy", "base", "crd")},
		ErrorIfCRDPathMissing: true,
	}

	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start envtest (is KUBEBUILDER_ASSETS set?): %v\n", err)
		return 1
	}
	defer func() {
		if err := env.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "stop envtest: %v\n", err)
		}
	}()

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, resourcev1.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			fmt.Fprintf(os.Stderr, "build scheme: %v\n", err)
			return 1
		}
	}
	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintf(os.Stderr, "build client: %v\n", err)
		return 1
	}

	if err := createDeviceClasses(); err != nil {
		fmt.Fprintf(os.Stderr, "create device classes: %v\n", err)
		return 1
	}

	stop, err := startManager(cfg, scheme)
	if err != nil {
		fmt.Fprintf(os.Stderr, "start manager: %v\n", err)
		return 1
	}
	code := m.Run()
	if err := stop(); err != nil {
		fmt.Fprintf(os.Stderr, "manager: %v\n", err)
	}
	return code
}

// startManager runs the reconciler as main does, with a short unschedulable
// delay so the test does not wait two minutes.
func startManager(cfg *rest.Config, scheme *runtime.Scheme) (func() error, error) {
	log.SetLogger(testLogger())
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Cache:                  CacheOptions(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		return nil, fmt.Errorf("new manager: %w", err)
	}
	r, err := NewGPUAssignmentReconciler(mgr, Config{
		DeviceClass:        testDeviceClass,
		AllocationPodImage: testImage,
		OptInLabel:         testOptInLabel,
		MaxDuration:        testMaxDuration,
		UnschedulableAfter: time.Second,
	})
	if err != nil {
		return nil, err
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()

	syncCtx, syncCancel := context.WithTimeout(ctx, 30*time.Second)
	defer syncCancel()
	if !mgr.GetCache().WaitForCacheSync(syncCtx) {
		cancel()
		return nil, errors.Join(errors.New("cache did not sync"), <-done)
	}
	return func() error {
		cancel()
		return <-done
	}, nil
}

// testLogger sends the controller's logs to stderr; go test shows them only
// for a failing run or with -v.
func testLogger() logr.Logger {
	return logr.FromSlogHandler(slog.NewTextHandler(os.Stderr, nil))
}

func createDeviceClasses() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for name, driver := range map[string]string{testDeviceClass: testDriver, otherDeviceClass: otherDriver} {
		dc := &resourcev1.DeviceClass{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{
				CEL: &resourcev1.CELDeviceSelector{Expression: fmt.Sprintf("device.driver == %q", driver)},
			}}},
		}
		if err := k8sClient.Create(ctx, dc); err != nil {
			return fmt.Errorf("create %s: %w", name, err)
		}
	}
	return nil
}

func TestEnvtestStarts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "envtest-smoke"}}
	if err := k8sClient.Create(ctx, ns); err != nil {
		t.Fatalf("create namespace: %v", err)
	}

	var got corev1.Namespace
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ns), &got); err != nil {
		t.Fatalf("get namespace: %v", err)
	}
	if got.Name != ns.Name {
		t.Fatalf("namespace name = %q, want %q", got.Name, ns.Name)
	}
}
