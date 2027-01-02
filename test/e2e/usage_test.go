//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// simActivity is the ConfigMap the simulated activity source reads
// (deploy/components/sim-activity).
const simActivity = "opengpuaas-sim-activity"

// usageWait bounds the wait for the controller to read the simulated
// activity (every 10s in the development component) and write the status.
const usageWait = 2 * time.Minute

// controllerArg returns the value of a --name= argument of the installed
// controller, and whether it is set.
func controllerArg(t *testing.T, name string) (string, bool) {
	t.Helper()
	var dep appsv1.Deployment
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: policyNamespace, Name: controllerDeployment}, &dep); err != nil {
		t.Fatalf("read the controller Deployment %s/%s: %v", policyNamespace, controllerDeployment, err)
	}
	for _, c := range dep.Spec.Template.Spec.Containers {
		for _, a := range c.Args {
			if v, ok := strings.CutPrefix(a, "--"+name+"="); ok {
				return v, true
			}
		}
	}
	return "", false
}

// requireActivitySource fails the test unless the controller reads the use
// these scenarios make: the simulated source, as a development overlay that
// includes deploy/components/sim-activity deploys it, or on a real card the
// NVIDIA exporter through Prometheus. It returns the times to work with.
func requireActivitySource(t *testing.T) usageSettings {
	t.Helper()
	want, component := "simulated", "sim-activity"
	if card.real {
		want, component = "prometheus", "activity-prometheus"
	}
	if v, _ := controllerArg(t, "activity-source"); v != want {
		t.Fatalf("the controller runs with --activity-source=%q, this test needs %s: include deploy/components/%s in the overlay you deploy from before running the suite", v, want, component)
	}
	interval := controller.DefaultActivityInterval
	if v, set := controllerArg(t, "activity-interval"); set {
		d, err := time.ParseDuration(v)
		if err != nil {
			t.Fatalf("the controller's --activity-interval: %v", err)
		}
		interval = d
	}
	set, err := readUsageSettings(os.Getenv, card.real, interval)
	if err != nil {
		t.Fatalf("the settings of use and idle: %v", err)
	}
	return set
}

// requireMeasuredSlice fails the test on a real card whose asked slice the
// product cannot measure.
func requireMeasuredSlice(t *testing.T) {
	t.Helper()
	if !card.real {
		return
	}
	if err := card.first.measured(); err != nil {
		t.Fatal(err)
	}
}

// requireWrittenFigures fails the test on a real card, where no figure is ever
// written by hand.
func requireWrittenFigures(t *testing.T) {
	t.Helper()
	if card.real {
		t.Fatalf("%s=1: this test writes the GPU's figures by hand, it is no proof on a real card: leave it out there", realCardEnv)
	}
}

// deviceUse is the use of one reservation's device, as a scenario makes it: in
// the simulated source, or on a real card by a load in the pod that holds the
// slice.
type deviceUse struct {
	ga             *v1alpha1.GPUReservation
	uuid, instance string      // simulated
	pod            *corev1.Pod // real: runs loadScript
	labels         string      // real: the device in the exporter's series
	started        time.Time   // real: the cluster's time when the load was asked for
	stopped        time.Time   // real: the cluster's time when the load was told to stop
}

// useOf is the use of ga's device. In the simulated source the device reads
// unknown until busy or idle. On a real card it starts the pod, sees it
// Running and waits until the exporter has read the device without use for
// longer than the product looks back, so no load of an earlier scenario counts.
func useOf(t *testing.T, ga *v1alpha1.GPUReservation) *deviceUse {
	t.Helper()
	u := &deviceUse{ga: ga}
	if !card.real {
		u.uuid, u.instance = simDevice(t, ga)
		return u
	}
	requireMeasuredSlice(t)
	u.labels = exporterLabels(t, ga)
	u.pod = startLoadPod(t, ga)
	u.waitExporter(t, requireActivitySource(t).lookback, "the device without use", func(r exporterRead) bool {
		return r.samples >= 2 && r.percent < usage.ActivePercent
	})
	return u
}

