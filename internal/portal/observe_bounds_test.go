package portal

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// eventLists counts the event lists in flight, over every load.
type eventLists struct {
	Kube
	mu                   sync.Mutex
	inFlight, most, seen int
	limits               map[int64]bool
}

func (k *eventLists) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.EventList); !ok {
		return k.Kube.List(ctx, list, opts...)
	}
	k.mu.Lock()
	k.inFlight++
	k.seen++
	k.most = max(k.most, k.inFlight)
	k.limits[(&client.ListOptions{}).ApplyOptions(opts).Limit] = true
	k.mu.Unlock()
	time.Sleep(200 * time.Microsecond)
	defer func() {
		k.mu.Lock()
		k.inFlight--
		k.mu.Unlock()
	}()
	return k.Kube.List(ctx, list, opts...)
}

// TestObserveEventsHeldAreFew: an event's message has no bound at the API and
// a team writes the events of its namespace, so the Observe pages hold ten of
// them at a time, one list in the whole portal, however many load a page.
func TestObserveEventsHeldAreFew(t *testing.T) {
	t.Parallel()
	s := problemsServer(t)
	for i := range 45 {
		s.kube.events = append(s.kube.events, controllerWarning("team-a", kindGPUReservation, fmt.Sprintf("x-%d", i), "u", "PodStopFailed", s.clk.Now()))
	}
	card := cardPath(t, s, "pool-a", 0)
	k := &eventLists{Kube: s.srv.kube, limits: map[int64]bool{}}
	s.srv.kube = k
	var wg sync.WaitGroup
	for range 4 {
		for _, p := range []string{problemsPath, "/admin/observe/problems.csv", card} {
			wg.Go(func() {
				if rec := s.do(http.MethodGet, p, "root"); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "cannot be read") {
					t.Errorf("GET %s: %d, or events not read", p, rec.Code)
				}
			})
		}
	}
	wg.Wait()
	if k.most != 1 || !reflect.DeepEqual(k.limits, map[int64]bool{10: true}) {
		t.Errorf("of %d event lists, %d at once with the limits %v; want one at a time of 10", k.seen, k.most, k.limits)
	}
}

// TestObserveEventsWaitEnds: a load whose time is over while it waits for its
// turn says that the events were not read.
func TestObserveEventsWaitEnds(t *testing.T) {
	t.Parallel()
	s := problemsServer(t)
	s.srv.eventTurn <- struct{}{} // another load reads
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	events, note := s.srv.controllerEvents(ctx, kindNode, metav1.NamespaceDefault, "nodes")
	if len(events) != 0 || !strings.Contains(note, "The events of the nodes cannot be read now") {
		t.Errorf("%d events, note %q", len(events), note)
	}
}

// TestWholeNodesAreTrimmed: of a node only what a problem needs is kept.
func TestWholeNodesAreTrimmed(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	kept := map[string]string{labelGPUPresent: labelTrue, v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse, v1alpha1.LabelMIGConfigState: "failed"}
	labels := map[string]string{"kubernetes.io/hostname": "h", "example.com/owner": "o"}
	for k, v := range kept {
		labels[k] = v
	}
	since := metav1.NewTime(s.clk.Now())
	allocatable := corev1.ResourceList{"cpu": resource.MustParse("8"), "nvidia.com/gpu": resource.MustParse("2"), "example.com/x": resource.MustParse("1")}
	s.kube.nodes = []corev1.Node{{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: types.UID("u"), Labels: labels, Annotations: map[string]string{"a": "b"},
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "m"}}},
		Spec: corev1.NodeSpec{ProviderID: "p", Taints: []corev1.Taint{{Key: "k"}}},
		Status: corev1.NodeStatus{Allocatable: allocatable, Capacity: allocatable,
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse},
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "r", Message: "m", LastHeartbeatTime: since, LastTransitionTime: since}},
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeHostName, Address: "a"}}, Images: []corev1.ContainerImage{{SizeBytes: 1}}, NodeInfo: corev1.NodeSystemInfo{KernelVersion: "k"}},
	}, {
		// Without a device-plugin GPU: that its resources were read is kept.
		ObjectMeta: metav1.ObjectMeta{Name: "node-b"}, Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{"cpu": resource.MustParse("8")}},
	}, {
		ObjectMeta: metav1.ObjectMeta{Name: "node-c"},
	}}
	got, note := s.srv.wholeNodes(t.Context())
	want := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "u", Labels: kept}, Status: corev1.NodeStatus{
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: since}},
			Allocatable: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("2")}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-b", Labels: map[string]string{}}, Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{"nvidia.com/gpu": {}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-c", Labels: map[string]string{}}},
	}
	if note != "" || !reflect.DeepEqual(got, want) {
		t.Errorf("note %q, kept\n%+v\nwant\n%+v", note, got, want)
	}
}

