//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/history"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// The usage histories and the node of a reservation (decision 38). The
// history scenarios need the development component deploy/components/
// sim-activity: the simulated source and --usage-history-step=30s. On a real
// card they need the same step with --activity-source=prometheus, and the
// figures are those of a load that runs in a pod on the slice: to be honest
// proof a slot must hold use and memory together.

// historyDenial is the refusal of gpuusagehistory-write-protection.
const historyDenial = "GPU usage histories are written only by the GPU portal controller and cluster administrators"

// historyWait bounds the wait for a written slot: the 30 s step, the
// writer's 30 s wake and a poll or two of the source.
const historyWait = 3 * time.Minute

// slotWait is historyWait, and on a real card, read every minute, the time for
// two more reads.
func slotWait(t *testing.T) time.Duration {
	t.Helper()
	if card.real {
		return historyWait + requireActivitySource(t).wait
	}
	return historyWait
}

// requireHistoryStep fails unless the controller steps its histories by 30 s.
func requireHistoryStep(t *testing.T) {
	t.Helper()
	requireActivitySource(t)
	if v, _ := controllerArg(t, "usage-history-step"); v != "30s" {
		how := "include deploy/components/sim-activity in the overlay you deploy from"
		if card.real {
			how = "add --usage-history-step=30s to the controller's arguments in the overlay you deploy from"
		}
		t.Fatalf("the controller runs with --usage-history-step=%q, this test needs 30s: %s", v, how)
	}
}

// wholeCardReservation reserves the largest size of the first pool that
// publishes two (a whole card: power and temperature are kept) and makes the
// simulated source report it at 35 %, 9 GiB, 300 W and 55 °C. On a real card it
// reserves the asked size, and a load runs in a pod on it until the test ends;
// the instance is then "" for the whole card only, and the use is that load (nil
// with the simulated source).
func wholeCardReservation(t *testing.T, prefix string) (*v1alpha1.GPUReservation, string, *deviceUse) {
	t.Helper()
	requireAssignmentAPI(t)
	if card.real {
		_, ga := reservedAssignment(t, prefix)
		u := inUse(t, ga)
		if card.first.slice == card.first.cardMemory {
			return ga, "", u
		}
		return ga, "a slice of " + card.first.slice, u
	}
	var pool string
	var largest resource.Quantity
	for _, p := range deployedPools(t) {
		var gp v1alpha1.GPUPool
		if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: p}, &gp); err == nil && len(gp.Status.Sizes) >= 2 {
			pool, largest = p, gp.Status.Sizes[len(gp.Status.Sizes)-1]
			break
		}
	}
	if pool == "" {
		t.Fatal("no pool publishes two sizes, this test needs one (the simulated driver's pool A or B)")
	}
	ns := newTestNamespace(t, prefix)
	joinTeam(t, ns)
	ga := newAssignment(ns, "e2e")
	ga.Spec.Pool, ga.Spec.Memory = pool, &largest
	createAssignment(t, ga)
	got := waitForAssignment(t, ga, 3*time.Minute, "phase Reserved with a device", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Device != ""
	})
	uuid, instance := simDevice(t, got)
	card := fmt.Sprintf("DCGM_FI_DEV_POWER_USAGE{UUID=%q} 300\nDCGM_FI_DEV_GPU_TEMP{UUID=%q} 55\n", uuid, uuid)
	setSimActivity(t, simSeries(uuid, instance, 0.35, 9216)+card, "unknown")
	return got, instance, nil
}

// waitForHistory polls the reservation's history until check accepts it.
func waitForHistory(t *testing.T, ga *v1alpha1.GPUReservation, timeout time.Duration, what string, check func(*v1alpha1.GPUUsageHistory) bool) *v1alpha1.GPUUsageHistory {
	t.Helper()
	h := &v1alpha1.GPUUsageHistory{}
	poll(t, timeout, what, func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), h); err != nil {
			return false, err.Error()
		}
		if h.Spec.Fine == nil {
			return false, "no fine series"
		}
		f := h.Spec.Fine
		return check(h), fmt.Sprintf("end %s memory %v util %v power %v temp %v", f.End, f.MemoryMiB, f.UtilizationPercent, f.PowerWatts, f.TemperatureCelsius)
	})
	return h
}

