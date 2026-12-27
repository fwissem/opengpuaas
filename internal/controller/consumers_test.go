package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// livePodEntry creates a pod that uses ga's claim and returns its reservedFor
// entry: the controller prunes the entries of pods that do not exist
// (decision 46), so a consumer needs a real pod.
func livePodEntry(t *testing.T, ga *v1alpha1.GPUReservation, name string) resourcev1.ResourceClaimConsumerReference {
	t.Helper()
	p := createPod(t, consumerPod(ga.Namespace, name, ClaimName(ga.Name)))
	return podEntry(p.Name, p.UID)
}

// staleEntries returns entries of pods that do not exist: one never made, one
// whose name another pod took (its own UID differs).
func staleEntries(t *testing.T, ga *v1alpha1.GPUReservation) []resourcev1.ResourceClaimConsumerReference {
	t.Helper()
	taken := createPod(t, consumerPod(ga.Namespace, "taken", ClaimName(ga.Name)))
	return []resourcev1.ResourceClaimConsumerReference{
		podEntry("never-made", types.UID("11111111-2222-3333-4444-"+randomSuffix(t)+"0000")),
		podEntry(taken.Name, types.UID("55555555-6666-7777-8888-"+randomSuffix(t)+"0000")),
	}
}

func entryNames(c *resourcev1.ResourceClaim) []string {
	names := make([]string, 0, len(c.Status.ReservedFor))
	for _, r := range c.Status.ReservedFor {
		names = append(names, r.Name)
	}
	return names
}

// TestPrunePatch: the patch removes the given entries from the last to the
// first, each guarded by its UID, the whole by the version, and never
// touches the allocation.
func TestPrunePatch(t *testing.T) {
	t.Parallel()
	claim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{ResourceVersion: "7"},
		Status: resourcev1.ResourceClaimStatus{
			Allocation: &resourcev1.AllocationResult{},
			ReservedFor: []resourcev1.ResourceClaimConsumerReference{
				podEntry("a", "ua"), {APIGroup: v1alpha1.GroupVersion.Group, Resource: "gpureservations", Name: "r", UID: "ur"}, podEntry("b", "ub"),
			},
		},
	}
	data, err := prunePatch(claim, []int{0, 2})
	if err != nil {
		t.Fatal(err)
	}
	var ops []jsonPatchOp
	if err := json.Unmarshal(data, &ops); err != nil {
		t.Fatal(err)
	}
	want := []jsonPatchOp{
		{Op: "test", Path: "/metadata/resourceVersion", Value: "7"},
		{Op: "test", Path: "/status/reservedFor/2/uid", Value: "ub"},
		{Op: "remove", Path: "/status/reservedFor/2"},
		{Op: "test", Path: "/status/reservedFor/0/uid", Value: "ua"},
		{Op: "remove", Path: "/status/reservedFor/0"},
	}
	if !slices.Equal(ops, want) {
		t.Errorf("ops = %+v, want %+v", ops, want)
	}
}

// pruneReader serves pods by name (a UID, or an error; absent: NotFound),
// as metadata or whole, and the claim, as the API server would; it counts
// the reads. Its list of the namespace's pods shows the pods with a UID that
// its field selector matches, but not the unlisted ones (made after the
// list), or fails with listErr.
type pruneReader struct {
	client.Reader
	pods  map[string]podRead
	claim *resourcev1.ResourceClaim
	gets  *int
	// lists counts the lists; nil: a list is a test failure (nil deref).
	lists   *int
	listErr error
}

// podRead is a pod as read: running on a node unless phase, unscheduled
// or deleting say otherwise.
type podRead struct {
	uid         types.UID
	err         error
	unlisted    bool
	phase       corev1.PodPhase
	unscheduled bool
	deleting    bool
}

func (p podRead) pod(key client.ObjectKey) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, UID: p.uid},
		Spec: corev1.PodSpec{NodeName: "node-1"}, Status: corev1.PodStatus{Phase: cmp.Or(p.phase, corev1.PodRunning)}}
	if p.unscheduled {
		pod.Spec.NodeName = ""
	}
	if p.deleting {
		pod.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	}
	return pod
}

