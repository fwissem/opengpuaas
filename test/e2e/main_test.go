//go:build e2e

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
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

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
	// runBegan is the API server's time when a run on a real card began; zero with
	// the simulated driver.
	runBegan time.Time
	// cardBefore is the cluster of the real card as it was before the run, with the
	// card, its node and the controller that the run is for.
	cardBefore cardState
)

// exporterSwitch is the GPU Operator's own label that keeps the exporter on a node.
const exporterSwitch = "nvidia.com/gpu.deploy.dcgm-exporter"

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
	// The group layout of a real card logs nobody in.
	if os.Getenv(passwordEnv) == "" && !(card.real && flag.Lookup("test.run").Value.String() == "^TestCardLayout$") {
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

	// On a real card the suite itself changes no setting of the cluster: it only
	// checks that the session has set what the run needs, and refuses what an
	// interrupted run left. Nothing is written before. Scenarios change one only in
	// the groups for it (changeSettingsEnv), and the end check wants it back.
	restore := func() error { return nil }
	if card.real {
		if cardBefore, err = checkRealCard(k8sClient); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: the real card is not ready for the run: %v\n", err)
			return 1
		}
		if runBegan, err = serverDate(context.Background(), apiHTTP, apiServer+"/version"); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: read the API server's clock: %v\n", err)
			return 1
		}
	} else if err := sweepStackSwitch(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: %v\n", err)
		return 1
	}
	if err := checkPoolsAtDefaults(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: %v\n", err)
		return 1
	}
	if !card.real {
		if restore, err = setSuiteMinimumDuration(suiteMinimum); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: %v\n", err)
			return 1
		}
	}
	code := m.Run()
	if err := restore(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: FAILED, the cluster keeps the suite's minimum duration or its namespace: %v\n", err)
		code = max(code, 1)
	}
	if card.real {
		if err := checkRealCardAfter(cardBefore); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: FAILED, the cluster is not as it was before the run: %v\n", err)
			code = max(code, 1)
		}
	}
	return code
}

