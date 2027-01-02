//go:build e2e && realcard

package e2e

// What only a real card shows: the groups outage, observe, layout and wholecard of
// make e2e-real-card. The tag keeps them out of the suite of the simulated labs,
// where each would only be skipped. The file is the last one by its name:
// TestCardLeftEmpty looks at what the scenarios before it left on the card.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const (
	observeCardsCSV    = "/admin/observe/cards.csv"
	observeProblemsCSV = "/admin/observe/problems.csv"

	unknownSoon = 210 * time.Second // until the product says that it has no readings
	endsSoon    = 210 * time.Second // from its end until a reservation has neither pod nor claim
	// figuresGone is how long the last figures may stand before the Problems list
	// has them as missing: two slots, the longest time between two reads and the
	// writer's delay (20.5 minutes).
	figuresGone = 21 * time.Minute
	pageLoad    = 12 * time.Minute // until the pages have a load
)

func init() {
	requireCardTool = func(t *testing.T) {
		t.Helper()
		node, _ := cardOf(t)
		if _, err := newCardTool(t, node).read(opContext(t)); err != nil {
			t.Fatal(err)
		}
	}
}

// requireRealCard stops a run of this build without a real card.
func requireRealCard(t *testing.T) {
	t.Helper()
	if !card.real {
		t.Fatalf("%s is not 1: this scenario is for a real card", realCardEnv)
	}
}

// reserveOn reserves the size for the time, in a namespace of its own.
func reserveOn(t *testing.T, prefix, size string, d time.Duration) *v1alpha1.GPUReservation {
	t.Helper()
	ns := newTestNamespace(t, prefix)
	joinTeam(t, ns)
	ga := newAssignment(ns, "e2e")
	ga.Spec.Memory, ga.Spec.Duration = sliceOf(size), &metav1.Duration{Duration: d}
	createAssignment(t, ga)
	return waitForAssignment(t, ga, 3*time.Minute, "phase Reserved with claim, device and end", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ClaimName != "" && g.Status.Device != "" && g.Status.ExpiresAt != nil
	})
}

// Parts of the cluster that the group outage stops.

// switched is a part that is stopped and started: where, and what it then is.
type switched struct {
	what  string
	obj   client.Object                          // with its uid of the start of the run
	off   map[string]any                         // the merge patch that stops it
	state func(ctx context.Context) (int, error) // its pods, and an error unless they are as they should run
}

// chosen is the part, and ends the test unless its object is still the one of the start of
// the run. Each read before the change asks that again (changeShared).
func (s switched) chosen(t *testing.T, live client.Object) switched {
	t.Helper()
	if s.obj.GetUID() == "" {
		t.Fatalf("%s has no uid of the start of the run", s.what)
	}
	if err := again(func(ctx context.Context) error { return same(k8sClient, s.obj).stays(ctx, live) }); err != nil {
		t.Fatal(err)
	}
	return s
}

// stop stops the part, waits until it has no pod and returns the time of that, and what
// starts it again, which waits until it runs and returns the time just before it was
// started and that of when it ran. Whatever happens, the end of the test starts it and is
// red unless it runs then.
func (s switched) stop(t *testing.T) (stopped time.Time, start func() (from, back time.Time)) {
	t.Helper()
	if !card.real || card.changes != outageGroup {
		t.Fatalf("%s=%q: only the group %s may stop %s", changeSettingsEnv, card.changes, outageGroup, s.what)
	}
	runs := func(ctx context.Context) (bool, string) {
		n, err := s.state(ctx)
		return err == nil, fmt.Sprintf("%d pods, %v", n, err)
	}
	poll(t, time.Minute, s.what+" runs before it is stopped", runs)
	t.Cleanup(func() { // after the change is put back
		if err := waitUntil(7*time.Minute, s.what+" runs again at the end", runs); err != nil {
			t.Error(err)
		}
	})
	var back func() error
	keep := func(f func() error) { back = f; atEnd(t)(f) }
	writes := &timedWrites{ownClient: k8sClient, clock: func(ctx context.Context) (time.Time, error) {
		return serverDate(ctx, apiHTTP, apiServer+"/version")
	}}
	if err := changeShared(writes, keep, s.obj, false, func(*unstructured.Unstructured) map[string]any { return s.off }); err != nil {
		t.Fatal(err)
	}
	poll(t, 3*time.Minute, s.what+" stopped", func(ctx context.Context) (bool, string) {
		n, err := s.state(ctx)
		return n == 0, fmt.Sprintf("%d pods, %v", n, err)
	})
	return clusterNow(t), func() (time.Time, time.Time) {
		t.Helper()
		writes.last = time.Time{}
		if err := back(); err != nil {
			t.Fatal(err)
		}
		if writes.last.IsZero() {
			t.Fatalf("%s was not started here, or the cluster's time of it was not read", s.what)
		}
		from := writes.last
		poll(t, 7*time.Minute, s.what+" runs again", runs)
		return from, clusterNow(t)
	}
}