// busy has the device used. On a real card it returns once the exporter sees
// the load.
func (u *deviceUse) busy(t *testing.T) {
	t.Helper()
	if !card.real {
		setSimDevice(t, u.uuid, u.instance, simSeries(u.uuid, u.instance, 0.5, 1024))
		return
	}
	u.started = clusterNow(t)
	podShell(t, u.pod, "rm -f /tmp/load-failed; : > /tmp/load; i=0; until [ -e /tmp/load-on ]; do [ $i -lt 20 ] || exit 1; i=$((i+1)); sleep 1; done")
	u.seenBusy(t)
}

// seenBusy fails unless the exporter shows the load now and no loop failed.
func (u *deviceUse) seenBusy(t *testing.T) {
	t.Helper()
	u.waitExporter(t, time.Minute, "the load", func(r exporterRead) bool { return r.percent >= usage.ActivePercent })
	podShell(t, u.pod, "[ ! -e /tmp/load-failed ] || { cat /tmp/load-failed; exit 1; }")
}

// idle has the device unused. On a real card it returns once the last loop of
// the load has ended and the exporter sees no use.
func (u *deviceUse) idle(t *testing.T) {
	t.Helper()
	if !card.real {
		setSimDevice(t, u.uuid, u.instance, simSeries(u.uuid, u.instance, 0, 0))
		return
	}
	u.stopped = clusterNow(t)
	podShell(t, u.pod, "rm -f /tmp/load; i=0; while [ -e /tmp/load-on ]; do [ $i -lt 20 ] || exit 1; i=$((i+1)); sleep 1; done")
	u.waitExporter(t, 45*time.Second, "the end of the load", func(r exporterRead) bool { return r.percent < usage.ActivePercent })
}

// holder is the running pod on the reservation: the pod of the load on a real
// card, else a consumer pod made here.
func (u *deviceUse) holder(t *testing.T) *corev1.Pod {
	t.Helper()
	if u.pod != nil {
		return u.pod
	}
	pod := consumerPod(u.ga.Namespace, "user", u.ga.Status.ClaimName)
	startPod(t, pod)
	return pod
}

// exporter asks the exporter for the device's figures over the last time,
// beside the product and with a token of its own. On a real card a querier
// that cannot be asked fails the test: thanosQuery alone would skip it.
func (u *deviceUse) exporter(t *testing.T, over time.Duration) func() (exporterRead, error) {
	t.Helper()
	ask := realQuery(t, exporterQuery(u.labels, over))
	return func() (exporterRead, error) {
		res, err := ask()
		if err != nil {
			return exporterRead{}, err
		}
		names, values := make([]string, 0, 3), make([][]any, 0, 3)
		for _, r := range res.Data.Result {
			names, values = append(names, r.Metric["what"]), append(values, r.Value)
		}
		return exporterFigures(names, values)
	}
}

func (u *deviceUse) waitExporter(t *testing.T, over time.Duration, what string, check func(exporterRead) bool) {
	t.Helper()
	ask := u.exporter(t, over)
	// The exporter reads the card, and Prometheus the exporter, every half
	// minute at most.
	poll(t, over+2*time.Minute, "the exporter shows "+what, func(context.Context) (bool, string) {
		r, err := ask()
		if err != nil {
			return false, err.Error()
		}
		return check(r), fmt.Sprintf("%+v over %s", r, over)
	})
}

// realQuery is thanosQuery for a real card: a skip there becomes a failure.
func realQuery(t *testing.T, query string) func() (thanosResult, error) {
	t.Helper()
	asked := false
	t.Cleanup(func() {
		if !asked {
			t.Error("the exporter's figures could not be asked for: without them nothing is proven on a real card")
		}
	})
	ask := thanosQuery(t, query)
	asked = true
	return ask
}

