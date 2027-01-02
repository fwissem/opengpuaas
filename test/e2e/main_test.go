//go:build e2e

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

var (
	k8sClient client.Client
	discover  discovery.DiscoveryInterface
	// apiHTTP and apiServer reach the API server for its clock (clusterNow).
	apiHTTP   *http.Client
	apiServer string
)

// card is the card of this run (realcard_test.go); run stops on cardErr.
var card, cardErr = readCardSettings(os.Getenv)

// Parallel scenarios: a top-level test that calls t.Parallel() (first
// statement) runs after every serial one, beside the others, up to -parallel
// (make e2e: E2E_PARALLEL, 4). Only a scenario with its own namespace and
// team, at most two 20Gi slices of the first pool, no cluster-wide change
// (policy parameters, GPUPool spec, simulated driver or activity, controller
// restart, admin binding), no portal session (portalLogin and
// bindPortalAdmin act per user, cluster-wide), no wait for an empty pool and
// no assertion on whole-cluster counts or global metric deltas may. No
// parallel scenario holds a slice of the other pools: they only dry-run or
// are refused there.
func TestMain(m *testing.M) {
	flag.Parse()
	// Four scenarios of at most two slices fit the first pool's eight (fewer
	// on a real card); a plain go test would otherwise run GOMAXPROCS of them
	// at once.
	if f := flag.Lookup("test.parallel"); f != nil {
		if n, err := strconv.Atoi(f.Value.String()); err == nil && n > card.parallel() {
			_ = f.Value.Set(strconv.Itoa(card.parallel()))
		}
	}
	os.Exit(run(m))
}

func run(m *testing.M) int {
	if cardErr != nil {
		fmt.Fprintf(os.Stderr, "e2e: the settings of the card: %v\n", cardErr)
		return 1
	}
	// The whole suite needs these; failing here beats scenarios that skip and
	// leave the run green. Only TestOLMInstall (without E2E_OLM) and
	// TestReservationNoticesReachTheReceiver (without E2E_NOTIFICATIONS), which
	// need another install, may skip.
	if os.Getenv(passwordEnv) == "" {
		fmt.Fprintf(os.Stderr, "e2e: %s is not set: export it as the password of %s and %s\n", passwordEnv, testUser, adminTestUser)
		return 1
	}
	for _, tool := range [][2]string{{ocEnv, "oc"}, {bashEnv, "bash"}} {
		if _, err := lookTool(tool[0], tool[1]); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: %v\n", err)
			return 1
		}
	}

	// The default loading rules honour the KUBECONFIG environment variable.
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{})
	restConfig, err := cc.ClientConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e: cannot load kubeconfig (set KUBECONFIG): %v\n", err)
		return 1
	}
	restConfig.Timeout = 30 * time.Second
	// Parallel scenarios share this client: client-go's default 5 QPS would
	// queue their polls against their own time bounds.
	restConfig.QPS, restConfig.Burst = 50, 100

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, resourcev1.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: build scheme: %v\n", err)
			return 1
		}
	}

	k8sClient, err = client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e: build client: %v\n", err)
		return 1
	}
	discover, err = discovery.NewDiscoveryClientForConfig(restConfig)
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e: build discovery client: %v\n", err)
		return 1
	}
	apiServer = strings.TrimSuffix(restConfig.Host, "/")
	if apiHTTP, err = rest.HTTPClientFor(restConfig); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: build the API server's HTTP client: %v\n", err)
		return 1
	}

	if _, err := discover.ServerVersion(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: cluster unreachable, check KUBECONFIG: %v\n", err)
		return 1
	}

	if err := sweepStackSwitch(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: %v\n", err)
		return 1
	}
	if err := checkPoolsAtDefaults(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: %v\n", err)
		return 1
	}
	if card.real {
		if err := checkRealCard(); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: the real card is not ready for the run: %v\n", err)
			return 1
		}
	}
	restore, err := setSuiteMinimumDuration("1s")
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e: %v\n", err)
		return 1
	}
	defer restore()
	return m.Run()
}

