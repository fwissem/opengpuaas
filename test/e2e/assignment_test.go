//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// These scenarios need the controller installed from deploy/ and the
// simulated DRA driver offering a 20Gi device, or a real one offering the size
// of E2E_SLICE_SIZE (realcard_test.go).

const (
	consumerImage = "registry.access.redhat.com/ubi9/ubi-minimal:latest"
	pollInterval  = 2 * time.Second
)

// requireAssignmentAPI fails fast when the GPUReservation CRD is not served.
func requireAssignmentAPI(t *testing.T) {
	t.Helper()
	gv := v1alpha1.GroupVersion.String()
	list, err := discover.ServerResourcesForGroupVersion(gv)
	if err != nil {
		t.Fatalf("%s is not served (install the controller from deploy/ first): %v", gv, err)
	}
	for _, r := range list.APIResources {
		if r.Name == "gpureservations" {
			return
		}
	}
	t.Fatalf("%s is served but has no gpureservations resource (install the CRD from deploy/base/crd)", gv)
}

// joinTeam puts the namespace in a team: the pools are default and carry no
// limit, so the scenarios that do not test access keep working. The team is the
// namespace's own name unless one is given, so that team-wide settings (step 6
// quotas) never couple two tests.
func joinTeam(t *testing.T, ns string, team ...string) {
	t.Helper()
	labelTeam(t, ns, team...)
}

// labelTeam sets the namespace's team label, as a cluster administrator does,
// and its service level to the first one, default (a namespace without a
// level gets no GPU once the levels are enforced). The keys are the ones in
// force, read from the policy parameters; the team is the namespace's own
// name unless one is given. It returns once the namespace's reservation
// quota (decision 70) is in force: until the cluster's quota controller has
// filled its usage, the API server refuses every reservation create there.
func labelTeam(t *testing.T, ns string, team ...string) {
	t.Helper()
	value := ns
	if len(team) > 0 {
		value = team[0]
	}
	labelNS(t, ns, map[string]string{teamKey(t): value})
	labelLevel(t, ns, "default")
	// An empty value is no team, so the controller keeps no quota there.
	if value != "" && reservationQuotaOn(t) {
		waitReservationQuota(t, ns, 0)
	}
}

// labelLevel sets the namespace's service level label, as a cluster
// administrator does.
func labelLevel(t *testing.T, ns, level string) {
	t.Helper()
	labelNS(t, ns, map[string]string{levelKey(t): level})
}

// teamKey is the team label key in force (data.teamLabel of the policy
// parameters).
func teamKey(t *testing.T) string {
	t.Helper()
	k, ok := paramValue(t, "teamLabel")
	if !ok || k == "" {
		t.Fatal("the policy parameters set no teamLabel")
	}
	return k
}

// poll calls cond until it returns true or timeout passes. On timeout it
// fails with cond's last account and the latest events of the test's
// namespaces (namespaceEvents), so the failure says why. The timeout is a
// span of this machine's clock, never compared with a cluster time.
func poll(t *testing.T, timeout time.Duration, what string, cond func(ctx context.Context) (bool, string)) {
	t.Helper()
	if err := waitUntil(timeout, what, cond); err != nil {
		t.Fatalf("%v%s", err, namespaceEvents(t))
	}
}

// sliceOf is a spec.memory of the given size.
func sliceOf(size string) *resource.Quantity { return ptr.To(resource.MustParse(size)) }

// newAssignment asks for one slice of the first pool, the one the policies
// know: 20Gi, or the size of the real card (realcard_test.go).
func newAssignment(ns, name string) *v1alpha1.GPUReservation {
	return &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: v1alpha1.GPUReservationSpec{
			Pool:     firstPool(),
			Memory:   sliceOf(card.first.slice),
			Duration: &metav1.Duration{Duration: time.Hour},
			// No requester: gpureservation-policy accepts only the caller's own user
			// name there, and the kubeconfig user varies between clusters.
		},
	}
}

