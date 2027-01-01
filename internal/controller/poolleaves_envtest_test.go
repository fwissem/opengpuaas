package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// TestPoolLeavesSettings: a pool made by hand leaves the settings and its
// DeviceClass goes while reservations run. Only the controller still writes
// their claims, expiry, billing and quota go on, and the release is as ever.
func TestPoolLeavesSettings(t *testing.T) {
	const pool = testPoolB
	ns := newNamespace(t, true)
	bindClusterRole(t, ns, testWorkloadsRole, userSubject("alice"))
	waitForAccess(t, "alice", ns, "update", "resource.k8s.io", "resourceclaims")
	alice := clientAs(t, aliceIdentity)

	patch := func(body string) func(context.Context, client.Object) error {
		return func(ctx context.Context, claim client.Object) error {
			return alice.Patch(ctx, claim, client.RawPatch(types.MergePatchType, []byte(body)))
		}
	}
	type write struct {
		what string
		do   func(context.Context, client.Object) error
	}
	noFinalizer := write{"removes the claim's finalizers", patch(`{"metadata":{"finalizers":null}}`)}
	cases := []struct {
		name, device string
		writes       []write
		ga           *v1alpha1.GPUReservation
		pod          *corev1.Pod
	}{
		{name: "untouched", device: "gpu-0-partition-0"},
		{name: "owner", device: "gpu-0-partition-1", writes: []write{
			{"removes the claim's owner reference", patch(`{"metadata":{"ownerReferences":null}}`)}}},
		{name: "label", device: "gpu-1-partition-0", writes: []write{
			{"removes the claim's project label", patch(`{"metadata":{"labels":{"app.kubernetes.io/part-of":null}}}`)}}},
		{name: "deleted", device: "gpu-1-partition-1", writes: []write{
			{"deletes the claim", func(ctx context.Context, claim client.Object) error { return alice.Delete(ctx, claim) }}, noFinalizer}},
	}
	for i := range cases {
		tc := &cases[i]
		ga := createAssignment(t, ns, tc.name, time.Hour, func(g *v1alpha1.GPUReservation) {
			g.Spec.Pool, g.Spec.Memory = pool, sliceOf("40Gi")
		})
		t.Cleanup(func() { forceGone(t, ga) })
		tc.ga = reserveDevice(t, ga, testDriverB, tc.device)
		// A user's pod runs on the GPU, and the scheduler's finalizer protects the claim.
		tc.pod = createPod(t, consumerPod(ns, "job-"+tc.name, ClaimName(ga.Name)))
		updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })
		updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
			c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(tc.pod.Name, tc.pod.UID))
		})
		waitForRecord(t, crStore(t), ga, "one open interval", intervals(1, true))
	}

	for _, tc := range cases { // while the pool is listed, all of it is refused
		for _, w := range tc.writes {
			claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: ClaimName(tc.ga.Name)}}
			wantDenied(t, "the pool is listed: alice "+w.what, w.do(testCtx(t), claim), denyMessage)
		}
	}
	takePoolOut(t, pool, false)
	eventually(t, waitTimeout, "the policies no longer list the pool", func(ctx context.Context) (bool, string) {
		c := plainClaim(ns, "probe")
		c.Spec.Devices.Requests[0].Exactly.DeviceClassName = pool
		err := alice.Create(ctx, c, client.DryRunAll)
		return err == nil, fmt.Sprint(err)
	})
	store := crStore(t)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, w := range tc.writes {
				claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: ClaimName(tc.ga.Name)}}
				wantDenied(t, "alice "+w.what, w.do(testCtx(t), claim), denyMessage)
			}
			wantHoldGoesOn(t, store, tc.ga, tc.pod)
			if len(tc.writes) == 0 {
				wantReleased(t, store, tc.ga, tc.pod)
			}
		})
	}
}