func (r pruneReader) List(_ context.Context, obj client.ObjectList, opts ...client.ListOption) error {
	*r.lists++
	if r.listErr != nil {
		return r.listErr
	}
	lo := (&client.ListOptions{}).ApplyOptions(opts)
	list := obj.(*metav1.PartialObjectMetadataList) //nolint:forcetypeassert // only pods are listed here
	for name, p := range r.pods {
		pod := p.pod(client.ObjectKey{Name: name})
		matches := lo.FieldSelector == nil ||
			lo.FieldSelector.Matches(fields.Set{"status.phase": string(pod.Status.Phase), "spec.nodeName": pod.Spec.NodeName})
		if p.err == nil && !p.unlisted && matches {
			list.Items = append(list.Items, metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: name, UID: p.uid}})
		}
	}
	return nil
}

func (r pruneReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	*r.gets++
	p, isPod := r.pods[key.Name]
	switch o := obj.(type) {
	case *metav1.PartialObjectMetadata, *corev1.Pod:
		if !isPod {
			return apierrors.NewNotFound(corev1.Resource("pods"), key.Name)
		}
		if p.err != nil {
			return p.err
		}
		if pod, ok := o.(*corev1.Pod); ok {
			p.pod(key).DeepCopyInto(pod)
			return nil
		}
		o.SetName(key.Name)
		o.SetNamespace(key.Namespace)
		o.SetUID(p.uid)
	case *resourcev1.ResourceClaim:
		r.claim.DeepCopyInto(o)
	default:
		return fmt.Errorf("unexpected read of %T", obj)
	}
	return nil
}

// pruneClient's status patch fails with err, or succeeds and leaves the
// claim with the entries of after, as the API server's answer would.
type pruneClient struct {
	client.Client
	err     error
	after   []resourcev1.ResourceClaimConsumerReference
	patches *int
}

func (c pruneClient) Status() client.SubResourceWriter { return pruneStatus{c: c} }

type pruneStatus struct {
	client.SubResourceWriter
	c pruneClient
}

func (s pruneStatus) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
	*s.c.patches++
	if s.c.err != nil {
		return s.c.err
	}
	claim := obj.(*resourcev1.ResourceClaim) //nolint:forcetypeassert // only claims are patched here
	claim.Status.ReservedFor = s.c.after
	claim.ResourceVersion += "-pruned"
	return nil
}

// TestStalePodUIDs: an entry is stale only on the API server's word (the
// pod is not found, or another pod has its name); a pod that exists with
// the entry's UID is kept, and so is one that cannot be read, without
// stopping the check of the others. Non-pod entries are never read.
func TestStalePodUIDs(t *testing.T) {
	t.Parallel()
	unavailable := apierrors.NewServiceUnavailable("etcd timeout")
	forbidden := apierrors.NewForbidden(corev1.Resource("pods"), "p1", errors.New("no"))
	for _, tc := range []struct {
		name      string
		pods      map[string]podRead
		wantStale map[types.UID]string
		wantErr   error
	}{
		{"not found: removed", map[string]podRead{}, map[types.UID]string{"u1": "p1"}, nil},
		{"another UID under the name: removed", map[string]podRead{"p1": {uid: "other"}}, map[types.UID]string{"u1": "p1"}, nil},
		{"same UID: kept", map[string]podRead{"p1": {uid: "u1"}}, map[types.UID]string{}, nil},
		// Decision 54 (audit C-2): a pod that is done, as Kubernetes'
		// resourceclaim controller reads it, gives its device back even
		// while a finalizer keeps its object.
		{"succeeded: removed", map[string]podRead{"p1": {uid: "u1", phase: corev1.PodSucceeded}}, map[types.UID]string{"u1": "p1"}, nil},
		{"failed: removed", map[string]podRead{"p1": {uid: "u1", phase: corev1.PodFailed, deleting: true}}, map[types.UID]string{"u1": "p1"}, nil},
		{"deleting on no node: removed", map[string]podRead{"p1": {uid: "u1", phase: corev1.PodPending, unscheduled: true, deleting: true}}, map[types.UID]string{"u1": "p1"}, nil},
		{"deleting on a node: kept", map[string]podRead{"p1": {uid: "u1", deleting: true}}, map[types.UID]string{}, nil},
		{"pending on no node: kept", map[string]podRead{"p1": {uid: "u1", phase: corev1.PodPending, unscheduled: true}}, map[types.UID]string{}, nil},
		{"read error: kept", map[string]podRead{"p1": {err: unavailable}}, map[types.UID]string{}, unavailable},
		{"forbidden: kept", map[string]podRead{"p1": {err: forbidden}}, map[types.UID]string{}, forbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gets := 0
			r := &GPUReservationReconciler{apiReader: pruneReader{pods: tc.pods, gets: &gets}}
			reservedFor := []resourcev1.ResourceClaimConsumerReference{
				podEntry("p1", "u1"),
				{APIGroup: ReservationAPIGroup, Resource: ReservationResource, Name: "r", UID: "ur"},
			}
			stale, err := r.stalePodUIDs(context.Background(), "ns", reservedFor)
			if (err != nil) != (tc.wantErr != nil) || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Errorf("err = %v, want %v", err, tc.wantErr)
			}
			if len(stale) != len(tc.wantStale) || !maps.Equal(stale, tc.wantStale) {
				t.Errorf("stale = %v, want %v", stale, tc.wantStale)
			}
			if gets != 1 {
				t.Errorf("%d reads, want 1: one per pod entry, none for the reservation's", gets)
			}
		})
	}

	t.Run("an unreadable pod does not stop the others", func(t *testing.T) {
		t.Parallel()
		gets := 0
		r := &GPUReservationReconciler{apiReader: pruneReader{gets: &gets, pods: map[string]podRead{
			"broken": {err: unavailable}, "live": {uid: "ul"},
		}}}
		stale, err := r.stalePodUIDs(context.Background(), "ns", []resourcev1.ResourceClaimConsumerReference{
			podEntry("broken", "ub"), podEntry("gone", "ug"), podEntry("live", "ul"),
		})
		if !errors.Is(err, unavailable) {
			t.Errorf("err = %v, want it to wrap the read error", err)
		}
		if want := map[types.UID]string{"ug": "gone"}; !maps.Equal(stale, want) {
			t.Errorf("stale = %v, want %v", stale, want)
		}
	})
}

