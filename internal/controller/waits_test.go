package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// consistently is the negative counterpart of eventually: it polls check
// every pollEvery for the window and fails the test at the first poll that
// returns a non-empty complaint. The first poll runs at once and the last
// one no later than the window's end (polling stops when less than one
// interval is left), so the window argument alone is the contract.
func consistently(t *testing.T, window time.Duration, what string, check func(ctx context.Context) string) {
	t.Helper()
	consistentlyEvery(t, window, pollEvery, what, check)
}

// consistentlyEvery is consistently with its own poll interval, for checks
// that are heavy (several API calls, the metrics registry) and would contend
// with the controller at pollEvery. It returns the number of polls made.
func consistentlyEvery(t *testing.T, window, every time.Duration, what string, check func(ctx context.Context) string) int {
	t.Helper()
	deadline := time.Now().Add(window)
	polls := 0
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		complaint := check(ctx)
		cancel()
		polls++
		if complaint != "" {
			t.Fatalf("%s: %s", what, complaint)
		}
		if time.Until(deadline) < every {
			return polls
		}
		time.Sleep(every)
	}
}

// podsUntouched returns a complaint when one of the pods is gone or
// terminating, and "" otherwise.
func podsUntouched(ctx context.Context, pods ...*corev1.Pod) string {
	for _, p := range pods {
		var cur corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(p), &cur); err != nil || !cur.DeletionTimestamp.IsZero() {
			return fmt.Sprintf("pod %s/%s: %v, deletion %v", p.Namespace, p.Name, err, cur.DeletionTimestamp)
		}
	}
	return ""
}