// TestUsageHistoryWritten: the simulated 35 % and 9 GiB of a whole card
// appear in its reservation's history as 35 and 9216 MiB, with 300 W and
// 55 °C; the history is owned by the reservation. On a real card: the use and
// memory of the load, and of a card that is not cut its power and temperature in
// the same slot.
func TestUsageHistoryWritten(t *testing.T) {
	requireHistoryStep(t)
	ga, instance, u := wholeCardReservation(t, "history")
	if instance != "" {
		t.Logf("the largest size is a slice (instance %q): power and temperature are not kept", instance)
	}
	h := waitForHistory(t, ga, slotWait(t), "a slot of 35 % and 9216 MiB, or of the load", func(h *v1alpha1.GPUUsageHistory) bool {
		f := h.Spec.Fine
		if card.real {
			return realSlots(f, u.started, instance == "") > 0
		}
		for i := range f.MemoryMiB {
			if f.MemoryMiB[i] == 9216 && f.UtilizationPercent[i] == 35 &&
				(instance != "" || (len(f.PowerWatts) > i && f.PowerWatts[i] == 300 && f.TemperatureCelsius[i] == 55)) {
				return true
			}
		}
		return false
	})
	ref := metav1.GetControllerOf(h)
	if ref == nil || ref.Kind != "GPUReservation" || ref.UID != ga.UID || h.Spec.Reservation == nil || h.Spec.Reservation.UID != ga.UID {
		t.Errorf("history owners %+v, subject %+v; want the reservation %s", h.OwnerReferences, h.Spec.Reservation, ga.UID)
	}
	if h.Spec.Fine.StepSeconds != 30 {
		t.Errorf("fine step %d s, want 30", h.Spec.Fine.StepSeconds)
	}
}

// cardHistoryOf is the history object of the card the reservation's device
// sits on, and the card's identity, found with the controller's inventory
// and card attribute.
func cardHistoryOf(t *testing.T, ga *v1alpha1.GPUReservation) (client.ObjectKey, string) {
	t.Helper()
	res := getClaim(t, ga.Namespace, ga.Status.ClaimName).Status.Allocation.Devices.Results[0]
	var class resourcev1.DeviceClass
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: ga.Spec.Pool}, &class); err != nil {
		t.Fatalf("read DeviceClass %s: %v", ga.Spec.Pool, err)
	}
	var sliceList resourcev1.ResourceSliceList
	if err := k8sClient.List(opContext(t), &sliceList); err != nil {
		t.Fatalf("list resource slices: %v", err)
	}
	cardAttr, set := controllerArg(t, "card-attribute")
	if !set {
		cardAttr = controller.DefaultCardAttribute
	}
	p, err := inventory.Build(opContext(t), &class, controller.DriverName(&class), sliceList.Items, nil, inventory.Options{CardAttribute: cardAttr})
	if err != nil {
		t.Fatalf("inventory of %s: %v", ga.Spec.Pool, err)
	}
	for i := range p.Cards {
		for _, m := range p.Cards[i].Members {
			if m.Pool == res.Pool && m.Name == res.Device {
				id := p.Cards[i].ID
				return client.ObjectKey{Namespace: policyNamespace, Name: controller.CardHistoryName(ga.Spec.Pool, id)}, id
			}
		}
	}
	t.Fatalf("no card of %s holds the device %s/%s", ga.Spec.Pool, res.Pool, res.Device)
	return client.ObjectKey{}, ""
}

// waitForCardErrors polls a card's history until check accepts its fine
// series; a timeout shows the last slots of what check reads.
func waitForCardErrors(t *testing.T, key client.ObjectKey, what string, check func(*v1alpha1.UsageSeries) bool) *v1alpha1.GPUUsageHistory {
	t.Helper()
	h := &v1alpha1.GPUUsageHistory{}
	poll(t, historyWait, what, func(ctx context.Context) (bool, string) {
		*h = v1alpha1.GPUUsageHistory{}
		if err := k8sClient.Get(ctx, key, h); err != nil {
			return false, err.Error()
		}
		f := h.Spec.Fine
		if f == nil {
			return false, "no fine series"
		}
		last := func(col []int32) []int32 { return col[max(len(col)-8, 0):] }
		return check(f), fmt.Sprintf("end %s, last slots: memory %v use %v xid %v ecc %v", f.End,
			last(f.MemoryMiB), last(f.UtilizationPercent), last(f.XidCode), last(f.ECCUncorrected))
	})
	return h
}

