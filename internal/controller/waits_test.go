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
// every pollEvery for the whole window (and at least once) and fails the
// test at the first poll that returns a non-empty complaint. A test that
// proves the controller does NOT act uses it instead of sleeping, so a
// violation is reported as soon as it happens.
func consistently(t *testing.T, window time.Duration, what string, check func(ctx context.Context) string) {
	t.Helper()
	deadline := time.Now().Add(window)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		complaint := check(ctx)
		cancel()
		if complaint != "" {
			t.Fatalf("%s: %s", what, complaint)
		}
		if !time.Now().Before(deadline) {
			return
		}
		time.Sleep(pollEvery)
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