// exporterLabels name ga's device in the exporter's series.
func exporterLabels(t *testing.T, ga *v1alpha1.GPUReservation) string {
	t.Helper()
	claim := getClaim(t, ga.Namespace, ga.Status.ClaimName)
	if claim.Status.Allocation == nil || len(claim.Status.Allocation.Devices.Results) != 1 {
		t.Fatalf("claim %s does not hold one device: %+v", claim.Name, claim.Status.Allocation)
	}
	res := claim.Status.Allocation.Devices.Results[0]
	var published resourcev1.ResourceSliceList
	if err := k8sClient.List(opContext(t), &published); err != nil {
		t.Fatalf("list resource slices: %v", err)
	}
	for _, s := range published.Items {
		if s.Spec.Driver != res.Driver || s.Spec.Pool.Name != res.Pool {
			continue
		}
		for _, d := range s.Spec.Devices {
			if d.Name != res.Device {
				continue
			}
			labels, err := deviceSeries(d, res.Driver)
			if err != nil {
				t.Fatal(err)
			}
			return labels
		}
	}
	t.Fatalf("no slice lists the device %s/%s", res.Pool, res.Device)
	return ""
}

// startLoadPod starts the pod that holds ga's slice and runs the load when
// asked.
func startLoadPod(t *testing.T, ga *v1alpha1.GPUReservation) *corev1.Pod {
	t.Helper()
	pod := consumerPod(ga.Namespace, "user", ga.Status.ClaimName)
	makeLoadPod(pod, requireActivitySource(t).loadImage)
	startPod(t, pod)
	return pod
}

// startPod creates the pod and waits until it runs; pod is then the one of the
// cluster. The time covers the first pull of the load's image.
func startPod(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	if err := k8sClient.Create(opContext(t), pod); err != nil {
		t.Fatalf("create pod %s: %v", pod.Name, err)
	}
	poll(t, 5*time.Minute, "pod "+pod.Name+" Running", func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
			return false, err.Error()
		}
		return pod.Status.Phase == corev1.PodRunning, podSeen(pod)
	})
}

// stillRunning fails unless the pod is the one that was started and never
// stopped.
func stillRunning(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	var cur corev1.Pod
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(pod), &cur); err != nil {
		t.Fatalf("read pod %s: %v", pod.Name, err)
	}
	restarted := slices.ContainsFunc(cur.Status.ContainerStatuses, func(s corev1.ContainerStatus) bool { return s.RestartCount > 0 })
	if cur.UID != pod.UID || cur.DeletionTimestamp != nil || cur.Status.Phase != corev1.PodRunning || restarted {
		t.Fatalf("pod %s (uid %s, was %s) no longer runs as it was started: %s", pod.Name, cur.UID, pod.UID, podSeen(&cur))
	}
}

// podShell runs a shell command in the pod and fails the test when it fails.
func podShell(t *testing.T, pod *corev1.Pod, script string) {
	t.Helper()
	out, err := exec.CommandContext(opContext(t), ocBinary(t), "-n", pod.Namespace, "exec", pod.Name, "--", "sh", "-c", script).CombinedOutput()
	if err != nil {
		t.Fatalf("in pod %s, %q: %v: %s", pod.Name, script, err, out)
	}
}

// simDevice is the monitoring identity of the reservation's device: the
// controller's own join (usage.DevicesOf) over the claim's allocation and the
// ResourceSlices, with the attributes the installed controller is given.
func simDevice(t *testing.T, ga *v1alpha1.GPUReservation) (uuid, instance string) {
	t.Helper()
	claim := getClaim(t, ga.Namespace, ga.Status.ClaimName)
	if claim.Status.Allocation == nil {
		t.Fatalf("claim %s has no allocated device", claim.Name)
	}
	var slices resourcev1.ResourceSliceList
	if err := k8sClient.List(opContext(t), &slices); err != nil {
		t.Fatalf("list resource slices: %v", err)
	}
	uuidAttrs, set := controllerArg(t, "activity-uuid-attributes")
	if !set {
		uuidAttrs = controller.DefaultActivityUUIDAttributes
	}
	instanceAttr, _ := controllerArg(t, "activity-instance-attribute")
	a := usage.Attributes{UUID: controller.SplitList(uuidAttrs), Instance: instanceAttr}
	devs, ok := usage.DevicesOf(claim.Status.Allocation.Devices.Results, usage.IndexDevices(slices.Items), a)
	if !ok || len(devs) != 1 {
		t.Fatalf("claim %s: devices %v (%v) with attributes %+v, want one named device", claim.Name, devs, ok, a)
	}
	return devs[0].UUID, devs[0].Instance
}