// operatorPod returns what finds the pod of an app of the GPU Operator on the node
// (podOf). Which workload that is, by its uid, is settled now.
func operatorPod(t *testing.T, app, container, node string) func(ctx context.Context) (*corev1.Pod, int, error) {
	t.Helper()
	ns := exporterNamespace(t)
	var sets appsv1.DaemonSetList
	if err := k8sClient.List(opContext(t), &sets, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	set, err := setOf(sets.Items, app)
	if err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context) (*corev1.Pod, int, error) {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels(set.Spec.Selector.MatchLabels)); err != nil {
			return nil, -1, err
		}
		return podOf(pods.Items, set.UID, node, container)
	}
}

// exporterOn is the NVIDIA exporter of the node.
func exporterOn(t *testing.T, name string) switched {
	t.Helper()
	pod := operatorPod(t, "nvidia-dcgm-exporter", "nvidia-dcgm-exporter", name)
	return switched{
		what: "the exporter", obj: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: cardBefore.nodes[name]}},
		off: map[string]any{"metadata": map[string]any{"labels": map[string]any{exporterSwitch: "false"}}},
		state: func(ctx context.Context) (int, error) {
			_, n, err := pod(ctx)
			return n, err
		},
	}.chosen(t, &corev1.Node{})
}

// theController is the product's controller.
func theController(t *testing.T) switched {
	t.Helper()
	return switched{
		what: "the controller", obj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: policyNamespace, Name: controllerDeployment, UID: cardBefore.controller}},
		off: map[string]any{"spec": map[string]any{"replicas": 0}},
		state: func(ctx context.Context) (int, error) {
			dep, pods, err := controllerPods(ctx, k8sClient, policyNamespace, controllerDeployment)
			if err != nil || dep.UID != cardBefore.controller {
				return -1, cmp.Or(err, errNotOurs)
			}
			return len(pods.Items), controllerReady(dep, pods)
		},
	}.chosen(t, &appsv1.Deployment{})
}

// cardTool runs nvidia-smi in the driver's pod of the card's node, and in no other one
// than it found first.
type cardTool func(ctx context.Context, args ...string) (string, error)

func newCardTool(t *testing.T, node string) cardTool {
	t.Helper()
	const container = "nvidia-driver-ctr"
	pod := operatorPod(t, "nvidia-driver-daemonset", container, node)
	first, _, err := pod(opContext(t))
	if err != nil {
		t.Fatal(err)
	}
	same := func(ctx context.Context) error {
		p, _, err := pod(ctx)
		if err == nil && p.UID != first.UID {
			err = errPodReplaced
		}
		return err
	}
	return func(ctx context.Context, args ...string) (string, error) {
		if err := same(ctx); err != nil {
			return "", err
		}
		var said strings.Builder
		cmd := exec.CommandContext(ctx, ocBinary(t), append([]string{"-n", first.Namespace, "exec", first.Name, "-c", container, "--", "nvidia-smi"}, args...)...)
		cmd.Stderr = &said
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("nvidia-smi %v: %w: %.300q, and %.300q", args, err, said.String(), out)
		}
		return string(out), same(ctx)
	}
}

