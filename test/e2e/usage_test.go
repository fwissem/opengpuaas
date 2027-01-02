//go:build e2e

package e2e

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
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
	uuid, instance string         // simulated
	pod            *corev1.Pod    // real: runs loadScript
	target         exporterTarget // real: the device in the exporter's series
	ask            exporterAsk    // real: asks for them
	started        time.Time      // real: the cluster's time when the load was asked for
	stopped        time.Time      // real: the cluster's time when the load was told to stop
}

// loadOf is the use of ga's device, on a real card with its pod Running and no
// load yet.
func loadOf(t *testing.T, ga *v1alpha1.GPUReservation) *deviceUse {
	t.Helper()
	u := &deviceUse{ga: ga}
	if !card.real {
		u.uuid, u.instance = simDevice(t, ga)
		return u
	}
	requireMeasuredSlice(t)
	u.target, u.ask = exporterTargetOf(t, ga), askExporter(t)
	u.pod = startLoadPod(t, ga)
	return u
}

// inUse is useOf for a scenario in which the idle time counts. On a real card that
// time runs from the reservation on, through the start of the pod: the load
// starts at once, and inUse returns when the exporter and the product have read
// it. The scenario's idle time then begins at the end of this load (idle), however
// long the setup took.
func inUse(t *testing.T, ga *v1alpha1.GPUReservation) *deviceUse {
	t.Helper()
	u := loadOf(t, ga)
	if card.real {
		u.busy(t)
		waitInUse(t, ga, requireActivitySource(t))
	}
	return u
}

