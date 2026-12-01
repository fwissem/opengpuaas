//go:build e2e

package e2e

import (
	"context"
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
// simulated DRA driver (or a real one) offering a 20Gi device.

const (
	optInLabel    = "opengpuaas/enabled"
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

// optIn labels the namespace so the controller reconciles assignments in it.
// optIn opts the namespace in and gives it access to every pool (a generous
// quota for each), so the scenarios that do not test access keep working.
func optIn(t *testing.T, ns string) {
	t.Helper()
	optInOnly(t, ns)
	grantPools(t, ns)
}

// optInOnly labels the namespace for the portal and nothing else: without a
// quota for a pool it has no access to it.
func optInOnly(t *testing.T, ns string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var obj corev1.Namespace
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
		t.Fatalf("get namespace %s: %v", ns, err)
	}
	before := obj.DeepCopy()
	obj.Labels[optInLabel] = "true"
	if err := k8sClient.Patch(ctx, &obj, client.MergeFrom(before)); err != nil {
		t.Fatalf("label namespace %s: %v", ns, err)
	}
}

// poll calls cond until it returns true or timeout passes.
func poll(t *testing.T, timeout time.Duration, what string, cond func(ctx context.Context) (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		ok, seen := cond(ctx)
		cancel()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not reached within %s; last seen: %s", what, timeout, seen)
		}
		time.Sleep(pollInterval)
	}
}

// newAssignment asks for 20Gi of the first pool, the one the policies know.
func newAssignment(ns, name string) *v1alpha1.GPUReservation {
	return &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: v1alpha1.GPUReservationSpec{
			Pool:     firstPool(),
			Memory:   resource.MustParse("20Gi"),
			Duration: metav1.Duration{Duration: time.Hour},
			// No requester: gpureservation-policy accepts only the caller's own user
			// name there, and the kubeconfig user varies between clusters.
		},
	}
}

func createAssignment(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create assignment %s/%s: %v", ga.Namespace, ga.Name, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, ga); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete assignment %s: %v", ga.Name, err)
		}
	})
}

// waitForAssignment polls the assignment until check accepts it.
func waitForAssignment(t *testing.T, ga *v1alpha1.GPUReservation, timeout time.Duration, what string, check func(*v1alpha1.GPUReservation) bool) *v1alpha1.GPUReservation {
	t.Helper()
	got := &v1alpha1.GPUReservation{}
	poll(t, timeout, what, func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), got); err != nil {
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

// consumerPod uses the claim by name and prints the device environment the
// driver injects, as hack/phase0/lib.sh pod_manifest does with attach=yes.
func consumerPod(ns, name, claim string) *corev1.Pod {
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
				Command: []string{"sh", "-c", "env | grep -E '^(GPU_DEVICE|DRA_)' ; sleep infinity"},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
					RunAsNonRoot:             ptr.To(true),
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5m"), corev1.ResourceMemory: resource.MustParse("8Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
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
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	cfg.Timeout = 30 * time.Second
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("build clientset: %v", err)
	}
	return cs
}

func TestAssignmentReservesClaim(t *testing.T) {
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, "assign")
	optIn(t, ns)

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
		return p.Status.Phase == corev1.PodRunning, fmt.Sprintf("phase=%s conditions=%v", p.Status.Phase, p.Status.Conditions)
	})

	cs := clientset(t)
	poll(t, time.Minute, "consumer log shows GPU_DEVICE_", func(ctx context.Context) (bool, string) {
		raw, err := cs.CoreV1().Pods(ns).GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
		if err != nil {
			return false, err.Error()
		}
		return strings.Contains(string(raw), "GPU_DEVICE_"), string(raw)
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

func TestAssignmentRejectedOutsideOptIn(t *testing.T) {
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, "reject")

	// gpureservation-policy refuses the assignment at admission; the
	// controller's own rejection (phase Failed, reason Rejected) is the
	// fallback and is covered by the envtest suite.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := k8sClient.Create(ctx, newAssignment(ns, "e2e-rejected"))
	if err == nil {
		t.Fatal("assignment in a namespace not opted in was admitted, want it denied by gpureservation-policy")
	}
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "is not enabled for GPU assignments") {
		t.Fatalf("create in a namespace not opted in: got %v, want the gpureservation-policy denial", err)
	}
	t.Logf("denied: %v", err)

	var claims resourcev1.ResourceClaimList
	if err := k8sClient.List(ctx, &claims, client.InNamespace(ns)); err != nil {
		t.Fatalf("list claims: %v", err)
	}
	if len(claims.Items) != 0 {
		t.Errorf("rejected assignment has %d claims in its namespace, want none", len(claims.Items))
	}
}
