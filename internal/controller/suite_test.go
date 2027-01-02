package controller

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Test configuration of the controller under test. The three pools stand for
// three card models; each DeviceClass selects the driver of the same name, as
// the simulated driver's classes do.
const (
	// testProtectedClass is the protected class of the suite's policies
	// (decision 48): a vendor-like class over pool A's driver.
	testProtectedClass = "vendor.gpu-a.example.com"
	testDeviceClass    = "gpu-a.example.com"
	testDriver         = "gpu-a.example.com"
	testPoolB          = "gpu-b.example.com"
	testDriverB        = "gpu-b.example.com"
	testPoolC          = "gpu-c.example.com"
	testDriverC        = "gpu-c.example.com"
	// testTeamLabel is the team label key of deploy/base (params.yaml
	// teamLabel); the suite labels a namespace with its own name as the team.
	testTeamLabel = teams.DefaultTeamKey
	// testLevelLabel is the level label key of deploy/base (params.yaml
	// levelLabel) and testLevel the first level, which the suite's
	// namespaces carry: a namespace without a level gets no GPU. Its Timed
	// maximum is testMaximum (timedMaximum.default).
	testLevelLabel = teams.DefaultLevelKey
	testLevel      = "default"
	testMaximum    = 720 * time.Hour
	testImage      = "registry.example.com/opengpuaas:test"
	// testTaintKey is the taint key the suite's controller-restrictions-pods
	// lets allocation pods tolerate, as an overlay sets it for tainted GPU
	// nodes (--allocation-pod-tolerations); the suite's controller sets none.
	testTaintKey = "nvidia.com/gpu"
	// The device attributes of the suite's ResourceSlices, named as the
	// simulated driver names them.
	testProductAttribute = "model"
	testCardAttribute    = "uuid"
	// testPositionAttribute is the partition index the simulated driver
	// publishes on its partitions (not on the full device).
	testPositionAttribute = "partition"
	// The ResourceSlice pool (the driver's pool, not a GPU pool) and the
	// models and cards of the suite's devices.
	testSlicePool = "node-a"
	testModelA    = "SIM-A-80GB"
	testCardA     = "GPU-A-0"
	testModelB    = "SIM-B-80GB"
	testCardB     = "GPU-B-0"
	testModelC    = "SIM-C-80GB"
	testCardC     = "GPU-C-0"
	testCardC1    = "GPU-C-1"
)

// testPools is the controller's --pools.
var testPools = []string{testDeviceClass, testPoolB, testPoolC}

// testPoolList is testPools as the policies print it in a denial.
var testPoolList = strings.Join(testPools, ", ")

var (
	// k8sClient acts as kube-system (see kubernetesIdentity).
	k8sClient client.Client
	// adminClient is envtest's admin user, a cluster admin that impersonates
	// nobody.
	adminClient client.Client
	// claimWriter makes GPU claims and templates by hand (claimWriterIdentity).
	claimWriter client.Client
	// testReconciler is the reconciler under test, for the tests that
	// switch --serialize-per-pool (setSerializePerPool) or
	// --position-preference (setPositionPreference).
	testReconciler *GPUReservationReconciler
	// testCfg and testScheme build further clients for other identities.
	testCfg    *rest.Config
	testScheme *runtime.Scheme
)

// Identities of the suite.
const (
	controllerSA = "system:serviceaccount:opengpuaas:opengpuaas-controller"
	portalSA     = "system:serviceaccount:opengpuaas:opengpuaas-portal"
)

var (
	// controllerIdentity is the controller's ServiceAccount, with the groups
	// the API server gives a ServiceAccount token.
	controllerIdentity = rest.ImpersonationConfig{
		UserName: controllerSA,
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:opengpuaas"},
	}
	// kubernetesIdentity stands for the control plane the envtest suite has
	// not got: the scheduler, the kubelet and the kube-controller-manager. It
	// carries the exact name of the resourceclaim controller, which the
	// write-protection policies exempt for pods, and for the update and
	// deletion of claims, so a typo in that exemption fails the existing
	// controller tests. It makes no GPU claim: claimWriter does. system:masters
	// gives it the rights RBAC would grant those components.
	kubernetesIdentity = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:kube-system:resource-claim-controller",
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:kube-system", "system:masters"},
	}
	// claimWriterIdentity makes the GPU claims and templates that a test needs
	// and that no real identity but the controller may make. Only the suite's
	// own copy of the two claim policies lets it through (installPolicies).
	claimWriterIdentity = rest.ImpersonationConfig{UserName: "test-only:gpu-claim-writer", Groups: []string{"system:masters"}}
	// nodeIdentity is a kubelet, which deletes terminated pods.
	nodeIdentity = rest.ImpersonationConfig{
		UserName: "system:node:envtest-node",
		Groups:   []string{"system:nodes", "system:masters"},
	}
	// paramsEditorIdentity may update ConfigMaps in opengpuaas through
	// RBAC (see createTestRoles), but not the policies.
	paramsEditorIdentity = rest.ImpersonationConfig{UserName: "params-editor", Groups: []string{"system:authenticated"}}
)

// impersonating returns a copy of cfg that acts as id. envtest's admin may
// impersonate anyone.
func impersonating(cfg *rest.Config, id rest.ImpersonationConfig) *rest.Config {
	c := rest.CopyConfig(cfg)
	c.Impersonate = id
	return c
}