// setSuiteMinimumDuration sets the minimum duration of a reservation
// (decision 66, the policy parameter minimumDuration) for the suite's run,
// whose scenarios ask for seconds, and returns what restores the value it
// had. The policy reads its parameters through an informer: both ways it
// polls a dry-run request of a second in a scratch namespace with a team
// and a level until the value is in force.
func setSuiteMinimumDuration(value string) (func(), error) {
	const key = "minimumDuration"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var cm corev1.ConfigMap
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: policyParams}, &cm); err != nil {
		return nil, fmt.Errorf("read the policy parameters: %w", err)
	}
	old, had := cm.Data[key]
	if had && old == value {
		// Left by a run that could not restore it (killed by -timeout, a
		// panic, an orphaned session): restoring it would keep the suite's
		// value for the cluster's real users. The key is removed instead, as
		// deploy/base leaves it (the shorter of 10m and the smallest level
		// maximum); an operator writes its own value back.
		fmt.Fprintf(os.Stderr, "e2e: warning: %s is already %s, left by an interrupted run; the key is removed at the end (its default, at most 10m)\n", key, value)
		had = false
	}
	sweepProbeNamespaces()
	probe, done, err := secondRequestProbe(cm.Data["teamLabel"], cm.Data["levelLabel"])
	if err != nil {
		return nil, err
	}
	patch := func(v any) error {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		body, _ := json.Marshal(map[string]any{"data": map[string]any{key: v}})
		return k8sClient.Patch(ctx, &cm, client.RawPatch(types.MergePatchType, body))
	}
	// The value the key had (absent: null removes it).
	var oldValue any = old
	if !had {
		oldValue = nil
	}
	if err := patch(value); err != nil {
		done()
		return nil, fmt.Errorf("set %s for the suite: %w", key, err)
	}
	if err := waitUntil(time.Minute, "a request of a second admitted", func(ctx context.Context) (bool, string) {
		err := probe(ctx)
		return err == nil, fmt.Sprint(err)
	}); err != nil {
		// TestMain exits without calling restore: put the value back here, or
		// the cluster keeps the suite's value for its real users.
		if rerr := patch(oldValue); rerr != nil {
			fmt.Fprintf(os.Stderr, "e2e: restore %s: %v\n", key, rerr)
		}
		done()
		return nil, err
	}
	return func() {
		defer done()
		if err := patch(oldValue); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: restore %s: %v\n", key, err)
			return
		}
		// Refused for the minimum again: the restored value is in force.
		if err := waitUntil(time.Minute, "the restored minimum in force", func(ctx context.Context) (bool, string) {
			err := probe(ctx)
			return err != nil && strings.Contains(err.Error(), "minimum"), fmt.Sprint(err)
		}); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: restore %s: %v\n", key, err)
		}
	}, nil
}

// sweepProbeNamespaces deletes the scratch namespaces of probes an
// interrupted run left (-timeout, a panic, a killed session); they carry a
// team label and would show as a stray team to administrators.
func sweepProbeNamespaces() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var list corev1.NamespaceList
	if err := k8sClient.List(ctx, &list, client.MatchingLabels{"opengpuaas/test": "true"}); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: list leftover probe namespaces: %v\n", err)
		return
	}
	for i := range list.Items {
		ns := &list.Items[i]
		if !strings.HasPrefix(ns.Name, "min-probe-") {
			continue
		}
		if err := k8sClient.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
			fmt.Fprintf(os.Stderr, "e2e: delete leftover namespace %s: %v\n", ns.Name, err)
		}
	}
}

// secondRequestProbe creates a scratch namespace with a team and the level
// default, and returns a dry-run create of a reservation of a second there
// and what deletes the namespace.
func secondRequestProbe(teamLabel, levelLabel string) (func(context.Context) error, func(), error) {
	if teamLabel == "" || levelLabel == "" {
		return nil, nil, fmt.Errorf("the policy parameters set no teamLabel or levelLabel")
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return nil, nil, fmt.Errorf("random suffix: %w", err)
	}
	name := "min-probe-" + hex.EncodeToString(suffix)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
		"app.kubernetes.io/part-of": "opengpuaas", "opengpuaas/test": "true", teamLabel: name, levelLabel: "default",
	}}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := k8sClient.Create(ctx, ns); err != nil {
		return nil, nil, fmt.Errorf("create namespace %s: %w", name, err)
	}
	probe := func(ctx context.Context) error {
		ga := newAssignment(name, "minimum-probe")
		ga.Spec.Duration.Duration = time.Second
		return k8sClient.Create(ctx, ga, client.DryRunAll)
	}
	done := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
			fmt.Fprintf(os.Stderr, "e2e: delete namespace %s: %v\n", name, err)
		}
	}
	return probe, done, nil
}

// waitUntil calls cond until it returns true or timeout passes, as poll
// does where there is no test.
func waitUntil(timeout time.Duration, what string, cond func(ctx context.Context) (bool, string)) error {
	deadline := time.Now().Add(timeout)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		ok, seen := cond(ctx)
		cancel()
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s: not reached within %s; last seen: %s", what, timeout, seen)
		}
		time.Sleep(pollInterval)
	}
}