// read is what the tool says now of the card of the run.
func (run cardTool) read(ctx context.Context) (toolCard, error) {
	answer, err := run(ctx, "-q", "-x")
	if err != nil {
		return toolCard{}, err
	}
	tool, err := readTool(answer)
	if err != nil || tool.uuid != cardBefore.parent {
		return tool, fmt.Errorf("the card %q, want %s: %w: %.300q", tool.uuid, cardBefore.parent, cmp.Or(err, errNoRow), answer)
	}
	return tool, nil
}

// instance is the GPU instance of the one slice with the profile.
func (run cardTool) instance(ctx context.Context, profile string) (string, error) {
	answer, err := run(ctx, "mig", "-lgi")
	if err != nil {
		return "", err
	}
	return toolInstance(answer, profile)
}

// file reads a page or a file of the portal as the administrator.
func (p portalPages) file(path string) (string, error) {
	code, _, body, err := portalDo(p.admin, http.MethodGet, p.host, path, nil)
	if err != nil || code != http.StatusOK || len(body) == 0 {
		return "", fmt.Errorf("GET %s: status %d, %d bytes: %w", path, code, len(body), cmp.Or(err, errNoRow))
	}
	return string(body), nil
}

// figures are the card's row and the Problems list.
func (p portalPages) figures(node string) (row map[string]string, problems string, err error) {
	cards, err := p.file(observeCardsCSV)
	if err != nil {
		return nil, "", err
	}
	if row, err = csvRow(cards, "node", node); err != nil {
		return nil, "", err
	}
	problems, err = p.file(observeProblemsCSV)
	return row, problems, err
}

// TestCardOutage: the exporter stops and comes back, once while the controller is
// away too. A, unused and flagged, is then unknown, never released, and flagged
// again by new readings, told once in all. B ends by its own time without a figure.
// The pages show no figure that was not read, why, and what to do. After a part that
// failed nothing more is stopped: the end of the test starts what is not running.
func TestCardOutage(t *testing.T) {
	requireRealCard(t)
	set := requireActivitySource(t)
	requireMeasuredSlice(t)
	if grace := deployedExpiryGrace(t); grace > maxE2EGrace {
		t.Fatalf("the controller runs with --expiry-grace=%s, this test needs at most %s", grace, maxE2EGrace)
	}
	node, _ := cardOf(t)
	const free, freeProfile = "40192Mi", "3g.40gb"
	// Read late below: an answer of another form must show before the time is paid for.
	tool := newCardTool(t, node)
	_, err := tool.read(opContext(t))
	if _, err2 := tool.instance(opContext(t), freeProfile); err != nil || err2 != nil {
		t.Fatal(errors.Join(err, err2))
	}
	exporter, controller, began := exporterOn(t, node), theController(t), clusterNow(t)

	first := reserveOn(t, "outage-a", card.first.slice, idleLifeEnd)
	pages := idlePages(t, first.Namespace)
	a := &idleLife{set: set, u: &deviceUse{ga: first}, pod: runConsumer(t, first)}
	a.want = held(t, stillUnreleased(t, first), a.pod)
	look := func(t *testing.T) *v1alpha1.GPUReservation {
		t.Helper()
		cur := stillUnreleased(t, first)
		a.same(t, "A", cur)
		return cur
	}
	flagged := func(t *testing.T, from, back time.Time) {
		t.Helper()
		poll(t, set.threshold+330*time.Second, "A flagged by a reading after "+back.String(), func(context.Context) (bool, string) {
			err := flaggedAgain(look(t), from, back, set.apart)
			return err == nil, fmt.Sprint(err)
		})
	}
	unknown := func(t *testing.T, since time.Time) {
		t.Helper()
		poll(t, max(0, untilCluster(t, since.Add(unknownSoon))), "A unknown", func(context.Context) (bool, string) {
			cur := look(t)
			return idleIs(cur, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable) && cur.Status.Usage != nil && cur.Status.Usage.UnknownSince != nil,
				fmt.Sprintf("Idle %q, usage %+v", conditionMessage(cur, v1alpha1.ConditionIdle), cur.Status.Usage)
		})
		if err := inTime(clusterNow(t), since, unknownSoon); err != nil {
			t.Fatal(err)
		}
		away(t, exporter)
	}
	flagged(t, began, began)
	waitTold(t, first)

	b := reserveOn(t, "outage-b", free, 20*time.Minute)
	endOfB := watchEnd(t, b, runConsumer(t, b))

	_, startController := controller.stop(t)
	_, startExporter := exporter.stop(t)
	time.Sleep(time.Minute)
	_, running := startController()
	if !t.Run("F12_11", func(t *testing.T) { unknown(t, running) }) || !t.Run("F12_6b", func(t *testing.T) {
		endOfB(t, func() { look(t) })
		away(t, exporter)
	}) || !t.Run("F3_4", func(t *testing.T) {
		poll(t, figuresGone, "the pages without figures, with why and what to do", func(context.Context) (bool, string) {
			look(t)
			row, problems, err := pages.figures(node)
			if err == nil {
				err = withoutFigures(row, problems)
			}
			if errors.Is(err, errFigureWithoutReading) {
				t.Fatal(err)
			}
			return err == nil, fmt.Sprint(err)
		})
		away(t, exporter)
	}) {
		return
	}
	from, back := startExporter()
	if !t.Run("F3_4b", func(t *testing.T) {
		poll(t, 10*time.Minute, "the pages with new figures", func(context.Context) (bool, string) {
			look(t)
			row, problems, err := pages.figures(node)
			if err == nil {
				err = withFigures(row, problems, back)
			}
			return err == nil, fmt.Sprint(err)
		})
	}) || !t.Run("F12_11b", func(t *testing.T) { flagged(t, from, back) }) ||
		!t.Run("F12_1", func(t *testing.T) { threeAgree(t, set, free, tool) }) {
		return
	}

	stopped, startExporter := exporter.stop(t)
	if !t.Run("F12_6", func(t *testing.T) { unknown(t, stopped) }) {
		return
	}
	from, back = startExporter()
	t.Run("F12_6c", func(t *testing.T) { flagged(t, from, back) })
	t.Run("F12_6d", func(t *testing.T) { toldOnce(t, first) })
}

