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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Decision 68: gpureservation-ended-claim refuses a new pod on the claim of
// a reservation that has ended (released, reclaimed or expired), so a
// Deployment's replacement is not started and stopped once a minute until
// the stop date (owner's report of 10 Dec 2026), while the pod already
// running keeps its GPU until then.

// endedDenial is the refusal of gpureservation-ended-claim.
func endedDenial(reservation string) string {
	return "reservation " + reservation + " has ended; create a new reservation"
}

// claimDeployment creates a one-replica Deployment whose pods use claim by
// name, scaled to zero when the test ends (before the reservation's
// cleanup, registered earlier).
func claimDeployment(t *testing.T, ns, name, claim string) (*appsv1.Deployment, map[string]string) {
	t.Helper()
	labels := map[string]string{"app": name}
	template := consumerPod(ns, "", claim)
	template.Labels["app"] = name
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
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
	return dep, labels
}

// runningPodOf waits for a Running pod with labels, not terminating, other
// than exclude.
func runningPodOf(t *testing.T, ns string, labels map[string]string, exclude types.UID) corev1.Pod {
	t.Helper()
	var found corev1.Pod
	poll(t, 3*time.Minute, "a Running pod of "+labels["app"], func(ctx context.Context) (bool, string) {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels(labels)); err != nil {
			return false, err.Error()
		}
		var seen []string
		for _, p := range pods.Items {
			seen = append(seen, fmt.Sprintf("%s(%s,deleting=%v)", p.Name, p.Status.Phase, p.DeletionTimestamp != nil))
			if p.UID != exclude && p.DeletionTimestamp == nil && p.Status.Phase == corev1.PodRunning {
				found = p
				return true, ""
			}
		}
		return false, strings.Join(seen, "; ")
	})
	return found
}

// restarts sums the restart counts of the pod's containers.
func restarts(p *corev1.Pod) int32 {
	var n int32
	for _, s := range p.Status.ContainerStatuses {
		n += s.RestartCount
	}
	return n
}

// keepsRunning checks, until until, that pod runs on unchanged (same UID,
// not terminating, no restart) and is the only pod with labels.
func keepsRunning(t *testing.T, pod corev1.Pod, labels map[string]string, until time.Time) {
	t.Helper()
	for time.Now().Before(until) {
		ctx := opContext(t)
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(pod.Namespace), client.MatchingLabels(labels)); err != nil {
			t.Fatal(err)
		}
		if len(pods.Items) != 1 {
			t.Fatalf("%d pods of %s, want only %s", len(pods.Items), labels["app"], pod.Name)
		}
		cur := pods.Items[0]
		if cur.UID != pod.UID || cur.DeletionTimestamp != nil || cur.Status.Phase != corev1.PodRunning || restarts(&cur) != restarts(&pod) {
			t.Fatalf("pod %s: uid %s (was %s), deleting %v, phase %s, restarts %d (were %d), want it running on unchanged",
				cur.Name, cur.UID, pod.UID, cur.DeletionTimestamp != nil, cur.Status.Phase, restarts(&cur), restarts(&pod))
		}
		time.Sleep(pollInterval)
	}
}

// onlyPod checks, for window, that no pod with labels other than uid
// exists: the owner makes none.
func onlyPod(t *testing.T, ns string, labels map[string]string, uid types.UID, window time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(window); time.Now().Before(deadline); time.Sleep(pollInterval) {
		var pods corev1.PodList
		if err := k8sClient.List(opContext(t), &pods, client.InNamespace(ns), client.MatchingLabels(labels)); err != nil {
			t.Fatal(err)
		}
		for _, p := range pods.Items {
			if p.UID != uid {
				t.Fatalf("pod %s (%s, phase %s) of %s was created while the reservation has ended", p.Name, p.UID, p.Status.Phase, labels["app"])
			}
		}
	}
}

// waitForEndedDenial waits until a new pod on claim is refused with the
// message of gpureservation-ended-claim (the API server reads the
// reservations through an informer).
func waitForEndedDenial(t *testing.T, ns, claim, reservation string) {
	t.Helper()
	poll(t, 30*time.Second, "a new pod on claim "+claim+" refused", func(ctx context.Context) (bool, string) {
		err := k8sClient.Create(ctx, consumerPod(ns, "late", claim), client.DryRunAll)
		return apierrors.IsForbidden(err) && strings.Contains(err.Error(), endedDenial(reservation)), fmt.Sprint(err)
	})
}

