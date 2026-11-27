package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

const assignmentCRD = "gpuassignments.gaas.dra-gpu-portal.io"

// setPoolRequired makes spec.pool required in the GPUAssignment CRD, or not,
// and waits until the API server validates accordingly.
func setPoolRequired(ctx context.Context, required bool, ns string) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
		if err := adminClient.Get(ctx, client.ObjectKey{Name: assignmentCRD}, crd); err != nil {
			return err
		}
		versions, _, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
		if err != nil || len(versions) != 1 {
			return fmt.Errorf("CRD versions: %v (%d)", err, len(versions))
		}
		v := versions[0].(map[string]any)
		path := []string{"schema", "openAPIV3Schema", "properties", "spec", "required"}
		req, _, err := unstructured.NestedStringSlice(v, path...)
		if err != nil {
			return err
		}
		req = slices.DeleteFunc(req, func(s string) bool { return s == "pool" })
		if required {
			req = append(req, "pool")
		}
		if err := unstructured.SetNestedStringSlice(v, req, path...); err != nil {
			return err
		}
		if err := unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions"); err != nil {
			return err
		}
		return adminClient.Update(ctx, crd)
	})
	if err != nil {
		return fmt.Errorf("update CRD: %w", err)
	}
	for {
		err := adminClient.Create(ctx, poolless(ns, "probe"), client.DryRunAll)
		if required == apierrors.IsInvalid(err) && (required || err == nil) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("CRD change (pool required: %v) not in force, last result: %v", required, err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// poolless is an assignment as stored before spec.deviceClassName became
// spec.pool: it has no pool.
func poolless(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       "GPUAssignment",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec":       map[string]any{"memory": "20Gi", "duration": "1h"},
	}}
}

// TestPolicyGPUAssignmentWithoutPool: an assignment stored before the rename
// has no spec.pool. A metadata-only UPDATE of it, as the controller makes to
// remove its finalizer, must not fail in gpuassignment-policy. Such an object
// cannot be created any more, so the test makes spec.pool optional in the CRD
// for a moment, creates one in a namespace the policy binding does not cover,
// restores the CRD and brings the namespace under the binding.
func TestPolicyGPUAssignmentWithoutPool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "pol-legacy-" + randomSuffix(t)}}
	if err := adminClient.Create(ctx, ns); err != nil {
		t.Fatalf("create namespace: %v", err)
	}

	restored := false
	t.Cleanup(func() {
		if !restored {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := setPoolRequired(ctx, true, ns.Name); err != nil {
				t.Errorf("restore the CRD: %v", err)
			}
		}
	})
	if err := setPoolRequired(ctx, false, ns.Name); err != nil {
		t.Fatal(err)
	}
	ga := poolless(ns.Name, "legacy")
	if err := adminClient.Create(ctx, ga); err != nil {
		t.Fatalf("create an assignment without pool: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), ga) })
	if err := setPoolRequired(ctx, true, ns.Name); err != nil {
		t.Fatal(err)
	}
	restored = true

	// Bring the namespace under the gpuassignment-policy binding and wait
	// until the policy answers there.
	ns.Labels = map[string]string{policyTestLabel: "true"}
	if err := adminClient.Update(ctx, ns); err != nil {
		t.Fatalf("label namespace: %v", err)
	}
	eventually(t, waitTimeout, "gpuassignment-policy applies in the namespace", func(ctx context.Context) (bool, string) {
		probe := plainAssignment(ns.Name, "probe", time.Hour)
		probe.Spec.Pool = "other.example.com"
		err := adminClient.Create(ctx, probe, client.DryRunAll)
		return err != nil && apierrors.IsForbidden(err), fmt.Sprint(err)
	})

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := &unstructured.Unstructured{}
		cur.SetGroupVersionKind(ga.GroupVersionKind())
		if err := adminClient.Get(ctx, client.ObjectKeyFromObject(ga), cur); err != nil {
			return err
		}
		cur.SetLabels(map[string]string{"touched": "true"})
		return adminClient.Update(ctx, cur)
	})
	switch {
	case apierrors.IsInvalid(err) && !strings.Contains(err.Error(), "ValidatingAdmissionPolicy"):
		t.Skipf("the API server's schema validation refuses any update of an assignment without spec.pool, "+
			"so such objects must be drained before upgrading: %v", err)
	case err != nil:
		t.Fatalf("metadata-only update of an assignment without pool: %v, want allowed", err)
	}
}