func impersonatingClient(id rest.ImpersonationConfig) (client.Client, error) {
	return client.New(impersonating(testCfg, id), client.Options{Scheme: testScheme})
}

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, resourcev1.AddToScheme, admissionregistrationv1.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			fmt.Fprintf(os.Stderr, "build scheme: %v\n", err)
			return 1
		}
	}
	testScheme = scheme

	// make fast-tests runs only the tests that need no cluster (metric names,
	// policy manifests, cache options): no envtest, no manager. Any other test
	// run this way fails on the nil clients.
	if os.Getenv("OPENGPUAAS_NO_ENVTEST") == "1" {
		return m.Run()
	}
	env := &envtest.Environment{
		BinaryAssetsDirectory: os.Getenv("KUBEBUILDER_ASSETS"),
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "deploy", "base", "crd")},
		ErrorIfCRDPathMissing: true,
	}
	// Device.Taints in a ResourceSlice (card health) is kept only with the
	// gate on; nothing else of the suite depends on it.
	env.ControlPlane.GetAPIServer().Configure().Append("feature-gates", "DRADeviceTaints=true")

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

	testCfg = cfg
	adminClient, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintf(os.Stderr, "build client: %v\n", err)
		return 1
	}

	// The admission policies and RBAC of deploy/base go in before anything
	// else writes, so every test runs with them in force.
	if err := installPolicies(); err != nil {
		fmt.Fprintf(os.Stderr, "install admission policies: %v\n", err)
		return 1
	}

	// The tests play the scheduler, the kubelet and the resourceclaim
	// controller, which the policies exempt as kube-system identities.
	// envtest's own admin is a cluster admin and is not exempt.
	k8sClient, err = impersonatingClient(kubernetesIdentity)
	if err != nil {
		fmt.Fprintf(os.Stderr, "build client: %v\n", err)
		return 1
	}

	claimWriter, err = impersonatingClient(claimWriterIdentity)
	if err != nil {
		fmt.Fprintf(os.Stderr, "build client: %v\n", err)
		return 1
	}

	if err := createDeviceClasses(); err != nil {
		fmt.Fprintf(os.Stderr, "create device classes: %v\n", err)
		return 1
	}

	// The suite's fixtures are dynamic MIG (pools b and c publish counters;
	// pool a, plain devices, fits either): the suite's cluster is set to
	// Dynamic, as a cluster on dynamic MIG must be (decision 26). The static
	// tests set Static for their duration (setMIGMode, through republishPoolA).
	// The suite's reservations expire after seconds: its runs set the minimum
	// duration to a second (decision 66; TestPolicyMinimumDuration sets 10m
	// for its own duration).
	if err := patchParams(context.Background(), adminClient, map[string]any{
		inventory.ParamMIGMode: string(inventory.ModeDynamic), inventory.ParamMIGTechnologyPreviewAcknowledged: "true",
		reservation.ParamMinimumDuration: "1s",
	}); err != nil {
		fmt.Fprintf(os.Stderr, "set the MIG mode of the suite: %v\n", err)
		return 1
	}

	// The parameters as installed, before the controller publishes sizes.
	if initialParams, err = readPolicyParams(); err != nil {
		fmt.Fprintf(os.Stderr, "read policy parameters: %v\n", err)
		return 1
	}

	// Short, so TestPreemptedNodeFlagged waits seconds for the recheck;
	// written once, before any manager reads it.
	nodeRecheck = 2 * time.Second
	// Short, so TestGPUStackSwitch's waits take seconds.
	gpuStackPoll = time.Second
	pluginSettle = 3 * time.Second

	// The controller acts as its ServiceAccount, as it does in a cluster, so
	// its ClusterRole and the controller-restrictions policies apply to it.
	stopManager, err = startManager(impersonating(cfg, controllerIdentity), scheme)
	if err != nil {
		fmt.Fprintf(os.Stderr, "start manager: %v\n", err)
		return 1
	}
	code := m.Run()
	if err := stopManager(); err != nil {
		fmt.Fprintf(os.Stderr, "manager: %v\n", err)
	}
	return code
}

// stopManager stops the manager under test; restartManager replaces it.
var stopManager func() error

// restartManager stops the manager under test and starts a new one, as a
// restart or a leader change of the controller does. between runs while there is none.
func restartManager(t *testing.T, between ...func()) {
	t.Helper()
	if err := stopManager(); err != nil {
		t.Fatalf("stop the manager: %v", err)
	}
	for _, do := range between {
		do()
	}
	stop, err := startManager(impersonating(testCfg, controllerIdentity), testScheme)
	if err != nil {
		t.Fatalf("start a new manager: %v", err)
	}
	stopManager = stop
}

// testManagedPools are the pools of testPools that the next manager started
// manages (useManagedPool); none by default.
var testManagedPools []string

// testPoolCards are the cards the classes of the pools select
// (createDeviceClasses).
func testPoolCards(managed []string) map[string]PoolCards {
	all := map[string]PoolCards{testDeviceClass: {Driver: testDriver, Model: testModelA}, testPoolB: {Driver: testDriverB, Model: testModelB},
		testPoolC: {Driver: testDriverC, Model: testModelC}}
	maps.DeleteFunc(all, func(pool string, _ PoolCards) bool { return !slices.Contains(managed, pool) })
	return all
}

// testClient wraps the client of the next controller started; nil: as it is.
var testClient func(client.Client) client.Client