// away fails unless the part is stopped: what was seen was seen without it.
func away(t *testing.T, s switched) {
	t.Helper()
	if n, err := s.state(opContext(t)); n != 0 {
		t.Fatalf("%s has %d pods (%v), want none until now", s.what, n, err)
	}
}

// watchEnd reads what the reservation holds now, and returns what waits for its end by its
// own time (ownEnd).
func watchEnd(t *testing.T, ga *v1alpha1.GPUReservation, pod *corev1.Pod) func(t *testing.T, meanwhile func()) {
	t.Helper()
	claim := getClaim(t, ga.Namespace, ga.Status.ClaimName)
	w := ownEnd{reservation: ga.UID, pod: pod.UID, claim: claim.UID, end: ga.Status.ExpiresAt.Time, long: endsSoon, apart: 45 * time.Second}
	return func(t *testing.T, meanwhile func()) {
		t.Helper()
		poll(t, untilCluster(t, w.end)+w.long+time.Minute, ga.Name+" ended by its own time", func(context.Context) (bool, string) {
			meanwhile()
			var l endLook
			var cur v1alpha1.GPUReservation
			if err := again(func(ctx context.Context) error { //nolint:contextcheck // it bounds its read with its own timeout
				return errors.Join(l.reservation.read(ctx, ga, &cur), l.pod.read(ctx, pod, &corev1.Pod{}), l.claim.read(ctx, claim, &resourcev1.ResourceClaim{}))
			}); err != nil {
				t.Fatal(err)
			}
			l.phase, l.at = cur.Status.Phase, clusterNow(t) //nolint:contextcheck // it bounds its read with its own timeout
			over, err := w.look(l)
			if err != nil {
				t.Fatalf("%s: %v", ga.Name, err)
			}
			return over, fmt.Sprintf("%+v", l)
		})
	}
}

