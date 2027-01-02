//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"regexp"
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
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// deviceLine matches the environment a DRA driver injects for a device, for
// example GPU_DEVICE_0=gpu-0-partition-0.
var deviceLine = regexp.MustCompile(`(?m)^GPU_DEVICE_[A-Za-z0-9_]*=.*$`)

// printDevices is the shell command with which a test pod writes the devices it
// sees to its log: the environment of the simulated driver, or what the real
// driver's own tool lists. The tool is not in consumerImage: the real driver
// puts it into a container that has a device. Where it does not, the log says
// "command not found", no device is read and the scenario fails with that log.
func printDevices() string {
	if card.real {
		return "nvidia-smi -L"
	}
	return "env | grep -E '^(GPU_DEVICE|DRA_)'"
}

// deviceMark is how the reservation's device shows in the log of its pod: its
// name on the simulated driver, its UUID as the driver publishes it on a real
// card.
func deviceMark(t *testing.T, ga *v1alpha1.GPUReservation) string {
	t.Helper()
	if !card.real {
		return ga.Status.Device
	}
	var list resourcev1.ResourceSliceList
	if err := k8sClient.List(opContext(t), &list); err != nil {
		t.Fatalf("list resource slices: %v", err)
	}
	for _, s := range list.Items {
		if s.Spec.Driver != card.first.driver || s.Spec.Pool.Name != ga.Status.ResourcePool {
			continue
		}
		for _, d := range s.Spec.Devices {
			if uuid := deviceText(d, s.Spec.Driver, "uuid"); d.Name == ga.Status.Device && uuid != "" {
				return uuid
			}
		}
	}
	t.Fatalf("the driver %s publishes no uuid for device %s of %s: what a pod sees cannot be compared with it",
		card.first.driver, ga.Status.Device, ga.Status.ResourcePool)
	return ""
}

// deviceLines returns the devices a log shows, sorted: its GPU_DEVICE_* lines,
// or the UUIDs on a real card.
func deviceLines(log string) []string {
	if card.real {
		return gpuUUIDs(log)
	}
	lines := deviceLine.FindAllString(log, -1)
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], "\r")
	}
	slices.Sort(lines)
	return lines
}

// showsDevice reports whether the log has a GPU_DEVICE_* line for the device
// with the mark (deviceMark). On a real card the pod must see that device and
// no other.
func showsDevice(log, mark string) bool {
	if card.real {
		return slices.Equal(deviceLines(log), []string{mark})
	}
	for _, l := range deviceLines(log) {
		if strings.HasSuffix(l, "="+mark) {
			return true
		}
	}
	return false
}

func podLog(ctx context.Context, cs kubernetes.Interface, ns, name string, previous bool) (string, error) {
	raw, err := cs.CoreV1().Pods(ns).GetLogs(name, &corev1.PodLogOptions{Previous: previous}).DoRaw(ctx)
	return string(raw), err
}

func opContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// reservedAssignment creates an assignment in a new namespace with a team and
// waits until it is Reserved with a device.
func reservedAssignment(t *testing.T, prefix string) (string, *v1alpha1.GPUReservation) {
	t.Helper()
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, prefix)
	joinTeam(t, ns)
	ga := newAssignment(ns, "e2e")
	createAssignment(t, ga)
	got := waitForAssignment(t, ga, 3*time.Minute, "phase Reserved with claim and device", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ClaimName != "" && g.Status.Device != ""
	})
	t.Logf("assignment reserved claim %s, device %s", got.Status.ClaimName, got.Status.Device)
	return ns, got
}

func getClaim(t *testing.T, ns, name string) *resourcev1.ResourceClaim {
	t.Helper()
	var claim resourcev1.ResourceClaim
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: ns, Name: name}, &claim); err != nil {
		t.Fatalf("get claim %s: %v", name, err)
	}
	return &claim
}

// allocatedDevice returns the first allocated device of a claim, "" if none.
func allocatedDevice(claim *resourcev1.ResourceClaim) string {
	if claim.Status.Allocation == nil || len(claim.Status.Allocation.Devices.Results) == 0 {
		return ""
	}
	r := claim.Status.Allocation.Devices.Results[0]
	return r.Pool + "/" + r.Device
}

func reservedForUID(claim *resourcev1.ResourceClaim, uid types.UID) bool {
	return slices.ContainsFunc(claim.Status.ReservedFor, func(r resourcev1.ResourceClaimConsumerReference) bool { return r.UID == uid })
}

