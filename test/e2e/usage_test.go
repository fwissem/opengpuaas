//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// simActivity is the ConfigMap the simulated activity source reads
// (deploy/components/sim-activity).
const simActivity = "opengpuaas-sim-activity"

// usageWait bounds the wait for the controller to read the simulated
// activity (every 10s in the development component) and write the status.
const usageWait = 2 * time.Minute

// controllerArg returns the value of a --name= argument of the installed
// controller, and whether it is set.
func controllerArg(t *testing.T, name string) (string, bool) {
	t.Helper()
	var dep appsv1.Deployment
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: policyNamespace, Name: controllerDeployment}, &dep); err != nil {
		t.Fatalf("read the controller Deployment %s/%s: %v", policyNamespace, controllerDeployment, err)
	}
	for _, c := range dep.Spec.Template.Spec.Containers {
		for _, a := range c.Args {
			if v, ok := strings.CutPrefix(a, "--"+name+"="); ok {
				return v, true
			}
		}
	}
	return "", false
}

// requireSimulatedActivity fails the test unless the controller runs with the
// simulated activity source, as a development overlay that includes
// deploy/components/sim-activity deploys it.
func requireSimulatedActivity(t *testing.T) {
	t.Helper()
	if v, _ := controllerArg(t, "activity-source"); v != "simulated" {
		t.Fatalf("the controller runs with --activity-source=%q, this test needs simulated: include deploy/components/sim-activity in the overlay you deploy from before running the suite", v)
	}
}

// simDevice is the monitoring identity of the reservation's device, read from
// the attributes the controller is told to use, as the device's ResourceSlice
// publishes them (no guess): the card's UUID and the slice's instance ("" for
// a whole card).
func simDevice(t *testing.T, ga *v1alpha1.GPUReservation) (uuid, instance string) {
	t.Helper()
	claim := getClaim(t, ga.Namespace, ga.Status.ClaimName)
	if claim.Status.Allocation == nil || len(claim.Status.Allocation.Devices.Results) == 0 {
		t.Fatalf("claim %s has no allocated device", claim.Name)
	}
	res := claim.Status.Allocation.Devices.Results[0]
	var slices resourcev1.ResourceSliceList
	if err := k8sClient.List(opContext(t), &slices); err != nil {
		t.Fatalf("list resource slices: %v", err)
	}
	var dev *resourcev1.Device
	for i := range slices.Items {
		s := &slices.Items[i]
		if s.Spec.Driver != res.Driver || s.Spec.Pool.Name != res.Pool {
			continue
		}
		for j := range s.Spec.Devices {
			if s.Spec.Devices[j].Name == res.Device {
				dev = &s.Spec.Devices[j]
			}
		}
	}
	if dev == nil {
		t.Fatalf("device %s/%s/%s is in no ResourceSlice", res.Driver, res.Pool, res.Device)
	}
	attr := func(name string) string {
		a, ok := dev.Attributes[resourcev1.QualifiedName(name)]
		if !ok {
			a, ok = dev.Attributes[resourcev1.QualifiedName(res.Driver+"/"+name)]
		}
		switch {
		case !ok:
			return ""
		case a.StringValue != nil:
			return *a.StringValue
		case a.IntValue != nil:
			return fmt.Sprint(*a.IntValue)
		}
		return ""
	}
	uuidAttr, _ := controllerArg(t, "activity-uuid-attributes")
	uuidAttr, _, _ = strings.Cut(uuidAttr, ",")
	instanceAttr, _ := controllerArg(t, "activity-instance-attribute")
	if uuid = attr(uuidAttr); uuid == "" {
		t.Fatalf("device %s carries no %s attribute", res.Device, uuidAttr)
	}
	if instanceAttr != "" {
		instance = attr(instanceAttr)
	}
	return uuid, instance
}

// simSeries is the simulated activity of one device: activity as a ratio
// and memory in MiB.
func simSeries(uuid, instance string, ratio float64, mib int) string {
	labels := fmt.Sprintf(`UUID=%q,GPU_I_ID=%q`, uuid, instance)
	return fmt.Sprintf("DCGM_FI_PROF_GR_ENGINE_ACTIVE{%s} %g\nDCGM_FI_DEV_FB_USED{%s} %d\n", labels, ratio, labels, mib)
}

// setSimActivity writes the simulated activity, creating the ConfigMap when
// it is missing, and restores what it held when the test ends.
func setSimActivity(t *testing.T, series, unlisted string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	key := client.ObjectKey{Namespace: policyNamespace, Name: simActivity}
	var cm corev1.ConfigMap
	err := k8sClient.Get(ctx, key, &cm)
	switch {
	case apierrors.IsNotFound(err):
		cm = corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
		cm.Data = map[string]string{"series": series, "unlisted": unlisted}
		if err := k8sClient.Create(ctx, &cm); err != nil {
			t.Fatalf("create %s: %v", simActivity, err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := k8sClient.Delete(ctx, &cm); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete %s: %v", simActivity, err)
			}
		})
		return
	case err != nil:
		t.Fatalf("read %s: %v", simActivity, err)
	}
	old := maps.Clone(cm.Data)
	cm.Data = map[string]string{"series": series, "unlisted": unlisted}
	if err := k8sClient.Update(ctx, &cm); err != nil {
		t.Fatalf("write %s: %v", simActivity, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var cur corev1.ConfigMap
		if err := k8sClient.Get(ctx, key, &cur); err != nil {
			t.Errorf("read %s to restore it: %v", simActivity, err)
			return
		}
		cur.Data = old
		if err := k8sClient.Update(ctx, &cur); err != nil {
			t.Errorf("restore %s: %v", simActivity, err)
		}
	})
}