// wantHoldGoesOn ends the reservation's time and checks that it expires, is
// still billed (its pod runs) and counted in the quota, and keeps its claim.
func wantHoldGoesOn(t *testing.T, store billing.Store, ga *v1alpha1.GPUReservation, pod *corev1.Pod) {
	t.Helper()
	ctx := testCtx(t)
	shorten := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"duration":"1s"}}`))
	if err := k8sClient.Patch(ctx, ga.DeepCopy(), shorten); err != nil {
		t.Fatalf("shorten: %v", err)
	}
	var got *v1alpha1.GPUReservation
	expired := false
	for end := time.Now().Add(waitTimeout); !expired && time.Now().Before(end); time.Sleep(pollEvery) {
		var err error
		if got, err = getAssignment(ctx, ga); err != nil {
			t.Fatal(err)
		}
		expired = got.Status.Phase == v1alpha1.PhaseExpired && meta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ConditionReserved)
	}
	if !expired {
		t.Errorf("expiry: the time is over and the reservation is not Expired with its GPU held: %s", describe(got))
	}
	if rec, found, err := store.Get(ctx, ga.UID); err != nil || !found || !intervals(1, true)(rec) {
		t.Errorf("billing: found %t, %v, intervals %+v, want one open interval: pod %s runs", found, err, rec.Intervals, pod.Name)
	}
	if held, err := claimHeld(ctx, testReconciler.client)(got); err != nil || !held {
		t.Errorf("quota: the claim counts %t, %v, want counted", held, err)
	}
	claim, err := getClaim(ctx, ga)
	if err != nil {
		t.Errorf("claim: %v, want it kept: pod %s runs", err, pod.Name)
	} else if claim.Status.Allocation == nil || ourEntry(claim, ga) == nil || !claim.DeletionTimestamp.IsZero() {
		t.Errorf("claim: allocated %t, reserved for %v, deleted %v, want the GPU held for the reservation",
			claim.Status.Allocation != nil, entryNames(claim), claim.DeletionTimestamp)
	}
}

// wantReleased ends the pod, deletes the reservation and plays the
// resourceclaim controller: the reservation and its claim go, and the stored
// billing record is closed.
func wantReleased(t *testing.T, store billing.Store, ga *v1alpha1.GPUReservation, pod *corev1.Pod) {
	t.Helper()
	ctx := testCtx(t)
	if err := k8sClient.Delete(ctx, pod.DeepCopy(), client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	removeEntry(t, ga, pod.UID)
	if err := k8sClient.Delete(ctx, ga.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	eventually(t, waitTimeout, "the claim deleted and reserved for nobody", func(ctx context.Context) (bool, string) {
		claim, err := getClaim(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return !claim.DeletionTimestamp.IsZero() && len(claim.Status.ReservedFor) == 0,
			fmt.Sprintf("deleted %v, reserved for %v", claim.DeletionTimestamp, entryNames(claim))
	})
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.RemoveFinalizer(c, resourcev1.Finalizer) })
	waitForAssignmentGone(t, ga)
	if _, err := getClaim(ctx, ga); !apierrors.IsNotFound(err) {
		t.Errorf("claim after the release: %v, want not found", err)
	}
	waitForRecord(t, store, ga, "its one interval closed", intervals(1, false))
}

// TestWaitingPoolLeavesSettings: a pool made by hand leaves the settings while
// its DeviceClass stays and requests have a claim but are not Reserved yet. The
// claim without a GPU goes, with its allocation pod. The one that got its GPU
// while no controller looked is reserved, billed and expires as ever.
func TestWaitingPoolLeavesSettings(t *testing.T) {
	const pool = testPoolB
	ns := newNamespace(t, true)
	request := func(name string) *v1alpha1.GPUReservation {
		ga := createAssignment(t, ns, name, time.Hour, func(g *v1alpha1.GPUReservation) {
			g.Spec.Pool, g.Spec.Memory = pool, sliceOf("40Gi")
		})
		t.Cleanup(func() { forceGone(t, ga) })
		return ga
	}
	waiting, given := request("waiting"), request("given")
	waitForPod(t, waiting)
	alloc := waitForPod(t, given)
	var job *corev1.Pod
	takePoolOut(t, pool, true, func() {
		allocateDevice(t, given, alloc, testDriverB, testSlicePool, "gpu-0-partition-0")
		job = createPod(t, consumerPod(ns, "job-given", ClaimName(given.Name)))
		updateClaimStatus(t, given, func(c *resourcev1.ResourceClaim) {
			c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(job.Name, job.UID))
		})
		// The scheduler's finalizer protects the claim.
		updateClaim(t, given, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })
	})

	eventually(t, waitTimeout, "the claim without a GPU gone", func(ctx context.Context) (bool, string) {
		_, err := getClaim(ctx, waiting)
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	waitForPodGone(t, waiting)
	waitForAssignment(t, waiting, "told that the pool is not offered", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonUnknownPool)
	})

	waitForAssignment(t, given, "Reserved, used by its pod", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Device == "gpu-0-partition-0"
	})
	waitForPodGone(t, given)
	store := crStore(t)
	waitForRecord(t, store, given, "one open interval", intervals(1, true))
	wantHoldGoesOn(t, store, given, job)
	wantReleased(t, store, given, job)
}

// takePoolOut takes the pool out of every list of the policies and out of
// --pools, and its DeviceClass away unless keepClass, until the test ends.
// between runs while no controller does.
func takePoolOut(t *testing.T, pool string, keepClass bool, between ...func()) {
	t.Helper()
	all := testPools
	var left []string
	list := "["
	for _, p := range all {
		if p != pool {
			if len(left) > 0 {
				list += ", "
			}
			left, list = append(left, p), list+fmt.Sprintf("%q", p)
		}
	}
	list += "]"
	for _, name := range []string{"controller-restrictions-claims", "gpu-claim-template-write-protection", "gpu-claim-write-protection",
		"gpu-extended-resource-protection", "gpupool-write-protection", "gpureservation-policy"} {
		var before admissionregistrationv1.ValidatingAdmissionPolicySpec
		write := func(ctx context.Context, edit func(*admissionregistrationv1.ValidatingAdmissionPolicy) error) error {
			return retry.RetryOnConflict(retry.DefaultRetry, func() error {
				var p admissionregistrationv1.ValidatingAdmissionPolicy
				if err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &p); err != nil {
					return err
				}
				if err := edit(&p); err != nil {
					return err
				}
				return adminClient.Update(ctx, &p)
			})
		}
		if err := write(testCtx(t), func(p *admissionregistrationv1.ValidatingAdmissionPolicy) error {
			before = *p.Spec.DeepCopy()
			return setVariable(p, "pools", list)
		}); err != nil {
			t.Fatalf("take the pool out of %s: %v", name, err)
		}
		t.Cleanup(func() {
			if err := write(testCtx(t), func(p *admissionregistrationv1.ValidatingAdmissionPolicy) error { p.Spec = before; return nil }); err != nil {
				t.Errorf("put %s back: %v", name, err)
			}
		})
	}
	var class resourcev1.DeviceClass
	if err := adminClient.Get(testCtx(t), client.ObjectKey{Name: pool}, &class); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		restartManager(t, func() {
			testPools = all
			if keepClass {
				return
			}
			again := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: pool}, Spec: class.Spec}
			if err := adminClient.Create(testCtx(t), again); err != nil {
				t.Errorf("make DeviceClass %s again: %v", pool, err)
			}
		})
	})
	restartManager(t, func() {
		testPools = left
		for _, do := range between {
			do()
		}
		if keepClass {
			return
		}
		if err := adminClient.Delete(testCtx(t), &class); err != nil {
			t.Errorf("delete DeviceClass %s: %v", pool, err)
		}
	})
}

// forceGone removes a reservation, its pods and what is left of its claim,
// whatever the test did to them.
func forceGone(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	ctx := testCtx(t)
	strip := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))
	now := &client.DeleteOptions{GracePeriodSeconds: ptr.To[int64](0)}
	_ = adminClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ga.Namespace, Name: "job-" + ga.Name}}, now)
	_ = k8sClient.Delete(ctx, ga.DeepCopy())
	eventually(t, waitTimeout, "reservation "+ga.Name+" and its claim gone", func(ctx context.Context) (bool, string) {
		claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}}
		_ = claimWriter.Patch(ctx, claim.DeepCopy(), strip)
		_ = claimWriter.Delete(ctx, claim)
		_, gaErr := getAssignment(ctx, ga)
		_, claimErr := getClaim(ctx, ga)
		return client.IgnoreNotFound(gaErr) == nil && gaErr != nil && client.IgnoreNotFound(claimErr) == nil && claimErr != nil,
			fmt.Sprintf("reservation: %v, claim: %v", gaErr, claimErr)
	})
}

// TestStoredClaimProtection: a stored claim with the project label is written
// by the controller only, whatever its class; the break-glass is the one of a
// pool's claim. Claims without that label are their owners' business.
func TestStoredClaimProtection(t *testing.T) {
	ctx := testCtx(t)
	ns := newNamespace(t, true)
	bindClusterRole(t, ns, testWorkloadsRole, userSubject("alice"))
	waitForAccess(t, "alice", ns, "update", "resource.k8s.io", "resourceclaims")
	alice := clientAs(t, aliceIdentity)
	breakGlass := scopedPolicyUpdater(t, ns, "bg-stored", "gpu-claim-write-protection")

	ours := otherClassClaim(ns, "ours") // of a class no list names
	ours.Labels = map[string]string{LabelPartOf: PartOfValue}
	ours.Finalizers = []string{testHoldFinalizer}
	if err := adminClient.Create(ctx, ours); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := testCtx(t)
		_ = claimWriter.Patch(ctx, ours.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))
		_ = claimWriter.Delete(ctx, ours.DeepCopy())
	})
	edit := func(change func(*resourcev1.ResourceClaim)) *resourcev1.ResourceClaim {
		c := ours.DeepCopy()
		change(c)
		return c
	}
	noLabel := edit(func(c *resourcev1.ResourceClaim) { c.Labels = nil })
	noFinalizer := edit(func(c *resourcev1.ResourceClaim) { c.Finalizers = nil })
	note := edit(func(c *resourcev1.ResourceClaim) { c.Annotations = map[string]string{"a": "b"} })
	wantDenied(t, "alice deletes our claim", alice.Delete(ctx, ours.DeepCopy(), client.DryRunAll), denyMessage)
	wantDenied(t, "alice removes the label", alice.Update(ctx, noLabel.DeepCopy(), client.DryRunAll), denyMessage)
	wantDenied(t, "alice removes the finalizer", alice.Update(ctx, noFinalizer.DeepCopy(), client.DryRunAll), denyMessage)
	wantDenied(t, "alice adds an annotation", alice.Update(ctx, note.DeepCopy(), client.DryRunAll), denyMessage)

	// A write of the status leaves the labels as they are.
	status := noLabel.DeepCopy()
	status.Status.Allocation = &resourcev1.AllocationResult{}
	if err := k8sClient.Status().Update(ctx, status); err != nil {
		t.Fatalf("write the status: %v", err)
	}
	if err := adminClient.Get(ctx, client.ObjectKeyFromObject(ours), ours); err != nil {
		t.Fatal(err)
	}
	if ours.Status.Allocation == nil || ours.Labels[LabelPartOf] != PartOfValue {
		t.Errorf("after a write of the status: allocated %t, labels %v, want allocated and the label kept", ours.Status.Allocation != nil, ours.Labels)
	}

	for name, labels := range map[string]map[string]string{"bare": nil, "other-value": {LabelPartOf: "other"}, "other-label": {"a": "b"}} {
		c := otherClassClaim(ns, name)
		c.Labels, c.Finalizers = labels, []string{testHoldFinalizer}
		wantAllowed(t, name+": create", alice.Create(ctx, c))
		c.Annotations, c.Labels, c.Finalizers = map[string]string{"x": "y"}, nil, nil
		wantAllowed(t, name+": update", alice.Update(ctx, c))
		wantAllowed(t, name+": delete", alice.Delete(ctx, c))
	}

	// Each claim of a collection is judged by itself: ours stays.
	if err := alice.Create(ctx, otherClassClaim(ns, "hers")); err != nil {
		t.Fatal(err)
	}
	wantDenied(t, "alice deletes all claims of the namespace",
		alice.DeleteAllOf(ctx, &resourcev1.ResourceClaim{}, client.InNamespace(ns)), denyMessage)
	if err := adminClient.Get(ctx, client.ObjectKeyFromObject(ours), ours); err != nil {
		t.Fatal(err)
	}
	if !ours.DeletionTimestamp.IsZero() {
		t.Error("our claim is deleted with the collection, want it kept")
	}

	wantDenied(t, "the break-glass removes the label",
		breakGlass.Update(ctx, edit(func(c *resourcev1.ResourceClaim) { c.Labels = nil }), client.DryRunAll), denyMessage)
	free := edit(func(c *resourcev1.ResourceClaim) { c.Finalizers = nil })
	wantAllowed(t, "the break-glass removes the finalizer", breakGlass.Update(ctx, free))
	wantAllowed(t, "the break-glass deletes the claim", breakGlass.Delete(ctx, free))
}