// read is a look at what has the name of obj now, by cur.
func (o *seenObject) read(ctx context.Context, obj, cur client.Object) error {
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), cur); err != nil {
		*o = seenObject{}
		return client.IgnoreNotFound(err)
	}
	*o = seenObject{cur.GetUID(), cur.GetDeletionTimestamp() != nil}
	return nil
}

// threeAgree loads a slice of the size and is red unless the product, the exporter
// and the card's own tool agree about it.
func threeAgree(t *testing.T, set usageSettings, size string, tool cardTool) {
	t.Helper()
	u := loadOf(t, reserveOn(t, "outage-load", size, time.Hour))
	figuresAgree(t, set, u, func() {
		poll(t, 3*time.Minute, "the exporter and the card's own tool agree", func(ctx context.Context) (bool, string) {
			instance, err := tool.instance(ctx, u.target.profile)
			if err != nil {
				return false, err.Error()
			}
			says, err := tool.read(ctx)
			if err != nil {
				return false, err.Error()
			}
			read, err := u.ask(ctx, u.target, 0, u.started)
			if err == nil {
				err = toolAgrees(read, says, instance)
			}
			return err == nil, fmt.Sprint(err)
		})
	})
}

// loadOnPages waits until the card's row, and the row of the reservation's slice when
// the card is cut, agree with the exporter about the load that runs.
func loadOnPages(t *testing.T, pages portalPages, u *deviceUse, node string) {
	t.Helper()
	key, _ := cardHistoryOf(t, u.ga)
	gb := 0.3
	if u.target.profile == "" {
		gb = 0.5
	}
	poll(t, pageLoad, "the pages and the exporter agree about the load", func(ctx context.Context) (bool, string) {
		row, _, err := pages.figures(node)
		if err != nil {
			return false, err.Error()
		}
		read, err := u.ask(ctx, u.target, 0, u.started)
		if err != nil {
			return false, err.Error()
		}
		saw, err := oneDevice(read)
		if err != nil {
			return false, err.Error()
		}
		if err := pageAgrees(row, saw, u.started, gb); err != nil {
			return false, err.Error()
		}
		if u.target.profile == "" {
			temperature, err1 := figure(row, "temperature_celsius")
			power, err2 := figure(row, "power_watts")
			return temperature > 0 && power > 0, fmt.Sprintf("%v °C, %v W, %v", temperature, power, errors.Join(err1, err2))
		}
		file, err := pages.file("/admin/observe/cards/" + key.Name + "/slices.csv")
		if err != nil {
			return false, err.Error()
		}
		if row, err = csvRow(file, "namespace", u.ga.Namespace); err == nil {
			err = pageAgrees(row, saw, u.started, gb)
		}
		return err == nil, fmt.Sprint(err)
	})
	podShell(t, u.pod, loadFine)
	stillRunning(t, u.pod)
}