// deletePodAndWait deletes a pod and waits until it is gone.
func deletePodAndWait(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	if err := k8sClient.Delete(opContext(t), pod); err != nil && !apierrors.IsNotFound(err) {
		t.Errorf("delete pod %s: %v", pod.Name, err)
		return
	}
	poll(t, 2*time.Minute, "pod "+pod.Name+" gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
}

// TestConsumerRestartKeepsDevice checks that a consumer container restarted
// by the kubelet gets the same device again, and that the restarts disturb
// neither the assignment nor the claim.
func TestConsumerRestartKeepsDevice(t *testing.T) {
	t.Parallel()
	ns, ga := reservedAssignment(t, "restart")
	claimName, mark := ga.Status.ClaimName, deviceMark(t, ga)
	allocBefore := allocatedDevice(getClaim(t, ns, claimName))

	pod := consumerPod(ns, "crasher", claimName)
	pod.Spec.RestartPolicy = corev1.RestartPolicyAlways
	pod.Spec.Containers[0].Command = []string{"sh", "-c", printDevices() + " ; exit 1"}
	if err := k8sClient.Create(opContext(t), pod); err != nil {
		t.Fatalf("create consumer pod: %v", err)
	}
	// Registered after the assignment's cleanup, so it runs first.
	t.Cleanup(func() { deletePodAndWait(t, pod) })

	cs := clientset(t)
	var firstRun []string
	var restarts int32
	samples := 0
	deadline := time.Now().Add(3 * time.Minute)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		var cur v1alpha1.GPUReservation
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &cur); err != nil {
			cancel()
			t.Fatalf("get assignment: %v", err)
		}
		samples++
		if cur.Status.Phase != v1alpha1.PhaseReserved || cur.Status.ClaimName != claimName {
			t.Errorf("sample %d: phase=%s claim=%s, want Reserved with claim %s", samples, cur.Status.Phase, cur.Status.ClaimName, claimName)
		}
		var p corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &p); err != nil {
			cancel()
			t.Fatalf("get consumer pod: %v", err)
		}
		pod.UID = p.UID
		if len(p.Status.ContainerStatuses) > 0 {
			restarts = p.Status.ContainerStatuses[0].RestartCount
			if firstRun == nil {
				// The first run is the current log before any restart, and
				// the previous log right after the first one.
				switch restarts {
				case 0:
					if log, err := podLog(ctx, cs, ns, pod.Name, false); err == nil && len(deviceLines(log)) > 0 {
						firstRun = deviceLines(log)
					}
				case 1:
					if log, err := podLog(ctx, cs, ns, pod.Name, true); err == nil && len(deviceLines(log)) > 0 {
						firstRun = deviceLines(log)
					}
				}
			}
		}
		cancel()
		if restarts >= 2 && firstRun != nil {
			break
		}
		if time.Now().After(deadline) {
			log, err := podLog(opContext(t), cs, ns, pod.Name, restarts > 0)
			t.Fatalf("restartCount >= 2 with the first run's log: not reached within 3m; restarts=%d firstRun=%v; pod %s; log %q (%v)%s",
				restarts, firstRun, podSeen(&p), log, err, namespaceEvents(t))
		}
		time.Sleep(5 * time.Second)
	}
	t.Logf("container restarted %d times, %d assignment samples, first run saw %v", restarts, samples, firstRun)

	var latest []string
	var latestLog string
	poll(t, time.Minute, "latest run's log shows the device", func(ctx context.Context) (bool, string) {
		log, err := podLog(ctx, cs, ns, pod.Name, false)
		if err != nil {
			return false, err.Error()
		}
		latest, latestLog = deviceLines(log), log
		return len(latest) > 0, log
	})
	if !slices.Equal(latest, firstRun) {
		t.Errorf("latest run saw %v, first run saw %v, want the same device", latest, firstRun)
	}
	if !showsDevice(latestLog, mark) {
		t.Errorf("latest run saw %v, want the assignment's device %s (%s)", latest, ga.Status.Device, mark)
	}

	claim := getClaim(t, ns, claimName)
	if got := allocatedDevice(claim); got != allocBefore {
		t.Errorf("claim allocation is %q, want it unchanged at %q", got, allocBefore)
	}
	if !reservedForUID(claim, pod.UID) {
		t.Errorf("claim reservedFor %v does not contain the pod's UID %s", claim.Status.ReservedFor, pod.UID)
	}

	deletePodAndWait(t, pod)
}