// useOf is the use of ga's device. In the simulated source the device reads
// unknown until busy or idle. On a real card it starts the pod, sees it
// Running and waits until the exporter has read the device without use, in
// samples of this pod's own time, for longer than the product looks back: no load
// of an earlier holder counts.
func useOf(t *testing.T, ga *v1alpha1.GPUReservation) *deviceUse {
	t.Helper()
	u := loadOf(t, ga)
	if !card.real {
		return u
	}
	quiet := requireActivitySource(t).lookback
	u.waitExporter(t, quiet+3*time.Minute, 0, clusterNow(t), fmt.Sprintf("the device without use for %s", quiet), func(r exporterRead) bool {
		return r.quietFor(quiet)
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
	u.startLoad(t)
	u.seenBusy(t)
}

// startLoad asks for the load and returns once its loops run.
func (u *deviceUse) startLoad(t *testing.T) {
	t.Helper()
	loadSettled.Delete(u.pod.UID)
	u.started = clusterNow(t)
	podShell(t, u.pod, loadStart)
}

// seenBusy fails unless the exporter shows the load now, in samples taken since
// it was asked for, and no loop of it ever failed.
func (u *deviceUse) seenBusy(t *testing.T) {
	t.Helper()
	u.waitExporter(t, 3*time.Minute, time.Minute, u.started, "the load", func(r exporterRead) bool { return r.percent >= usage.ActivePercent })
	podShell(t, u.pod, loadFine)
}

// idle has the device unused. On a real card it returns once the last loop of
// the load has ended, none of them failed, and the exporter sees no use.
func (u *deviceUse) idle(t *testing.T) {
	t.Helper()
	if !card.real {
		setSimDevice(t, u.uuid, u.instance, simSeries(u.uuid, u.instance, 0, 0))
		return
	}
	u.stopped = clusterNow(t)
	podShell(t, u.pod, loadStop)
	u.waitExporter(t, 3*time.Minute, 45*time.Second, u.stopped, "the end of the load", func(r exporterRead) bool { return r.percent < usage.ActivePercent })
	settleLoad(t, u.pod)
}

// loadSettled has the pods, by uid, whose load was looked at for the last time:
// only these may be gone when the test ends.
var loadSettled sync.Map

// settleLoad is the last look at a pod that the product, or the test, may stop
// from now on: it runs as it was started and no loop of its load ever failed.
func settleLoad(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	podShell(t, pod, loadFine)
	stillRunning(t, pod)
	loadSettled.Store(pod.UID, true)
}

// What a test asks of loadScript in the pod. loadFine fails once a loop failed,
// however long ago, and prints what it said.
const (
	loadFine  = "[ ! -e /tmp/load-failed ] || { cat /tmp/load-failed; exit 1; }"
	loadStart = ": > /tmp/load; i=0; until [ -e /tmp/load-on ]; do [ $i -lt 20 ] || exit 1; i=$((i+1)); sleep 1; done; " + loadFine
	loadStop  = "rm -f /tmp/load; i=0; while [ -e /tmp/load-on ]; do [ $i -lt 20 ] || exit 1; i=$((i+1)); sleep 1; done; " + loadFine
)

// exporterAsk asks the exporter for the target's figures over the last time, but
// of no sample before after; over 0: of every sample since after.
type exporterAsk func(ctx context.Context, to exporterTarget, over time.Duration, after time.Time) (map[exporterDevice]exporterRead, error)

// readerToken is a token of 15 minutes of the ServiceAccount that the session made
// to read metrics, and no other one that took its name.
func readerToken(t *testing.T) string {
	t.Helper()
	ns, name, ok := strings.Cut(card.reader, "/")
	if !ok {
		t.Fatalf("%s is not set: this test reads the platform's metrics", exporterReaderEnv)
	}
	seconds := int64(900)
	accounts := clientset(t).CoreV1().ServiceAccounts(ns)
	token, err := accounts.CreateToken(opContext(t), name, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &seconds},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("a token of %s: %v", card.reader, err)
	}
	// After the token: an account that was replaced before it shows here.
	account, err := accounts.Get(opContext(t), name, metav1.GetOptions{})
	if err != nil || string(account.UID) != card.readerUID {
		t.Fatalf("the ServiceAccount %s is not the one of %s=%s: %v", card.reader, exporterReaderUIDEnv, card.readerUID, err)
	}
	return token.Status.Token
}

// askExporter asks beside the product, through the platform's querier, as the
// session's reader: never with the token of the kubeconfig, and never sent on by a
// redirect. A querier that cannot be asked, or refuses, fails the test: without it
// nothing is proven on a real card.
func askExporter(t *testing.T) exporterAsk {
	t.Helper()
	host, err := thanosHost()
	if err != nil {
		t.Fatalf("the exporter's figures cannot be asked for: %v", err)
	}
	token, made := readerToken(t), time.Now()
	hc := noRedirect(ingressTransport(t, host, discoverOAuth(t)), nil)
	return func(ctx context.Context, to exporterTarget, over time.Duration, after time.Time) (map[exporterDevice]exporterRead, error) {
		if time.Since(made) > 10*time.Minute {
			token, made = readerToken(t), time.Now() //nolint:contextcheck // it bounds its requests with its own timeout
		}
		now, err := serverDate(ctx, apiHTTP, apiServer+"/version")
		if err != nil {
			return nil, err
		}
		from := now.Add(-over)
		if over == 0 || from.Before(after) {
			from = after
		}
		if !from.Before(now) {
			return nil, fmt.Errorf("no time has passed since %s", from)
		}
		q := url.Values{"query": {to.query(now.Sub(from))}, "time": {strconv.FormatInt(now.Unix(), 10)}, "partial_response": {"false"}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/api/v1/query?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("the querier answered %s", res.Status)
		}
		const most = 16 << 20
		body, err := io.ReadAll(io.LimitReader(res.Body, most+1))
		if err != nil || len(body) > most {
			return nil, fmt.Errorf("the answer, %d bytes, was not read whole: %w", len(body), cmp.Or(err, io.ErrShortBuffer))
		}
		return to.parseExporter(body, from, now)
	}
}

// since are the figures of u's device from every sample after a time.
func (u *deviceUse) since(t *testing.T, after time.Time) exporterRead {
	t.Helper()
	read, err := u.ask(opContext(t), u.target, 0, after)
	if err == nil {
		var r exporterRead
		if r, err = oneDevice(read); err == nil {
			return r
		}
	}
	t.Fatalf("the exporter since %s: %v", after, err)
	return exporterRead{}
}

// waitExporter waits until the figures of u's device over the last time, and of no
// sample before after, pass check. The exporter reads the card, and Prometheus the
// exporter, every half minute at most.
func (u *deviceUse) waitExporter(t *testing.T, timeout, over time.Duration, after time.Time, what string, check func(exporterRead) bool) {
	t.Helper()
	poll(t, timeout, "the exporter shows "+what, func(ctx context.Context) (bool, string) {
		read, err := u.ask(ctx, u.target, over, after)
		if err != nil {
			return false, err.Error()
		}
		r, err := oneDevice(read)
		if err != nil {
			return false, err.Error()
		}
		return check(r), fmt.Sprintf("%+v over %s", r, over)
	})
}

// exporterNamespace is where the exporter runs, as the controller has it.
func exporterNamespace(t *testing.T) string {
	t.Helper()
	if ns, set := controllerArg(t, "activity-namespace"); set {
		return ns
	}
	return usage.DefaultPrometheusNamespace
}

// requireCardTool fails the test unless the card's own tool answers in the form that
// the scenarios of zcard_test.go read, whose build sets it.
var requireCardTool func(t *testing.T)

// cardToolFirst is requireCardTool in a run that ends with TestCardLeftEmpty, which reads
// that tool: what can be the first scenario of use or history calls it before all else.
func cardToolFirst(t *testing.T) {
	t.Helper()
	if card.real && strings.Contains(flag.Lookup("test.run").Value.String(), "TestCardLeftEmpty") {
		requireCardTool(t)
	}
}

// cardOf is the node of the one real card of the run, both those of its start, and what
// the driver publishes of it.
func cardOf(t *testing.T) (node string, devices []publishedDevice) {
	t.Helper()
	var published resourcev1.ResourceSliceList
	if err := k8sClient.List(opContext(t), &published); err != nil {
		t.Fatalf("list resource slices: %v", err)
	}
	node, devices, err := onCard(published.Items, card.first.driver, cardBefore.parent)
	if err != nil {
		t.Fatal(err)
	}
	if node != cardBefore.node {
		t.Fatalf("the card is on the node %s, it was on %s when the run began", node, cardBefore.node)
	}
	return node, devices
}

// exporterTargetOf is ga's device as the exporter's series name it.
func exporterTargetOf(t *testing.T, ga *v1alpha1.GPUReservation) exporterTarget {
	t.Helper()
	claim := getClaim(t, ga.Namespace, ga.Status.ClaimName)
	if claim.Status.Allocation == nil || len(claim.Status.Allocation.Devices.Results) != 1 {
		t.Fatalf("claim %s does not hold one device: %+v", claim.Name, claim.Status.Allocation)
	}
	res := claim.Status.Allocation.Devices.Results[0]
	_, devices := cardOf(t)
	for _, d := range devices {
		if d.pool == res.Pool && d.Name == res.Device {
			to, err := deviceTarget(d.Device, res.Driver, exporterNamespace(t), ga.Spec.Memory.String())
			if err != nil {
				t.Fatal(err)
			}
			return to
		}
	}
	t.Fatalf("no slice lists the device %s/%s", res.Pool, res.Device)
	return exporterTarget{}
}

// startLoadPod starts the pod that holds ga's slice and runs the load when
// asked. When the test ends, a loop of the load that ever failed fails it, and so
// does a pod that is gone without a last look at it (settleLoad).
func startLoadPod(t *testing.T, ga *v1alpha1.GPUReservation) *corev1.Pod {
	t.Helper()
	image := os.Getenv(loadImageEnv) // not the idle times: a run without them has a load too
	if image == "" {
		t.Fatalf("%s is not set: a load needs it", loadImageEnv)
	}
	pod := consumerPod(ga.Namespace, "user", ga.Status.ClaimName)
	makeLoadPod(pod, image)
	startPod(t, pod)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var cur corev1.Pod
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &cur)
		if apierrors.IsNotFound(err) || err == nil && (cur.UID != pod.UID || cur.DeletionTimestamp != nil) {
			if _, settled := loadSettled.Load(pod.UID); settled {
				return
			}
			err = fmt.Errorf("it is gone or another one, and nobody meant to stop it: %w", cmp.Or(err, errPodReplaced))
		} else if err == nil {
			err = podShellErr(ctx, t, pod, loadFine)
		}
		if err != nil {
			t.Errorf("the load of pod %s at the end: %v", pod.Name, err)
		}
	})
	return pod
}

