package controller

import (
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Envtest tests of gpuusagehistory-write-protection and of who reads a
// history (decision 38): written only by the controller, a reservation's
// history owned by its reservation, a card's in the application namespace
// without owner, a pool's owned by its GPUPool; read by whoever reads the
// reservation.

// Refusals of gpuusagehistory-write-protection.
const (
	historyWriterDenial      = "GPU usage histories are written only by the GPU portal controller and cluster administrators"
	historyFinalizerDenial   = "the GPU portal controller sets no finalizer on a usage history"
	historyReservationDenial = "the GPU portal controller writes a reservation's usage history only owned by that reservation"
	historyCardDenial        = "the GPU portal controller writes a card's usage history only in its own namespace, without owner, named card- and 16 hexadecimal digits"
	historyPoolDenial        = "the GPU portal controller writes a pool's history only owned by that GPUPool"
	historyMetadataDenial    = "the GPU portal controller sets no annotation and only its own labels on a usage history"
)

// historiesEditRole grants on both kinds what OLM aggregates into edit.
const historiesEditRole = "envtest-gpuusagehistories-edit"

const historyUID = types.UID("0b7a1f6e-3c1d-4a51-9a59-3f1a2b3c4d5e")

// ownedHistory is a reservation's history in ns, owned as the controller
// writes it.
func ownedHistory(ns, name string) *v1alpha1.GPUUsageHistory {
	h := newUsageHistory(name)
	h.Namespace = ns
	h.Spec.Reservation.UID = historyUID
	h.OwnerReferences = []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation",
		Name: name, UID: historyUID, Controller: ptr.To(true)}}
	return h
}

// historyTestPool names the card histories the policy tests create: a pool
// the suite's controller does not list, so its live history writer never
// writes or deletes an object of that name.
const historyTestPool = "history-test.example.com"

// cardHistory is a card's history in ns, named as the controller names it
// after key (CardHistoryName) for historyTestPool.
func cardHistory(ns, key string) *v1alpha1.GPUUsageHistory {
	h := newUsageHistory(CardHistoryName(historyTestPool, key))
	h.Namespace = ns
	h.Spec.Reservation, h.Spec.Card = nil, &v1alpha1.HistoryCardRef{ID: "node-a/gpu-0", Node: "node-a"}
	return h
}

