//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// controllerUser is the controller's ServiceAccount as the policies name it.
const controllerUser = "system:serviceaccount:" + policyNamespace + ":opengpuaas-controller"

// maxE2EGrace is the longest deployed --expiry-grace TestExpiryDeletion
// waits for.
const maxE2EGrace = 2 * time.Minute

// deployedExpiryGrace returns the --expiry-grace of the controller
// Deployment, or the controller's default when the argument is absent.
func deployedExpiryGrace(t *testing.T) time.Duration {
	t.Helper()
	var dep appsv1.Deployment
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: policyNamespace, Name: controllerDeployment}, &dep); err != nil {
		t.Fatalf("read the controller Deployment %s/%s: %v", policyNamespace, controllerDeployment, err)
	}
	for _, c := range dep.Spec.Template.Spec.Containers {
		for _, a := range c.Args {
			if v, ok := strings.CutPrefix(a, "--expiry-grace="); ok {
				d, err := time.ParseDuration(v)
				if err != nil {
					t.Fatalf("the controller's %s does not parse: %v", a, err)
				}
				return d
			}
		}
	}
	return 72 * time.Hour
}

// TestControllerPodDeletePolicy checks controller-restrictions-pods as
// installed, impersonating the controller's ServiceAccount with dry-run
// deletes: a pod that uses a GPU claim (gpur-*) by name may be deleted, a pod
// that does not may not.
func TestControllerPodDeletePolicy(t *testing.T) {
	ns := newTestNamespace(t, "stop-policy")
	labelTeam(t, ns)
	ctx := opContext(t)
	// The claim need not exist: the policy reads only the pod. The pod waits
	// for its claim and never runs.
	gpu := consumerPod(ns, "uses-gpu", "gpur-e2e-policy")
	plain := consumerPod(ns, "plain", "gpur-e2e-policy")
	plain.Spec.ResourceClaims = nil
	plain.Spec.Containers[0].Resources.Claims = nil
	other := consumerPod(ns, "other-claim", "team-claim")
	for _, p := range []*corev1.Pod{gpu, plain, other} {
		if err := k8sClient.Create(ctx, p); err != nil {
			t.Fatalf("create pod %s: %v", p.Name, err)
		}
	}
	controller := clientAs(t, controllerUser)
	if err := controller.Delete(ctx, gpu, client.DryRunAll); err != nil {
		t.Errorf("dry-run delete of a pod using a GPU claim as the controller: %v, want allowed", err)
	}
	wantPolicyDenial(t, "dry-run delete of a pod without a claim", controller.Delete(ctx, plain, client.DryRunAll), "may delete only allocation pods")
	wantPolicyDenial(t, "dry-run delete of a pod using another claim", controller.Delete(ctx, other, client.DryRunAll), "may delete only allocation pods")
	for _, p := range []*corev1.Pod{gpu, plain, other} {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(p), &corev1.Pod{}); err != nil {
			t.Errorf("pod %s after the dry runs: %v", p.Name, err)
		}
	}
}

// TestExpiryDeletion checks the deletion after expiry on the cluster: the
// assignment is expired (its duration shortened), flagged with a deletion
// date, and at that date deleted; the controller stops a bare consumer pod
// and a Deployment's pod, the Deployment's replacement does not get the
// claim, and the claim and the assignment go. It needs a controller
// deployed with --expiry-grace of at most two minutes (for example
// --expiry-grace=1m in a development overlay) and fails otherwise; the deployed
// default is 72h.
func TestExpiryDeletion(t *testing.T) {
	grace := deployedExpiryGrace(t)
	if grace > maxE2EGrace {
		t.Fatalf("the controller runs with --expiry-grace=%s, this test needs at most %s: add --expiry-grace=1m to the controller's arguments in the overlay you deploy from before running the suite", grace, maxE2EGrace)
	}
	ns, ga := reservedAssignment(t, "expiry")
	claimName := ga.Status.ClaimName

	bare := consumerPod(ns, "bare", claimName)
	if err := k8sClient.Create(opContext(t), bare); err != nil {
		t.Fatalf("create consumer pod: %v", err)
	}
	labels := map[string]string{"app": "expiry-consumer"}
	template := consumerPod(ns, "", claimName)
	template.Labels["app"] = labels["app"]
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "expiry-consumer", Namespace: ns},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](1),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: template.Labels}, Spec: template.Spec},
		},
	}
	if err := k8sClient.Create(opContext(t), dep); err != nil {
		t.Fatalf("create deployment: %v", err)
	}
	t.Cleanup(func() { scaleToZero(t, dep, labels) })
	waitForAssignment(t, ga, 3*time.Minute, "both consumers listed", func(g *v1alpha1.GPUReservation) bool {
		return len(g.Status.Consumers) == 2
	})

	// Expire it now.
	poll(t, time.Minute, "duration shortened", func(ctx context.Context) (bool, string) {
		var cur v1alpha1.GPUReservation
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &cur); err != nil {
			return false, err.Error()
		}
		cur.Spec.Duration = &metav1.Duration{Duration: time.Second}
		err := k8sClient.Update(ctx, &cur)
		return err == nil, fmt.Sprint(err)
	})
	expired := waitForAssignment(t, ga, time.Minute, "phase Expired with a deletion date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.DeleteAfter != nil
	})
	t.Logf("expired at %s, deletion date %s", expired.Status.ExpiresAt, expired.Status.DeleteAfter)

	// At the deletion date: the assignment is deleted, its consumers are
	// stopped, and the claim and the assignment go.
	poll(t, grace+3*time.Minute, "claim and assignment gone", func(ctx context.Context) (bool, string) {
		cerr := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: claimName}, &resourcev1.ResourceClaim{})
		gerr := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, assignment: %v", cerr, gerr)
	})
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(bare), &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Errorf("bare consumer pod: %v, want stopped", err)
	}
	// The Deployment is left alone; its replacement waits for the claim.
	var pods corev1.PodList
	if err := k8sClient.List(opContext(t), &pods, client.InNamespace(ns), client.MatchingLabels(labels)); err != nil {
		t.Fatal(err)
	}
	for _, p := range pods.Items {
		if p.DeletionTimestamp == nil && p.Status.Phase == corev1.PodRunning {
			t.Errorf("deployment pod %s is Running after its claim was released", p.Name)
		}
	}
	var events corev1.EventList
	if err := k8sClient.List(opContext(t), &events, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	var reasons []string
	for _, e := range events.Items {
		if e.InvolvedObject.UID == ga.UID || e.InvolvedObject.Kind == "Pod" {
			reasons = append(reasons, e.Reason)
		}
	}
	for _, want := range []string{"Expired", "DeletedAfterExpiry", "PodStopped"} {
		if !slices.Contains(reasons, want) {
			t.Errorf("no %s event in %v", want, reasons)
		}
	}
}