// waitForFailedCreate waits for a FailedCreate event of a ReplicaSet in ns
// whose message carries the refusal of gpureservation-ended-claim.
func waitForFailedCreate(t *testing.T, ns, reservation string) {
	t.Helper()
	poll(t, 2*time.Minute, "FailedCreate on the ReplicaSet with the refusal", func(ctx context.Context) (bool, string) {
		var events corev1.EventList
		if err := k8sClient.List(ctx, &events, client.InNamespace(ns)); err != nil {
			return false, err.Error()
		}
		var seen []string
		for _, e := range events.Items {
			if e.InvolvedObject.Kind == "ReplicaSet" {
				if e.Reason == "FailedCreate" && strings.Contains(e.Message, endedDenial(reservation)) {
					return true, ""
				}
				seen = append(seen, e.Reason+": "+e.Message)
			}
		}
		return false, strings.Join(seen, "; ")
	})
}

// pokeReplicaSets annotates the ReplicaSets with labels, which makes the
// ReplicaSet controller sync them at once instead of at the end of its
// backoff after refused creations.
func pokeReplicaSets(t *testing.T, ns string, labels map[string]string) {
	t.Helper()
	var sets appsv1.ReplicaSetList
	if err := k8sClient.List(opContext(t), &sets, client.InNamespace(ns), client.MatchingLabels(labels)); err != nil {
		t.Fatal(err)
	}
	patch := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"annotations":{"opengpuaas.io/e2e-poke":%q}}}`, time.Now().Format(time.RFC3339Nano))))
	for i := range sets.Items {
		if err := k8sClient.Patch(opContext(t), &sets.Items[i], patch); err != nil {
			t.Fatalf("annotate ReplicaSet %s: %v", sets.Items[i].Name, err)
		}
	}
}

// TestEndedReservationExpiryNoRestartLoop is the regression test of the
// loop: a Deployment uses the claim of a reservation that expires. Until
// the stop date its pod runs on unchanged and a new pod on the claim is
// refused; at the stop date the controller stops the pod and the
// ReplicaSet's replacement is refused (FailedCreate with the reservation's
// name), so no pod is made again; renewed before its deletion date, the
// reservation is Reserved again and the Deployment's pod starts on the
// claim. It needs --expiry-stop-delay shorter than --expiry-grace, both at
// most two minutes (as TestExpiryStopDelay).
func TestEndedReservationExpiryNoRestartLoop(t *testing.T) {
	grace := deployedExpiryGrace(t)
	delay := deployedDuration(t, "--expiry-stop-delay", 24*time.Hour)
	if grace > maxE2EGrace || delay >= grace {
		t.Fatalf("the controller runs with --expiry-grace=%s and --expiry-stop-delay=%s, this test needs a stop delay shorter than the grace, both at most %s: add --expiry-stop-delay=20s and --expiry-grace=1m to the controller's arguments in the overlay you deploy from", grace, delay, maxE2EGrace)
	}
	ns, ga := reservedAssignment(t, "ended-expiry")
	claim := ga.Status.ClaimName
	_, labels := claimDeployment(t, ns, "ended-expiry", claim)
	first := runningPodOf(t, ns, labels, "")
	waitForAssignment(t, ga, 3*time.Minute, "the Deployment's pod listed as a consumer", func(g *v1alpha1.GPUReservation) bool {
		return slices.Contains(g.Status.Consumers, first.Name)
	})

	setDuration := func(d time.Duration) {
		poll(t, time.Minute, "duration set to "+d.String(), func(ctx context.Context) (bool, string) {
			var cur v1alpha1.GPUReservation
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &cur); err != nil {
				return false, err.Error()
			}
			cur.Spec.Duration = &metav1.Duration{Duration: d}
			err := k8sClient.Update(ctx, &cur)
			return err == nil, fmt.Sprint(err)
		})
	}
	setDuration(time.Second)
	expired := waitForAssignment(t, ga, time.Minute, "Expired with a stop date before the deletion date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.PodsStopAt != nil && g.Status.DeleteAfter != nil
	})
	stop, del := expired.Status.PodsStopAt.Time, expired.Status.DeleteAfter.Time
	if !stop.Before(del) {
		t.Fatalf("podsStopAt %s not before deleteAfter %s", stop, del)
	}
	waitForEndedDenial(t, ns, claim, ga.Name)
	keepsRunning(t, first, labels, stop.Add(-3*time.Second))

	// At the stop date: the pod is stopped and its replacement refused.
	poll(t, time.Until(stop)+time.Minute, "the Deployment's pod stopped", func(ctx context.Context) (bool, string) {
		var p corev1.Pod
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&first), &p)
		return apierrors.IsNotFound(err) || (err == nil && p.DeletionTimestamp != nil), fmt.Sprint(err)
	})
	waitForFailedCreate(t, ns, ga.Name)
	window := min(15*time.Second, time.Until(del)-20*time.Second)
	if window < 5*time.Second {
		t.Fatalf("the deletion date %s leaves no time to watch for a replacement and renew; raise --expiry-grace", del)
	}
	onlyPod(t, ns, labels, first.UID, window)

	// Renewed: Reserved again, and the Deployment's pod starts on the claim.
	setDuration(time.Hour)
	waitForAssignment(t, ga, time.Minute, "renewed to Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.DeletionTimestamp == nil
	})
	pokeReplicaSets(t, ns, labels)
	next := runningPodOf(t, ns, labels, first.UID)
	t.Logf("after the renewal pod %s runs on claim %s", next.Name, claim)
}

// TestEndedReservationReleaseRefusesNewPods: a Deployment uses the claim
// of a reservation that is released. Until the stop date its pod runs on
// unchanged; a new pod on the claim is refused, and the Deployment scaled
// to two shows FailedCreate with the reservation's name on its ReplicaSet
// and makes no pod. A new reservation in the same namespace works at once:
// a pod on its claim starts while the first one is still being released.
// At the stop date the pod, the claim and the released reservation go, and
// the Deployment pointed at the new claim runs again. It needs
// --release-stop-delay of at most two minutes (as TestReleaseStopDelay).
func TestEndedReservationReleaseRefusesNewPods(t *testing.T) {
	delay := deployedDuration(t, "--release-stop-delay", 15*time.Minute)
	if delay > maxE2EGrace {
		t.Fatalf("the controller runs with --release-stop-delay=%s, this test needs at most %s: add --release-stop-delay=1m to the controller's arguments in the overlay you deploy from before running the suite", delay, maxE2EGrace)
	}
	ns, ga := reservedAssignment(t, "ended-release")
	claim := ga.Status.ClaimName
	dep, labels := claimDeployment(t, ns, "ended-release", claim)
	first := runningPodOf(t, ns, labels, "")
	waitForAssignment(t, ga, 3*time.Minute, "the Deployment's pod listed as a consumer", func(g *v1alpha1.GPUReservation) bool {
		return slices.Contains(g.Status.Consumers, first.Name)
	})

	if err := k8sClient.Delete(opContext(t), ga.DeepCopy()); err != nil {
		t.Fatalf("release the reservation: %v", err)
	}
	waiting := waitForAssignment(t, ga, time.Minute, "Releasing with a published stop date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReleasing && g.Status.PodsStopAt != nil &&
			condition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse)
	})
	stop := waiting.Status.PodsStopAt.Time
	waitForEndedDenial(t, ns, claim, ga.Name)
	scale := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":2}}`))
	if err := k8sClient.Patch(opContext(t), dep.DeepCopy(), scale); err != nil {
		t.Fatalf("scale the Deployment to 2: %v", err)
	}
	waitForFailedCreate(t, ns, ga.Name)

	// A new reservation in the same namespace: a pod on its claim starts.
	fresh := newAssignment(ns, "e2e-new")
	createAssignment(t, fresh)
	fresh = waitForAssignment(t, fresh, 3*time.Minute, "the new reservation Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ClaimName != ""
	})
	bare := consumerPod(ns, "on-new-claim", fresh.Status.ClaimName)
	if err := k8sClient.Create(opContext(t), bare); err != nil {
		t.Fatalf("create a pod on the new reservation's claim: %v", err)
	}
	poll(t, 3*time.Minute, "the pod on the new claim Running", func(ctx context.Context) (bool, string) {
		var p corev1.Pod
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bare), &p)
		return err == nil && p.Status.Phase == corev1.PodRunning, fmt.Sprintf("%v %s", err, p.Status.Phase)
	})

	// Until the stop date the Deployment's pod runs on, and no other is made.
	keepsRunning(t, first, labels, stop.Add(-3*time.Second))
	poll(t, time.Until(stop)+3*time.Minute, "pod, claim and released reservation gone", func(ctx context.Context) (bool, string) {
		perr := k8sClient.Get(ctx, client.ObjectKeyFromObject(&first), &corev1.Pod{})
		cerr := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: claim}, &resourcev1.ResourceClaim{})
		gerr := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
		return apierrors.IsNotFound(perr) && apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr),
			fmt.Sprintf("pod: %v, claim: %v, reservation: %v", perr, cerr, gerr)
	})

	// The Deployment pointed at the new claim runs again.
	deletePodAndWait(t, bare)
	repoint := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(
		`{"spec":{"replicas":1,"template":{"spec":{"resourceClaims":[{"name":"gpu","resourceClaimName":%q}]}}}}`, fresh.Status.ClaimName)))
	if err := k8sClient.Patch(opContext(t), dep.DeepCopy(), repoint); err != nil {
		t.Fatalf("point the Deployment at claim %s: %v", fresh.Status.ClaimName, err)
	}
	next := runningPodOf(t, ns, labels, first.UID)
	if got := ptr.Deref(next.Spec.ResourceClaims[0].ResourceClaimName, ""); got != fresh.Status.ClaimName {
		t.Errorf("pod %s uses claim %q, want %s", next.Name, got, fresh.Status.ClaimName)
	}
}