// TestCardObserve: the Observe pages show a load as the exporter does, all of them
// and their files are there, and the user workload monitoring reads the product, the
// platform's does not.
func TestCardObserve(t *testing.T) {
	requireRealCard(t)
	node, _ := cardOf(t)
	_, ga := reservedAssignment(t, "observe")
	pages := idlePages(t, ga.Namespace)
	u := loadOf(t, ga)
	u.busy(t)

	t.Run("F3_2", func(t *testing.T) { loadOnPages(t, pages, u, node) })
	t.Run("F3_5", func(t *testing.T) {
		const o = "/admin/observe"
		key, _ := cardHistoryOf(t, ga)
		const model, late = "model", 9 * time.Minute // a pool's hour is written when it ends
		for path, want := range map[string]struct {
			text    string
			columns []string
			above0  string // a column with a figure above 0
			wait    time.Duration
		}{
			o: {text: "<h1>Fleet overview"}, o + "/cards": {text: "<h1>Cards"}, o + "/cards/" + key.Name: {text: cardHeading},
			o + "/time": {text: "<h1>Over time"}, o + "/problems": {text: "<h1>Problems"},
			observeProblemsCSV:    {columns: []string{"level", "problem", "fix", "no_data_reason"}},
			o + "/time/teams.csv": {columns: []string{"pool", "team", "gb_hours", "share_percent"}},
			o + "/models.csv":     {text: card.first.model, columns: []string{model}, above0: "cards"},
			observeCardsCSV:       {text: card.first.model, columns: []string{model}, above0: "compute_percent"},
			o + "/time/hours.csv": {above0: "capacity_gb", wait: late}, o + "/time/days.csv": {above0: "hours_counted", wait: late},
		} {
			poll(t, want.wait, path+" has what it must have", func(context.Context) (bool, string) {
				body, err := pages.file(path)
				if err == nil && want.columns != nil {
					_, err = csvRows(body, want.columns...)
				}
				highest := 1.0
				if err == nil && want.above0 != "" {
					highest, err = most(body, want.above0)
				}
				return err == nil && highest > 0 && strings.Contains(body, want.text), fmt.Sprintf("%q in it %v, %s at most %v, %v", want.text, strings.Contains(body, want.text), want.above0, highest, err)
			})
		}
	})
	t.Run("F14_1", func(t *testing.T) {
		var jobs []string
		for _, ep := range metricsEndpoints {
			jobs = append(jobs, ep.service)
		}
		ask := thanosQuery(t, fmt.Sprintf("up{namespace=%q}[2m]", portalNamespace))
		poll(t, time.Minute, "the user workload monitoring alone reads the product", func(context.Context) (bool, string) {
			r, err := ask()
			if err == nil {
				err = userStackReads(r, jobs, clusterNow(t)) //nolint:contextcheck // it bounds its read with its own timeout
			}
			return err == nil, fmt.Sprint(err)
		})
	})
	settleLoad(t, u.pod)
}

// cardPlan is the plan object of the node: it reads and plans, and changes nothing.
type cardPlan struct {
	obj  *v1alpha1.GPUNodeLayout
	uuid string // of the card
}

func newCardPlan(t *testing.T, node string, devices []publishedDevice) cardPlan {
	t.Helper()
	p := cardPlan{obj: &v1alpha1.GPUNodeLayout{ObjectMeta: metav1.ObjectMeta{Name: node}}}
	d, driver := devices[0].Device, card.first.driver
	if p.uuid = cmp.Or(deviceText(d, driver, "parentUUID"), deviceText(d, driver, "uuid")); p.uuid == "" {
		t.Fatalf("device %s names no card", d.Name)
	}
	own(t, p.obj)
	return p
}

func (p cardPlan) whole() v1alpha1.GPUNodeLayoutCard {
	return v1alpha1.GPUNodeLayoutCard{UUID: p.uuid, Mode: "Whole"}
}

func (p cardPlan) cut(profiles map[string]int32) v1alpha1.GPUNodeLayoutCard {
	return v1alpha1.GPUNodeLayoutCard{UUID: p.uuid, Mode: "Mig", Profiles: profiles}
}

func (p cardPlan) sevenSmall() v1alpha1.GPUNodeLayoutCard {
	return p.cut(map[string]int32{"1g.10gb": 7})
}

// ask asks for the cards, none to look only, and waits until the answer to just that
// is what want says: its phase, its plan and, in right, the rest. The product looks
// again every minute.
func (p cardPlan) ask(t *testing.T, cards []v1alpha1.GPUNodeLayoutCard, phase string, plan []v1alpha1.GPUNodeLayoutCard, right func(s *v1alpha1.GPUNodeLayoutStatus) bool) {
	t.Helper()
	if err := changeSame(k8sClient, p.obj, map[string]any{"spec": map[string]any{"cards": cards}}); err != nil {
		t.Fatalf("ask for the layout %+v: %v", cards, err)
	}
	cur, asked := p.obj.DeepCopy(), p.obj.Generation
	poll(t, 4*time.Minute, fmt.Sprintf("the plan for %+v is %s", cards, phase), func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(p.obj), cur); err != nil {
			return false, err.Error()
		}
		s := &cur.Status
		return cur.UID == p.obj.UID && cur.Generation == asked && s.ObservedGeneration == asked && s.Phase == phase &&
			equality.Semantic.DeepEqual(s.Plan, plan) && right(s), fmt.Sprintf("generation %d, %+v", cur.Generation, *s)
	})
}