// simSeries is the simulated activity of one device: activity as a ratio
// and memory in MiB.
func simSeries(uuid, instance string, ratio float64, mib int) string {
	labels := fmt.Sprintf(`UUID=%q,GPU_I_ID=%q`, uuid, instance)
	return fmt.Sprintf("DCGM_FI_PROF_GR_ENGINE_ACTIVE{%s} %g\nDCGM_FI_DEV_FB_USED{%s} %d\n", labels, ratio, labels, mib)
}

// setSimActivity writes the simulated activity, creating the ConfigMap when
// it is missing, and restores what it held when the test ends.
func setSimActivity(t *testing.T, series, unlisted string) {
	t.Helper()
	requireWrittenFigures(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	key := client.ObjectKey{Namespace: policyNamespace, Name: simActivity}
	var cm corev1.ConfigMap
	err := k8sClient.Get(ctx, key, &cm)
	switch {
	case apierrors.IsNotFound(err):
		cm = corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
		cm.Data = map[string]string{"series": series, "unlisted": unlisted}
		if err := k8sClient.Create(ctx, &cm); err != nil {
			t.Fatalf("create %s: %v", simActivity, err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := k8sClient.Delete(ctx, &cm); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete %s: %v", simActivity, err)
			}
		})
		return
	case err != nil:
		t.Fatalf("read %s: %v", simActivity, err)
	}
	old := maps.Clone(cm.Data)
	cm.Data = map[string]string{"series": series, "unlisted": unlisted}
	if err := k8sClient.Update(ctx, &cm); err != nil {
		t.Fatalf("write %s: %v", simActivity, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var cur corev1.ConfigMap
		if err := k8sClient.Get(ctx, key, &cur); err != nil {
			t.Errorf("read %s to restore it: %v", simActivity, err)
			return
		}
		cur.Data = old
		if err := k8sClient.Update(ctx, &cur); err != nil {
			t.Errorf("restore %s: %v", simActivity, err)
		}
	})
}

// idleIs reports whether the reservation's Idle condition has the status and reason.
func idleIs(g *v1alpha1.GPUReservation, status metav1.ConditionStatus, reason string) bool {
	c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionIdle)
	return c != nil && c.Status == status && c.Reason == reason
}

// TestUsageFigures: a reservation of the pool's largest size (a whole card)
// whose device the simulated source reports at 35 % and 9 GiB gets peak and
// average activity and peak memory in status.usage, and the hint names the
// smallest size the pool publishes that holds 9 GiB. The pool is the first
// that publishes two sizes: pool A (20Gi, 80Gi) on dynamic MIG, pool B
// (40Gi, 80Gi) on static MIG, where pool A is cut in 20Gi slices only. On a
// real card: realUsageFigures.
func TestUsageFigures(t *testing.T) {
	set := requireActivitySource(t)
	requireAssignmentAPI(t)
	if card.real {
		realUsageFigures(t, set)
		return
	}
	var pool string
	var sizes []resource.Quantity
	for _, p := range deployedPools(t) {
		var gp v1alpha1.GPUPool
		if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: p}, &gp); err != nil {
			t.Fatalf("read GPUPool %s: %v", p, err)
		}
		if len(gp.Status.Sizes) >= 2 {
			pool, sizes = p, gp.Status.Sizes
			break
		}
	}
	if pool == "" {
		t.Fatalf("no pool publishes two sizes, this test needs one (the simulated driver's pool A: 20Gi and 80Gi, or pool B on static MIG)")
	}
	largest := sizes[len(sizes)-1]
	peak := resource.MustParse("9Gi")
	var want resource.Quantity
	for _, s := range sizes {
		if s.Cmp(peak) >= 0 {
			want = s
			break
		}
	}
	if want.Cmp(largest) >= 0 {
		t.Fatalf("pool %s sizes %v have no size between 9Gi and the largest", pool, sizes)
	}

	ns := newTestNamespace(t, "usage")
	joinTeam(t, ns)
	ga := newAssignment(ns, "e2e")
	ga.Spec.Pool, ga.Spec.Memory = pool, &largest
	createAssignment(t, ga)
	got := waitForAssignment(t, ga, 3*time.Minute, "phase Reserved with a device", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Device != ""
	})
	uuid, instance := simDevice(t, got)
	t.Logf("device %s: UUID %q, instance %q", got.Status.Device, uuid, instance)
	setSimActivity(t, simSeries(uuid, instance, 0.35, 9216), "unknown")

	got = waitForAssignment(t, ga, usageWait, "status.usage with peak 35, average above 0, peak memory 9Gi and the hint", func(g *v1alpha1.GPUReservation) bool {
		u := g.Status.Usage
		return u != nil && u.PeakGPUPercent != nil && *u.PeakGPUPercent == 35 &&
			u.AverageGPUPercent != nil && *u.AverageGPUPercent > 0 &&
			u.PeakMemory != nil && u.PeakMemory.Cmp(peak) == 0 &&
			u.SuggestedSize != nil && u.SuggestedSize.Cmp(want) == 0 &&
			idleIs(g, metav1.ConditionFalse, v1alpha1.ReasonActive)
	})
	t.Logf("usage %+v, suggested %s for %s", *got.Status.Usage, got.Status.Usage.SuggestedSize.String(), largest.String())
}