// createAssignment creates the reservation. Admission reads the namespace's
// team and level labels from the API server's namespace cache, which can lag
// a label written a moment ago: a denial that names a missing label right
// after labelTeam is retried for a few seconds, any other denial is final.
func createAssignment(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := k8sClient.Create(ctx, ga)
		cancel()
		if err == nil {
			break
		}
		lag := apierrors.IsForbidden(err) && (strings.Contains(err.Error(), "has no GPU service level") || strings.Contains(err.Error(), "has no team"))
		if !lag || time.Now().After(deadline) {
			t.Fatalf("create assignment %s/%s: %v", ga.Namespace, ga.Name, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	created := ga.DeepCopy()
	t.Cleanup(func() { deleteAssignment(t, created) })
}

// waitForAssignment polls the reservation that ga was made or read as until check accepts
// it. Another one of its name, or its deletion, ends the test at once.
func waitForAssignment(t *testing.T, ga *v1alpha1.GPUReservation, timeout time.Duration, what string, check func(*v1alpha1.GPUReservation) bool) *v1alpha1.GPUReservation {
	t.Helper()
	return waitAssignment(t, same(k8sClient, ga).stays, timeout, what, check)
}

// waitReleased is waitForAssignment for one that the test has released: it is being deleted.
func waitReleased(t *testing.T, ga *v1alpha1.GPUReservation, timeout time.Duration, what string, check func(*v1alpha1.GPUReservation) bool) *v1alpha1.GPUReservation {
	t.Helper()
	return waitAssignment(t, same(k8sClient, ga).into, timeout, what, check)
}

func waitAssignment(t *testing.T, read func(context.Context, client.Object) error, timeout time.Duration, what string, check func(*v1alpha1.GPUReservation) bool) *v1alpha1.GPUReservation {
	t.Helper()
	got := &v1alpha1.GPUReservation{}
	poll(t, timeout, what, func(ctx context.Context) (bool, string) {
		if err := read(ctx, got); errors.Is(err, errNotOurs) {
			t.Fatalf("%s: %v", what, err)
		} else if err != nil {
			return false, err.Error()
		}
		var conds []string
		for _, c := range got.Status.Conditions {
			conds = append(conds, fmt.Sprintf("%s=%s/%s(%s)", c.Type, c.Status, c.Reason, c.Message))
		}
		return check(got), fmt.Sprintf("phase=%q claim=%q device=%q consumers=%v conditions=%v",
			got.Status.Phase, got.Status.ClaimName, got.Status.Device, got.Status.Consumers, conds)
	})
	return got
}

// consumerPod uses the claim by name and prints the devices it sees
// (printDevices), as hack/phase0/lib.sh pod_manifest does with attach=yes.
func consumerPod(ns, name, claim string) *corev1.Pod {
	cpu, memory := "50m", "32Mi"
	if card.real {
		cpu, memory = "500m", "256Mi" // the real driver's tool needs more than env
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Labels:    map[string]string{"opengpuaas/test": "true"},
		},
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: ptr.To[int64](2),
			ResourceClaims:                []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(claim)}},
			Containers: []corev1.Container{{
				Name:    "main",
				Image:   consumerImage,
				Command: []string{"sh", "-c", printDevices() + " ; sleep infinity"},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
					RunAsNonRoot:             ptr.To(true),
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5m"), corev1.ResourceMemory: resource.MustParse("8Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)},
					Claims:   []corev1.ResourceClaim{{Name: "gpu"}},
				},
			}},
		},
	}
}

// clientset builds a typed client for pod logs, which the controller-runtime
// client does not read.
func clientset(t *testing.T) kubernetes.Interface {
	t.Helper()
	return clientsetWithTimeout(t, 30*time.Second)
}

// clientsetWithTimeout is clientset with the given http.Client timeout; 0 means
// none, which a watch needs (the timeout would end it), bounded by its context.
func clientsetWithTimeout(t *testing.T, timeout time.Duration) kubernetes.Interface {
	t.Helper()
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	cfg.Timeout = timeout
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("build clientset: %v", err)
	}
	return cs
}