// shows reports whether the plan sees the card so, with these holders and no other.
func shows(s *v1alpha1.GPUNodeLayoutStatus, want v1alpha1.GPUNodeLayoutCard, reservations ...string) bool {
	return len(s.Cards) == 1 && equality.Semantic.DeepEqual(s.Cards[0].GPUNodeLayoutCard, want) &&
		slices.Equal(s.Cards[0].Reservations, reservations) && len(s.Cards[0].Claims) == 0
}

// TestCardLayout: the plan object shows the card's cut and who holds it, refuses a
// new cut while anything does, naming it, plans one when nothing does, and changes
// nothing.
func TestCardLayout(t *testing.T) {
	requireRealCard(t)
	node, devices := cardOf(t)
	asIs := func() string {
		var n corev1.Node
		if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: node}, &n); err != nil {
			t.Fatal(err)
		}
		_, now := cardOf(t)
		return nodeAsIs(&n, now, card.first.driver)
	}
	before := asIs()
	plan := newCardPlan(t, node, devices)
	cut, small := plan.cut(cutOf(devices, card.first.driver)), []v1alpha1.GPUNodeLayoutCard{plan.sevenSmall()}
	_, ga := reservedAssignment(t, "layout")
	holder := ga.Namespace + "/" + ga.Name
	if len(cut.Profiles) < 2 {
		t.Fatalf("the card is cut as %v, this test needs a mixed cut", cut.Profiles)
	}

	t.Run("F1_1", func(t *testing.T) {
		plan.ask(t, nil, "Ready", nil, func(s *v1alpha1.GPUNodeLayoutStatus) bool { return shows(s, cut, holder) })
	})
	t.Run("F1_3", func(t *testing.T) {
		claim := handMadeClaim(t)
		plan.ask(t, small, "Refused", nil, func(s *v1alpha1.GPUNodeLayoutStatus) bool {
			return slices.Contains(s.Blocked, "Card 0: reservation "+holder) && slices.Contains(s.Blocked, "Card 0: claim "+claim)
		})
	})
	deleteAssignment(t, ga)
	waitDeleted(t, getClaimObject(ga))
	t.Run("F1_2", func(t *testing.T) {
		plan.ask(t, small, "Ready", small, func(s *v1alpha1.GPUNodeLayoutStatus) bool {
			return shows(s, cut) && slices.Equal(s.Changed, []int32{0}) && len(s.ModeChanges) == 0
		})
		whole := []v1alpha1.GPUNodeLayoutCard{plan.whole()}
		plan.ask(t, whole, "Ready", whole, func(s *v1alpha1.GPUNodeLayoutStatus) bool {
			return shows(s, cut) && slices.Equal(s.Changed, []int32{0}) && slices.Equal(s.ModeChanges, []int32{0})
		})
	})
	t.Run("F1_4", func(t *testing.T) {
		if after := asIs(); after != before {
			t.Errorf("the node and its devices before:\n%s\nand after the plans:\n%s", before, after)
		}
	})
}

// handMadeClaim is a claim on a device of the card that no reservation made, by a
// DeviceClass of the run, with the pod that has it allocated.
func handMadeClaim(t *testing.T) string {
	t.Helper()
	ns := newTestNamespace(t, "layout-hand")
	claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hand"}}
	claim.Spec.Devices.Requests = []resourcev1.DeviceRequest{{Name: "gpu", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: ns}}}
	own(t, &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: ns}, Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{
		CEL: &resourcev1.CELDeviceSelector{Expression: fmt.Sprintf("device.driver == %q", card.first.driver)},
	}}}}, claim)
	pod := consumerPod(ns, "hand", claim.Name)
	pod.Spec.TerminationGracePeriodSeconds = ptr.To[int64](1)
	startPod(t, pod)
	return ns + "/" + claim.Name
}