// setSuiteMinimumDuration sets the minimum duration of a reservation
// (decision 66, the policy parameter minimumDuration) for the suite's run,
// whose scenarios ask for seconds, and returns what restores the value it
// had. The policy reads its parameters through an informer: both ways it
// polls a dry-run request of a second in a scratch namespace with a team
// and a level until the value is in force. What restores it returns an error when
// it could not: the run is then red, whatever its scenarios said.
func setSuiteMinimumDuration(value string) (func() error, error) {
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
		// The answer may be lost and the change made.
		err = fmt.Errorf("set %s for the suite: %w", key, err)
		if rerr := patch(oldValue); rerr != nil {
			err = errors.Join(err, fmt.Errorf("restore it: %w", rerr))
		}
		return nil, errors.Join(err, done())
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
		return nil, errors.Join(err, done())
	}
	return func() error {
		// Refused for the minimum again: the restored value is in force.
		err := waitUntil(time.Minute, "the minimum duration restored and in force", func(ctx context.Context) (bool, string) {
			if err := patch(oldValue); err != nil {
				return false, err.Error()
			}
			err := probe(ctx)
			return err != nil && strings.Contains(err.Error(), "minimum"), fmt.Sprint(err)
		})
		return errors.Join(err, done())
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
// and what deletes the namespace, whose error makes the run red.
func secondRequestProbe(teamLabel, levelLabel string) (func(context.Context) error, func() error, error) {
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
	done := func() error {
		return deleteSame(k8sClient, ns)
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

// checkRealCard reads the cluster and is an error unless it is ready for a run
// (cardSettings.ready). It takes a reader: it cannot change anything.
func checkRealCard(r client.Reader) (cardState, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := readCardState(ctx, r)
	if err != nil {
		return s, err
	}
	err = card.ready(&s) // sets the card, so before s is copied
	return s, err
}

func readCardState(ctx context.Context, r client.Reader) (cardState, error) {
	var (
		s            cardState
		system       corev1.Namespace
		params       corev1.ConfigMap
		published    resourcev1.ResourceSliceList
		claims       resourcev1.ResourceClaimList
		reservations v1alpha1.GPUReservationList
		nodes        corev1.NodeList
		pools        v1alpha1.GPUPoolList
		namespaces   corev1.NamespaceList
		bindings     rbacv1.ClusterRoleBindingList
		reader       corev1.ServiceAccount
		unmanaged    corev1.NodeList
		teams        v1alpha1.GPUTeamList
		controller   appsv1.Deployment
		noExporter   corev1.NodeList
		every        corev1.NodeList
		policies     admissionregistrationv1.ValidatingAdmissionPolicyList
	)
	if err := r.Get(ctx, client.ObjectKey{Name: metav1.NamespaceSystem}, &system); err != nil {
		return s, fmt.Errorf("read which cluster it is: %w", err)
	}
	if err := r.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: policyParams}, &params); err != nil {
		return s, fmt.Errorf("read the policy parameters: %w", err)
	}
	if ns, name, ok := strings.Cut(card.reader, "/"); ok {
		if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &reader); err != nil {
			return s, fmt.Errorf("read the ServiceAccount of %s: %w", exporterReaderEnv, err)
		}
	}
	if err := r.List(ctx, &namespaces, client.MatchingLabels{"opengpuaas/test": "true"}); err != nil {
		return s, fmt.Errorf("list the namespaces of earlier runs: %w", err)
	}
	for _, list := range []client.ObjectList{&published, &claims, &reservations, &pools, &bindings, &teams, &every, &policies} {
		if err := r.List(ctx, list); err != nil {
			return s, fmt.Errorf("list %T: %w", list, err)
		}
	}
	if err := r.List(ctx, &nodes, client.HasLabels{onlyBLabel}); err != nil {
		return s, fmt.Errorf("list the nodes: %w", err)
	}
	if err := r.List(ctx, &unmanaged, client.MatchingLabels{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse}); err != nil {
		return s, fmt.Errorf("list the nodes outside OpenGPUaaS: %w", err)
	}
	if err := errors.Join(r.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: controllerDeployment}, &controller),
		r.List(ctx, &noExporter, client.MatchingLabels{exporterSwitch: "false"})); err != nil {
		return s, fmt.Errorf("look for stopped parts: %w", err)
	}
	objs, err := stackFixtures(ctx, r)
	if err != nil {
		return s, fmt.Errorf("look for the objects of the GPU stack switch scenario: %w", err)
	}
	s.cluster, s.reader, s.params, s.published, s.claims = string(system.UID), string(reader.UID), params.Data, published.Items, claims.Items
	if s.leftovers, err = settingsLeft(ctx, r, params.Data["teamLabel"], policies.Items); err != nil {
		return s, err
	}
	s.keep(&params)
	s.keep(&controller)
	for i := range pools.Items {
		s.keep(&pools.Items[i])
	}
	for i := range bindings.Items {
		s.keep(&bindings.Items[i])
	}
	for i := range policies.Items {
		s.keep(&policies.Items[i])
	}
	s.nodes = map[string]types.UID{}
	for i, n := range every.Items {
		s.keep(&every.Items[i])
		if n.DeletionTimestamp == nil {
			s.nodes[n.Name] = n.UID
		}
	}
	if controller.DeletionTimestamp == nil {
		s.controller = controller.UID
	}
	if n := controller.Spec.Replicas; n != nil && *n == 0 {
		s.leftovers = append(s.leftovers, "the controller with 0 replicas")
	}
	for _, n := range noExporter.Items {
		s.leftovers = append(s.leftovers, "the label "+exporterSwitch+"=false on the node "+n.Name)
	}
	s.pools, s.teams = map[string]string{}, map[string]string{}
	for _, p := range pools.Items {
		spec, err := json.Marshal(p.Spec)
		if err != nil {
			return s, err
		}
		s.pools[p.Name] = string(p.UID) + " " + string(spec)
		s.leftovers = append(s.leftovers, poolLeft(p.Name, p.Spec)...)
	}
	for _, g := range teams.Items {
		s.teams[g.Name] = string(g.UID)
		if suiteTeam.MatchString(g.Name) {
			s.leftovers = append(s.leftovers, "the GPUTeam "+g.Name)
		}
	}
	for _, n := range unmanaged.Items {
		s.leftovers = append(s.leftovers, "the label "+v1alpha1.LabelManaged+" on the node "+n.Name)
	}
	for _, n := range namespaces.Items {
		s.leftovers = append(s.leftovers, "the namespace "+n.Name)
	}
	for _, b := range bindings.Items {
		if strings.HasPrefix(b.Name, "e2e-") {
			s.leftovers = append(s.leftovers, "the ClusterRoleBinding "+b.Name)
		}
		if b.Name != adminBinding {
			continue
		}
		for _, subject := range b.Subjects {
			s.admins = append(s.admins, subject.Kind+"/"+subject.Name)
			if subject.Kind == rbacv1.UserKind && suiteUser.MatchString(subject.Name) {
				s.leftovers = append(s.leftovers, "the test user "+subject.Name+" as an administrator of the portal")
			}
		}
		slices.Sort(s.admins)
	}
	for _, g := range reservations.Items {
		s.reservations = append(s.reservations, g.Namespace+"/"+g.Name)
	}
	for _, n := range nodes.Items {
		s.leftovers = append(s.leftovers, "a label on the node "+n.Name)
	}
	for _, o := range objs {
		s.leftovers = append(s.leftovers, fmt.Sprintf("%T %s", o, o.GetName()))
	}
	return s, nil
}