var errPodReplaced = errors.New("the pod is another one or being deleted")

// startedPods are the pods that startPod made in this run, by uid.
var startedPods sync.Map

// samePod is an error unless the pod is still the one that was created, and not being
// deleted; cur is it as it is now.
func samePod(ctx context.Context, pod *corev1.Pod) (cur *corev1.Pod, err error) {
	cur = &corev1.Pod{}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), cur); err != nil {
		return cur, err
	}
	if cur.UID != pod.UID || cur.DeletionTimestamp != nil {
		return cur, fmt.Errorf("pod %s, uid %s, was %s: %w", pod.Name, cur.UID, pod.UID, errPodReplaced)
	}
	return cur, nil
}

// startPod creates the pod and waits until it runs, that one and no other of its name; pod
// is then the one of the cluster. The time covers the first pull of the load's image.
func startPod(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	if err := k8sClient.Create(opContext(t), pod); err != nil {
		t.Fatalf("create pod %s: %v", pod.Name, err)
	}
	startedPods.Store(pod.UID, pod.Namespace+"/"+pod.Name)
	poll(t, 5*time.Minute, "pod "+pod.Name+" Running", func(ctx context.Context) (bool, string) {
		cur, err := samePod(ctx, pod)
		if errors.Is(err, errPodReplaced) {
			t.Fatal(err)
		}
		if err != nil {
			return false, err.Error()
		}
		*pod = *cur
		return pod.Status.Phase == corev1.PodRunning, podSeen(pod)
	})
}

