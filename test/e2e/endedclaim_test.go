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
// cleanup, registered earlier). mutate changes the pod template's spec.
func claimDeployment(t *testing.T, ns, name, claim string, mutate ...func(*corev1.PodSpec)) (*appsv1.Deployment, map[string]string) {
	t.Helper()
	labels := map[string]string{"app": name}
	template := consumerPod(ns, "", claim)
	template.Labels["app"] = name
	for _, m := range mutate {
		m(&template.Spec)
	}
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
		checkRunning(t, pod, labels)
		time.Sleep(pollInterval)
	}
}

// checkRunning checks once that pod runs on unchanged and is the only pod
// with labels.
func checkRunning(t *testing.T, pod corev1.Pod, labels map[string]string) {
	t.Helper()
	var pods corev1.PodList
	if err := k8sClient.List(opContext(t), &pods, client.InNamespace(pod.Namespace), client.MatchingLabels(labels)); err != nil {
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

// waitForFailedCreate waits, at most timeout, for a FailedCreate event of
// a ReplicaSet in ns whose message carries the refusal of
// gpureservation-ended-claim. The ReplicaSets with labels are poked first,
// so a backoff after earlier refusals does not delay the attempt.
func waitForFailedCreate(t *testing.T, ns string, labels map[string]string, reservation string, timeout time.Duration) {
	t.Helper()
	pokeReplicaSets(t, ns, labels)
	poll(t, timeout, "FailedCreate on the ReplicaSet with the refusal", func(ctx context.Context) (bool, string) {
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

// mustSetDuration sets the reservation's spec.duration (setDuration) or
// fails the test.
func mustSetDuration(t *testing.T, ga *v1alpha1.GPUReservation, d time.Duration) {
	t.Helper()
	if err := setDuration(opContext(t), k8sClient, ga, d); err != nil {
		t.Fatalf("set the duration of %s to %s: %v", ga.Name, d, err)
	}
}

// podStoppedEvents counts the PodStopped events of the pod.
func podStoppedEvents(t *testing.T, pod *corev1.Pod) int {
	t.Helper()
	var events corev1.EventList
	if err := k8sClient.List(opContext(t), &events, client.InNamespace(pod.Namespace)); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range events.Items {
		if e.InvolvedObject.UID == pod.UID && e.Reason == "PodStopped" {
			n += max(int(e.Count), 1)
		}
	}
	return n
}

// TestEndedReservationRenewal: a reservation used by a Deployment, extended
// before its expiry, stays Reserved and admits new pods; expired, it
// refuses them; renewed before its deletion date, it is Reserved again,
// admits them again and the Deployment has a Running pod.
func TestEndedReservationRenewal(t *testing.T) {
	ns, ga := reservedAssignment(t, "ended-renew")
	claim := ga.Status.ClaimName
	_, labels := claimDeployment(t, ns, "ended-renew", claim)
	runningPodOf(t, ns, labels, "")
	newPod := func(ctx context.Context) error {
		return k8sClient.Create(ctx, consumerPod(ns, "late", claim), client.DryRunAll)
	}

	mustSetDuration(t, ga, 2*time.Hour)
	want := ga.CreationTimestamp.Add(2 * time.Hour)
	waitForAssignment(t, ga, time.Minute, "extended, still Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(want)
	})
	if err := newPod(opContext(t)); err != nil {
		t.Errorf("a new pod on the claim of the extended reservation: %v, want admitted", err)
	}

	mustSetDuration(t, ga, time.Second)
	waitForAssignment(t, ga, time.Minute, "Expired", func(g *v1alpha1.GPUReservation) bool { return g.Status.Phase == v1alpha1.PhaseExpired })
	waitForEndedDenial(t, ns, claim, ga.Name)

	mustSetDuration(t, ga, time.Hour)
	waitForAssignment(t, ga, time.Minute, "renewed to Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.DeletionTimestamp == nil
	})
	poll(t, 30*time.Second, "a new pod on the renewed claim admitted", func(ctx context.Context) (bool, string) {
		err := newPod(ctx)
		return err == nil, fmt.Sprint(err)
	})
	// With a short --expiry-stop-delay its pod may have been stopped
	// meanwhile; the ReplicaSet makes it again at once.
	pokeReplicaSets(t, ns, labels)
	runningPodOf(t, ns, labels, "")
}

// TestEndedReservationReclaim: Reclaim now (the mark, then the delete, as
// the portal does) behaves like a release whose stop date is now: a new
// pod on the claim is refused, the Deployment's pod is stopped at once,
// its replacement is refused (FailedCreate) and no pod is made while the
// reservation is being released; then the claim and the reservation go.
func TestEndedReservationReclaim(t *testing.T) {
	ns, ga := reservedAssignment(t, "ended-reclaim")
	claim := ga.Status.ClaimName
	// sh as PID 1 ignores SIGTERM: the pod takes its grace period to stop,
	// the time to watch the reservation while it is released.
	_, labels := claimDeployment(t, ns, "ended-reclaim", claim, func(s *corev1.PodSpec) { s.TerminationGracePeriodSeconds = ptr.To[int64](30) })
	first := runningPodOf(t, ns, labels, "")
	waitForAssignment(t, ga, 3*time.Minute, "the Deployment's pod listed as a consumer", func(g *v1alpha1.GPUReservation) bool {
		return slices.Contains(g.Status.Consumers, first.Name)
	})

	var cur v1alpha1.GPUReservation
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(ga), &cur); err != nil {
		t.Fatal(err)
	}
	before := cur.DeepCopy()
	metav1.SetMetaDataAnnotation(&cur.ObjectMeta, v1alpha1.AnnotationReclaim,
		fmt.Sprintf(`{"at":%q,"reason":"e2e ended claim"}`, time.Now().UTC().Format(time.RFC3339)))
	if err := k8sClient.Patch(opContext(t), &cur, client.MergeFrom(before)); err != nil {
		t.Fatalf("mark the reservation for Reclaim now: %v", err)
	}
	reclaimed := time.Now()
	if err := k8sClient.Delete(opContext(t), &cur); err != nil {
		t.Fatalf("delete the reservation: %v", err)
	}
	waitForEndedDenial(t, ns, claim, ga.Name)
	poll(t, time.Minute, "the Deployment's pod stopping", func(ctx context.Context) (bool, string) {
		var p corev1.Pod
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&first), &p)
		return apierrors.IsNotFound(err) || (err == nil && p.DeletionTimestamp != nil), fmt.Sprint(err)
	})
	if late := time.Since(reclaimed); late > 45*time.Second {
		t.Errorf("the pod was stopped %s after Reclaim now, want at once", late)
	}
	waitForFailedCreate(t, ns, labels, ga.Name, time.Minute)
	// No pod is made while the reservation is being released.
	poll(t, 3*time.Minute, "claim and reservation gone, no new pod meanwhile", func(ctx context.Context) (bool, string) {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels(labels)); err != nil {
			return false, err.Error()
		}
		cerr := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: claim}, &resourcev1.ResourceClaim{})
		gerr := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
		gone := apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr)
		for _, p := range pods.Items {
			if p.UID != first.UID && !gone {
				t.Fatalf("pod %s was created while reservation %s was being reclaimed", p.Name, ga.Name)
			}
		}
		return gone, fmt.Sprintf("claim: %v, reservation: %v", cerr, gerr)
	})
	if n := podStoppedEvents(t, &first); n != 1 {
		t.Errorf("%d PodStopped events on pod %s, want 1", n, first.Name)
	}
}
