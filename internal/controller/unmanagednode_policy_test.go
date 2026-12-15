package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// unmanagedNodeDenial is part of the refusal of unmanaged-node-claims.
const unmanagedNodeDenial = "is outside OpenGPUaaS"

// createNode creates a Node with the labels until the test ends.
func createNode(t *testing.T, name string, labels map[string]string) *corev1.Node {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	if err := adminClient.Create(testCtx(t), node); err != nil {
		t.Fatalf("create node %s: %v", name, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := client.IgnoreNotFound(adminClient.Delete(ctx, node)); err != nil {
			t.Errorf("delete node %s: %v", name, err)
		}
	})
	return node
}

// setManaged writes the label opengpuaas.io/managed of the node: "false"
// takes it out of OpenGPUaaS, "" removes the label.
func setManaged(t *testing.T, name, value string) {
	t.Helper()
	label := "null"
	if value != "" {
		label = fmt.Sprintf("%q", value)
	}
	patch := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:%s}}}`, v1alpha1.LabelManaged, label)))
	if err := adminClient.Patch(testCtx(t), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}, patch); err != nil {
		t.Fatalf("label node %s: %v", name, err)
	}
}

// onNode is an allocation of one device on the node, as the scheduler
// writes it for a node-local resource pool, for the claim's request (its
// "any" alternative when it has alternatives).
func onNode(c *resourcev1.ResourceClaim, driver, node, device string) *resourcev1.AllocationResult {
	request := c.Spec.Devices.Requests[0].Name
	if len(c.Spec.Devices.Requests[0].FirstAvailable) > 0 {
		request += "/" + SubRequestAny
	}
	return &resourcev1.AllocationResult{
		Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{
			Request: request, Driver: driver, Pool: node, Device: device,
		}}},
		NodeSelector: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
			{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node}}}}}},
	}
}

// allocateClaimOn writes, as the scheduler (the suite's control-plane
// identity), an allocation of the claim on the node; opts may make it a dry
// run. A conflict with a write of the controller is retried (E30), so that
// the result is the policy's word.
func allocateClaimOn(ctx context.Context, key client.ObjectKey, node string, opts ...client.SubResourceUpdateOption) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var c resourcev1.ResourceClaim
		if err := k8sClient.Get(ctx, key, &c); err != nil {
			return err
		}
		c.Status.Allocation = onNode(&c, testDriver, node, "gpu-0-partition-0")
		return k8sClient.Status().Update(ctx, &c, opts...)
	})
}

// TestPolicyUnmanagedNodeClaims (F13): unmanaged-node-claims refuses the
// allocation of a GPU claim (labelled by the controller) on a node labelled
// opengpuaas.io/managed=false, and only that: the same allocation on a
// managed node, a claim nobody labelled on the node outside, and the status
// writes of a claim allocated on a node before it left (its consumers come
// and go while it drains) are admitted.
func TestPolicyUnmanagedNodeClaims(t *testing.T) {
	ctx := testCtx(t)
	suffix := randomSuffix(t)
	outside := createNode(t, "outside-"+suffix, map[string]string{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse})
	later := createNode(t, "later-"+suffix, nil)
	managed := createNode(t, "managed-"+suffix, map[string]string{v1alpha1.LabelManaged: "true"})
	ns := newNamespace(t, true)

	ga := createAssignment(t, ns, "outside", time.Hour)
	t.Cleanup(func() { releaseAssignment(t, ga) })
	waitForPod(t, ga)
	key := claimKey(ga)
	// The API server reads the nodes through an informer.
	eventually(t, waitTimeout, "an allocation on the node outside refused", func(ctx context.Context) (bool, string) {
		err := allocateClaimOn(ctx, key, outside.Name, client.DryRunAll)
		return apierrors.IsForbidden(err) && strings.Contains(err.Error(), unmanagedNodeDenial), fmt.Sprint(err)
	})
	err := allocateClaimOn(ctx, key, outside.Name)
	wantDenied(t, "an allocation of a GPU claim on the node outside", err, "node "+outside.Name+" "+unmanagedNodeDenial)
	wantAllowed(t, "an allocation on a node labelled managed=true", allocateClaimOn(ctx, key, managed.Name, client.DryRunAll))

	// A claim nobody labelled: not the policy's business.
	plain := otherClassClaim(ns, "plain-"+suffix)
	if err := adminClient.Create(ctx, plain); err != nil {
		t.Fatal(err)
	}
	plain.Status.Allocation = onNode(plain, "other.example.com", outside.Name, "d")
	wantAllowed(t, "an allocation of an unlabelled claim on the node outside", adminClient.Status().Update(ctx, plain))

	// Allocated on a managed node that then leaves: its status still moves.
	wantAllowed(t, "an allocation on a node still managed", allocateClaimOn(ctx, key, later.Name))
	setManaged(t, later.Name, v1alpha1.LabelManagedFalse)
	other := createAssignment(t, ns, "probe", time.Hour)
	t.Cleanup(func() { releaseAssignment(t, other) })
	waitForPod(t, other)
	eventually(t, waitTimeout, "the node that left seen by the API server", func(ctx context.Context) (bool, string) {
		err := allocateClaimOn(ctx, claimKey(other), later.Name, client.DryRunAll)
		return apierrors.IsForbidden(err), fmt.Sprint(err)
	})
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry("consumer", types.UID("00000000-0000-0000-0000-"+suffix+"0001")))
	})
	// Its release, the allocation cleared, is never blocked (review L5).
	wantAllowed(t, "the release of a claim allocated on the node that left", retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var c resourcev1.ResourceClaim
		if err := k8sClient.Get(ctx, key, &c); err != nil {
			return err
		}
		c.Status.ReservedFor, c.Status.Allocation = nil, nil
		return k8sClient.Status().Update(ctx, &c, client.DryRunAll)
	}))

	// Back to managed: admitted again.
	setManaged(t, later.Name, "")
	eventuallyAllowed(t, "an allocation on the node back in OpenGPUaaS", func(ctx context.Context) error {
		return allocateClaimOn(ctx, claimKey(other), later.Name, client.DryRunAll)
	})
}