// startManager runs the reconciler as main does, with a short unschedulable
// delay so the test does not wait two minutes.
func startManager(cfg *rest.Config, scheme *runtime.Scheme) (func() error, error) {
	log.SetLogger(testLogger())
	mgr, err := ctrl.NewManager(SendClaimLimit(rest.CopyConfig(cfg)), ctrl.Options{
		Scheme:                 scheme,
		Cache:                  CacheOptions(policyParamsKey, testPools),
		Client:                 ClientOptions(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		return nil, fmt.Errorf("new manager: %w", err)
	}
	r, err := NewGPUReservationReconciler(mgr, Config{
		Pools:              testPools,
		ManagedPools:       testManagedPools,
		PoolCards:          testPoolCards(testManagedPools),
		ProductAttribute:   testProductAttribute,
		CardAttribute:      testCardAttribute,
		AllocationPodImage: testImage,
		PolicyParams:       policyParamsKey,
		UnschedulableAfter: time.Second,
		SerializePerPool:   true,
		// Short so TestQueueTimeout waits seconds. The publication test
		// temporarily restores the production default for its own requests.
		SerializeTimeout: 2 * time.Second,
		// The position attribute is set, the preference off: the packing
		// tests see the two alternatives of before, the position tests turn
		// it on (setPositionPreference).
		PositionAttribute:  testPositionAttribute,
		PositionPreference: ptr.To(false),
	})
	if err != nil {
		return nil, err
	}
	if testClient != nil {
		r.client = testClient(r.client)
		r.fresh = newFreshCopy(r.client, r.apiReader)
	}
	testReconciler = r
	r.nodeNow = nodeNow // of the tests of a wrong clock; else time.Now
	readDatesUnless(mgr.GetHTTPClient(), &noDates)
	// The demand status follows each publication, not once a minute: the
	// tests read it at once, and a refresh due later would write a GPUPool
	// in the middle of a test that expects no write.
	demandFigures.Load().SetStatusEvery(0)
	// A pool's sizes go 5 s after its slices, not a minute (decision 82):
	// the tests that empty a pool wait for that, still through the armed
	// refresh (longer than the debounce). TestSizesEmptyConfirmDefault pins
	// the production value.
	sizesEmptyConfirm = 5 * time.Second
	if err := r.SetupWithManager(mgr); err != nil {
		return nil, err
	}
	// The maintenance webhook events go to a recorder (decision 87); set
	// before the manager starts the publisher.
	r.sizesPublisher.notify = testNotices.add
	// envtest runs no quota controller, so a reservation quota would refuse
	// every create in a namespace with a team; TestReservationQuotaKept
	// runs a publisher of its own.
	r.teamPublisher.noReservationQuota = true

	others, err := stillRunning()
	if err != nil {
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
		return forgiveStuckQueue(others, func() error {
			cancel()
			return <-done
		})
	}, nil
}

// testLogger sends the controller's logs to stderr; go test shows them only
// for a failing run or with -v.
func testLogger() logr.Logger {
	return logr.FromSlogHandler(slog.NewTextHandler(os.Stderr, nil))
}

// createDeviceClasses creates the DeviceClass of each pool, selecting the
// driver and the model as the simulated driver's classes do, and the
// ResourceSlices of each pool's driver:
//
//   - pool a, one card without counters (the card attribute groups its
//     devices): gpu-0-partition-0 and gpu-0-partition-1 of 20Gi and
//     gpu-0-full of 80Gi. Pool a offers 20Gi and 80Gi.
//   - pool b, two cards as the simulated driver publishes them: on card i,
//     gpu-i-partition-0 and gpu-i-partition-1 of 40Gi and gpu-i-full of 80Gi,
//     consuming the memory and compute counters of the counter set
//     gpu-i-counters, which a separate slice of the same resource pool
//     publishes. Pool b offers 40Gi and 80Gi, a card's full device and its
//     partitions exclude each other, and with two cards packing is visible.
//   - pool c, the same two cards; its class selects the full devices only,
//     so it offers 80Gi and holds two whole cards.
func createDeviceClasses() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Pool c's class selects the full 80Gi devices only, as the simulated
	// driver's class does.
	fullOnly := " && " + CELSelector(testDriverC, resource.MustParse("80Gi"))
	for _, p := range []struct{ class, driver, model, extra string }{
		{testDeviceClass, testDriver, testModelA, ""},
		{testPoolB, testDriverB, testModelB, ""},
		{testPoolC, testDriverC, testModelC, fullOnly},
	} {
		dc := &resourcev1.DeviceClass{
			ObjectMeta: metav1.ObjectMeta{Name: p.class},
			Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{
				CEL: &resourcev1.CELDeviceSelector{Expression: fmt.Sprintf("device.driver == %q && device.attributes[%q].%s == %q%s",
					p.driver, p.driver, testProductAttribute, p.model, p.extra)},
			}}},
		}
		if err := k8sClient.Create(ctx, dc); err != nil {
			return fmt.Errorf("create %s: %w", p.class, err)
		}
	}

	sliceA := testSlice(testDriver, testSlicePool,
		testDevice("gpu-0-partition-0", testModelA, testCardA, "20Gi"),
		testDevice("gpu-0-partition-1", testModelA, testCardA, "20Gi"),
		testDevice("gpu-0-full", testModelA, testCardA, "80Gi"))
	if err := k8sClient.Create(ctx, sliceA); err != nil {
		return fmt.Errorf("create slice of %s: %w", testDriver, err)
	}

	for _, s := range append(poolBSlices(), poolCSlices()...) {
		if err := k8sClient.Create(ctx, s); err != nil {
			return fmt.Errorf("create slice %s: %w", s.Name, err)
		}
	}
	return checkCountersKept(ctx)
}

// testCounterSet0 and testCounterSet1 are the counter sets the simulated
// driver publishes for cards 0 and 1 of every instance (gpu-<i>-counters);
// testCardB1 is card 1 of pool b's card attribute.
const (
	testCounterSet0 = "gpu-0-counters"
	testCounterSet1 = "gpu-1-counters"
	testCardB1      = "GPU-B-1"
)

// gpuCounters are the memory and compute counters of a card or a device.
func gpuCounters(memory string, compute int64) map[string]resourcev1.Counter {
	return map[string]resourcev1.Counter{
		"memory":  {Value: resource.MustParse(memory)},
		"compute": {Value: *resource.NewQuantity(compute, resource.DecimalSI)},
	}
}

// testNode is the node of pool b's slices.
const testNode = "envtest-node"

// poolBSlices are the counter slice and the device slice of pool b's
// driver: two cards, each with two 40Gi partitions and the full 80Gi device
// consuming the card's counter set. They are node-local, as the simulated
// driver publishes them, so pool b's two cards are on one node (the
// whole-card tests).
func poolBSlices() []*resourcev1.ResourceSlice {
	return twoCardSlices(testDriverB, testModelB, testCardB, testCardB1)
}