// realUsageFigures is TestUsageFigures on a real card. To be honest proof it
// must see the exporter itself read the load while it runs, and the product's
// peak use, peak memory and hint agree with what the exporter read, not with a
// figure known beforehand.
func realUsageFigures(t *testing.T, set usageSettings) {
	began := time.Now()
	_, ga := reservedAssignment(t, "usage")
	u := useOf(t, ga)
	loaded := time.Now()
	u.busy(t)
	waitForAssignment(t, ga, set.wait, "Idle False (Active) during the load", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionFalse, v1alpha1.ReasonActive) && g.Status.Usage != nil && g.Status.Usage.LastActivity != nil
	})
	// Long enough for an average above 0 beside the quiet minutes before.
	time.Sleep(set.wait)
	stillRunning(t, u.pod)
	u.idle(t)
	during, err := u.exporter(t, time.Since(loaded))()
	if err != nil {
		t.Fatalf("the exporter during the load: %v", err)
	}
	all, err := u.exporter(t, time.Since(began)+2*time.Minute)()
	if err != nil {
		t.Fatalf("the exporter since the reservation: %v", err)
	}
	t.Logf("the exporter during the load: %+v, in all: %+v", during, all)
	poll(t, set.wait, "the product's figures agree with the exporter's", func(ctx context.Context) (bool, string) {
		var g v1alpha1.GPUReservation
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &g); err != nil {
			return false, err.Error()
		}
		if err := judgeFigures(g.Status.Usage, during, all, card.first.slice, card.first.sizeList()); err != nil {
			return false, err.Error()
		}
		return true, ""
	})
}

// TestIdleFlag: with the idle threshold at 1m (the params key idleThreshold,
// restored afterwards), a reservation whose device reads 0 % is flagged idle,
// and activity clears the flag. On a real card the threshold is the setting's,
// and to be honest proof the 0 % is the exporter's for a slice with a running
// pod, and the activity a load in that same pod.
func TestIdleFlag(t *testing.T) {
	set := requireActivitySource(t)
	setParam(t, usage.ParamIdleThreshold, set.threshold.String())
	ns, ga := reservedAssignment(t, "idle")
	u := useOf(t, ga)
	u.idle(t)

	idle := waitForAssignment(t, ga, set.threshold+set.judged, "Idle True (NoActivity) with idleSince", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) && g.Status.Usage != nil && g.Status.Usage.IdleSince != nil
	})
	t.Logf("idle since %s in %s", idle.Status.Usage.IdleSince, ns)
	if idle.Status.Phase != v1alpha1.PhaseReserved {
		t.Errorf("phase %s after the idle flag, want Reserved: the flag releases nothing", idle.Status.Phase)
	}

	u.busy(t)
	waitForAssignment(t, ga, set.wait, "Idle False (Active) on activity", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionFalse, v1alpha1.ReasonActive) && g.Status.Usage != nil &&
			g.Status.Usage.IdleSince == nil && g.Status.Usage.LastActivity != nil
	})
	if u.pod != nil {
		stillRunning(t, u.pod)
	}
}

