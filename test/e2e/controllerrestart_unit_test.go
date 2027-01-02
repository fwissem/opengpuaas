//go:build !e2e

package e2e

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"os"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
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

// podCluster is a fakeCluster that lists its pods.
type podCluster struct{ *fakeCluster }

func (c podCluster) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	pods := list.(*corev1.PodList)
	for key := range c.objs {
		if strings.HasPrefix(key, "Pod/") {
			var p corev1.Pod
			if err := c.load(key, &p); err != nil {
				return err
			}
			pods.Items = append(pods.Items, p)
		}
	}
	return nil
}

// TestDeleteControllerPods: on a real card only the pods of the Deployment of the start
// of the run are deleted, and only while it stays. A healthy one that took its name, with
// a ReplicaSet and ready pods of its own, loses none.
func TestDeleteControllerPods(t *testing.T) {
	dep := func(uid string) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "controller", UID: types.UID(uid)}}
	}
	ending := dep("dep-uid")
	ending.DeletionTimestamp = ptr.To(metav1.Now())
	known := func(deps ...*appsv1.Deployment) *cardState {
		s := &cardState{}
		for _, d := range deps {
			s.keep(d)
		}
		return s
	}
	for _, tt := range []struct {
		name     string
		start    *cardState
		live     *appsv1.Deployment
		podOwner string // the uid of the Deployment of the ReplicaSet; "" is live's
		ready    bool
		replaced bool // the pod, just before the delete
		deletes  int
		ours     bool // the refusal is errNotOurs
	}{
		{name: "the one of the start", start: known(dep("dep-uid")), live: dep("dep-uid"), ready: true, deletes: 1},
		{name: "a healthy one took its name", start: known(dep("dep-uid")), live: dep("dep-2-uid"), ready: true, ours: true},
		{name: "it is being deleted, its pods ready", start: known(dep("dep-uid")), live: ending, ready: true, ours: true},
		{name: "none at the start", start: known(), live: dep("dep-uid"), ready: true, ours: true},
		{name: "it was being deleted at the start", start: known(ending), live: dep("dep-uid"), ready: true, ours: true},
		{name: "a pod not ready", start: known(dep("dep-uid")), live: dep("dep-uid")},
		{name: "another workload's pod", start: known(dep("dep-uid")), live: dep("dep-uid"), podOwner: "other-uid", ready: true},
		{name: "the pod replaced just before the delete", start: known(dep("dep-uid")), live: dep("dep-uid"), ready: true, replaced: true},
		{name: "simulated, whatever Deployment is there", live: dep("dep-2-uid"), ready: true, deletes: 1},
		{name: "simulated, being deleted", live: ending, ready: true, deletes: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := podCluster{&fakeCluster{}}
			pod := controllerPod("pod", "set", "set-uid", tt.ready)
			pod.Namespace = "ns"
			set := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "set", UID: "set-uid",
				OwnerReferences: ownedBy("Deployment", "controller", cmp.Or(tt.podOwner, string(tt.live.UID)))}}
			for _, obj := range []client.Object{tt.live.DeepCopy(), set, pod.DeepCopy()} {
				if err := c.Create(t.Context(), obj); err != nil {
					t.Fatal(err)
				}
			}
			c.writes = nil
			if tt.replaced {
				c.before = func() { c.objs["Pod/ns/pod"]["metadata"].(map[string]any)["uid"] = "pod-2" }
			}
			live, old, err := deleteControllerPods(t.Context(), c, tt.start, dep(""))
			if (err == nil) != (tt.deletes > 0) || errors.Is(err, errNotOurs) != tt.ours {
				t.Errorf("error %v, want none: %v, not ours: %v", err, tt.deletes > 0, tt.ours)
			}
			if len(c.writes) != tt.deletes || tt.deletes == 0 && c.objs["Pod/ns/pod"] == nil {
				t.Errorf("wrote %v, want %d deletes", c.writes, tt.deletes)
			}
			if err == nil && (live.UID != tt.live.UID || !maps.Equal(old, map[string]bool{"pod": true})) {
				t.Errorf("the Deployment %s with the old pods %v", live.UID, old)
			}
		})
	}
}

// TestControllerRestartAsksForTheStart: restartController needs a cluster, so that it
// deletes nothing itself and names the start of the run is read here.
func TestControllerRestartAsksForTheStart(t *testing.T) {
	src, err := os.ReadFile("history_test.go")
	if err != nil {
		t.Fatal(err)
	}
	_, body, found := strings.Cut(string(src), "func restartController(")
	body, _, _ = strings.Cut(body, "\n}\n")
	if !found || strings.Contains(body, ".Delete(") || !strings.Contains(body, "deleteControllerPods(opContext(t), k8sClient, startOfRun(),") {
		t.Errorf("restartController must delete through deleteControllerPods, with the start of the run:\n%s", body)
	}
}

// TestSharedChangesAskForTheStart: so does each other change of something shared, which
// needs a cluster too: it takes the object of the start of the run (identified), or one
// that this run made.
func TestSharedChangesAskForTheStart(t *testing.T) {
	for _, tt := range []struct{ file, function, want string }{
		{"main_test.go", "change(", "changeShared(k8sClient, atEnd(t), identified(t, obj),"},
		{"portal_admin_teams_test.go", "restorePool(", "keepShared(k8sClient, atEnd(t), identified(t, &v1alpha1.GPUPool{"},
		{"settings_test.go", "setTeamLiteral(", "changeShared(k8sClient, atEnd(t), identified(t, obj),"},
		{"unmanaged_test.go", "TestUnmanagedNodeLeavesPoolB(", "marked := identified(t, &corev1.Node{"},
		{"static_test.go", "recutRealCard(", "node := identified(t, &corev1.Node{"},
		{"portal_test.go", "grantPortalAdmin(", "crb := readAdminBinding(t)\n\tif card.real {\n\t\tif err := cardBefore.grantable(crb, adminBindingMade, user); err != nil {\n\t\t\tt.Fatal(err)"},
		{"quota_test.go", "setTeamSpec(", "changeMade(k8sClient, atEnd(t), gt, card.real,"},
	} {
		src, err := os.ReadFile(tt.file)
		if err != nil {
			t.Fatal(err)
		}
		_, body, found := strings.Cut(strings.ReplaceAll(string(src), "\r\n", "\n"), "\nfunc "+tt.function)
		body, _, _ = strings.Cut(body, "\n}\n")
		if !found || !strings.Contains(body, tt.want) {
			t.Errorf("%s in %s has no %q", tt.function, tt.file, tt.want)
		}
	}
}