// TestCardErrorHistory (feature F3, decision 98): a reserved card reports Xid
// 79 and an ECC counter of 5, then 7. Its history keeps the code 79 and
// exactly 2 new errors, also once the card shows its errors alone, with no
// memory and no use in those slots. Its reservation, idle and about to be
// released, then reads unknown: the release is withdrawn and nothing is
// released at the date that was announced. The card may hold slots, and the
// controller a counter, of an earlier run: only slots that began after a
// change are judged, on the cluster's clock. About 4 minutes.
func TestCardErrorHistory(t *testing.T) {
	requireWrittenFigures(t)
	requireHistoryStep(t)
	set := setIdleRelease(t, "On")
	ga, uuid, instance := reservedIdleable(t, "card-errors")
	key, cardID := cardHistoryOf(t, ga)
	errorSeries := func(ecc int) string {
		return fmt.Sprintf("DCGM_FI_DEV_XID_ERROR{UUID=%q} 79\nDCGM_FI_DEV_ECC_DBE_AGG_TOTAL{UUID=%q} %d\n", uuid, uuid, ecc)
	}
	// clusterNow is cut to the second, and the controller's node may differ
	// a little from the API server's.
	const clockSlack = 2 * time.Second

	// Idle, a model loaded: 1024 MiB and 0 %.
	setSimDevice(t, uuid, instance, simSeries(uuid, instance, 0, 1024)+errorSeries(5))
	reported := clusterNow(t).Add(clockSlack)
	releaseAt := waitScheduled(t, ga, set).Status.Usage.ReleaseAt.Time
	// The first slot that began after the change must end before the next
	// one, at most two steps later; the warning takes about as long. It is
	// judged from the history at the end, so its write takes no time here.
	time.Sleep(max(untilCluster(t, reported.Add(time.Minute)), 0))
	if left := untilCluster(t, releaseAt); left < 15*time.Second {
		t.Fatalf("only %s left before the release: too late to judge that it is withdrawn", left)
	}

	// The errors alone, two more.
	setSimDevice(t, uuid, instance, errorSeries(7))
	alone := clusterNow(t).Add(clockSlack)
	waitForAssignment(t, ga, usageWait, "Idle Unknown, the release withdrawn", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable) &&
			condition(g, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionFalse, v1alpha1.ReasonIdleReleaseCancelled) &&
			g.Status.Usage != nil && g.Status.Usage.ReleaseAt == nil
	})
	if got := staysUnreleased(t, ga, releaseAt.Add(releaseSlack)); !idleIs(got, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable) {
		t.Errorf("Idle %q after the announced date, want unknown", conditionMessage(got, v1alpha1.ConditionIdle))
	}

	var wrong error
	h := waitForCardErrors(t, key, "a slot with Xid 79 and 1024 MiB, then two with the errors alone", func(f *v1alpha1.UsageSeries) bool {
		base, ok := slotWithXid(f, reported, 79, 1024)
		if !ok {
			return false
		}
		var full int
		full, wrong = judgeCardErrors(f, base, alone, 79, 2)
		return full >= 2
	})
	if wrong != nil {
		t.Errorf("the card's history: %v", wrong)
	}
	if c := h.Spec.Card; c == nil || c.ID != cardID || h.Spec.Pool != ga.Spec.Pool || h.Spec.Reservation != nil {
		t.Errorf("history %s is of card %+v, pool %s, reservation %+v; want card %s of %s", key.Name, c, h.Spec.Pool, h.Spec.Reservation, cardID, ga.Spec.Pool)
	}
	own := waitForHistory(t, ga, historyWait, "the reservation's history", func(h *v1alpha1.GPUUsageHistory) bool {
		return slices.Contains(h.Spec.Fine.MemoryMiB, 1024)
	})
	if f := own.Spec.Fine; f.XidCode != nil || f.ECCUncorrected != nil {
		t.Errorf("the reservation's history holds the card's errors: xid %v, ecc %v", f.XidCode, f.ECCUncorrected)
	}
}

