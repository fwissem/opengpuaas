package e2e

// No build tag: make test-unit runs this pure helper's test without a
// cluster; the e2e build uses it in the "last seen" text of pod waits.

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// containerStates describes each container of p, init ones first: its
// state (waiting reason and message, exit code, start), readiness, restarts
// and last termination, so a pod that does not run says why.
func containerStates(p *corev1.Pod) string {
	var parts []string
	for _, s := range slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses) {
		part := fmt.Sprintf("%s: %s ready=%v restarts=%d", s.Name, stateText(s.State), s.Ready, s.RestartCount)
		if s.LastTerminationState.Terminated != nil {
			part += " last " + stateText(s.LastTerminationState)
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return "none reported"
	}
	return strings.Join(parts, "; ")
}

// stateText is one container state in words.
func stateText(st corev1.ContainerState) string {
	switch {
	case st.Waiting != nil:
		return fmt.Sprintf("waiting %s %q", st.Waiting.Reason, st.Waiting.Message)
	case st.Terminated != nil:
		return fmt.Sprintf("terminated %s exit %d %q", st.Terminated.Reason, st.Terminated.ExitCode, st.Terminated.Message)
	case st.Running != nil:
		return "running since " + st.Running.StartedAt.UTC().Format(time.RFC3339)
	}
	return "no state"
}

// podSeen is the "last seen" of a pod wait: phase, node, deletion, the
// conditions not True and the containers' states, so a pod that does not
// run says why.
func podSeen(p *corev1.Pod) string {
	var conds []string
	for _, c := range p.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			conds = append(conds, fmt.Sprintf("%s=%s %s %q", c.Type, c.Status, c.Reason, c.Message))
		}
	}
	return fmt.Sprintf("phase=%s node=%q deleting=%v conditions=[%s] containers=[%s]",
		p.Status.Phase, p.Spec.NodeName, p.DeletionTimestamp != nil, strings.Join(conds, "; "), containerStates(p))
}

// eventAt is when the cluster first saw an event: its eventTime
// (events.k8s.io), else its first timestamp (client-go's recorder), else
// its creation.
func eventAt(e corev1.Event) time.Time {
	switch {
	case !e.EventTime.IsZero():
		return e.EventTime.UTC()
	case !e.FirstTimestamp.IsZero():
		return e.FirstTimestamp.UTC()
	}
	return e.CreationTimestamp.UTC()
}

// eventLastSeen is when the cluster last saw an event: its last timestamp
// (client-go's recorder), its series' last observation (events.k8s.io),
// else when it was first seen (eventAt).
func eventLastSeen(e corev1.Event) time.Time {
	switch {
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.UTC()
	case e.Series != nil && !e.Series.LastObservedTime.IsZero():
		return e.Series.LastObservedTime.UTC()
	}
	return eventAt(e)
}

// eventLines is the last limit events by the time last seen, oldest first,
// one line each (that time, object, type, reason, message, repeats), so an
// event that keeps repeating is kept; "none" without any.
func eventLines(events []corev1.Event, limit int) string {
	if len(events) == 0 {
		return "none"
	}
	sorted := slices.Clone(events)
	slices.SortStableFunc(sorted, func(a, b corev1.Event) int { return eventLastSeen(a).Compare(eventLastSeen(b)) })
	sorted = sorted[max(0, len(sorted)-limit):]
	lines := make([]string, 0, len(sorted))
	for _, e := range sorted {
		line := fmt.Sprintf("%s %s/%s %s %s: %s", eventLastSeen(e).Format(time.TimeOnly),
			e.InvolvedObject.Kind, e.InvolvedObject.Name, e.Type, e.Reason, e.Message)
		n := e.Count
		if e.Series != nil {
			n = max(n, e.Series.Count)
		}
		if n > 1 {
			line += fmt.Sprintf(" (x%d)", n)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func TestContainerStates(t *testing.T) {
	started := metav1.NewTime(time.Date(2026, 12, 18, 19, 2, 7, 0, time.UTC))
	tests := []struct {
		name     string
		status   corev1.PodStatus
		expected string
	}{
		{name: "no status yet", expected: "none reported"},
		{
			name: "waiting",
			status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name: "main", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerError", Message: "device not found"}},
			}}},
			expected: `main: waiting CreateContainerError "device not found" ready=false restarts=0`,
		},
		{
			name: "init then main, restarted after a crash",
			status: corev1.PodStatus{
				InitContainerStatuses: []corev1.ContainerStatus{{
					Name: "init", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Completed"}},
				}},
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: "main", Ready: true, RestartCount: 2,
					State:                corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: started}},
					LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 137, Message: "killed"}},
				}},
			},
			expected: `init: terminated Completed exit 0 "" ready=false restarts=0; ` +
				`main: running since 2026-12-18T19:02:07Z ready=true restarts=2 last terminated Error exit 137 "killed"`,
		},
		{
			name:     "no state",
			status:   corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "main"}}},
			expected: "main: no state ready=false restarts=0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := containerStates(&corev1.Pod{Status: tt.status}); got != tt.expected {
				t.Errorf("containerStates = %s\nwant %s", got, tt.expected)
			}
		})
	}
}