// TestUsageUnknown: a device the simulated source does not list, with
// unlisted devices unknown, makes the reservation's usage unknown: Idle
// Unknown (SourceUnavailable) with unknownSince, never idle. On a real card:
// realUsageUnknown.
func TestUsageUnknown(t *testing.T) {
	if set := requireActivitySource(t); card.real {
		realUsageUnknown(t, set)
		return
	}
	setSimActivity(t, "", "unknown")
	_, ga := reservedAssignment(t, "usage-unknown")
	waitForAssignment(t, ga, usageWait, "Idle Unknown (SourceUnavailable) with unknownSince", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable) &&
			g.Status.Usage != nil && g.Status.Usage.UnknownSince != nil
	})
}

// realUsageUnknown is TestUsageUnknown on a real card: two slices of one size,
// one busy and one idle. The product cannot tell them apart, so both are
// unknown, and the idle release, switched on, releases neither. To be honest
// proof the exporter must show one slice of the profile in use and another one
// without at the same time, so a guess would be wrong, and the controller's own
// metrics must say that it reads the source and names neither slice: a source
// it may not read gives the same status.
func realUsageUnknown(t *testing.T, set usageSettings) {
	if card.first.slices < 2 {
		t.Fatalf("the card has one slice of %s=%s, this test needs two of one size: run it on a card cut with more", sliceSizeEnv, card.first.slice)
	}
	_, first := reservedAssignment(t, "usage-unknown")
	_, second := reservedAssignment(t, "usage-unknown")
	u := &deviceUse{ga: first, pod: startLoadPod(t, first), labels: exporterLabels(t, first)}
	idlePod := startLoadPod(t, second)
	podShell(t, u.pod, ": > /tmp/load")
	setIdleRelease(t, "On")
	var ask func() (thanosResult, error)
	bothSeen := func(context.Context) (bool, string) {
		res, err := ask()
		if err != nil {
			return false, err.Error()
		}
		busy, quiet, seen := 0, 0, []any{}
		for _, r := range res.Data.Result {
			if len(r.Value) != 2 {
				return false, fmt.Sprintf("the value %v", r.Value)
			}
			v, err := strconv.ParseFloat(fmt.Sprint(r.Value[1]), 64)
			switch {
			case err != nil:
				return false, err.Error()
			case 100*v >= usage.ActivePercent:
				busy++
			default:
				quiet++
			}
			seen = append(seen, r.Value[1])
		}
		return busy == 1 && quiet >= 1, fmt.Sprintf("use of the slices of this profile: %v", seen)
	}
	query := deviceMax("max_over_time", seriesUse, u.labels, time.Minute)
	ask = realQuery(t, query)
	poll(t, 3*time.Minute, "the exporter shows one busy slice and an idle one", bothSeen)
	unknown := func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable) && g.Status.Usage != nil && g.Status.Usage.UnknownSince != nil
	}
	until := clusterNow(t).Add(set.delay + set.slack)
	for _, ga := range []*v1alpha1.GPUReservation{first, second} {
		waitForAssignment(t, ga, set.wait, "Idle Unknown (SourceUnavailable) with unknownSince", unknown)
	}
	metrics := controllerMetrics(t, first.Namespace)
	sourceSeen := func(when string) {
		t.Helper()
		read := metrics()
		poll(t, set.wait, "the controller reads its source and names neither slice, "+when, func(context.Context) (bool, string) {
			body, err := read()
			if err == nil {
				err = sourceReads(body, 2)
			}
			return err == nil, fmt.Sprint(err)
		})
	}
	sourceSeen("at the start")
	for {
		for _, ga := range []*v1alpha1.GPUReservation{first, second} {
			if got := staysUnreleased(t, ga, time.Time{}); !unknown(got) {
				t.Fatalf("%s/%s: Idle %q, want unknown for as long as the two slices cannot be told apart", ga.Namespace, ga.Name, conditionMessage(got, v1alpha1.ConditionIdle))
			}
		}
		if clusterNow(t).After(until) {
			break
		}
		time.Sleep(5 * time.Second)
	}
	ask = realQuery(t, query) // the first one's token may have ended
	poll(t, time.Minute, "one busy slice and an idle one at the end as well", bothSeen)
	sourceSeen("at the end")
	stillRunning(t, u.pod)
	stillRunning(t, idlePod)
}