// TestDeploymentReplacesPodOnSameClaim checks that a Deployment's replacement
// pod gets the same device through the same claim, and that the claim follows
// the change of consumer without losing its allocation.
func TestDeploymentReplacesPodOnSameClaim(t *testing.T) {
	t.Parallel()
	ns, ga := reservedAssignment(t, "deploy")
	claimName, device, mark := ga.Status.ClaimName, ga.Status.Device, deviceMark(t, ga)
	allocBefore := allocatedDevice(getClaim(t, ns, claimName))

	labels := map[string]string{"app": "gpu-consumer"}
	template := consumerPod(ns, "", claimName)
	template.Labels["app"] = labels["app"]
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-consumer", Namespace: ns},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](1),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			// One claim cannot serve two pods of the rollout at once unless
			// shared; Recreate keeps it simple.
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: template.Labels},
				Spec:       template.Spec,
			},
		},
	}
	if err := k8sClient.Create(opContext(t), dep); err != nil {
		t.Fatalf("create deployment: %v", err)
	}
	// Registered after the assignment's cleanup, so it runs first.
	t.Cleanup(func() { scaleToZero(t, dep, labels) })

	cs := clientset(t)
	// runningPod waits for a Running pod of the Deployment that is not
	// excluded and whose log shows the device.
	runningPod := func(what string, exclude types.UID) corev1.Pod {
		var found corev1.Pod
		poll(t, 3*time.Minute, what, func(ctx context.Context) (bool, string) {
			var pods corev1.PodList
			if err := k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels(labels)); err != nil {
				return false, err.Error()
			}
			var seen []string
			for _, p := range pods.Items {
				seen = append(seen, fmt.Sprintf("%s(%s) %s", p.Name, p.UID, podSeen(&p)))
				if p.UID == exclude || p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning {
					continue
				}
				log, err := podLog(ctx, cs, ns, p.Name, false)
				if err != nil || !showsDevice(log, mark) {
					seen = append(seen, fmt.Sprintf("log of %s: %q err=%v", p.Name, log, err))
					continue
				}
				found = p
				return true, ""
			}
			return false, strings.Join(seen, "; ")
		})
		return found
	}

	first := runningPod("deployment pod Running with the device", "")
	t.Logf("first pod %s (%s) sees device %s", first.Name, first.UID, device)

	if err := k8sClient.Delete(opContext(t), &first, client.GracePeriodSeconds(0), client.Preconditions{UID: &first.UID}); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("force-delete pod %s: %v", first.Name, err)
	}
	second := runningPod("replacement pod Running with the same device", first.UID)
	t.Logf("replacement pod %s (%s) sees device %s", second.Name, second.UID, device)

	got := waitForAssignment(t, ga, 90*time.Second, "reservedFor and consumers list the replacement pod", func(g *v1alpha1.GPUReservation) bool {
		return slices.Contains(g.Status.Consumers, second.Name)
	})
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.ClaimName != claimName || got.Status.Device != device {
		t.Errorf("after the replacement: phase=%s claim=%s device=%s, want Reserved with claim %s and device %s",
			got.Status.Phase, got.Status.ClaimName, got.Status.Device, claimName, device)
	}
	poll(t, 90*time.Second, "claim reservedFor contains the replacement pod", func(ctx context.Context) (bool, string) {
		var claim resourcev1.ResourceClaim
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: claimName}, &claim); err != nil {
			return false, err.Error()
		}
		return reservedForUID(&claim, second.UID), fmt.Sprintf("reservedFor=%v", claim.Status.ReservedFor)
	})
	claim := getClaim(t, ns, claimName)
	if got := allocatedDevice(claim); got != allocBefore {
		t.Errorf("claim allocation is %q, want it unchanged at %q", got, allocBefore)
	}

	// The resourceclaim controller drops the old pod's entry; report, do not
	// fail, if it is slow.
	oldGone := false
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(pollInterval) {
		if c := getClaim(t, ns, claimName); !reservedForUID(c, first.UID) {
			oldGone = true
			break
		}
	}
	if oldGone {
		t.Logf("old pod %s left reservedFor", first.UID)
	} else {
		t.Logf("INFO: old pod %s is still in reservedFor after 90s", first.UID)
	}

	scaleToZero(t, dep, labels)
	deleteAssignment(t, ga)
	poll(t, 2*time.Minute, "claim and assignment gone", func(ctx context.Context) (bool, string) {
		cerr := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: claimName}, &resourcev1.ResourceClaim{})
		gerr := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, assignment: %v", cerr, gerr)
	})
}

// scaleToZero scales the Deployment to no replicas and waits until its pods
// are gone, so the claim has no consumer left.
func scaleToZero(t *testing.T, dep *appsv1.Deployment, labels map[string]string) {
	t.Helper()
	patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":0}}`))
	if err := k8sClient.Patch(opContext(t), dep.DeepCopy(), patch); err != nil {
		if !apierrors.IsNotFound(err) {
			t.Errorf("scale deployment %s to 0: %v", dep.Name, err)
		}
		return
	}
	poll(t, 2*time.Minute, "deployment pods gone", func(ctx context.Context) (bool, string) {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(dep.Namespace), client.MatchingLabels(labels)); err != nil {
			return false, err.Error()
		}
		return len(pods.Items) == 0, fmt.Sprintf("%d pods left", len(pods.Items))
	})
}
