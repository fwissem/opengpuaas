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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const (
	// exporterSwitch is the GPU Operator's own label that keeps the exporter on a node.
	exporterSwitch = "nvidia.com/gpu.deploy.dcgm-exporter"

	observeCardsCSV    = "/admin/observe/cards.csv"
	observeProblemsCSV = "/admin/observe/problems.csv"

	unknownSoon = 210 * time.Second // until the product says that it has no readings
	// figuresGone is how long the last figures may stand before the Problems list
	// has them as missing: two slots, the longest time between two reads and the
	// writer's delay (20.5 minutes).
	figuresGone = 21 * time.Minute
	pageLoad    = 12 * time.Minute // until the pages have a load
)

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
	obj   client.Object
	off   map[string]any                         // the merge patch that stops it
	state func(ctx context.Context) (int, error) // its pods, and an error unless they are as they should run
}

// stop stops the part and waits until it has no pod. It returns what starts it
// again, which waits until it runs and returns when it was asked for. Whatever
// happens, the end of the test starts it and is red unless it runs then.
func (s switched) stop(t *testing.T) (start func() time.Time) {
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
	if err := changeShared(k8sClient, keep, s.obj, false, func(*unstructured.Unstructured) map[string]any { return s.off }); err != nil {
		t.Fatal(err)
	}
	poll(t, 3*time.Minute, s.what+" stopped", func(ctx context.Context) (bool, string) {
		n, err := s.state(ctx)
		return n == 0, fmt.Sprintf("%d pods, %v", n, err)
	})
	return func() time.Time {
		t.Helper()
		at := clusterNow(t)
		if err := back(); err != nil {
			t.Fatal(err)
		}
		poll(t, 7*time.Minute, s.what+" runs again", runs)
		return at
	}
}

// exporterOn is the NVIDIA exporter of the node.
func exporterOn(t *testing.T, node string) switched {
	t.Helper()
	ns := exporterNamespace(t)
	return switched{
		what: "the exporter", obj: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}},
		off: map[string]any{"metadata": map[string]any{"labels": map[string]any{exporterSwitch: "false"}}},
		state: func(ctx context.Context) (int, error) {
			pods, err := podsOn(ctx, ns, "nvidia-dcgm-exporter", node)
			if err != nil {
				return -1, err
			}
			if len(pods) != 1 || !podReady(&pods[0]) {
				return len(pods), fmt.Errorf("want one pod that is ready on %s", node)
			}
			return 1, nil
		},
	}
}

// theController is the product's controller.
func theController() switched {
	return switched{
		what: "the controller", obj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: policyNamespace, Name: controllerDeployment}},
		off: map[string]any{"spec": map[string]any{"replicas": 0}},
		state: func(ctx context.Context) (int, error) {
			dep, pods, err := controllerPods(ctx, k8sClient, policyNamespace, controllerDeployment)
			if err != nil {
				return -1, err
			}
			return len(pods.Items), controllerReady(dep, pods)
		},
	}
}

// podsOn are the pods of an app of the GPU Operator on the node.
func podsOn(ctx context.Context, ns, app, node string) ([]corev1.Pod, error) {
	var list corev1.PodList
	if err := k8sClient.List(ctx, &list, client.InNamespace(ns), client.MatchingLabels{"app": app}); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list.Items, func(p corev1.Pod) bool { return p.Spec.NodeName != node }), nil
}