// TestStalePodUIDsManyEntries: past maxPodReads pod entries, one list of the
// namespace's pods replaces the reads of the entries it shows live, and only
// the others are read (security review M4: a pod-churning user must not
// cost a read per entry per reconcile). Still only the API server's word
// removes an entry: a pod missing from the list but found by its read (made
// after the list) is kept, and a failed list prunes nothing.
func TestStalePodUIDsManyEntries(t *testing.T) {
	t.Parallel()
	livePods := func() (map[string]podRead, []resourcev1.ResourceClaimConsumerReference) {
		pods := map[string]podRead{}
		var refs []resourcev1.ResourceClaimConsumerReference
		for i := range maxPodReads {
			name, uid := fmt.Sprintf("p%d", i), types.UID(fmt.Sprintf("u%d", i))
			pods[name] = podRead{uid: uid}
			refs = append(refs, podEntry(name, uid))
		}
		return pods, refs
	}
	listFailed := errors.New("list refused")
	for _, tc := range []struct {
		name string
		// extra is the entry past the bound, how its pod reads, and what the
		// list does.
		extra               podRead
		present             bool
		listErr             error
		wantStale           map[types.UID]string
		wantLists, wantGets int
		wantErr             error
	}{
		{name: "all live: one list, no read", extra: podRead{uid: "ux"}, present: true, wantStale: map[types.UID]string{}, wantLists: 1},
		{name: "one gone: read to confirm, removed", wantStale: map[types.UID]string{"ux": "px"}, wantLists: 1, wantGets: 1},
		{name: "made after the list: kept", extra: podRead{uid: "ux", unlisted: true}, present: true, wantStale: map[types.UID]string{}, wantLists: 1, wantGets: 1},
		// Decision 54: the list shows only pods not done, so a finished one
		// is read, and removed on its read's word.
		{name: "one finished: read to confirm, removed", extra: podRead{uid: "ux", phase: corev1.PodFailed}, present: true, wantStale: map[types.UID]string{"ux": "px"}, wantLists: 1, wantGets: 1},
		{name: "one unscheduled: read, kept", extra: podRead{uid: "ux", phase: corev1.PodPending, unscheduled: true}, present: true, wantStale: map[types.UID]string{}, wantLists: 1, wantGets: 1},
		{name: "list failed: nothing removed", present: false, listErr: listFailed, wantLists: 1, wantErr: listFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pods, refs := livePods()
			if tc.present {
				pods["px"] = tc.extra
			}
			refs = append(refs, podEntry("px", "ux"))
			gets, lists := 0, 0
			r := &GPUReservationReconciler{apiReader: pruneReader{pods: pods, gets: &gets, lists: &lists, listErr: tc.listErr}}
			stale, err := r.stalePodUIDs(context.Background(), "ns", refs)
			if !errors.Is(err, tc.wantErr) || (err != nil) != (tc.wantErr != nil) {
				t.Errorf("err = %v, want %v", err, tc.wantErr)
			}
			if len(stale) != len(tc.wantStale) || !maps.Equal(stale, tc.wantStale) {
				t.Errorf("stale = %v, want %v", stale, tc.wantStale)
			}
			if lists != tc.wantLists || gets != tc.wantGets {
				t.Errorf("%d lists and %d reads, want %d and %d", lists, gets, tc.wantLists, tc.wantGets)
			}
		})
	}
}