// checkPoolsAtDefaults fails the suite unless every GPUPool is enabled and
// default with no teamQuota, level or lifetimeLimit: the scenarios that
// change a pool restore it, and a broken cleanup must not skew the scenarios
// that follow it silently.
func checkPoolsAtDefaults() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var gps v1alpha1.GPUPoolList
	if err := k8sClient.List(ctx, &gps); err != nil {
		return fmt.Errorf("list GPUPools: %w", err)
	}
	for _, gp := range gps.Items {
		s := gp.Spec
		if !s.SwitchedOn(false) || !s.OpenToEveryTeam(false) || s.TeamQuota != nil || s.Level != "" || s.LifetimeLimit != nil {
			return fmt.Errorf("GPUPool %s is not at its defaults (enabled %v, default %v, teamQuota %v, level %q, lifetimeLimit %v): restore it before the suite",
				gp.Name, s.SwitchedOn(false), s.OpenToEveryTeam(false), s.TeamQuota, s.Level, s.LifetimeLimit)
		}
	}
	return nil
}

// checkRealCard stops the run when the cluster's card is not the one of the
// settings (checkPublished), or a killed run left its short idle release on.
func checkRealCard() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var params corev1.ConfigMap
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: policyParams}, &params); err != nil {
		return fmt.Errorf("read the policy parameters: %w", err)
	}
	if err := releaseLeftOn(params.Data); err != nil {
		return err
	}
	var published resourcev1.ResourceSliceList
	if err := k8sClient.List(ctx, &published); err != nil {
		return fmt.Errorf("list the resource slices: %w", err)
	}
	return card.checkPublished(params.Data["pools"], published.Items)
}

// clusterNow is the API server's clock, to the second (serverDate): the
// clock of object timestamps and managedFields, and the controller's. Tests
// compare it, never this machine's clock, with a time the cluster wrote
// (old-error E74: the laptop's clock is not synchronised).
func clusterNow(t *testing.T) time.Time {
	t.Helper()
	now, err := serverDate(opContext(t), apiHTTP, apiServer+"/version")
	if err != nil {
		t.Fatalf("read the API server's clock: %v", err)
	}
	return now
}

// untilCluster is the time left until at, a time the cluster wrote, on the
// cluster's clock (at most a second more than the real time left).
func untilCluster(t *testing.T, at time.Time) time.Duration {
	t.Helper()
	return at.Sub(clusterNow(t))
}

// testNamespaces holds, by top-level test, the namespaces newTestNamespace
// made, whose events a wait that times out prints (namespaceEvents).
var testNamespaces = struct {
	sync.Mutex
	byTest map[string][]string
}{byTest: map[string][]string{}}

func topTest(t *testing.T) string {
	name, _, _ := strings.Cut(t.Name(), "/")
	return name
}

func rememberNamespace(t *testing.T, ns string) {
	testNamespaces.Lock()
	defer testNamespaces.Unlock()
	testNamespaces.byTest[topTest(t)] = append(testNamespaces.byTest[topTest(t)], ns)
}

// namespaceEvents is the latest events of the test's namespaces, for the
// failure of a wait: scheduling, kubelet, claim and controller events say
// why a pod, claim or reservation did not get there. Empty without any.
func namespaceEvents(t *testing.T) string {
	testNamespaces.Lock()
	names := slices.Clone(testNamespaces.byTest[topTest(t)])
	testNamespaces.Unlock()
	var b strings.Builder
	for _, ns := range names {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		var list corev1.EventList
		err := k8sClient.List(ctx, &list, client.InNamespace(ns))
		cancel()
		text := eventLines(list.Items, 20)
		if err != nil {
			text = err.Error()
		}
		fmt.Fprintf(&b, "\nevents in %s:\n%s", ns, text)
	}
	return b.String()
}

// newTestNamespace creates a uniquely named, labelled namespace and deletes it
// again, waiting for the deletion to finish, when the test ends.
func newTestNamespace(t *testing.T, prefix string) string {
	t.Helper()

	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatalf("random suffix: %v", err)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: prefix + "-" + hex.EncodeToString(suffix),
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "opengpuaas",
			"opengpuaas/test":           "true",
		},
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := k8sClient.Create(ctx, ns); err != nil {
		t.Fatalf("create namespace %s: %v", ns.Name, err)
	}
	rememberNamespace(t, ns.Name)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := k8sClient.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete namespace %s: %v", ns.Name, err)
			return
		}
		for ctx.Err() == nil {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ns), &corev1.Namespace{})
			if apierrors.IsNotFound(err) {
				return
			}
			time.Sleep(time.Second)
		}
		t.Errorf("namespace %s not deleted in time", ns.Name)
	})

	return ns.Name
}