func podReady(p *corev1.Pod) bool {
	return p.DeletionTimestamp.IsZero() && slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// cardTool runs nvidia-smi in the GPU Operator's driver pod of the node.
func cardTool(ctx context.Context, t *testing.T, ns, node string, args ...string) (string, error) {
	t.Helper()
	pods, err := podsOn(ctx, ns, "nvidia-driver-daemonset", node)
	if err != nil || len(pods) != 1 {
		return "", fmt.Errorf("%d driver pods on %s, want one: %w", len(pods), node, errors.Join(err, errNoRow))
	}
	out, err := exec.CommandContext(ctx, ocBinary(t), append([]string{"-n", ns, "exec", pods[0].Name, "-c", "nvidia-driver-ctr", "--", "nvidia-smi"}, args...)...).Output()
	if err != nil {
		return "", fmt.Errorf("nvidia-smi %v: %w", args, err)
	}
	return string(out), nil
}

// readCard is what the card's own tool says now.
func readCard(ctx context.Context, t *testing.T, ns, node string) (toolCard, error) {
	t.Helper()
	answer, err := cardTool(ctx, t, ns, node, "-q", "-x")
	if err != nil {
		return toolCard{}, err
	}
	return readTool(answer)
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
// The pages show no figure that was not read, why, and what to do.
func TestCardOutage(t *testing.T) {
	requireRealCard(t)
	set := requireActivitySource(t)
	requireMeasuredSlice(t)
	node, _ := cardOf(t)
	exporter, began := exporterOn(t, node), clusterNow(t)
	const free = "40192Mi"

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
	flagged := func(t *testing.T, after time.Time) {
		t.Helper()
		poll(t, set.threshold+330*time.Second, "A flagged by a reading after "+after.String(), func(context.Context) (bool, string) {
			cur := look(t)
			err := idleAfter(cur, after)
			if err == nil && cur.Status.Usage.UnknownSince != nil {
				err = fmt.Errorf("unknown since %s", cur.Status.Usage.UnknownSince)
			}
			return err == nil, fmt.Sprint(err)
		})
	}
	unknown := func(t *testing.T) {
		t.Helper()
		poll(t, unknownSoon, "A unknown", func(context.Context) (bool, string) {
			cur := look(t)
			return idleIs(cur, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable) && cur.Status.Usage != nil && cur.Status.Usage.UnknownSince != nil,
				fmt.Sprintf("Idle %q, usage %+v", conditionMessage(cur, v1alpha1.ConditionIdle), cur.Status.Usage)
		})
		away(t, exporter)
	}
	flagged(t, began)
	waitTold(t, first)

	b := reserveOn(t, "outage-b", free, 20*time.Minute)
	bPod := runConsumer(t, b)

	startController := theController().stop(t)
	startExporter := exporter.stop(t)
	time.Sleep(time.Minute)
	startController()
	t.Run("F12_11", unknown)
	t.Run("F12_6b", func(t *testing.T) {
		endsByItself(t, b, bPod, func() { look(t) })
		away(t, exporter)
	})
	t.Run("F3_4", func(t *testing.T) {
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
	})
	back := startExporter()
	t.Run("F3_4b", func(t *testing.T) {
		poll(t, 10*time.Minute, "the pages with new figures", func(context.Context) (bool, string) {
			look(t)
			row, problems, err := pages.figures(node)
			if err == nil {
				err = withFigures(row, problems, back)
			}
			return err == nil, fmt.Sprint(err)
		})
	})
	t.Run("F12_11b", func(t *testing.T) { flagged(t, back) })
	t.Run("F12_1", func(t *testing.T) { threeAgree(t, set, free, node) })

	startExporter = exporter.stop(t)
	t.Run("F12_6", unknown)
	back = startExporter()
	t.Run("F12_6c", func(t *testing.T) { flagged(t, back) })
	t.Run("F12_6d", func(t *testing.T) { toldOnce(t, first) })
}

// away fails unless the part is stopped: what was seen was seen without it.
func away(t *testing.T, s switched) {
	t.Helper()
	if n, err := s.state(opContext(t)); n != 0 {
		t.Fatalf("%s has %d pods (%v), want none until now", s.what, n, err)
	}
}

// endsByItself waits until the reservation is Expired and its pod and claim are
// gone: not before its end, and at most 3.5 minutes after it.
func endsByItself(t *testing.T, ga *v1alpha1.GPUReservation, pod *corev1.Pod, meanwhile func()) {
	t.Helper()
	end := ga.Status.ExpiresAt.Time
	gone := func(ctx context.Context, obj client.Object, uid types.UID) (bool, error) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		return apierrors.IsNotFound(err) || err == nil && obj.GetUID() != uid, client.IgnoreNotFound(err)
	}
	claim := getClaim(t, ga.Namespace, ga.Status.ClaimName)
	poll(t, untilCluster(t, end)+210*time.Second, ga.Name+" ended by its own time", func(ctx context.Context) (bool, string) {
		meanwhile()
		var cur v1alpha1.GPUReservation
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &cur); err != nil {
			return false, err.Error()
		}
		noPod, podErr := gone(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name}}, pod.UID)
		noClaim, claimErr := gone(ctx, &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: claim.Namespace, Name: claim.Name}}, claim.UID)
		seen := fmt.Sprintf("phase %s, pod gone %v, claim gone %v, %v", cur.Status.Phase, noPod, noClaim, errors.Join(podErr, claimErr))
		if cur.UID != ga.UID || clusterNow(t).Before(end) && (cur.Status.Phase != v1alpha1.PhaseReserved || noPod || noClaim) { //nolint:contextcheck // it bounds its read with its own timeout
			t.Fatalf("before its end %s: %s", end, seen)
		}
		return cur.Status.Phase == v1alpha1.PhaseExpired && noPod && noClaim, seen
	})
}

