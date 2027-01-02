package e2e

// Shared with controllerrestart_unit_test.go, so that what restartController
// may delete, and what it takes for a restart, is tested offline.
import (
	"context"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// controllerComponent is the label of the controller's pods. Any pod can have
// it, so it only finds them; their owners tell whose they are.
var controllerComponent = client.MatchingLabels{"app.kubernetes.io/component": "controller"}

// controllerPods returns the controller's Deployment and its pods, by owner UID
// (Deployment, ReplicaSet, pod). A pod with the label that is not the
// Deployment's is an error: nothing may be deleted then, nor counted.
func controllerPods(ctx context.Context, c client.Reader, ns, name string) (*appsv1.Deployment, *corev1.PodList, error) {
	var dep appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &dep); err != nil {
		return nil, nil, fmt.Errorf("read the controller Deployment: %w", err)
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(ns), controllerComponent); err != nil {
		return nil, nil, fmt.Errorf("list the controller pods: %w", err)
	}
	for _, p := range pods.Items {
		set := metav1.GetControllerOf(&p)
		if set == nil || set.Kind != "ReplicaSet" {
			return nil, nil, fmt.Errorf("pod %s has the controller's label and no ReplicaSet", p.Name)
		}
		var rs appsv1.ReplicaSet
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: set.Name}, &rs); err != nil {
			return nil, nil, fmt.Errorf("read the ReplicaSet of pod %s: %w", p.Name, err)
		}
		if rs.UID != set.UID || !metav1.IsControlledBy(&rs, &dep) {
			return nil, nil, fmt.Errorf("pod %s has the controller's label and belongs to another workload", p.Name)
		}
	}
	return &dep, &pods, nil
}

// controllerReady returns an error unless pods are exactly the ones dep asks
// for, all ready and none being deleted.
func controllerReady(dep *appsv1.Deployment, pods *corev1.PodList) error {
	want := 1
	if dep.Spec.Replicas != nil {
		want = int(*dep.Spec.Replicas)
	}
	if want == 0 || len(pods.Items) != want {
		return fmt.Errorf("%d controller pods, the Deployment asks for %d", len(pods.Items), want)
	}
	for _, p := range pods.Items {
		ready := slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		})
		if !ready || !p.DeletionTimestamp.IsZero() {
			return fmt.Errorf("controller pod %s: ready %t, deletion %v", p.Name, ready, p.DeletionTimestamp)
		}
	}
	return nil
}

// controllerReplaced returns an error until the same Deployment has all its
// pods ready and none of them is one of old.
func controllerReplaced(dep *appsv1.Deployment, was types.UID, pods *corev1.PodList, old map[string]bool) error {
	if dep.UID != was {
		return fmt.Errorf("the controller Deployment was made again")
	}
	for _, p := range pods.Items {
		if old[string(p.UID)] {
			return fmt.Errorf("controller pod %s is still there", p.Name)
		}
	}
	return controllerReady(dep, pods)
}