// TestPruneStaleConsumersCountsEach: two stale entries pruned in one patch
// count two, on a pool of their own; the live pod's entry stays.
func TestPruneStaleConsumersCountsEach(t *testing.T) {
	t.Parallel()
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns", UID: "ur"},
		Spec: v1alpha1.GPUReservationSpec{Pool: "prune-counts-each"}}
	own, live := reservationEntry(ga), podEntry("live", "ul")
	claim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "gpur-r", Namespace: "ns", UID: "c", ResourceVersion: "5"},
		Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{},
			ReservedFor: []resourcev1.ResourceClaimConsumerReference{own, podEntry("gone-1", "ug1"), live, podEntry("gone-2", "ug2")}},
	}
	gets, patches := 0, 0
	r := &GPUReservationReconciler{
		apiReader: pruneReader{pods: map[string]podRead{"live": {uid: "ul"}}, claim: claim.DeepCopy(), gets: &gets},
		client:    pruneClient{after: []resourcev1.ResourceClaimConsumerReference{own, live}, patches: &patches},
		recorder:  record.NewFakeRecorder(8),
	}
	before := counterValue(t, staleConsumersPruned, ga.Spec.Pool)
	r.pruneStaleConsumers(context.Background(), ga, claim)
	if got := counterValue(t, staleConsumersPruned, ga.Spec.Pool) - before; got != 2 {
		t.Errorf("%s grew by %v, want 2", metricStalePruned, got)
	}
	if patches != 1 || !slices.Equal(entryNames(claim), []string{"r", "live"}) {
		t.Errorf("%d patches, claim lists %v; want one patch leaving r and live", patches, entryNames(claim))
	}
	// One event for the prune, not one per entry (security review L1: a burst
	// would use up the reservation's event budget and hide its other events).
	rec := r.recorder.(*record.FakeRecorder) //nolint:forcetypeassert // set above
	if n := len(rec.Events); n != 1 {
		t.Fatalf("%d events, want 1", n)
	}
	if e, want := <-rec.Events, "Normal "+eventStaleConsumerPruned+" removed from claim gpur-r the reservedFor entries of pods that are gone (2): gone-1, gone-2"; e != want {
		t.Errorf("event %q, want %q", e, want)
	}
}

// TestPruneMessage: the event names at most five pods, then the count of the
// others.
func TestPruneMessage(t *testing.T) {
	t.Parallel()
	names := []string{"a", "b", "c", "d", "e", "f", "g"}
	for _, tc := range []struct {
		n    int
		want string
	}{
		{1, "removed from claim c1 the reservedFor entries of pods that are gone (1): a"},
		{5, "removed from claim c1 the reservedFor entries of pods that are gone (5): a, b, c, d, e"},
		{7, "removed from claim c1 the reservedFor entries of pods that are gone (7): a, b, c, d, e and 2 more"},
	} {
		if got := pruneMessage("c1", names[:tc.n]); got != tc.want {
			t.Errorf("pruneMessage(%d names) = %q, want %q", tc.n, got, tc.want)
		}
	}
}