// poolCSlices are the slices of pool c's driver: two cards of the same shape
// as pool b's; the pool's class selects their full devices only.
func poolCSlices() []*resourcev1.ResourceSlice {
	return twoCardSlices(testDriverC, testModelC, testCardC, testCardC1)
}

// twoCardSlices are the counter slice and the device slice of a driver whose
// pool has two cards, card0 on counter set testCounterSet0 and card1 on
// testCounterSet1, each with two 40Gi partitions and a full 80Gi device.
func twoCardSlices(driver, model, card0, card1 string) []*resourcev1.ResourceSlice {
	device := func(name, card, set, memory string, compute int64) resourcev1.Device {
		d := testDevice(name, model, card, memory)
		d.ConsumesCounters = []resourcev1.DeviceCounterConsumption{{CounterSet: set, Counters: gpuCounters(memory, compute)}}
		return d
	}
	devices := testSlice(driver, testSlicePool,
		device("gpu-0-partition-0", card0, testCounterSet0, "40Gi", 1),
		device("gpu-0-partition-1", card0, testCounterSet0, "40Gi", 1),
		device("gpu-0-full", card0, testCounterSet0, "80Gi", 2),
		device("gpu-1-partition-0", card1, testCounterSet1, "40Gi", 1),
		device("gpu-1-partition-1", card1, testCounterSet1, "40Gi", 1),
		device("gpu-1-full", card1, testCounterSet1, "80Gi", 2))
	devices.Spec.Pool.ResourceSliceCount = 2
	counters := testSlice(driver, testSlicePool)
	counters.Name += "-counters"
	counters.Spec.Pool.ResourceSliceCount = 2
	counters.Spec.SharedCounters = []resourcev1.CounterSet{
		{Name: testCounterSet0, Counters: gpuCounters("80Gi", 2)},
		{Name: testCounterSet1, Counters: gpuCounters("80Gi", 2)},
	}
	for _, s := range []*resourcev1.ResourceSlice{counters, devices} {
		s.Spec.AllNodes, s.Spec.NodeName = nil, ptr.To(testNode)
	}
	return []*resourcev1.ResourceSlice{counters, devices}
}

// checkCountersKept fails when the API server dropped the counters of pool
// b's and pool c's slices, which it does when the DRAPartitionableDevices
// feature is off.
func checkCountersKept(ctx context.Context) error {
	for _, s := range append(poolBSlices(), poolCSlices()...) {
		var got resourcev1.ResourceSlice
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(s), &got); err != nil {
			return err
		}
		if len(s.Spec.SharedCounters) != len(got.Spec.SharedCounters) ||
			(len(s.Spec.Devices) > 0 && len(got.Spec.Devices[0].ConsumesCounters) == 0) {
			return fmt.Errorf("slice %s lost its counters: is the DRAPartitionableDevices feature enabled?", s.Name)
		}
	}
	return nil
}

// testDevice is a device as the simulated driver lists it: a device named
// gpu-<i>-partition-<j> carries the integer attribute partition = j, the
// full device none.
func testDevice(name, model, card, memory string) resourcev1.Device {
	d := resourcev1.Device{
		Name: name,
		Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			testProductAttribute: {StringValue: ptr.To(model)},
			testCardAttribute:    {StringValue: ptr.To(card)},
		},
		Capacity: map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{
			"memory": {Value: resource.MustParse(memory)},
		},
	}
	if _, part, ok := strings.Cut(name, "-partition-"); ok {
		if j, err := strconv.ParseInt(part, 10, 64); err == nil {
			d.Attributes[testPositionAttribute] = resourcev1.DeviceAttribute{IntValue: ptr.To(j)}
		}
	}
	return d
}

// testSlice is a ResourceSlice of the driver's pool, available on all nodes.
func testSlice(driver, pool string, devices ...resourcev1.Device) *resourcev1.ResourceSlice {
	return &resourcev1.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: driver + "-" + pool},
		Spec: resourcev1.ResourceSliceSpec{
			Driver:   driver,
			Pool:     resourcev1.ResourcePool{Name: pool, Generation: 1, ResourceSliceCount: 1},
			AllNodes: ptr.To(true),
			Devices:  devices,
		},
	}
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

// Admission policies and RBAC of deploy/base, installed by installPolicies.
const (
	policyParamsName = "opengpuaas-policy-params"
	// policyTestLabel marks the namespaces the bindings of
	// the three GPUReservation policies apply to in this
	// suite. The controller tests create assignments that the policies would
	// refuse (in namespaces without a team, with another device class, above
	// the maximum duration, on a pool switched off) to test the controller's own
	// checks, which back the policies up; there the bindings do not apply.
	policyTestLabel = "envtest.opengpuaas.io/gpureservation-policy"
	// denyMessage is the message of the write-protection policies.
	denyMessage = "GPU claims and their reservations are managed by the GPU portal controller"
)

// policyNames are the ValidatingAdmissionPolicies in deploy/base/policies.
var policyNames = []string{
	"policy-params-protection",
	"gpu-claim-write-protection",
	"gpu-claim-template-write-protection",
	"claim-label-protection",
	"gpu-extended-resource-protection",
	"allocation-pod-write-protection",
	"pod-access-protection",
	"gpureservation-policy",
	"gpureservation-static-policy",
	"gpureservation-pool-policy",
	"gpureservation-team-policy",
	"gpureservation-orphan-delete",
	"gpureservation-ended-claim",
	"gpupool-write-protection",
	"gpunodelayout-write-protection",
	"gputeam-write-protection",
	"gpuusagerecord-write-protection",
	"gpuusagehistory-write-protection",
	"controller-restrictions-pods",
	"controller-restrictions-claims",
	"controller-restrictions-assignments",
	"controller-restrictions-quotas",
	"namespace-label-fence",
	"unmanaged-node-claims",
	"chosen-node-claims",
	"gpu-stack-node-writes",
	"managed-label-protection",
	"managed-node-delete-protection",
}