// fixtureLabel marks every cluster-wide object the OpenShift AI scenario
// makes: the stand-ins of the vendor's kinds and the option itself. What
// carries it is the scenario's to delete, also when an earlier run was
// interrupted; what does not is never touched.
const fixtureLabel = "opengpuaas.io/test-fixture"

// settingsLeft is what an interrupted run left cluster-wide: its team label key in
// the policy parameters (teamLabel) or a policy, the webhook's Secret, what
// TestOpenShiftAIOption made or opened, and whatever has the mark of a run. It reads
// no content of a Secret.
func settingsLeft(ctx context.Context, r client.Reader, teamLabel string, policies []admissionregistrationv1.ValidatingAdmissionPolicy) ([]string, error) {
	literals := map[string]string{}
	for _, p := range policies {
		if i := teamLabelVariable(p.Spec.Variables); i >= 0 {
			literals[p.Name] = p.Spec.Variables[i].Expression
		}
	}
	left := teamLabelLeft(teamLabel, literals)
	for _, k := range []struct{ group, version, kind, label string }{
		{"", "v1", "Secret", "opengpuaas/test"},
		{"apiextensions.k8s.io", "v1", "CustomResourceDefinition", fixtureLabel},
		{"admissionregistration.k8s.io", "v1", "MutatingWebhookConfiguration", fixtureLabel},
		{"admissionregistration.k8s.io", "v1", "ValidatingAdmissionPolicy", fixtureLabel},
		{"admissionregistration.k8s.io", "v1", "ValidatingAdmissionPolicyBinding", fixtureLabel},
		{"rbac.authorization.k8s.io", "v1", "ClusterRole", fixtureLabel},
		{"rbac.authorization.k8s.io", "v1", "ClusterRoleBinding", fixtureLabel},
		{"apps", "v1", "Deployment", fixtureLabel},
		{v1alpha1.GroupVersion.Group, v1alpha1.GroupVersion.Version, "GPUPool", fixtureLabel},
		{"rbac.authorization.k8s.io", "v1", "ClusterRole", runLabel},
		{"rbac.authorization.k8s.io", "v1", "ClusterRoleBinding", runLabel},
		{v1alpha1.GroupVersion.Group, v1alpha1.GroupVersion.Version, "GPUTeam", runLabel},
		{v1alpha1.GroupVersion.Group, v1alpha1.GroupVersion.Version, "GPUNodeLayout", runLabel},
		{"resource.k8s.io", "v1", "DeviceClass", runLabel},
	} {
		var list metav1.PartialObjectMetadataList
		list.SetGroupVersionKind(schema.GroupVersionKind{Group: k.group, Version: k.version, Kind: k.kind + "List"})
		if err := r.List(ctx, &list, client.HasLabels{k.label}); err != nil {
			return nil, fmt.Errorf("list each %s of the scenarios: %w", k.kind, err)
		}
		for _, o := range list.Items {
			left = append(left, k.kind+" "+o.Name)
		}
	}
	return left, nil
}