// TestPruneStaleConsumersFailSafe: the prune patches only while the
// reservation's own entry is on the claim, as read and as read again from
// the API server, and only the same claim; a refused patch leaves the
// claim as read and counts nothing. Each case counts on its own pool.
func TestPruneStaleConsumersFailSafe(t *testing.T) {
	t.Parallel()
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns", UID: "ur"}}
	own := reservationEntry(ga)
	claimWith := func(uid types.UID, entries ...resourcev1.ResourceClaimConsumerReference) *resourcev1.ResourceClaim {
		return &resourcev1.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "gpur-r", Namespace: "ns", UID: uid, ResourceVersion: "5"},
			Status:     resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{}, ReservedFor: entries},
		}
	}
	gone := podEntry("gone", "ug")
	refused := apierrors.NewInvalid(schema.GroupKind{Group: resourcev1.GroupName, Kind: "ResourceClaim"}, "gpur-r", nil)
	for _, tc := range []struct {
		name     string
		claim    *resourcev1.ResourceClaim // as the reconcile read it
		fresh    *resourcev1.ResourceClaim // as the API server serves it
		patchErr error
		// wantReads counts the API reads, wantPatches the patches tried,
		// wantPruned the counter's growth.
		wantReads, wantPatches int
		wantPruned             float64
	}{
		{name: "own entry absent: nothing read", claim: claimWith("c", gone), fresh: claimWith("c", gone)},
		{name: "claim replaced since: no patch", claim: claimWith("c", own, gone), fresh: claimWith("c2", own, gone), wantReads: 2},
		{name: "own entry gone since: no patch", claim: claimWith("c", own, gone), fresh: claimWith("c", gone), wantReads: 2},
		{name: "patch refused: claim left as read", claim: claimWith("c", own, gone), fresh: claimWith("c", own, gone),
			patchErr: refused, wantReads: 2, wantPatches: 1},
		{name: "patch failed: claim left as read", claim: claimWith("c", own, gone), fresh: claimWith("c", own, gone),
			patchErr: errors.New("connection reset"), wantReads: 2, wantPatches: 1},
		{name: "pruned", claim: claimWith("c", own, gone), fresh: claimWith("c", own, gone), wantReads: 2, wantPatches: 1, wantPruned: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gets, patches := 0, 0
			r := &GPUReservationReconciler{
				apiReader: pruneReader{pods: map[string]podRead{}, claim: tc.fresh, gets: &gets},
				client:    pruneClient{err: tc.patchErr, after: []resourcev1.ResourceClaimConsumerReference{own}, patches: &patches},
				recorder:  record.NewFakeRecorder(8),
			}
			ga := ga.DeepCopy()
			ga.Spec.Pool = "prune-" + strings.ReplaceAll(tc.name, " ", "-")
			before := counterValue(t, staleConsumersPruned, ga.Spec.Pool)
			claim := tc.claim.DeepCopy()
			r.pruneStaleConsumers(context.Background(), ga, claim)
			if gets != tc.wantReads || patches != tc.wantPatches {
				t.Errorf("%d reads and %d patches, want %d and %d", gets, patches, tc.wantReads, tc.wantPatches)
			}
			want := tc.claim
			if tc.wantPruned > 0 {
				want = claimWith("c", own)
				want.ResourceVersion = "5-pruned"
			}
			if claim.ResourceVersion != want.ResourceVersion || !slices.Equal(claim.Status.ReservedFor, want.Status.ReservedFor) {
				t.Errorf("claim at %s with %v, want %s with %v", claim.ResourceVersion, entryNames(claim), want.ResourceVersion, entryNames(want))
			}
			if got := counterValue(t, staleConsumersPruned, ga.Spec.Pool) - before; got != tc.wantPruned {
				t.Errorf("%s grew by %v, want %v", metricStalePruned, got, tc.wantPruned)
			}
			// Decision 47: one Normal event per pruned entry, naming the pod
			// and the claim, so a wave of prunes is visible.
			var events []string
			for rec := r.recorder.(*record.FakeRecorder); len(rec.Events) > 0; { //nolint:forcetypeassert // set above
				events = append(events, <-rec.Events)
			}
			var wantEvents []string
			if tc.wantPruned > 0 {
				wantEvents = []string{"Normal " + eventStaleConsumerPruned + " removed from claim gpur-r the reservedFor entries of pods that are gone (1): gone"}
			}
			if !slices.Equal(events, wantEvents) {
				t.Errorf("events %q, want %q", events, wantEvents)
			}
		})
	}
}

// Envtest runs no resourceclaim controller: nothing prunes reservedFor but
// the controller, as on Kubernetes 1.35 where the resourceclaim controller
// refuses claims carrying the reservation's entry (decision 46).