// policyParamsKey is the ConfigMap of policyParamsName, where the suite's
// controller publishes the pools' sizes, as --policy-params says.
var policyParamsKey = types.NamespacedName{Namespace: "opengpuaas", Name: policyParamsName}

// initialParams is the data of the parameter ConfigMap as installed from
// deploy/base, read before the manager starts.
var initialParams map[string]string

// readPolicyParams returns the data of the parameter ConfigMap.
func readPolicyParams() (map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var cm corev1.ConfigMap
	if err := adminClient.Get(ctx, policyParamsKey, &cm); err != nil {
		return nil, err
	}
	return cm.Data, nil
}

// paramsDenial is the message of policy-params-protection.
const paramsDenial = "the GPU portal policy parameters may be changed only by whoever may change the policies themselves"

// installPolicies creates the controller's ClusterRole and binding, the
// GPUReservation roles and the admission policies from deploy/base, as they
// are in the repository except for what an overlay would change: the
// allocation pod image variable of controller-restrictions-pods is the
// suite's test image, and the bindings of gpureservation-policy and
// gpureservation-pool-policy are limited to namespaces labelled
// policyTestLabel, that of gpureservation-ended-claim to namespaces labelled
// endedClaimTestLabel, and the two claim policies do not judge
// claimWriterIdentity. The pools of the policies and of the parameters are those
// of deploy/base, which the suite's controller uses too (testPools;
// TestPolicyManifestsAgreeWithDeployment ties them to --pools).
// It returns once every policy is enforced, and fails when one has
// type-checking warnings.
func installPolicies() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	if err := adminClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opengpuaas"}}); err != nil {
		return fmt.Errorf("create namespace opengpuaas: %w", err)
	}

	base := filepath.Join("..", "..", "deploy", "base")
	files := []string{
		filepath.Join(base, "controller", "clusterrole.yaml"),
		filepath.Join(base, "controller", "clusterrolebinding.yaml"),
		filepath.Join(base, "controller", "policy-params-role.yaml"),
		filepath.Join(base, "controller", "billing-role.yaml"),
	}
	for _, dir := range []string{"rbac", "policies"} {
		found, err := filepath.Glob(filepath.Join(base, dir, "*.yaml"))
		if err != nil {
			return err
		}
		for _, f := range found {
			if filepath.Base(f) != "kustomization.yaml" {
				files = append(files, f)
			}
		}
	}

	var policies int
	for _, f := range files {
		objs, err := decodeManifests(f)
		if err != nil {
			return err
		}
		for _, obj := range objs {
			switch o := obj.(type) {
			case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
				// Only the namespace selector: a binding's own resource
				// rules (the operations of gpureservation-policy's two
				// bindings) stay as they are.
				var selector *metav1.LabelSelector
				switch o.Name {
				case "gpureservation-policy", "gpureservation-policy-updates", "gpureservation-pool-policy", "gpureservation-team-policy":
					selector = &metav1.LabelSelector{MatchLabels: map[string]string{policyTestLabel: "true"}}
				case "gpureservation-static-policy":
					selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
						Key: policyTestLabel, Operator: metav1.LabelSelectorOpIn, Values: []string{"true", staticPolicyLabel},
					}}}
				}
				if selector != nil {
					if o.Spec.MatchResources == nil {
						o.Spec.MatchResources = &admissionregistrationv1.MatchResources{}
					}
					o.Spec.MatchResources.NamespaceSelector = selector
				}
				if o.Name == "gpureservation-ended-claim" {
					o.Spec.MatchResources = &admissionregistrationv1.MatchResources{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{endedClaimTestLabel: "true"}},
					}
				}
			case *admissionregistrationv1.ValidatingAdmissionPolicy:
				policies++
				// As an overlay does: the test image in place of the real one.
				if o.Name == "controller-restrictions-pods" {
					if err := setVariable(o, "allocationPodImage", strconv.Quote(testImage)); err != nil {
						return err
					}
					if err := setVariable(o, "allocationPodTolerationKeys", "["+strconv.Quote(testTaintKey)+"]"); err != nil {
						return err
					}
				}
				// As an overlay does: a protected class (decision 48).
				switch o.Name {
				case "gpu-claim-write-protection", "gpu-claim-template-write-protection", "gpu-extended-resource-protection":
					if err := setVariable(o, "protectedDeviceClasses", "["+strconv.Quote(testProtectedClass)+"]"); err != nil {
						return err
					}
				}
				switch o.Name {
				case "gpu-claim-write-protection", "gpu-claim-template-write-protection":
					o.Spec.MatchConditions = append(o.Spec.MatchConditions, admissionregistrationv1.MatchCondition{
						Name: "not-the-suite", Expression: "request.userInfo.username != " + strconv.Quote(claimWriterIdentity.UserName),
					})
				}
			}
			// As the kustomization does for the controller's Role and binding.
			switch obj.(type) {
			case *rbacv1.Role, *rbacv1.RoleBinding:
				if obj.GetNamespace() == "" {
					obj.SetNamespace("opengpuaas")
				}
			}
			if err := adminClient.Create(ctx, obj); err != nil {
				return fmt.Errorf("create %T %s from %s: %w", obj, obj.GetName(), f, err)
			}
		}
	}
	if policies != len(policyNames) {
		return fmt.Errorf("deploy/base/policies has %d policies, the suite knows %d (update policyNames)", policies, len(policyNames))
	}

	if err := createTestRoles(ctx); err != nil {
		return err
	}
	if err := waitForEnforcement(ctx); err != nil {
		return err
	}
	return checkTypeChecking(ctx)
}

