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