// TestUsageHistoryFenced: a namespace editor with create on histories (as
// OLM's -edit aggregation gives) cannot write one; a viewer of the
// namespace reads it; a viewer of another namespace does not.
func TestUsageHistoryFenced(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, "history-fence")
	other := newTestNamespace(t, "history-other")
	joinTeam(t, ns)
	grantEdit(t, ns)
	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "e2e-gpuusagehistories-edit", Labels: map[string]string{"opengpuaas/test": "true"}},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpuusagehistories"}, Verbs: []string{"create", "update", "delete"}}},
	}
	if err := k8sClient.Create(opContext(t), role); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create role: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), role) })
	grantRole(t, ns, testUser, role.Name)
	forged := func() *v1alpha1.GPUUsageHistory {
		return &v1alpha1.GPUUsageHistory{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "forged"},
			Spec: v1alpha1.GPUUsageHistorySpec{
				Reservation: &v1alpha1.HistoryReservationRef{Name: "forged", UID: "00000000-0000-0000-0000-000000000000"},
				Pool:        firstPool(),
				Fine: &v1alpha1.UsageSeries{StepSeconds: 300, End: metav1.NewTime(time.Now().UTC().Truncate(5 * time.Minute)),
					MemoryMiB: []int32{1}, UtilizationPercent: []int32{1}},
			},
		}
	}
	alice := userClient(t)
	poll(t, time.Minute, "the policy refuses the history", func(ctx context.Context) (bool, string) {
		err := alice.Create(ctx, forged(), client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), historyDenial), fmt.Sprint(err)
	})
	// A cluster administrator may write one; the viewers read it.
	h := forged()
	if err := k8sClient.Create(opContext(t), h); err != nil {
		t.Fatalf("a cluster administrator creates a history: %v", err)
	}
	wantPolicyDenial(t, "a namespace editor deletes a history", alice.Delete(opContext(t), h.DeepCopy(), client.DryRunAll), historyDenial)
	const viewer, stranger = "e2e-history-viewer", "e2e-history-stranger"
	bindView := func(ns, user string) {
		rb := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: user + "-view", Namespace: ns},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
		}
		if err := k8sClient.Create(opContext(t), rb); err != nil {
			t.Fatalf("bind view to %s in %s: %v", user, ns, err)
		}
	}
	bindView(ns, viewer)
	bindView(other, stranger)
	poll(t, time.Minute, "the namespace's viewer reads its history", func(ctx context.Context) (bool, string) {
		err := clientAs(t, viewer).Get(ctx, client.ObjectKeyFromObject(h), &v1alpha1.GPUUsageHistory{})
		return err == nil, fmt.Sprint(err)
	})
	if err := clientAs(t, stranger).Get(opContext(t), client.ObjectKeyFromObject(h), &v1alpha1.GPUUsageHistory{}); !apierrors.IsForbidden(err) {
		t.Errorf("another namespace's viewer reads the history: %v, want forbidden", err)
	}
}