// TestErrorsOfWithoutFigures: why a card without a current figure shows no
// error: the date of the errors' own reading when it is the newest, else the
// reason of the figures.
func TestErrorsOfWithoutFigures(t *testing.T) {
	t.Parallel()
	const none = v1alpha1.NoReading
	now := newFakeClock().Now()
	old := now.Add(-time.Hour) // the newest slot closed 55 min ago
	empty := usageSeries(old, 5*time.Minute, []int32{none, none}, []int32{none, none})
	warm := usageSeries(old, 5*time.Minute, []int32{none, none}, []int32{none, none})
	warm.TemperatureCelsius, warm.XidCode = []int32{40, 41}, []int32{79, none}
	late := usageSeries(old, 5*time.Minute, []int32{1, none}, []int32{1, none})
	late.XidCode = []int32{none, 79}
	for name, tt := range map[string]struct {
		fine *v1alpha1.UsageSeries
		want string
	}{
		"no history":                  {nil, "the figures' reason"},
		"no reading at all":           {empty, "the figures' reason"},
		"figures newer than an error": {warm, "the figures' reason"},
		"an error newer than figures": {late, "last read 55 min ago"},
	} {
		got := errorsOf(&v1alpha1.GPUUsageHistorySpec{Fine: tt.fine}, "the figures' reason", now)
		if want := (errorWords{Xid: reading{Why: tt.want}, ECC: reading{Why: tt.want}}); got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
	// The counter goes on long after the code: it is not today's.
	long := usageSeries(now.Add(-6*time.Minute), 5*time.Minute, repeat(12, none), repeat(12, none))
	long.XidCode, long.ECCUncorrected = repeat(12, none), repeat(12, 0)
	long.XidCode[2] = 79
	want := errorWords{Xid: reading{Why: whyNotInLast}, ECC: reading{Value: "0 uncorrected memory errors in 1 h"}}
	if got := errorsOf(&v1alpha1.GPUUsageHistorySpec{Fine: long}, "the figures' reason", now); got != want {
		t.Errorf("the counter alone: %+v, want %+v", got, want)
	}
}

// TestObserveFileNotesAreGuarded: a note may begin with the name an
// administrator gave a pool.
func TestObserveFileNotesAreGuarded(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	gp := gpuPool("pool-a", false, "20Gi")
	gp.Spec.DisplayName = "=1+1"
	s.invr.gpuPools = []v1alpha1.GPUPool{gp}
	lines := observeFile(t, s, "/admin/observe/cards.csv")
	if last := lines[len(lines)-1]["card"]; !strings.HasPrefix(last, "'=1+1") || !strings.Contains(last, "is switched off") {
		t.Errorf("the note %q, want it guarded", last)
	}
}

// TestObserveProblemsFileIsBounded: 2000 problems, and how many there are.
func TestObserveProblemsFileIsBounded(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	for i := range maxProblemsFile + 5 {
		r := assignment(fmt.Sprintf("big-%04d", i), "pool-a", "", "", v1alpha1.PhaseFailed)
		r.Namespace, r.Status.Team = "team-d", "team-d"
		r.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonOverQuota}}
		s.invr.assignments = append(s.invr.assignments, r)
	}
	lines := observeFile(t, s, "/admin/observe/problems.csv")
	if last := lines[len(lines)-1]["problem"]; len(lines) != 2001 || last != "Only the first 2000 of 2005 problems are in this file" {
		t.Errorf("%d lines, the last %q", len(lines), last)
	}
}
