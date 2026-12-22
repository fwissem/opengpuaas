package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
)

// installProfiles gives the cluster OpenShift AI's kind (a stand-in) and the
// controller its right and its policy, as the option does, for one test.
func installProfiles(t *testing.T) {
	t.Helper()
	// Uninstalled last: the profiles go with it.
	crds, err := envtest.InstallCRDs(testCfg, envtest.CRDInstallOptions{
		Paths: []string{filepath.Join("..", "openshiftai", "testdata", "crd", "hardwareprofiles.yaml")}, ErrorIfPathMissing: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := envtest.UninstallCRDs(testCfg, envtest.CRDInstallOptions{CRDs: crds}); err != nil {
			t.Error(err)
		}
	})
	data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "components", "openshift-ai", "controller-profiles.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for d := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096); ; {
		u := &unstructured.Unstructured{}
		if err := d.Decode(&u.Object); errors.Is(err, io.EOF) {
			return
		} else if err != nil {
			t.Fatal(err)
		}
		if len(u.Object) == 0 {
			continue
		}
		if err := adminClient.Create(testCtx(t), u); err != nil {
			t.Fatalf("%s %s: %v", u.GetKind(), u.GetName(), err)
		}
		t.Cleanup(func() { _ = adminClient.Delete(context.Background(), u) })
	}
}

// waitForProfile waits until the reservation says reason ("" for no
// condition) and names profile in its status, and OpenShift AI offers the
// reservation's profile or not.
func waitForProfile(t *testing.T, ga *v1alpha1.GPUReservation, what, reason, profile string, offered bool) {
	t.Helper()
	eventually(t, waitTimeout, what, func(ctx context.Context) (bool, string) {
		g, err := getAssignment(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		got := ""
		if c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionOpenShiftAIReady); c != nil {
			got = c.Reason + ": " + c.Message
			if c.Reason == reason && (c.Status == metav1.ConditionTrue) != offered {
				return false, fmt.Sprintf("condition %+v", c)
			}
		}
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(hwprofile.GroupVersionKind)
		err = adminClient.Get(ctx, client.ObjectKey{Namespace: g.Namespace, Name: ClaimName(ga.Name)}, u)
		is := err == nil && u.GetAnnotations()[hwprofile.DisabledAnnotation] == "false"
		if err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return false, err.Error()
		}
		match := reason == "" && got == "" || reason != "" && len(got) > len(reason) && got[:len(reason)+1] == reason+":"
		return match && g.Status.OpenShiftAIProfile == profile && is == offered,
			fmt.Sprintf("condition %q, status %q, offered %v", got, g.Status.OpenShiftAIProfile, is)
	})
}

// openPool opens the suite's first pool to OpenShift AI, or takes it out, as an
// administrator does, and waits until admission has seen it.
func openPool(t *testing.T, ns string, open bool) {
	t.Helper()
	patchPoolSpec(t, testDeviceClass, map[string]any{"openshiftAI": open})
	eventually(t, waitTimeout, fmt.Sprintf("a mark judged with the pool open %v", open), func(ctx context.Context) (bool, string) {
		probe := plainAssignment(ns, "probe", time.Hour)
		probe.Spec.OpenShiftAI = true
		err := adminClient.Create(ctx, probe, client.DryRunAll)
		return (err == nil) == open && (open || apierrors.IsForbidden(err)), fmt.Sprint(err)
	})
}