// checkRealCardAfter waits until the cluster is again as before the run: ready
// for another one, with the same card, policy parameters and pools, and nothing
// left of it. The last namespaces of the scenarios go in the background.
func checkRealCardAfter(before cardState) error {
	return waitUntil(5*time.Minute, "the cluster as it was before the run", func(context.Context) (bool, string) {
		after, err := checkRealCard(k8sClient) //nolint:contextcheck // it bounds its reads with its own timeout
		if err == nil {
			err = errors.Join(after.asBefore(before), checkPoolsAtDefaults()) //nolint:contextcheck // as above
		}
		return err == nil, fmt.Sprint(err)
	})
}

// clusterNow is the API server's clock, to the second (serverDate): the
// clock of object timestamps and managedFields, and the controller's. Tests
// compare it, never this machine's clock, with a time the cluster wrote
// (old-error E74: the laptop's clock is not synchronised).
func clusterNow(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	if err := again(func(ctx context.Context) (err error) {
		now, err = serverDate(ctx, apiHTTP, apiServer+"/version")
		return err
	}); err != nil {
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

	// Runs after the deletion that own registers.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		for ctx.Err() == nil {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ns), &corev1.Namespace{})
			if apierrors.IsNotFound(err) {
				return
			}
			time.Sleep(time.Second)
		}
		t.Errorf("namespace %s not deleted in time", ns.Name)
	})
	own(t, ns)
	rememberNamespace(t, ns.Name)

	return ns.Name
}

// atEnd registers what puts a write of the test back; a failure is the test's.
func atEnd(t *testing.T) func(func() error) {
	return func(f func() error) {
		t.Cleanup(func() {
			if err := f(); err != nil {
				t.Errorf("COULD NOT PUT BACK what the test changed: %v", err)
			}
		})
	}
}

// own creates objs as the run's (createOwned) and deletes them when the test ends.
func own(t *testing.T, objs ...client.Object) {
	t.Helper()
	if err := createOwned(opContext(t), k8sClient, atEnd(t), objs...); err != nil {
		t.Fatal(err)
	}
}

// startOfRun is the cluster at the start of a run on a real card, else nil.
func startOfRun() *cardState {
	if !card.real {
		return nil
	}
	return &cardBefore
}

// identified is obj as it was at the start of a run on a real card (cardState.identify).
func identified[T client.Object](t *testing.T, obj T) T {
	t.Helper()
	if err := startOfRun().identify(obj); err != nil {
		t.Fatal(err)
	}
	return obj
}

// change merge-patches an object that the run did not make, and puts the old
// values back when the test ends (changeShared): on a real card only while the
// object still says what the test wrote.
func change(t *testing.T, obj client.Object, patch map[string]any) {
	t.Helper()
	if err := changeShared(k8sClient, atEnd(t), identified(t, obj), !card.real, func(*unstructured.Unstructured) map[string]any { return patch }); err != nil {
		t.Fatal(err)
	}
}