func TestPodSeen(t *testing.T) {
	gone := metav1.NewTime(time.Date(2026, 12, 18, 19, 2, 7, 0, time.UTC))
	tests := []struct {
		name     string
		pod      corev1.Pod
		expected string
	}{
		{name: "new pod", expected: `phase= node="" deleting=false conditions=[] containers=[none reported]`},
		{
			name: "unschedulable",
			pod: corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{
				{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/3 nodes are available"},
			}}},
			expected: `phase=Pending node="" deleting=false conditions=[PodScheduled=False Unschedulable "0/3 nodes are available"] containers=[none reported]`,
		},
		{
			name: "terminating on a node, only the false conditions",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &gone},
				Spec:       corev1.PodSpec{NodeName: "worker-1"},
				Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{
					{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
					{Type: corev1.PodReady, Status: corev1.ConditionFalse, Reason: "ContainersNotReady"},
				}},
			},
			expected: `phase=Running node="worker-1" deleting=true conditions=[Ready=False ContainersNotReady ""] containers=[none reported]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := podSeen(&tt.pod); got != tt.expected {
				t.Errorf("podSeen = %s\nwant %s", got, tt.expected)
			}
		})
	}
}

func TestEventLines(t *testing.T) {
	at := func(s int) time.Time { return time.Date(2026, 12, 18, 19, 2, s, 0, time.UTC) }
	ev := func(kind, name, reason string) corev1.Event {
		return corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(at(59))},
			InvolvedObject: corev1.ObjectReference{Kind: kind, Name: name},
			Type:           corev1.EventTypeWarning, Reason: reason, Message: reason + " message",
		}
	}
	core := ev("Pod", "user", "FailedScheduling") // client-go's recorder: first and last timestamps, a count
	core.FirstTimestamp, core.LastTimestamp, core.Count = metav1.NewTime(at(3)), metav1.NewTime(at(40)), 4
	series := ev("GPUReservation", "e2e", "NoCapacity") // events.k8s.io: eventTime and a series, repeating since early on
	series.EventTime = metav1.NewMicroTime(at(1))
	series.Series = &corev1.EventSeries{Count: 2, LastObservedTime: metav1.NewMicroTime(at(50))}
	bare := ev("ResourceClaim", "c", "Bare") // neither: the creation time
	old := ev("Pod", "old", "Pulled")
	old.FirstTimestamp = metav1.NewTime(at(0))

	if got := eventAt(core); !got.Equal(at(3)) {
		t.Errorf("eventAt(core) = %s, want its first time %s", got, at(3))
	}
	if got := eventAt(series); !got.Equal(at(1)) {
		t.Errorf("eventAt(series) = %s, want its eventTime %s", got, at(1))
	}
	if got := eventAt(bare); !got.Equal(at(59)) {
		t.Errorf("eventAt(bare) = %s, want its creation %s", got, at(59))
	}

	for _, tt := range []struct {
		name string
		e    corev1.Event
		want time.Time
	}{
		{"core: its last timestamp", core, at(40)},
		{"series: its last observed time", series, at(50)},
		{"first timestamp only", old, at(0)},
		{"bare: its creation", bare, at(59)},
	} {
		if got := eventLastSeen(tt.e); !got.Equal(tt.want) {
			t.Errorf("eventLastSeen, %s = %s, want %s", tt.name, got, tt.want)
		}
	}

	// The latest by the last time seen: an event repeating since early on is kept.
	got := eventLines([]corev1.Event{bare, core, old, series}, 2)
	want := "19:02:50 GPUReservation/e2e Warning NoCapacity: NoCapacity message (x2)\n" +
		"19:02:59 ResourceClaim/c Warning Bare: Bare message"
	if got != want {
		t.Errorf("eventLines, the last 2 by last seen:\n%s\nwant\n%s", got, want)
	}
	if got := eventLines(nil, 3); got != "none" {
		t.Errorf("eventLines(nil) = %q, want none", got)
	}
}
