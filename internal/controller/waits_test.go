package controller

import (
	"context"
	"fmt"
	"maps"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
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

// queueSnapshot is readQueue without its side effects: it copies the pool's
// moving and created maps under the lock and prunes nothing, so a test can
// poll the gate without doing the controller's bookkeeping for it.
func queueSnapshot(ctx context.Context, pool string) (queueView, error) {
	q := testReconciler.queues.pool(pool)
	q.mu.Lock()
	snap := &poolQueue{moving: maps.Clone(q.moving), created: maps.Clone(q.created)}
	q.mu.Unlock()
	var list v1alpha1.GPUAssignmentList
	if err := k8sClient.List(ctx, &list); err != nil {
		return queueView{}, err
	}
	claims := map[types.NamespacedName]*resourcev1.ResourceClaim{}
	live := map[types.NamespacedName]types.UID{}
	for i := range list.Items {
		a := &list.Items[i]
		if a.Spec.Pool != pool || !a.DeletionTimestamp.IsZero() {
			continue
		}
		live[client.ObjectKeyFromObject(a)] = a.UID
		key := types.NamespacedName{Namespace: a.Namespace, Name: assignmentClaimName(a)}
		var c resourcev1.ResourceClaim
		switch err := k8sClient.Get(ctx, key, &c); {
		case err == nil:
			claims[key] = &c
		case !apierrors.IsNotFound(err):
			return queueView{}, err
		}
	}
	lim := testReconciler.queueLimit(time.Now())
	created := map[types.NamespacedName]createdClaim{}
	for key, c := range snap.created {
		_, seen := claims[types.NamespacedName{Namespace: key.Namespace, Name: ClaimName(key.Name)}]
		if seen || live[key] != c.uid || lim.Now.Sub(c.at) > createdClaimTTL {
			continue
		}
		created[key] = c
	}
	for key, e := range snap.moving {
		if live[key] != e.uid {
			delete(snap.moving, key)
		}
	}
	ga := &v1alpha1.GPUAssignment{}
	v := buildQueueView(ga, pool, list.Items, claims, created, lim)
	addMoving(&v, snap, list.Items, ga.UID, lim)
	return v, nil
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