// TestStaleConsumersPrunedWhileReserved: the entries of pods that are gone
// (never made, or another pod under the name) are pruned while the
// reservation holds its claim, and only pods that exist are listed as
// consumers; a live pod's entry stays.
func TestStaleConsumersPrunedWhileReserved(t *testing.T) {
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "stale", time.Hour))
	before := counterValue(t, staleConsumersPruned, testDeviceClass)
	live := livePodEntry(t, ga, "live")
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, staleEntries(t, ga)...)
		c.Status.ReservedFor = append(c.Status.ReservedFor, live)
	})
	eventually(t, waitTimeout, "stale entries pruned, the live one kept", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return len(c.Status.ReservedFor) == 2 && ourEntry(c, ga) != nil && slices.Contains(entryNames(c), "live") &&
			c.Status.Allocation != nil, fmt.Sprint(entryNames(c))
	})
	waitForAssignment(t, ga, "only the live pod listed", func(g *v1alpha1.GPUReservation) bool {
		return slices.Equal(g.Status.Consumers, []string{"live"})
	})
	// Other reservations of the pool may prune at the same time (the exact
	// count is pinned on a pool of its own by TestPruneStaleConsumersCountsEach).
	if got := counterValue(t, staleConsumersPruned, testDeviceClass) - before; got < 2 {
		t.Errorf("%s grew by %v, want at least 2", metricStalePruned, got)
	}
}

// TestDeletedConsumerDroppedWithoutClaimEvent: on Kubernetes 1.35 nothing
// writes the claim when a user pod goes, and the controller caches only
// allocation pods, so no event follows the deletion; while the claim lists
// pods, the reservation is checked again every consumerRecheck, and the
// pod's entry and its name in status.consumers go within that time.
func TestDeletedConsumerDroppedWithoutClaimEvent(t *testing.T) {
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "user-gone", time.Hour))
	user := livePodEntry(t, ga, "user")
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) { c.Status.ReservedFor = append(c.Status.ReservedFor, user) })
	waitForAssignment(t, ga, "the user listed", func(g *v1alpha1.GPUReservation) bool {
		return slices.Equal(g.Status.Consumers, []string{"user"})
	})
	if err := clientAs(t, nodeIdentity).Delete(testCtx(t), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ga.Namespace, Name: user.Name}},
		client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	eventually(t, consumerRecheck+waitTimeout, "the entry pruned and no consumer listed", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		g, err := getAssignment(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return len(c.Status.ReservedFor) == 1 && ourEntry(c, ga) != nil && len(g.Status.Consumers) == 0,
			fmt.Sprintf("reservedFor=%v consumers=%v", entryNames(c), g.Status.Consumers)
	})
}

// TestReleaseWithStaleConsumers: a reservation whose claim lists only pods
// that are gone (the allocation pod's entry included) is released at once
// when deleted: no ClaimInUse wait for a stop date, no pod stopped, the
// claim and the reservation gone, the record closed at the release.
func TestReleaseWithStaleConsumers(t *testing.T) { forEachStore(t, releaseWithStaleConsumers) }

func releaseWithStaleConsumers(t *testing.T, store billing.Store) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "stuck", time.Hour)
	pod := waitForPod(t, ga)
	allocate(t, ga, pod)
	waitForPodGone(t, ga)
	// Nobody drops the allocation pod's entry: the controller does.
	waitForAssignment(t, ga, "Reserved without consumers", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && len(g.Status.Consumers) == 0
	})
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))
	stoppedBefore := counterValue(t, expiryPodsStopped, testDeviceClass)
	// A workload pod used the claim and went; its entry stays behind.
	user := createPod(t, consumerPod(ns, "gpu-workload", ClaimName(ga.Name)))
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID))
	})
	waitForAssignment(t, ga, "the workload listed", func(g *v1alpha1.GPUReservation) bool { return len(g.Status.Consumers) == 1 })
	if err := clientAs(t, nodeIdentity).Delete(testCtx(t), user, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	if err := k8sClient.Delete(testCtx(t), ga.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	deleted := time.Now()
	eventually(t, waitTimeout, "reservation removed and allocation cleared", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return len(c.Status.ReservedFor) == 0 && c.Status.Allocation == nil, fmt.Sprintf("reservedFor=%v", entryNames(c))
	})
	// The scheduler's finalizer goes once the claim is unused.
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.RemoveFinalizer(c, resourcev1.Finalizer) })
	waitForAssignmentGone(t, ga)
	if late := time.Since(deleted); late > inUseRequeue {
		t.Errorf("released %s after the delete, want at once (no wait for pods that are gone)", late)
	}
	rec := waitForRecord(t, store, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
	if end := rec.Intervals[len(rec.Intervals)-1].End; end.Before(deleted.Add(-time.Second)) || end.After(time.Now()) {
		t.Errorf("interval closed at %s, want at the release (deleted %s)", end, deleted)
	}
	if rec.EndReason != v1alpha1.UsageEndDeleted {
		t.Errorf("end reason %q, want Deleted", rec.EndReason)
	}
	if got := counterValue(t, expiryPodsStopped, testDeviceClass) - stoppedBefore; got != 0 {
		t.Errorf("%s grew by %v, want 0: no pod existed to stop", metricExpiryPodsStopped, got)
	}
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventClaimInUse); n != 0 {
		t.Errorf("%d ClaimInUse events, want none", n)
	}
}

