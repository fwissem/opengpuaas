//go:build !e2e

package e2e

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// workloads answers the reads of controllerPods.
type workloads struct {
	client.Reader
	deps []appsv1.Deployment
	sets []appsv1.ReplicaSet
	pods []corev1.Pod
}

func (w *workloads) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch o := obj.(type) {
	case *appsv1.Deployment:
		for _, d := range w.deps {
			if d.Name == key.Name {
				*o = d
				return nil
			}
		}
	case *appsv1.ReplicaSet:
		for _, s := range w.sets {
			if s.Name == key.Name {
				*o = s
				return nil
			}
		}
	}
	return errors.New("not found")
}

func (w *workloads) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	list.(*corev1.PodList).Items = w.pods
	return nil
}

func ownedBy(kind, name, uid string) []metav1.OwnerReference {
	yes := true
	return []metav1.OwnerReference{{Kind: kind, Name: name, UID: types.UID(uid), Controller: &yes}}
}

func controllerPod(uid, set, setUID string, ready bool) corev1.Pod {
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: uid, UID: types.UID(uid)}}
	if set != "" {
		p.OwnerReferences = ownedBy("ReplicaSet", set, setUID)
	}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}
	return p
}

// TestControllerRestartTouchesOnlyTheController: a pod that only has the label
// stops the restart before anything is deleted; a restart counts once the same
// Deployment has all its pods ready and no old one.
func TestControllerRestartTouchesOnlyTheController(t *testing.T) {
	ours := func(uid string, ready bool) corev1.Pod { return controllerPod(uid, "set", "set-uid", ready) }
	going := ours("new", true)
	going.DeletionTimestamp = &metav1.Time{}
	going.DeletionTimestamp.Time = metav1.Now().Time
	for name, tc := range map[string]struct {
		pods         []corev1.Pod
		replicas     int32
		dep          string
		wantOwned    bool
		wantReplaced bool
	}{
		"a new pod":                       {[]corev1.Pod{ours("new", true)}, 1, "dep-uid", true, true},
		"two new pods":                    {[]corev1.Pod{ours("new", true), ours("new-2", true)}, 2, "dep-uid", true, true},
		"the old pod":                     {[]corev1.Pod{ours("old", true)}, 1, "dep-uid", true, false},
		"the old pod beside a new one":    {[]corev1.Pod{ours("old", true), ours("new", true)}, 2, "dep-uid", true, false},
		"more pods than asked for":        {[]corev1.Pod{ours("new", true), ours("new-2", true)}, 1, "dep-uid", true, false},
		"fewer pods than asked for":       {[]corev1.Pod{ours("new", true)}, 2, "dep-uid", true, false},
		"one of two not ready":            {[]corev1.Pod{ours("new", true), ours("new-2", false)}, 2, "dep-uid", true, false},
		"a new pod being deleted":         {[]corev1.Pod{going}, 1, "dep-uid", true, false},
		"no pod":                          {nil, 1, "dep-uid", true, false},
		"the Deployment was made again":   {[]corev1.Pod{controllerPod("new", "set-2", "set-2-uid", true)}, 1, "dep-2-uid", true, false},
		"a pod of another Deployment":     {[]corev1.Pod{ours("new", true), controllerPod("x", "other", "other-uid", true)}, 1, "dep-uid", false, false},
		"a pod without an owner":          {[]corev1.Pod{controllerPod("x", "", "", true)}, 1, "dep-uid", false, false},
		"a pod of a set since made again": {[]corev1.Pod{controllerPod("x", "set", "set-old-uid", true)}, 1, "dep-uid", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := &workloads{pods: tc.pods}
			w.deps = []appsv1.Deployment{{ObjectMeta: metav1.ObjectMeta{Name: "controller", UID: types.UID(tc.dep)}, Spec: appsv1.DeploymentSpec{Replicas: &tc.replicas}}}
			for set, dep := range map[string]string{"set": "dep-uid", "set-2": "dep-2-uid", "other": "someone-uid"} {
				w.sets = append(w.sets, appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: set, UID: types.UID(set + "-uid"), OwnerReferences: ownedBy("Deployment", "controller", dep)}})
			}
			dep, pods, err := controllerPods(t.Context(), w, "ns", "controller")
			if (err == nil) != tc.wantOwned {
				t.Fatalf("controllerPods: %v, want the pods taken for the controller's: %t", err, tc.wantOwned)
			}
			if err != nil {
				return
			}
			if err := controllerReplaced(dep, "dep-uid", pods, map[string]bool{"old": true}); (err == nil) != tc.wantReplaced {
				t.Errorf("controllerReplaced: %v, want %t", err, tc.wantReplaced)
			}
		})
	}
}

// TestControllerRestartDeletesByUID: a pod that another one has replaced since
// the list is not deleted. restartController needs a cluster, so its one
// delete is read here: the API server refuses it when the UID is another.
func TestControllerRestartDeletesByUID(t *testing.T) {
	src, err := os.ReadFile("history_test.go")
	if err != nil {
		t.Fatal(err)
	}
	_, body, found := strings.Cut(string(src), "func restartController(")
	body, _, _ = strings.Cut(body, "\n}\n")
	if !found || strings.Count(body, ".Delete(") != 1 || !strings.Contains(body, "&pods.Items[i], client.Preconditions{UID: &pods.Items[i].UID})") {
		t.Errorf("restartController must delete once, and by UID:\n%s", body)
	}
}