func poolHistory(name string, owner *metav1.OwnerReference) *v1alpha1.GPUPoolHistory {
	h := &v1alpha1.GPUPoolHistory{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if owner != nil {
		h.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	return h
}

func TestPolicyGPUUsageHistoryWrites(t *testing.T) {
	ctx := testCtx(t)
	dry := client.DryRunAll
	if err := adminClient.Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: historiesEditRole},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{v1alpha1.GroupVersion.Group},
			Resources: []string{"gpuusagehistories", "gpupoolhistories"}, Verbs: []string{"*"}}},
	}); err != nil {
		t.Fatalf("create role: %v", err)
	}
	t.Cleanup(func() {
		_ = adminClient.Delete(testCtx(t), &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: historiesEditRole}})
	})
	user := newNamespace(t, true)
	editor := rest.ImpersonationConfig{UserName: "hugo", Groups: []string{"system:authenticated"}}
	bindClusterRole(t, user, historiesEditRole, userSubject(editor.UserName))
	waitForAccess(t, editor.UserName, user, "create", v1alpha1.GroupVersion.Group, "gpuusagehistories")
	hugo := clientAs(t, editor)
	controller := clientAs(t, controllerIdentity)

	// A namespace editor writes no history: no squatting a future
	// reservation's name, no forged chart.
	wantDeniedWith(t, "an editor creates a history in their namespace", hugo.Create(ctx, ownedHistory(user, "hugo"), dry), historyWriterDenial)
	stored := ownedHistory(user, "stored")
	if err := adminClient.Create(ctx, stored); err != nil {
		t.Fatalf("a cluster administrator creates a history: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), stored) })
	edited := stored.DeepCopy()
	edited.Spec.Fine.MemoryMiB[0] = 99
	wantDeniedWith(t, "an editor updates a history", hugo.Update(ctx, edited, dry), historyWriterDenial)
	forged := stored.DeepCopy()
	forged.Spec.Fine.XidCode, forged.Spec.Fine.ECCUncorrected = []int32{79, 79, 79}, []int32{1, 1, 1}
	wantDeniedWith(t, "an editor adds GPU errors to a history", hugo.Update(ctx, forged, dry), historyWriterDenial)
	wantDeniedWith(t, "an editor deletes a history", hugo.Delete(ctx, stored.DeepCopy(), dry), historyWriterDenial)

	// The controller: a reservation's history only owned by it.
	wantAllowed(t, "the controller creates an owned history", controller.Create(ctx, ownedHistory(user, "ok"), dry))
	for _, tc := range []struct {
		name   string
		mutate func(*v1alpha1.GPUUsageHistory)
		want   string
	}{
		{"without owner", func(h *v1alpha1.GPUUsageHistory) { h.OwnerReferences = nil }, historyReservationDenial},
		{"owned by another name", func(h *v1alpha1.GPUUsageHistory) { h.OwnerReferences[0].Name = "other" }, historyReservationDenial},
		{"owned by another uid", func(h *v1alpha1.GPUUsageHistory) { h.OwnerReferences[0].UID = "other" }, historyReservationDenial},
		{"naming another reservation", func(h *v1alpha1.GPUUsageHistory) { h.Spec.Reservation.Name = "other" }, historyReservationDenial},
		{"owned by another kind", func(h *v1alpha1.GPUUsageHistory) { h.OwnerReferences[0].Kind = "GPUPool" }, historyReservationDenial},
		{"owned without controller", func(h *v1alpha1.GPUUsageHistory) { h.OwnerReferences[0].Controller = nil }, historyReservationDenial},
		{"with two owners", func(h *v1alpha1.GPUUsageHistory) {
			h.OwnerReferences = append(h.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "y"})
		}, historyReservationDenial},
		{"with a finalizer", func(h *v1alpha1.GPUUsageHistory) { h.Finalizers = []string{"example.com/hold"} }, historyFinalizerDenial},
		{"with an annotation", func(h *v1alpha1.GPUUsageHistory) { h.Annotations = map[string]string{"x": "y"} }, historyMetadataDenial},
		{"with a label of its own", func(h *v1alpha1.GPUUsageHistory) { h.Labels = map[string]string{"example.com/x": "y"} }, historyMetadataDenial},
	} {
		h := ownedHistory(user, "bad")
		tc.mutate(h)
		wantDeniedWith(t, "the controller creates a history "+tc.name, controller.Create(ctx, h, dry), tc.want)
	}
	wantAllowed(t, "the controller deletes a history", controller.Delete(ctx, stored.DeepCopy(), dry))

	// A card's history: the application namespace, without owner.
	labelled := cardHistory("opengpuaas", "card-ok")
	labelled.Labels = map[string]string{LabelPartOf: PartOfValue, LabelPoolHash: shortHash(historyTestPool)}
	wantAllowed(t, "the controller creates a card's history with its labels", controller.Create(ctx, labelled, dry))
	misnamed := cardHistory("opengpuaas", "card-misnamed")
	misnamed.Name = "card-not-a-hash"
	wantDeniedWith(t, "the controller creates a card's history of another name", controller.Create(ctx, misnamed, dry), historyCardDenial)
	wantDeniedWith(t, "the controller creates a card's history elsewhere", controller.Create(ctx, cardHistory(user, "card-elsewhere"), dry), historyCardDenial)
	ownedCard := cardHistory("opengpuaas", "card-owned")
	ownedCard.OwnerReferences = ownedHistory("opengpuaas", "card-owned").OwnerReferences
	wantDeniedWith(t, "the controller creates an owned card's history", controller.Create(ctx, ownedCard, dry), historyCardDenial)

	// A pool's history: owned by the GPUPool of its name. Pools of this test
	// only: the suite's history writer owns the listed pools' histories.
	pool, otherPool := "history-"+randomSuffix(t)+".example.com", "history-"+randomSuffix(t)+".example.com"
	poolOwner := &metav1.OwnerReference{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUPool", Name: pool, UID: "1234"}
	wantAllowed(t, "the controller creates a pool's history", controller.Create(ctx, poolHistory(pool, poolOwner), dry))
	wantDeniedWith(t, "the controller creates a pool's history without owner", controller.Create(ctx, poolHistory(pool, nil), dry), historyPoolDenial)
	wantDeniedWith(t, "the controller creates a pool's history of another name",
		controller.Create(ctx, poolHistory(otherPool, poolOwner), dry), historyPoolDenial)
	// A pool's history is cluster-scoped: a namespace's edit role never
	// reaches it; one bound cluster-wide (a widened role) meets the policy.
	if err := hugo.Create(ctx, poolHistory(pool, poolOwner), dry); !apierrors.IsForbidden(err) {
		t.Errorf("a namespace editor creates a pool's history: %v, want forbidden", err)
	}
	crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: historiesEditRole + "-hugo"},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: historiesEditRole},
		Subjects: []rbacv1.Subject{userSubject(editor.UserName)}}
	if err := adminClient.Create(ctx, crb); err != nil {
		t.Fatalf("bind the role cluster-wide: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), crb) })
	waitForAccess(t, editor.UserName, "", "create", v1alpha1.GroupVersion.Group, "gpupoolhistories")
	wantDeniedWith(t, "a user with a cluster-wide create creates a pool's history", hugo.Create(ctx, poolHistory(pool, poolOwner), dry), historyWriterDenial)

	// The garbage collector deletes a history with its owner.
	gc := "system:serviceaccount:kube-system:generic-garbage-collector"
	bindClusterRole(t, user, historiesEditRole, userSubject(gc))
	waitForAccess(t, gc, user, "delete", v1alpha1.GroupVersion.Group, "gpuusagehistories")
	kube := clientAs(t, rest.ImpersonationConfig{UserName: gc, Groups: []string{"system:authenticated"}})
	wantAllowed(t, "the garbage collector deletes a history", kube.Delete(ctx, stored.DeepCopy(), dry))
}

// TestGPUUsageHistoryReaders: whoever views a namespace reads its histories
// (the view aggregate), and nobody else's; the controller holds no list or
// watch (it reads by name, uncached).
func TestGPUUsageHistoryReaders(t *testing.T) {
	ctx := testCtx(t)
	mine, theirs := newNamespace(t, true), newNamespace(t, true)
	h := ownedHistory(mine, "read")
	if err := adminClient.Create(ctx, h); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), h) })
	viewer := rest.ImpersonationConfig{UserName: "vera", Groups: []string{"system:authenticated"}}
	other := rest.ImpersonationConfig{UserName: "otto", Groups: []string{"system:authenticated"}}
	bindClusterRole(t, mine, "opengpuaas-gpureservations-view", userSubject(viewer.UserName))
	bindClusterRole(t, theirs, "opengpuaas-gpureservations-view", userSubject(other.UserName))
	waitForAccess(t, viewer.UserName, mine, "list", v1alpha1.GroupVersion.Group, "gpuusagehistories")
	waitForAccess(t, other.UserName, theirs, "list", v1alpha1.GroupVersion.Group, "gpuusagehistories")

	vera, otto := clientAs(t, viewer), clientAs(t, other)
	var got v1alpha1.GPUUsageHistory
	if err := vera.Get(ctx, client.ObjectKeyFromObject(h), &got); err != nil {
		t.Errorf("a viewer of the namespace gets its history: %v", err)
	}
	var list v1alpha1.GPUUsageHistoryList
	if err := vera.List(ctx, &list, client.InNamespace(mine)); err != nil || len(list.Items) != 1 {
		t.Errorf("a viewer lists the namespace's histories: %d, %v", len(list.Items), err)
	}
	if err := otto.Get(ctx, client.ObjectKeyFromObject(h), &got); !apierrors.IsForbidden(err) {
		t.Errorf("another namespace's user gets the history: %v, want forbidden", err)
	}
	if err := vera.Create(ctx, ownedHistory(mine, "vera"), client.DryRunAll); !apierrors.IsForbidden(err) {
		t.Errorf("a viewer creates a history: %v, want forbidden", err)
	}
	controller := clientAs(t, controllerIdentity)
	if err := controller.List(ctx, &list, client.InNamespace(mine)); !apierrors.IsForbidden(err) {
		t.Errorf("the controller lists histories: %v, want forbidden (no list, no informer)", err)
	}
	if err := controller.Get(ctx, client.ObjectKeyFromObject(h), &got); err != nil {
		t.Errorf("the controller gets a history by name: %v", err)
	}
}
