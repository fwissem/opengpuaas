//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Cards reserved for whole-card use: the key fullCardOnly.<pool> of the
// policy parameters lists them by card attribute value. The kubeconfig user
// is a cluster administrator, whom policy-params-protection lets change the
// parameters.
const (
	fullCardOnlyKeyPrefix = "fullCardOnly."
	// defaultCardAttribute is the controller's --card-attribute default.
	defaultCardAttribute = "parentUUID"
	// reservedNote is what a NoCapacity message adds for one reserved card.
	reservedNote = "1 card reserved for whole-card use"
)

// deployedCardAttribute returns the --card-attribute of the installed
// controller.
func deployedCardAttribute(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var dep appsv1.Deployment
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: controllerDeployment}, &dep); err != nil {
		t.Fatalf("read the controller Deployment %s/%s: %v", policyNamespace, controllerDeployment, err)
	}
	for _, c := range dep.Spec.Template.Spec.Containers {
		for _, a := range c.Args {
			if v, ok := strings.CutPrefix(a, "--card-attribute="); ok {
				return v
			}
		}
	}
	return defaultCardAttribute
}

// poolCards returns the distinct card attribute values of the devices the
// driver publishes, sorted. The pool's DeviceClass selects the driver of the
// same name.
func poolCards(t *testing.T, driver, attribute string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var list resourcev1.ResourceSliceList
	if err := k8sClient.List(ctx, &list); err != nil {
		t.Fatalf("list resource slices: %v", err)
	}
	name := attribute
	if !strings.Contains(name, "/") {
		name = driver + "/" + attribute
	}
	var cards []string
	for _, s := range list.Items {
		if s.Spec.Driver != driver {
			continue
		}
		for _, d := range s.Spec.Devices {
			a, ok := d.Attributes[resourcev1.QualifiedName(attribute)]
			if !ok {
				a, ok = d.Attributes[resourcev1.QualifiedName(name)]
			}
			if ok && a.StringValue != nil && *a.StringValue != "" {
				cards = append(cards, *a.StringValue)
			}
		}
	}
	slices.Sort(cards)
	return slices.Compact(cards)
}

// setFullCardOnly sets, or removes when value is empty, the pool's
// fullCardOnly key of the policy parameters.
func setFullCardOnly(t *testing.T, pool, value string) {
	t.Helper()
	var v any = value
	if value == "" {
		v = nil
	}
	body, err := json.Marshal(map[string]any{"data": map[string]any{fullCardOnlyKeyPrefix + pool: v}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: policyNamespace, Name: policyParams}}
	if err := k8sClient.Patch(ctx, cm, client.RawPatch(types.MergePatchType, body)); err != nil {
		t.Fatalf("set %s%s to %q in %s/%s: %v", fullCardOnlyKeyPrefix, pool, value, policyNamespace, policyParams, err)
	}
}

// TestFullCardOnly reserves the second card of the first pool (two cards of
// four 20Gi partitions and a full 80Gi device) for whole-card use. Four 20Gi
// slices land on the other card, a fifth waits with NoCapacity and the
// reservation in its message although the reserved card is empty, and an
// 80Gi request lands on the reserved card. The reservation is removed when
// the test ends, even when it fails.
func TestFullCardOnly(t *testing.T) {
	requireAssignmentAPI(t)
	pool := waitFirstPoolFree(t)
	cards := poolCards(t, pool, deployedCardAttribute(t))
	if len(cards) < 2 {
		t.Fatalf("pool %s has cards %v, want two", pool, cards)
	}
	other, reserved := cards[0], cards[1]
	setFullCardOnly(t, pool, reserved)
	// Registered first, so it runs last, after the assignments are deleted.
	t.Cleanup(func() { setFullCardOnly(t, pool, "") })
	t.Logf("card %s reserved for whole-card use, card %s not", reserved, other)

	ns := newTestNamespace(t, "full-card")
	joinTeam(t, ns)

	for i := range partitionsPerCard {
		ga := reserveOne(t, ns, fmt.Sprintf("e2e-fco-%d", i))
		if ga.Status.Card != other {
			t.Errorf("%s: status.card = %q, want %q: smaller requests never land on the reserved card", ga.Name, ga.Status.Card, other)
		}
	}

	fifth := newAssignment(ns, "e2e-fco-fifth")
	createAssignment(t, fifth)
	got := waitForAssignment(t, fifth, time.Minute, "phase Pending, reason NoCapacity", func(g *v1alpha1.GPUReservation) bool {
		reason, _ := reservedReason(g)
		return g.Status.Phase == v1alpha1.PhasePending && reason == v1alpha1.ReasonNoCapacity
	})
	if _, msg := reservedReason(got); !strings.Contains(msg, reservedNote) {
		t.Errorf("NoCapacity message %q, want it to say %q", msg, reservedNote)
	}
	assertNoClaim(t, fifth)

	whole := newAssignment(ns, "e2e-fco-whole")
	whole.Spec.Memory = resource.MustParse("80Gi")
	createAssignment(t, whole)
	got = waitForAssignment(t, whole, 3*time.Minute, "phase Reserved with a card", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Card != ""
	})
	if got.Status.Card != reserved {
		t.Errorf("80Gi: status.card = %q, want the reserved card %q", got.Status.Card, reserved)
	}
	wantPreferredOn(t, got, reserved)
}