// TestCardWhole: a card that is not cut is shown as whole and can be planned in
// slices, the plan for a whole card is what it is, and its pages show a load as the
// exporter does.
func TestCardWhole(t *testing.T) {
	requireRealCard(t)
	node, devices := cardOf(t)
	plan := newCardPlan(t, node, devices)
	small, whole := []v1alpha1.GPUNodeLayoutCard{plan.sevenSmall()}, []v1alpha1.GPUNodeLayoutCard{plan.whole()}
	t.Run("F1_5", func(t *testing.T) {
		plan.ask(t, small, "Ready", small, func(s *v1alpha1.GPUNodeLayoutStatus) bool {
			return shows(s, whole[0]) && slices.Equal(s.Changed, []int32{0}) && slices.Equal(s.ModeChanges, []int32{0})
		})
	})
	// By rule a plan is what was asked for, and nothing changes when that is the card as
	// it is now.
	t.Run("F1_6", func(t *testing.T) {
		plan.ask(t, whole, "Ready", whole, func(s *v1alpha1.GPUNodeLayoutStatus) bool {
			return shows(s, whole[0]) && len(s.Changed) == 0 && len(s.ModeChanges) == 0
		})
	})
	t.Run("F3_1", func(t *testing.T) {
		_, ga := reservedAssignment(t, "wholecard")
		pages := idlePages(t, ga.Namespace)
		u := loadOf(t, ga)
		u.busy(t)
		loadOnPages(t, pages, u, node)
		settleLoad(t, u.pod)
	})
}

// TestCardLeftEmpty is the last scenario of use, idle and outage: no pod of the run,
// no claim and no program is on the card, and the exporter has read each of its slices
// twice since then without use. In use and idle nothing showed that the card's own tool
// sees the program of a load, as F12_1 does in outage: there the exporter is the proof.
func TestCardLeftEmpty(t *testing.T) {
	requireRealCard(t)
	node, devices := cardOf(t)
	ns, driver, tool := exporterNamespace(t), card.first.driver, newCardTool(t, node)
	poll(t, 2*time.Minute, "nothing on the card", func(ctx context.Context) (bool, string) {
		var pods corev1.PodList
		var claims resourcev1.ResourceClaimList
		if err := errors.Join(k8sClient.List(ctx, &pods), k8sClient.List(ctx, &claims)); err != nil {
			return false, err.Error()
		}
		started := 0
		startedPods.Range(func(any, any) bool { started++; return true })
		if started == 0 {
			t.Fatal("no scenario of this run had a pod: there is nothing to look for")
		}
		for i := range pods.Items {
			if name, ours := startedPods.Load(pods.Items[i].UID); ours {
				return false, fmt.Sprintf("the pod %v is still there", name)
			}
		}
		for i := range claims.Items {
			if a := claims.Items[i].Status.Allocation; a != nil && slices.ContainsFunc(a.Devices.Results, func(r resourcev1.DeviceRequestAllocationResult) bool { return r.Driver == driver }) {
				return false, fmt.Sprintf("the claim %s/%s holds a device", claims.Items[i].Namespace, claims.Items[i].Name)
			}
		}
		says, err := tool.read(ctx)
		return err == nil && len(says.programs) == 0, fmt.Sprintf("%d pods of the run gone, the card's own tool: %+v, %v", started, says, err)
	})
	after, ask := clusterNow(t).Add(sampleAge), askExporter(t) // the last load may show until then
	targets, number := map[string]exporterTarget{}, map[string]int{}
	for _, d := range devices {
		size, _ := deviceMemory(d.Device, driver)
		to, err := deviceTarget(d.Device, driver, ns, size.String())
		if err != nil {
			t.Fatal(err)
		}
		targets[to.profile] = to
		number[to.profile]++
	}
	for _, profile := range slices.Sorted(maps.Keys(targets)) {
		poll(t, sampleAge+4*time.Minute, "each slice "+profile+" at zero in two new readings", func(ctx context.Context) (bool, string) {
			read, err := ask(ctx, targets[profile], 0, after)
			if err == nil {
				err = slicesAtZero(read, number[profile])
			}
			return err == nil, fmt.Sprint(err)
		})
	}
}