// stillRunning fails unless the pod is the one that was started and never
// stopped.
func stillRunning(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	cur, err := samePod(opContext(t), pod)
	if err != nil {
		t.Fatalf("read pod %s: %v: %s", pod.Name, err, podSeen(cur))
	}
	restarted := slices.ContainsFunc(cur.Status.ContainerStatuses, func(s corev1.ContainerStatus) bool { return s.RestartCount > 0 })
	if cur.Status.Phase != corev1.PodRunning || restarted {
		t.Fatalf("pod %s (uid %s, was %s) no longer runs as it was started: %s", pod.Name, cur.UID, pod.UID, podSeen(cur))
	}
}

// podShell runs a shell command in the pod and fails the test when it fails.
func podShell(t *testing.T, pod *corev1.Pod, script string) {
	t.Helper()
	if err := podShellErr(opContext(t), t, pod, script); err != nil {
		t.Fatal(err)
	}
}

func podShellErr(ctx context.Context, t *testing.T, pod *corev1.Pod, script string) error {
	t.Helper()
	if _, err := samePod(ctx, pod); err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, ocBinary(t), "-n", pod.Namespace, "exec", pod.Name, "--", "sh", "-c", script).CombinedOutput()
	if err != nil {
		return fmt.Errorf("in pod %s, %q: %w: %s", pod.Name, script, err, out)
	}
	return nil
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
	cardToolFirst(t)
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
	// The product's first read covers the time just before the reservation, and the
	// exporter can still show the load of the scenario before this one.
	time.Sleep(sampleAge + set.lookback)
	_, ga := reservedAssignment(t, "usage")
	figuresAgree(t, set, useOf(t, ga), func() {})
}

// figuresAgree loads u's device and is red unless the product's figures are the
// exporter's for the same load. underLoad is called while it runs.
func figuresAgree(t *testing.T, set usageSettings, u *deviceUse, underLoad func()) {
	t.Helper()
	ga := u.ga
	u.busy(t)
	waitForAssignment(t, ga, set.wait, "Idle False (Active) during the load", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionFalse, v1alpha1.ReasonActive) && g.Status.Usage != nil && g.Status.Usage.LastActivity != nil
	})
	underLoad()
	// Long enough for an average above 0 beside the quiet minutes before.
	time.Sleep(set.wait)
	stillRunning(t, u.pod)
	u.idle(t)
	during := u.since(t, u.started)
	t.Logf("the exporter during the load: %+v", during)
	poll(t, set.wait, "the product's figures agree with the exporter's", func(ctx context.Context) (bool, string) {
		var g v1alpha1.GPUReservation
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &g); err != nil {
			return false, err.Error()
		}
		if err := judgeFigures(g.Status.Usage, during, ga.Spec.Memory.String(), card.first.sizeList()); err != nil {
			return false, err.Error()
		}
		return true, ""
	})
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
// unknown, and with the release On neither is released. To be honest
// proof the exporter must show one slice of the profile in use and another one
// without at the same time, so a guess would be wrong (which reservation the quiet
// one is of, the exporter cannot say either), and the controller's own
// metrics must say that it reads the source and names neither slice: a source
// it may not read gives the same status.
func realUsageUnknown(t *testing.T, set usageSettings) {
	if card.first.slices < 2 {
		t.Fatalf("the card has one slice of %s=%s, this test needs two of one size: run it on a card cut with more", sliceSizeEnv, card.first.slice)
	}
	_, first := reservedAssignment(t, "usage-unknown")
	_, second := reservedAssignment(t, "usage-unknown")
	u := &deviceUse{ga: first, pod: startLoadPod(t, first), target: exporterTargetOf(t, first), ask: askExporter(t)}
	idlePod := startLoadPod(t, second)
	u.startLoad(t)
	setIdleRelease(t, "On")
	bothSeen := func(ctx context.Context) (bool, string) {
		read, err := u.ask(ctx, u.target, time.Minute, u.started)
		if err == nil {
			err = busyAndQuiet(read)
		}
		return err == nil, fmt.Sprint(err)
	}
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
	poll(t, time.Minute, "one busy slice and an idle one at the end as well", bothSeen)
	sourceSeen("at the end")
	for _, pod := range []*corev1.Pod{u.pod, idlePod} {
		podShell(t, pod, loadFine)
		stillRunning(t, pod)
	}
}