// TestUsageHistoryGoesWithReservation: once the reservation is deleted and
// its billing record ended, the garbage collector deletes its history
// (envtest runs no garbage collector: only this proves it).
func TestUsageHistoryGoesWithReservation(t *testing.T) {
	requireHistoryStep(t)
	ga, _, u := wholeCardReservation(t, "history-gc")
	h := waitForHistory(t, ga, slotWait(t), "a written slot", func(h *v1alpha1.GPUUsageHistory) bool {
		return loadSlots(h.Spec.Fine, card.real, 9216) >= 1
	})
	if u != nil {
		u.seenBusy(t)
		settleLoad(t, u.pod) // it goes with the reservation
	}
	if err := k8sClient.Delete(opContext(t), ga); err != nil {
		t.Fatalf("delete the reservation: %v", err)
	}
	poll(t, 2*time.Minute, "the billing record ended", func(ctx context.Context) (bool, string) {
		r, found, err := (&billing.CRStore{Reader: k8sClient, Writer: k8sClient, Namespace: policyNamespace}).Get(ctx, ga.UID)
		return err == nil && found && r.Ended(), fmt.Sprintf("found %v, err %v", found, err)
	})
	poll(t, 3*time.Minute, "the history deleted with the reservation", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(h), &v1alpha1.GPUUsageHistory{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	t.Cleanup(func() {
		rec := &v1alpha1.GPUUsageRecord{ObjectMeta: metav1.ObjectMeta{Namespace: policyNamespace, Name: string(ga.UID)}}
		_ = k8sClient.Delete(context.Background(), rec)
	})
}

// TestUsageHistoryControllerRestart: a controller restart between slots
// loses no stored slot and stores none twice: the slots written before are
// kept as they were, and the series goes on after it. On a real card the load
// runs on, and a slot that began after the restart must show it: a series of
// empty slots goes on as well.
func TestUsageHistoryControllerRestart(t *testing.T) {
	requireHistoryStep(t)
	ga, _, u := wholeCardReservation(t, "history-restart")
	before := waitForHistory(t, ga, slotWait(t), "two written slots", func(h *v1alpha1.GPUUsageHistory) bool {
		return loadSlots(h.Spec.Fine, card.real, 9216) >= 2
	})
	restartController(t)
	restarted, wait := clusterNow(t), 4*time.Minute
	if card.real {
		wait = max(wait, slotWait(t))
	}
	after := waitForHistory(t, ga, wait, "a slot written after the restart, on a real card with the load", func(h *v1alpha1.GPUUsageHistory) bool {
		return h.Spec.Fine.End.After(before.Spec.Fine.End.Add(time.Minute)) && (!card.real || realSlots(h.Spec.Fine, restarted, false) > 0)
	})
	if u != nil {
		u.seenBusy(t)
		stillRunning(t, u.pod)
	}
	// k slots between the ends; slot i of before is slot i+len(a)-len(b)-k
	// of after (the same index until the ring is full).
	k := int(after.Spec.Fine.End.Sub(before.Spec.Fine.End.Time) / (30 * time.Second))
	b, a := before.Spec.Fine.MemoryMiB, after.Spec.Fine.MemoryMiB
	if k <= 0 || len(a) != min(len(b)+k, v1alpha1.HistoryFinePoints) {
		t.Fatalf("after the restart %d slots ending %s, before %d ending %s: want one slot per 30 s, none twice", len(a), after.Spec.Fine.End, len(b), before.Spec.Fine.End)
	}
	for i := range b {
		if j := i + len(a) - len(b) - k; j >= 0 && b[i] != -1 && a[j] != b[i] {
			t.Errorf("slot %d was %d before the restart, %d after", i, b[i], a[j])
		}
	}
}

// restartController deletes the controller's pods and waits for a new one
// to be ready.
func restartController(t *testing.T) {
	t.Helper()
	selector := client.MatchingLabels{"app.kubernetes.io/component": "controller"}
	var pods corev1.PodList
	if err := k8sClient.List(opContext(t), &pods, client.InNamespace(policyNamespace), selector); err != nil || len(pods.Items) == 0 {
		t.Fatalf("list the controller pods: %d, %v", len(pods.Items), err)
	}
	old := map[string]bool{}
	for i := range pods.Items {
		old[string(pods.Items[i].UID)] = true
		if err := k8sClient.Delete(opContext(t), &pods.Items[i], client.Preconditions{UID: &pods.Items[i].UID}); err != nil && !apierrors.IsNotFound(err) {
			t.Fatalf("delete controller pod %s: %v", pods.Items[i].Name, err)
		}
	}
	poll(t, 3*time.Minute, "a new controller pod ready", func(ctx context.Context) (bool, string) {
		var now corev1.PodList
		if err := k8sClient.List(ctx, &now, client.InNamespace(policyNamespace), selector); err != nil {
			return false, err.Error()
		}
		for _, p := range now.Items {
			if old[string(p.UID)] || !p.DeletionTimestamp.IsZero() {
				continue
			}
			for _, c := range p.Status.Conditions {
				if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
					return true, ""
				}
			}
		}
		return false, fmt.Sprintf("%d pods", len(now.Items))
	})
}

// TestReservationNode: a reservation names the node of its device, the
// slice's; oc get shows it in the Node column; its billing record keeps it.
func TestReservationNode(t *testing.T) {
	t.Parallel()
	_, ga := reservedAssignment(t, "node")
	claim := getClaim(t, ga.Namespace, ga.Status.ClaimName)
	res := claim.Status.Allocation.Devices.Results[0]
	var sliceList resourcev1.ResourceSliceList
	if err := k8sClient.List(opContext(t), &sliceList); err != nil {
		t.Fatalf("list resource slices: %v", err)
	}
	want := ""
	for _, s := range sliceList.Items {
		if s.Spec.Driver == res.Driver && s.Spec.Pool.Name == res.Pool && s.Spec.NodeName != nil &&
			containsDevice(s.Spec.Devices, res.Device) {
			want = *s.Spec.NodeName
		}
	}
	if want == "" {
		t.Fatalf("no slice with a node lists the device %s/%s", res.Pool, res.Device)
	}
	got := waitForAssignment(t, ga, time.Minute, "status.node", func(g *v1alpha1.GPUReservation) bool { return g.Status.Node != "" })
	if got.Status.Node != want {
		t.Errorf("status.node %q, want the slice's %q", got.Status.Node, want)
	}
	out, err := exec.CommandContext(opContext(t), ocBinary(t), "get", "gpureservation", ga.Name, "-n", ga.Namespace).CombinedOutput()
	if err != nil {
		t.Fatalf("oc get: %v: %s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 || !slices.Contains(strings.Fields(lines[0]), "NODE") || !strings.Contains(lines[1], want) {
		t.Errorf("oc get gpureservation:\n%s\nwant a NODE column with %s", out, want)
	}
	poll(t, time.Minute, "the billing record keeps the node", func(ctx context.Context) (bool, string) {
		r, found, err := (&billing.CRStore{Reader: k8sClient, Writer: k8sClient, Namespace: policyNamespace}).Get(ctx, ga.UID)
		return err == nil && found && r.Node == want, fmt.Sprintf("found %v, node %q, err %v", found, r.Node, err)
	})
	t.Cleanup(func() {
		rec := &v1alpha1.GPUUsageRecord{ObjectMeta: metav1.ObjectMeta{Namespace: policyNamespace, Name: string(ga.UID)}}
		_ = k8sClient.Delete(context.Background(), rec)
	})
}

func containsDevice(devs []resourcev1.Device, name string) bool {
	return slices.ContainsFunc(devs, func(d resourcev1.Device) bool { return d.Name == name })
}

// TestPoolHistoryWritten: every listed pool gets a GPUPoolHistory owned by
// its GPUPool, with an hour of capacity (twelve 30 s steps: 6 minutes in
// the development component) and its unmeasured memory.
func TestPoolHistoryWritten(t *testing.T) {
	t.Parallel()
	requireHistoryStep(t)
	pool := firstPool()
	var gp v1alpha1.GPUPool
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: pool}, &gp); err != nil {
		t.Fatalf("read GPUPool %s: %v", pool, err)
	}
	ph := &v1alpha1.GPUPoolHistory{}
	poll(t, 9*time.Minute, "the pool's history with a capacity and the unmeasured memory of its newest hour", func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: pool}, ph); err != nil {
			return false, err.Error()
		}
		h := ph.Spec.Hourly
		// The newest hour may be of an earlier image, without the figure.
		got := history.UnmeasuredHours(h)
		return len(got) > 0 && got[len(got)-1] != v1alpha1.NoReading &&
			slices.ContainsFunc(h.CapacityMiB, func(v int32) bool { return v > 0 }), fmt.Sprintf("%+v, unmeasured %v", h, got)
	})
	if ref := metav1.GetControllerOf(ph); ref == nil || ref.Kind != "GPUPool" || ref.UID != gp.UID {
		t.Errorf("pool history owners %+v, want the GPUPool %s", ph.OwnerReferences, gp.UID)
	}
	if ph.Spec.Hourly.StepSeconds != 360 {
		t.Errorf("hourly step %d s, want 360 (twelve 30 s steps)", ph.Spec.Hourly.StepSeconds)
	}
	// The newest hour says how much held memory was not measured (0 when all
	// was), never more than was held: each mean is rounded alone, by 1 MiB.
	// That it is above 0 in an outage needs a reservation older than the
	// longest activity interval (10 minutes): the controller's tests cover it.
	h := ph.Spec.Hourly
	got := history.UnmeasuredHours(h)
	if last := len(got) - 1; got[last] > h.HeldMiB[last]+1 {
		t.Errorf("the newest hour has %d MiB unmeasured of %d MiB held", got[last], h.HeldMiB[last])
	}
}