func TestAssignmentReservesClaim(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, "assign")
	joinTeam(t, ns)

	ga := newAssignment(ns, "e2e")
	createAssignment(t, ga)
	got := waitForAssignment(t, ga, 3*time.Minute, "phase Reserved with claim and device", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ClaimName != "" && g.Status.Device != ""
	})
	claimName, device := got.Status.ClaimName, got.Status.Device
	t.Logf("assignment reserved claim %s, device %s", claimName, device)

	// The allocation pod is gone once the reservation is in place.
	poll(t, time.Minute, "allocation pod deleted", func(ctx context.Context) (bool, string) {
		var pods corev1.PodList
		err := k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"opengpuaas.io/role": "allocation"})
		return err == nil && len(pods.Items) == 0, fmt.Sprintf("err=%v pods=%d", err, len(pods.Items))
	})

	pod := consumerPod(ns, "consumer", claimName)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := k8sClient.Create(ctx, pod); err != nil {
		t.Fatalf("create consumer pod: %v", err)
	}
	poll(t, 3*time.Minute, "consumer pod Running", func(ctx context.Context) (bool, string) {
		var p corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &p); err != nil {
			return false, err.Error()
		}
		return p.Status.Phase == corev1.PodRunning, podSeen(&p)
	})

	cs, mark := clientset(t), deviceMark(t, got)
	poll(t, time.Minute, "consumer log shows the device "+mark, func(ctx context.Context) (bool, string) {
		log, err := podLog(ctx, cs, ns, pod.Name, false)
		if err != nil {
			return false, err.Error()
		}
		return showsDevice(log, mark), log
	})

	waitForAssignment(t, ga, time.Minute, "consumers list the pod", func(g *v1alpha1.GPUReservation) bool {
		return slices.Contains(g.Status.Consumers, pod.Name)
	})

	if err := k8sClient.Delete(opContext(t), pod); err != nil {
		t.Fatalf("delete consumer pod: %v", err)
	}
	poll(t, 2*time.Minute, "consumer pod gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	waitForAssignment(t, ga, time.Minute, "still Reserved without consumers", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && len(g.Status.Consumers) == 0
	})

	delCtx, delCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer delCancel()
	if err := k8sClient.Delete(delCtx, ga); err != nil {
		t.Fatalf("delete assignment: %v", err)
	}
	poll(t, 2*time.Minute, "claim and assignment gone", func(ctx context.Context) (bool, string) {
		cerr := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: claimName}, &resourcev1.ResourceClaim{})
		gerr := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, assignment: %v", cerr, gerr)
	})
}

// TestAssignmentRejectedWithoutTeam: in a namespace without a team label, or
// with an empty one, gpureservation-policy refuses an assignment.
func TestAssignmentRejectedWithoutTeam(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, "reject")

	// gpureservation-policy refuses the assignment at admission; the
	// controller's own rejection (phase Failed, reason NoTeamLabel) is the
	// fallback and is covered by the envtest suite.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := k8sClient.Create(ctx, newAssignment(ns, "e2e-rejected"))
	if err == nil {
		t.Fatal("assignment in a namespace without a team was admitted, want it denied by gpureservation-policy")
	}
	if want := "namespace " + ns + " has no team: ask a cluster administrator to set the label " + teamKey(t); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), want) {
		t.Fatalf("create in a namespace without a team: got %v, want the gpureservation-policy denial %q", err, want)
	}
	t.Logf("denied: %v", err)

	// An empty value is no team either.
	labelTeam(t, ns, "")
	poll(t, time.Minute, "create with an empty team label denied", func(ctx context.Context) (bool, string) {
		err := k8sClient.Create(ctx, newAssignment(ns, "e2e-rejected-empty"), client.DryRunAll)
		return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "has no team"), fmt.Sprint(err)
	})

	var claims resourcev1.ResourceClaimList
	if err := k8sClient.List(ctx, &claims, client.InNamespace(ns)); err != nil {
		t.Fatalf("list claims: %v", err)
	}
	if len(claims.Items) != 0 {
		t.Errorf("rejected assignment has %d claims in its namespace, want none", len(claims.Items))
	}
}