// TestReclaimWhileStoppingKeepsReason: Reclaim now pressed on a reservation
// whose release already passed its stop date (StoppingPods, the pod still
// terminating) ends Reclaimed once the pod is gone: the condition, one
// event, the counter, the record. Before decision 46 the reclaim was
// applied only when it moved the stop date, so this one ended Deleted.
func TestReclaimWhileStoppingKeepsReason(t *testing.T) {
	forEachStore(t, func(t *testing.T, store billing.Store) {
		ctx := testCtx(t)
		ns := newNamespace(t, true)
		ga := reserve(t, createAssignment(t, ns, "reclaim-late", time.Hour))
		waitForRecord(t, store, ga, "one open interval", intervals(1, true))
		user := livePodEntry(t, ga, "user")
		updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })
		updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) { c.Status.ReservedFor = append(c.Status.ReservedFor, user) })
		if err := k8sClient.Delete(ctx, ga.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		waitForAssignment(t, ga, "waiting for the pod", func(g *v1alpha1.GPUReservation) bool {
			return hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse)
		})
		// The stop date passes: the pod is stopped (no kubelet here, so it
		// stays terminating).
		setDeleteAfter(t, ga, time.Now().Add(-time.Second))
		waitForAssignment(t, ga, "stopping the pod", func(g *v1alpha1.GPUReservation) bool {
			return hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonStoppingPods)
		})
		reclaimsBefore := counterValue(t, reclaims, testDeviceClass)
		value, err := ReclaimValue(time.Now(), "urgent job")
		if err != nil {
			t.Fatal(err)
		}
		patch := client.RawPatch(types.MergePatchType,
			[]byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, v1alpha1.AnnotationReclaim, value)))
		if err := k8sClient.Patch(ctx, ga.DeepCopy(), patch); err != nil {
			t.Fatal(err)
		}
		waitForAssignment(t, ga, "the reclaim applied", func(g *v1alpha1.GPUReservation) bool {
			return meta.IsStatusConditionTrue(g.Status.Conditions, v1alpha1.ConditionReclaimed)
		})
		// The kubelet ends the pod: the controller prunes its entry itself.
		if err := clientAs(t, nodeIdentity).Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: user.Name}},
			client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		eventually(t, waitTimeout, "reservation removed and allocation cleared", func(ctx context.Context) (bool, string) {
			c, err := getClaim(ctx, ga)
			if err != nil {
				return apierrors.IsNotFound(err), err.Error()
			}
			return len(c.Status.ReservedFor) == 0 && c.Status.Allocation == nil, fmt.Sprintf("reservedFor=%v", entryNames(c))
		})
		updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.RemoveFinalizer(c, resourcev1.Finalizer) })
		waitForAssignmentGone(t, ga)
		rec := waitForRecord(t, store, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
		if rec.EndReason != v1alpha1.UsageEndReclaimed {
			t.Errorf("end reason %q, want Reclaimed", rec.EndReason)
		}
		if n := countEvents(t, ga, corev1.EventTypeWarning, eventReclaimed); n != 1 {
			t.Errorf("%d Reclaimed events, want 1", n)
		}
		if got := counterValue(t, reclaims, testDeviceClass) - reclaimsBefore; got != 1 {
			t.Errorf("%s grew by %v, want 1", metricReclaims, got)
		}
	})
}