// decodeManifests reads the objects of a multi-document YAML file into the
// typed objects of the suite's scheme.
func decodeManifests(path string) ([]client.Object, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	decoder := serializer.NewCodecFactory(testScheme).UniversalDeserializer()
	reader := utilyaml.NewYAMLReader(bufio.NewReader(f))
	var objs []client.Object
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return objs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		// A document of comments only converts to JSON null.
		if js, err := utilyaml.ToJSON(doc); err != nil || bytes.Equal(bytes.TrimSpace(js), []byte("null")) {
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", path, err)
			}
			continue
		}
		obj, _, err := decoder.Decode(doc, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", path, err)
		}
		co, ok := obj.(client.Object)
		if !ok {
			return nil, fmt.Errorf("%s: %T is not an object", path, obj)
		}
		objs = append(objs, co)
	}
}

// checkTypeChecking fails on any type-checking warning of a policy: a warning
// means an expression refers to a field the matched kinds do not have, or
// compares values of different types.
//
// Type checking is done by the ValidatingAdmissionPolicy status controller,
// which runs in kube-controller-manager, and envtest runs none: there
// status.observedGeneration stays 0 and this check can only say so. The e2e
// test TestPoliciesTypeChecked makes the same check on a real cluster. Every
// validation still runs in this suite, on denied and on allowed requests, so
// an expression that fails at run time shows up as a failing test.
func checkTypeChecking(ctx context.Context) error {
	deadline := time.Now().Add(5 * time.Second)
	for _, name := range policyNames {
		for {
			var p admissionregistrationv1.ValidatingAdmissionPolicy
			if err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &p); err != nil {
				return fmt.Errorf("get policy %s: %w", name, err)
			}
			if p.Status.ObservedGeneration == p.Generation {
				if p.Status.TypeChecking != nil && len(p.Status.TypeChecking.ExpressionWarnings) > 0 {
					var b strings.Builder
					for _, w := range p.Status.TypeChecking.ExpressionWarnings {
						fmt.Fprintf(&b, "\n  %s: %s", w.FieldRef, w.Warning)
					}
					return fmt.Errorf("policy %s has type-checking warnings:%s", name, b.String())
				}
				break
			}
			if time.Now().After(deadline) {
				fmt.Fprintf(os.Stderr, "notice: policy %s not type-checked (observedGeneration %d, generation %d): "+
					"envtest runs no kube-controller-manager, see checkTypeChecking\n", name, p.Status.ObservedGeneration, p.Generation)
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	return nil
}

// waitForEnforcement waits until each policy denies a request it must deny.
// The API server loads policies, bindings and parameters asynchronously, so
// a stored policy is not necessarily in force yet. The probes are dry
// runs and leave nothing behind.
func waitForEnforcement(ctx context.Context) (err error) {
	on := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "policy-probe-on", Labels: map[string]string{testTeamLabel: "policy-probe-on", testLevelLabel: testLevel, policyTestLabel: "true"}}}
	off := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "policy-probe-off", Labels: map[string]string{policyTestLabel: "true"}}}
	// A namespace of its own for the team switched off, so that no other probe
	// meets gpureservation-team-policy.
	teamOff := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "policy-probe-team", Labels: map[string]string{testTeamLabel: "policy-probe-team", testLevelLabel: testLevel, policyTestLabel: "true"}}}
	for _, ns := range []*corev1.Namespace{on, off, teamOff} {
		if err := adminClient.Create(ctx, ns); err != nil {
			return fmt.Errorf("create namespace %s: %w", ns.Name, err)
		}
	}
	controller, err := impersonatingClient(controllerIdentity)
	if err != nil {
		return err
	}
	editor, err := impersonatingClient(paramsEditorIdentity)
	if err != nil {
		return err
	}
	portal, err := impersonatingClient(portalIdentity)
	if err != nil {
		return err
	}
	labeler, err := impersonatingClient(labelerIdentity)
	if err != nil {
		return err
	}
	kubelet, err := impersonatingClient(nodeIdentity)
	if err != nil {
		return err
	}
	// A pod with the allocation pod's name shape, to evict. The name is
	// reserved (pod-access-protection): the control-plane stand-in creates it.
	controlPlane, err := impersonatingClient(kubernetesIdentity)
	if err != nil {
		return err
	}
	allocNamed := plainPod(on.Name, AllocationPodName("probe"))
	if err := controlPlane.Create(ctx, allocNamed); err != nil {
		return fmt.Errorf("create probe pod: %w", err)
	}
	// An assignment that has not expired, which the controller may not
	// delete. Its namespace is neither opted in nor under the
	// gpureservation-policy binding: the controller only rejects it.
	assignmentNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "policy-probe-assignments"}}
	if err := adminClient.Create(ctx, assignmentNS); err != nil {
		return fmt.Errorf("create namespace %s: %w", assignmentNS.Name, err)
	}
	probeAssignment := plainAssignment(assignmentNS.Name, "probe", time.Hour)
	if err := adminClient.Create(ctx, probeAssignment); err != nil {
		return fmt.Errorf("create probe assignment: %w", err)
	}
	// The portal may delete it (RBAC), so that its orphan delete meets
	// gpureservation-orphan-delete.
	portalDeletes := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "portal-gpureservations", Namespace: assignmentNS.Name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: gpuReservationsEditRole},
		Subjects:   []rbacv1.Subject{portalSubject},
	}
	if err := adminClient.Create(ctx, portalDeletes); err != nil {
		return fmt.Errorf("bind the portal in %s: %w", assignmentNS.Name, err)
	}
	// A pod asking for the GPU class as an extended resource.
	extendedResourcePod := plainPod(off.Name, "probe-gpu")
	gpuResource := corev1.ResourceList{corev1.ResourceName("deviceclass.resource.kubernetes.io/" + testDeviceClass): resource.MustParse("1")}
	extendedResourcePod.Spec.Containers[0].Resources = corev1.ResourceRequirements{Requests: gpuResource, Limits: gpuResource}
	labelledPod := plainPod(on.Name, "probe")
	labelledPod.Labels = map[string]string{LabelRole: RoleAllocation}
	// A claim of another class carrying the controller's label, which a
	// namespace user may not create (claim-label-protection): alice gets the
	// edit role's rights on claims in off, since a cluster administrator
	// passes the policy's break-glass.
	labelledClaim := otherClassClaim(off.Name, "probe")
	labelledClaim.Labels = map[string]string{LabelPartOf: PartOfValue}
	aliceWorkloads := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-workloads", Namespace: off.Name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: testWorkloadsRole},
		Subjects:   []rbacv1.Subject{userSubject("alice")},
	}
	if err := adminClient.Create(ctx, aliceWorkloads); err != nil {
		return fmt.Errorf("bind alice in %s: %w", off.Name, err)
	}
	alice, err := impersonatingClient(aliceIdentity)
	if err != nil {
		return err
	}
	// Pool b switched off, for which gpureservation-pool-policy refuses a
	// request. It is deleted on return, whatever the outcome: the controller,
	// started later, creates the pool's GPUPool with the defaults.
	offPool := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: testPoolB}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: testPoolB, Enabled: new(false), Default: new(false)}}
	if err := adminClient.Create(ctx, offPool); err != nil {
		return fmt.Errorf("create the probe GPUPool: %w", err)
	}
	defer func() {
		// The cleanup runs whatever the outcome, cancellation included.
		if derr := adminClient.Delete(context.WithoutCancel(ctx), offPool); derr != nil {
			err = errors.Join(err, fmt.Errorf("delete the probe GPUPool: %w", derr))
		}
	}()
	offPoolRequest := plainAssignment(on.Name, "probe-pool", time.Hour)
	offPoolRequest.Spec.Pool, offPoolRequest.Spec.Memory = testPoolB, sliceOf("40Gi")
	// The team of teamOff switched off, for which
	// gpureservation-team-policy refuses a request; deleted on return.
	offTeam := &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: teamOff.Name}, Spec: v1alpha1.GPUTeamSpec{Team: teamOff.Name}}
	if err := adminClient.Create(ctx, offTeam); err != nil {
		return fmt.Errorf("create the probe GPUTeam: %w", err)
	}
	defer func() {
		if derr := adminClient.Delete(context.WithoutCancel(ctx), offTeam); derr != nil {
			err = errors.Join(err, fmt.Errorf("delete the probe GPUTeam: %w", derr))
		}
	}()
	// An expired reservation, its status written by hand before the
	// controller starts, for which gpureservation-ended-claim refuses a pod
	// on its claim; deleted on return (it has no finalizer).
	endedNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "policy-probe-ended", Labels: map[string]string{endedClaimTestLabel: "true"}}}
	if err := adminClient.Create(ctx, endedNS); err != nil {
		return fmt.Errorf("create namespace %s: %w", endedNS.Name, err)
	}
	ended := plainAssignment(endedNS.Name, "probe", time.Hour)
	if err := adminClient.Create(ctx, ended); err != nil {
		return fmt.Errorf("create the probe reservation: %w", err)
	}
	defer func() {
		if derr := adminClient.Delete(context.WithoutCancel(ctx), ended); derr != nil {
			err = errors.Join(err, fmt.Errorf("delete the probe reservation: %w", derr))
		}
	}()
	ended.Status = v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseExpired, ClaimName: "probe-claim"}
	if err := adminClient.Status().Update(ctx, ended); err != nil {
		return fmt.Errorf("expire the probe reservation: %w", err)
	}
	// A node outside OpenGPUaaS and a claim of another class carrying the
	// controller's label (a cluster administrator passes
	// claim-label-protection's break-glass), whose allocation on the node
	// unmanaged-node-claims refuses; both deleted on return.
	outsideNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "policy-probe-outside",
		Labels: map[string]string{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse}}}
	outsideClaim := otherClassClaim(on.Name, "probe-outside")
	outsideClaim.Labels = map[string]string{LabelPartOf: PartOfValue}
	// And one made for chosen nodes, whose allocation elsewhere
	// chosen-node-claims refuses.
	chosenClaim := otherClassClaim(on.Name, "probe-chosen")
	chosenClaim.Labels, chosenClaim.Annotations = map[string]string{LabelPartOf: PartOfValue}, map[string]string{AnnotationNodes: "policy-probe-listed"}
	for _, obj := range []client.Object{outsideNode, outsideClaim, chosenClaim} {
		if err := adminClient.Create(ctx, obj); err != nil {
			return fmt.Errorf("create the probe %T: %w", obj, err)
		}
		defer func() {
			if derr := adminClient.Delete(context.WithoutCancel(ctx), obj); derr != nil {
				err = errors.Join(err, fmt.Errorf("delete the probe %T: %w", obj, derr))
			}
		}()
	}
	// A request on behalf of someone else, from a cluster administrator, not
	// the portal: refused by gpureservation-static-policy (rule d) alone.
	onBehalf := plainAssignment(on.Name, "probe-requester", time.Hour)
	onBehalf.Spec.Requester = "someone-else"
	create := func(c client.Client, obj client.Object) func(context.Context) error {
		return func(ctx context.Context) error {
			return c.Create(ctx, obj.DeepCopyObject().(client.Object), client.DryRunAll)
		}
	}
	probes := []struct {
		policy string
		do     func(context.Context) error
		want   string
	}{
		{"gpu-claim-write-protection", create(adminClient, plainClaim(off.Name, "probe")), denyMessage},
		{"gpu-claim-template-write-protection", create(adminClient, plainTemplate(off.Name, "probe")), denyMessage},
		{"claim-label-protection", create(alice, labelledClaim), claimLabelDenial},
		{"gpu-extended-resource-protection", create(adminClient, extendedResourcePod), "GPUs are requested through a GPUReservation"},
		{"allocation-pod-write-protection", create(adminClient, labelledPod), denyMessage},
		{"pod-access-protection", func(ctx context.Context) error { return evict(ctx, adminClient, allocNamed) }, denyMessage},
		{"policy-params-protection", func(ctx context.Context) error {
			var cm corev1.ConfigMap
			if err := adminClient.Get(ctx, client.ObjectKey{Namespace: "opengpuaas", Name: policyParamsName}, &cm); err != nil {
				return err
			}
			return editor.Update(ctx, &cm, client.DryRunAll)
		}, paramsDenial},
		{"gpureservation-policy", create(adminClient, plainAssignment(off.Name, "probe", time.Hour)), "has no team"},
		{"gpureservation-static-policy", create(adminClient, onBehalf), "spec.requester must be your own user name"},
		{"gpureservation-pool-policy", create(adminClient, offPoolRequest), "pool " + testPoolB + " is switched off by an administrator"},
		{"gpureservation-team-policy", create(adminClient, plainAssignment(teamOff.Name, "probe", time.Hour)), "team " + teamOff.Name + " is switched off by an administrator"},
		{"gpureservation-orphan-delete", func(ctx context.Context) error {
			return portal.Delete(ctx, probeAssignment.DeepCopy(), client.PropagationPolicy(metav1.DeletePropagationOrphan), client.DryRunAll)
		}, orphanDeleteDenial},
		{"gpureservation-ended-claim", create(adminClient, consumerPod(endedNS.Name, "probe", "probe-claim")), endedClaimDenial("probe")},
		{"gpupool-write-protection", create(controller, &v1alpha1.GPUPool{
			ObjectMeta: metav1.ObjectMeta{Name: "gpu-probe.example.com"},
			Spec:       v1alpha1.GPUPoolSpec{DeviceClassName: "gpu-probe.example.com", Enabled: new(true), Default: new(false)},
		}), "may create a GPUPool only"},
		{"gputeam-write-protection", create(portal, &v1alpha1.GPUTeam{
			ObjectMeta: metav1.ObjectMeta{Name: "probe-team", Finalizers: []string{"example.com/hold"}},
			Spec:       v1alpha1.GPUTeamSpec{Team: "probe-team", Enabled: true},
		}), gputeamMetaDenial},
		{"gpunodelayout-write-protection", create(adminClient, &v1alpha1.GPUNodeLayout{
			ObjectMeta: metav1.ObjectMeta{Name: "probe-layout", Finalizers: []string{"example.com/hold"}},
		}), "GPUNodeLayout must not have owner references or finalizers"},
		{"gpuusagerecord-write-protection", func(ctx context.Context) error {
			held := newUsageRecord("probe")
			held.Namespace, held.Finalizers = "opengpuaas", []string{"example.com/hold"}
			return controller.Create(ctx, held, client.DryRunAll)
		}, usageRecordMetadataDenial},
		{"gpuusagehistory-write-protection", create(controller, cardHistory(off.Name, "probe")), historyCardDenial},
		{"controller-restrictions-pods", create(controller, plainPod(off.Name, "probe")), "may create pods only"},
		{"controller-restrictions-claims", create(controller, plainClaim(on.Name, "probe")), "only claims labelled"},
		{"controller-restrictions-assignments", func(ctx context.Context) error {
			return controller.Delete(ctx, probeAssignment.DeepCopy(), client.DryRunAll)
		}, "may delete only an expired GPUReservation"},
		{"controller-restrictions-quotas", create(controller, &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: on.Name},
			Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{reservationQuotaResource: resource.MustParse("1")}},
		}), quotaNameDenial},
		{"namespace-label-fence", func(ctx context.Context) error {
			return patchNamespace(ctx, labeler, off.Name, `{"metadata":{"labels":{"example.com/other":"x"}}}`, client.DryRunAll)
		}, fenceLabelDenial},
		{"unmanaged-node-claims", func(ctx context.Context) error {
			c := outsideClaim.DeepCopy()
			c.Status.Allocation = onNode(c, "other.example.com", outsideNode.Name, "d")
			return controlPlane.Status().Update(ctx, c, client.DryRunAll)
		}, unmanagedNodeDenial},
		{"chosen-node-claims", func(ctx context.Context) error {
			c := chosenClaim.DeepCopy()
			c.Status.Allocation = onNode(c, "other.example.com", "policy-probe-other", "d")
			return controlPlane.Status().Update(ctx, c, client.DryRunAll)
		}, chosenNodeDenial},
		{"gpu-stack-node-writes", func(ctx context.Context) error {
			return patchNodeAs(ctx, controller, outsideNode.Name, map[string]any{"example.com/other": "x"}, nil, client.DryRunAll)
		}, stackLabelDenial},
		{"managed-label-protection", func(ctx context.Context) error {
			return patchNodeAs(ctx, kubelet, outsideNode.Name, map[string]any{v1alpha1.LabelManaged: nil}, nil, client.DryRunAll)
		}, managedNodeDenial},
		{"managed-node-delete-protection", func(ctx context.Context) error {
			return kubelet.Delete(ctx, outsideNode.DeepCopy(), client.DryRunAll)
		}, managedDeleteDenial},
	}
	if len(probes) != len(policyNames) {
		return fmt.Errorf("%d probes for %d policies", len(probes), len(policyNames))
	}
	for _, p := range probes {
		for {
			err := p.do(ctx)
			if err != nil && strings.Contains(err.Error(), p.want) {
				break
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("policy %s not enforced, last result: %v", p.policy, err)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	return nil
}

// evict asks c to evict pod, as a dry run.
func evict(ctx context.Context, c client.Client, pod *corev1.Pod) error {
	eviction := &policyv1.Eviction{DeleteOptions: &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}}}
	return c.SubResource("eviction").Create(ctx, pod, eviction)
}

// setVariable replaces the expression of a policy's variable.
func setVariable(p *admissionregistrationv1.ValidatingAdmissionPolicy, name, expression string) error {
	for i := range p.Spec.Variables {
		if p.Spec.Variables[i].Name == name {
			p.Spec.Variables[i].Expression = expression
			return nil
		}
	}
	return fmt.Errorf("policy %s has no variable %s", p.Name, name)
}