// idleIs reports whether the reservation's Idle condition has the status and reason.
func idleIs(g *v1alpha1.GPUReservation, status metav1.ConditionStatus, reason string) bool {
	c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionIdle)
	return c != nil && c.Status == status && c.Reason == reason
}

// TestUsageFigures: a reservation of the pool's largest size (a whole card)
// whose device the simulated source reports at 35 % and 9 GiB gets peak and
// average activity and peak memory in status.usage, and the hint names the
// smallest size the pool publishes that holds 9 GiB.
func TestUsageFigures(t *testing.T) {
	requireSimulatedActivity(t)
	requireAssignmentAPI(t)
	pool := firstPool()
	var gp v1alpha1.GPUPool
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: pool}, &gp); err != nil {
		t.Fatalf("read GPUPool %s: %v", pool, err)
	}
	sizes := gp.Status.Sizes
	if len(sizes) < 2 {
		t.Fatalf("pool %s publishes sizes %v, this test needs two (the simulated driver's pool A: 20Gi and 80Gi)", pool, sizes)
	}
	largest := sizes[len(sizes)-1]
	peak := resource.MustParse("9Gi")
	var want resource.Quantity
	for _, s := range sizes {
		if s.Cmp(peak) >= 0 {
			want = s
			break
		}
	}
	if want.Cmp(largest) >= 0 {
		t.Fatalf("pool %s sizes %v have no size between 9Gi and the largest", pool, sizes)
	}

	ns := newTestNamespace(t, "usage")
	joinTeam(t, ns)
	ga := newAssignment(ns, "e2e")
	ga.Spec.Memory = largest
	createAssignment(t, ga)
	got := waitForAssignment(t, ga, 3*time.Minute, "phase Reserved with a device", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Device != ""
	})
	uuid, instance := simDevice(t, got)
	t.Logf("device %s: UUID %q, instance %q", got.Status.Device, uuid, instance)
	setSimActivity(t, simSeries(uuid, instance, 0.35, 9216), "unknown")

	got = waitForAssignment(t, ga, usageWait, "status.usage with peak 35, average above 0, peak memory 9Gi and the hint", func(g *v1alpha1.GPUReservation) bool {
		u := g.Status.Usage
		return u != nil && u.PeakGPUPercent != nil && *u.PeakGPUPercent == 35 &&
			u.AverageGPUPercent != nil && *u.AverageGPUPercent > 0 &&
			u.PeakMemory != nil && u.PeakMemory.Cmp(peak) == 0 &&
			u.SuggestedSize != nil && u.SuggestedSize.Cmp(want) == 0 &&
			idleIs(g, metav1.ConditionFalse, v1alpha1.ReasonActive)
	})
	t.Logf("usage %+v, suggested %s for %s", *got.Status.Usage, got.Status.Usage.SuggestedSize.String(), largest.String())
}

// TestIdleFlag: with the idle threshold at 1m (the params key idleThreshold,
// restored afterwards), a reservation whose device reads 0 % is flagged idle,
// and activity clears the flag.
func TestIdleFlag(t *testing.T) {
	requireSimulatedActivity(t)
	setParam(t, "idleThreshold", "1m")
	ns, ga := reservedAssignment(t, "idle")
	uuid, instance := simDevice(t, ga)
	setSimActivity(t, simSeries(uuid, instance, 0, 0), "unknown")

	idle := waitForAssignment(t, ga, 3*time.Minute, "Idle True (NoActivity) with idleSince", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) && g.Status.Usage != nil && g.Status.Usage.IdleSince != nil
	})
	t.Logf("idle since %s in %s", idle.Status.Usage.IdleSince, ns)
	if idle.Status.Phase != v1alpha1.PhaseReserved {
		t.Errorf("phase %s after the idle flag, want Reserved: the flag releases nothing", idle.Status.Phase)
	}

	setSimActivity(t, simSeries(uuid, instance, 0.5, 1024), "unknown")
	waitForAssignment(t, ga, usageWait, "Idle False (Active) on activity", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionFalse, v1alpha1.ReasonActive) && g.Status.Usage != nil &&
			g.Status.Usage.IdleSince == nil && g.Status.Usage.LastActivity != nil
	})
}

// TestUsageUnknown: a device the simulated source does not list, with
// unlisted devices unknown, makes the reservation's usage unknown: Idle
// Unknown (SourceUnavailable) with unknownSince, never idle.
func TestUsageUnknown(t *testing.T) {
	requireSimulatedActivity(t)
	setSimActivity(t, "", "unknown")
	_, ga := reservedAssignment(t, "usage-unknown")
	waitForAssignment(t, ga, usageWait, "Idle Unknown (SourceUnavailable) with unknownSince", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable) &&
			g.Status.Usage != nil && g.Status.Usage.UnknownSince != nil
	})
}