// TestOpenShiftAIProfile: the running controller, with its own identity,
// follows the mark, the option's switch, the pool, the project and the
// reservation's end. The kind appears after the controller started, as when
// OpenShift AI is installed on a running system.
func TestOpenShiftAIProfile(t *testing.T) {
	waitPoolSizes(t)
	ns := newNamespace(t, true)
	marked := func(g *v1alpha1.GPUReservation) { g.Spec.OpenShiftAI = true }
	// The pool as the controller made it takes no mark.
	probe := plainAssignment(ns, "probe", time.Hour)
	marked(probe)
	wantPoolPolicyDenial(t, "a mark in a pool nobody opened", adminClient.Create(testCtx(t), probe, client.DryRunAll),
		"pool "+testDeviceClass+" is not open to OpenShift AI: ask your administrator, or leave spec.openshiftAI out")
	t.Cleanup(func() { patchPoolSpec(t, testDeviceClass, map[string]any{"openshiftAI": nil}) })
	openPool(t, ns, true)
	ga := createAssignment(t, ns, "notebook", time.Hour, marked)
	plain := createAssignment(t, ns, "plain", time.Hour)
	mark := func(on bool) {
		t.Helper()
		eventually(t, waitTimeout, "mark", func(ctx context.Context) (bool, string) {
			g, err := getAssignment(ctx, ga)
			if err != nil {
				return false, err.Error()
			}
			g.Spec.OpenShiftAI = on
			if err := adminClient.Update(ctx, g); err != nil {
				return false, err.Error()
			}
			return true, ""
		})
	}
	waitForProfile(t, ga, "the option is off", v1alpha1.ReasonOptionOff, "", false)
	reserve(t, ga)
	name := ClaimName(ga.Name)

	installProfiles(t)
	setParamKey(t, hwprofile.ParamProfiles, "true")
	waitForProfile(t, ga, "the profile by itself", v1alpha1.ReasonProfileReady, name, true)
	waitForProfile(t, plain, "a reservation without the mark", "", "", false)

	mark(false)
	waitForProfile(t, ga, "unmarked", "", "", false)
	mark(true)
	waitForProfile(t, ga, "marked again", v1alpha1.ReasonProfileReady, name, true)

	setParamKey(t, hwprofile.ParamProfiles, "false")
	waitForProfile(t, ga, "the option off", v1alpha1.ReasonOptionOff, "", false)
	setParamKey(t, hwprofile.ParamProfiles, "true")
	waitForProfile(t, ga, "the option on", v1alpha1.ReasonProfileReady, name, true)

	// The pool taken out and opened again; the reservation keeps its GPU.
	openPool(t, ns, false)
	waitForProfile(t, ga, "the pool taken out", v1alpha1.ReasonProfilePoolNotOpen, "", false)
	openPool(t, ns, true)
	waitForProfile(t, ga, "the pool opened again", v1alpha1.ReasonProfileReady, name, true)
	// Deleted, and made again by the controller, which opens no pool.
	if err := adminClient.Delete(testCtx(t), &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: testDeviceClass}}); err != nil {
		t.Fatal(err)
	}
	waitForProfile(t, ga, "the pool's object deleted", v1alpha1.ReasonProfilePoolNotOpen, "", false)
	waitPoolSizes(t)
	waitForProfile(t, ga, "the pool made again", v1alpha1.ReasonProfilePoolNotOpen, "", false)
	openPool(t, ns, true)
	waitForProfile(t, ga, "that pool opened", v1alpha1.ReasonProfileReady, name, true)

	// Kueue takes the project over, and leaves it.
	kueue := func(value string) {
		t.Helper()
		if err := adminClient.Patch(testCtx(t), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, client.RawPatch(types.MergePatchType,
			mustJSON(map[string]any{"metadata": map[string]any{"labels": map[string]any{hwprofile.KueueLabel: value}}}))); err != nil {
			t.Fatal(err)
		}
	}
	kueue("true")
	waitForProfile(t, ga, "a project of Kueue", v1alpha1.ReasonKueueProject, "", false)
	kueue("false")
	waitForProfile(t, ga, "a project without Kueue again", v1alpha1.ReasonProfileReady, name, true)
	if g, err := getAssignment(testCtx(t), ga); err != nil || g.Status.Phase != v1alpha1.PhaseReserved {
		t.Fatalf("the reservation did not keep its GPU: %v, %+v", err, g.Status)
	}

	// Released, while something holds the claim: disabled, and the
	// reservation goes once the claim does.
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, testHoldFinalizer) })
	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatal(err)
	}
	waitForProfile(t, ga, "being released", v1alpha1.ReasonProfileEnded, "", false)
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.RemoveFinalizer(c, testHoldFinalizer) })
	waitForAssignmentGone(t, ga)
}