// TestFinishedConsumerHeldByFinalizer (decision 54, audit C-2): a consumer
// pod whose tenant set a finalizer on it is stopped at the stop date, ends
// (the kubelet marks it Failed) and stays as an object; its entry is pruned
// as the entry of a pod that is done, so the release completes. Before,
// a pod that existed in any state kept its entry, and the GPU for ever.
func TestFinishedConsumerHeldByFinalizer(t *testing.T) {
	ctx := testCtx(t)
	ns := newNamespace(t, true)
	ga := reserve(t, createAssignment(t, ns, "held", time.Hour))
	pod := consumerPod(ns, "kept", ClaimName(ga.Name))
	pod.Finalizers = []string{"example.com/keep"}
	createPod(t, pod)
	t.Cleanup(func() {
		_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var p corev1.Pod
			if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &p); err != nil {
				return client.IgnoreNotFound(err)
			}
			p.Finalizers = nil
			return k8sClient.Update(context.Background(), &p)
		})
	})
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(pod.Name, pod.UID))
	})
	if err := k8sClient.Delete(ctx, ga.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	waitForAssignment(t, ga, "waiting for the pod", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse)
	})
	setDeleteAfter(t, ga, time.Now().Add(-time.Second))
	waitForAssignment(t, ga, "stopping the pod", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonStoppingPods)
	})
	// The pod is terminating on its node and keeps its entry; the kubelet
	// stops it and marks it Failed, and the finalizer keeps the object.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var p corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &p); err != nil {
			return err
		}
		if p.DeletionTimestamp.IsZero() {
			return fmt.Errorf("pod %s is not terminating", p.Name)
		}
		p.Status.Phase = corev1.PodFailed
		return k8sClient.Status().Update(ctx, &p)
	})
	if err != nil {
		t.Fatalf("mark the pod Failed: %v", err)
	}
	waitForAssignmentGone(t, ga)
}

// TestOrphanedClaimKeepsReservation (decision 54, audit C-1, in depth
// behind policy rule h): the garbage collector strips the owner reference of
// the claim while the release waits for its pod (a delete with orphan
// propagation). The claim still holds the reservation and the controller may
// no longer write it, so the release keeps the reservation, billed and
// counted, and says why, instead of letting it go and leaving the GPU held
// with no expiry, billing or quota.
func TestOrphanedClaimKeepsReservation(t *testing.T) {
	ns := newNamespace(t, true)
	ga := reserve(t, createAssignment(t, ns, "orphaned", time.Hour))
	user := livePodEntry(t, ga, "user")
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) { c.Status.ReservedFor = append(c.Status.ReservedFor, user) })
	if err := k8sClient.Delete(testCtx(t), ga.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			g, err := getAssignment(context.Background(), ga)
			if err != nil {
				return client.IgnoreNotFound(err)
			}
			controllerutil.RemoveFinalizer(g, Finalizer)
			return k8sClient.Update(context.Background(), g)
		})
	})
	waitForAssignment(t, ga, "waiting for the pod", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse)
	})
	before := counterValue(t, claimsOrphaned, testDeviceClass)
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { c.OwnerReferences = nil })
	g := waitForAssignment(t, ga, "the orphaned claim reported", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimOrphaned)
	})
	if !meta.IsStatusConditionTrue(g.Status.Conditions, v1alpha1.ConditionReserved) || !controllerutil.ContainsFinalizer(g, Finalizer) {
		t.Errorf("conditions %v, finalizers %v: want Reserved True and the release finalizer kept", g.Status.Conditions, g.Finalizers)
	}
	// Counted when the condition is first set (review of #170): the state
	// needs a cluster administrator, so alerting must see it.
	eventually(t, waitTimeout, metricClaimsOrphaned+" counted once", func(context.Context) (bool, string) {
		got := counterValue(t, claimsOrphaned, testDeviceClass) - before
		return got == 1, fmt.Sprint(got)
	})
}

// TestMarkReclaimedOnce: the reclaim of a deleted reservation is applied
// once, pods or not; a live reservation, an annotation that does not count,
// or none, apply nothing.
func TestMarkReclaimedOnce(t *testing.T) {
	t.Parallel()
	now := time.Now()
	valid, err := ReclaimValue(now, "urgent job")
	if err != nil {
		t.Fatal(err)
	}
	stale, err := ReclaimValue(now.Add(-time.Hour), "old")
	if err != nil {
		t.Fatal(err)
	}
	future, err := ReclaimValue(now.Add(time.Hour), "forged")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, value string
		live, want  bool
	}{
		{"deleted, valid", valid, false, true},
		{"live", valid, true, false},
		{"stale", stale, false, false},
		{"dated in the future", future, false, false},
		{"malformed", "{", false, false},
		{"none", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGraceReconciler(DefaultExpiryGrace)
			ga := reclaimed("mark", tc.value, now)
			if tc.live {
				ga.DeletionTimestamp = nil
			}
			r.markReclaimed(context.Background(), ga)
			r.markReclaimed(context.Background(), ga)
			if got := meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReclaimed); got != tc.want {
				t.Errorf("Reclaimed = %v, want %v", got, tc.want)
			}
			if n := reclaimEvents(r.recorder.(*record.FakeRecorder)); (n == 1) != tc.want || n > 1 {
				t.Errorf("%d Reclaimed events, want one only when applied", n)
			}
		})
	}
}