// threeAgree loads a slice of the size and is red unless the product, the exporter
// and the card's own tool agree about it.
func threeAgree(t *testing.T, set usageSettings, size, node string) {
	t.Helper()
	began, ns := clusterNow(t), exporterNamespace(t)
	u := loadOf(t, reserveOn(t, "outage-load", size, time.Hour))
	figuresAgree(t, set, u, began, func() {
		poll(t, 3*time.Minute, "the exporter and the card's own tool agree", func(ctx context.Context) (bool, string) {
			cut, err := cardTool(ctx, t, ns, node, "mig", "-lgi")
			if err != nil {
				return false, err.Error()
			}
			instance, err := toolInstance(cut, u.target.profile)
			if err != nil {
				return false, err.Error()
			}
			tool, err := readCard(ctx, t, ns, node)
			if err != nil {
				return false, err.Error()
			}
			read, err := u.ask(ctx, u.target, 0, u.started)
			if err == nil {
				err = toolAgrees(read, tool, instance)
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
		files := map[string]string{}
		for _, path := range []string{
			o, o + "/cards", o + "/cards/" + key.Name, o + "/time", o + "/problems",
			o + "/models.csv", observeCardsCSV, observeProblemsCSV, o + "/time/hours.csv", o + "/time/days.csv", o + "/time/teams.csv",
		} {
			body, err := pages.file(path)
			if err != nil {
				t.Error(err)
			}
			files[path] = body
		}
		for path, column := range map[string]string{
			o + "/models.csv": "cards", o + "/time/hours.csv": "capacity_gb", o + "/time/days.csv": "hours_counted", observeCardsCSV: "compute_percent",
		} {
			if v, err := most(files[path], column); err != nil || !(v > 0) {
				t.Errorf("%s: %s is at most %v (%v), want more than 0", path, column, v, err)
			}
		}
		for _, path := range []string{o + "/models.csv", observeCardsCSV} {
			if !strings.Contains(files[path], card.first.model) {
				t.Errorf("%s does not name the model %s", path, card.first.model)
			}
		}
	})
	t.Run("F14_1", func(t *testing.T) {
		var jobs []string
		for _, ep := range metricsEndpoints {
			jobs = append(jobs, ep.service)
		}
		ask := thanosQuery(t, fmt.Sprintf("up{namespace=%q}", portalNamespace))
		poll(t, time.Minute, "the user workload monitoring alone reads the product", func(context.Context) (bool, string) {
			r, err := ask()
			if err == nil {
				err = userStackReads(r, jobs)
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
	cur := p.obj.DeepCopy()
	before := cur.DeepCopy()
	cur.Spec.Cards = cards
	if err := k8sClient.Patch(opContext(t), cur, client.MergeFrom(before)); err != nil {
		t.Fatalf("ask for the layout %+v: %v", cards, err)
	}
	p.obj.Spec = *cur.Spec.DeepCopy()
	asked := cur.Generation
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
	})
	t.Run("F1_4", func(t *testing.T) {
		if after := asIs(); after != before {
			t.Errorf("the node and its devices before:\n%s\nand after the plans:\n%s", before, after)
		}
	})
}

// getClaimObject names the reservation's claim.
func getClaimObject(ga *v1alpha1.GPUReservation) *resourcev1.ResourceClaim {
	return &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ga.Namespace, Name: ga.Status.ClaimName}}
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
	// The plan that TestCardLayout could make of the cut card is this one by rule: what
	// was asked for. Here it must be the card as it is now.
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
// twice since then without use.
func TestCardLeftEmpty(t *testing.T) {
	requireRealCard(t)
	node, devices := cardOf(t)
	ns, driver := exporterNamespace(t), card.first.driver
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
		tool, err := readCard(ctx, t, ns, node)
		return err == nil && tool.programs == 0, fmt.Sprintf("%d pods of the run gone, the card's own tool: %+v, %v", started, tool, err)
	})
	after, ask := clusterNow(t), askExporter(t)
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
		poll(t, 4*time.Minute, "each slice "+profile+" at zero in two new readings", func(ctx context.Context) (bool, string) {
			read, err := ask(ctx, targets[profile], 0, after)
			if err == nil {
				err = slicesAtZero(read, number[profile])
			}
			return err == nil, fmt.Sprint(err)
		})
	}
}