// TestForcedStopCapsGracePeriod (F4) checks on the cluster that a consumer
// pod asking for a year's grace period, whose container ignores SIGTERM, does
// not keep the GPU past a Reclaim now: the controller deletes it with
// stopGracePeriod (set to 1m here), announces it with ForcedStop events, and
// the kubelet ends it, so the claim and the reservation go.
func TestForcedStopCapsGracePeriod(t *testing.T) {
	setParam(t, "stopGracePeriod", "1m")
	ns, ga := reservedAssignment(t, "forced-stop")
	pod := consumerPod(ns, "stubborn", ga.Status.ClaimName)
	pod.Spec.TerminationGracePeriodSeconds = ptr.To[int64](365 * 24 * 3600)
	pod.Spec.Containers[0].Command = []string{"sh", "-c", "trap '' TERM; while true; do sleep 1; done"}
	if err := k8sClient.Create(opContext(t), pod); err != nil {
		t.Fatalf("create consumer pod: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))
	})
	waitForAssignment(t, ga, 3*time.Minute, "the pod listed as a consumer", func(g *v1alpha1.GPUReservation) bool {
		return slices.Contains(g.Status.Consumers, pod.Name)
	})

	// Reclaim now, as the portal does: the mark, then the delete.
	var cur v1alpha1.GPUReservation
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(ga), &cur); err != nil {
		t.Fatal(err)
	}
	before := cur.DeepCopy()
	metav1.SetMetaDataAnnotation(&cur.ObjectMeta, v1alpha1.AnnotationReclaim,
		fmt.Sprintf(`{"at":%q,"reason":"e2e forced stop"}`, time.Now().UTC().Format(time.RFC3339)))
	if err := k8sClient.Patch(opContext(t), &cur, client.MergeFrom(before)); err != nil {
		t.Fatalf("mark the reservation for Reclaim now: %v", err)
	}
	if err := k8sClient.Delete(opContext(t), &cur); err != nil {
		t.Fatalf("delete the reservation: %v", err)
	}
	poll(t, 2*time.Minute, "the pod deleted with the 60 s stop grace period", func(ctx context.Context) (bool, string) {
		var p corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &p); err != nil {
			return false, err.Error()
		}
		return p.DeletionGracePeriodSeconds != nil && *p.DeletionGracePeriodSeconds == 60, fmt.Sprint(p.DeletionGracePeriodSeconds)
	})
	poll(t, 3*time.Minute, "pod, claim and reservation gone", func(ctx context.Context) (bool, string) {
		perr := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})
		cerr := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: ga.Status.ClaimName}, &resourcev1.ResourceClaim{})
		gerr := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
		return apierrors.IsNotFound(perr) && apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr),
			fmt.Sprintf("pod: %v, claim: %v, reservation: %v", perr, cerr, gerr)
	})
	var events corev1.EventList
	if err := k8sClient.List(opContext(t), &events, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	forced := map[string]bool{}
	for _, e := range events.Items {
		if e.Reason == "ForcedStop" && e.Type == corev1.EventTypeWarning {
			forced[e.InvolvedObject.Kind] = true
		}
	}
	if !forced["Pod"] || !forced["GPUReservation"] {
		t.Errorf("ForcedStop events on %v, want on the pod and on the reservation", forced)
	}
}
