//go:build e2e

package e2e

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// paramValue reads a key of the policy parameters.
func paramValue(t *testing.T, key string) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var cm corev1.ConfigMap
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: policyParams}, &cm); err != nil {
		t.Fatalf("read the policy parameters: %v", err)
	}
	v, ok := cm.Data[key]
	return v, ok
}

// setParam sets a key of the policy parameters as the cluster administrator
// and restores its value when the test ends. On a real card only the two groups
// for it change anything (changeSettingsEnv); in the others the session has set it
// for the whole run, or the test fails.
func setParam(t *testing.T, key, value string) {
	t.Helper()
	if !card.mayChange(key) {
		if old, had := paramValue(t, key); !had || !sameSetting(old, value) {
			t.Fatalf("the policy parameter %s is %q, want %q: on a real card the session sets it before the run: %s", key, old, value, paramsCommand(map[string]string{key: value}))
		}
		return
	}
	change(t, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: policyNamespace, Name: policyParams}},
		map[string]any{"data": map[string]any{key: value}})
}

// requireChange fails the test, before it writes anything, unless it may change
// the policy parameter key: for a scenario that writes it without setParam.
func requireChange(t *testing.T, key string) {
	t.Helper()
	if !card.mayChange(key) {
		t.Fatalf("this test changes the policy parameter %s: on a real card it runs only with %s=%s", key, changeSettingsEnv, settingsGroup)
	}
}

// labelNS sets labels on a namespace as the cluster administrator.
func labelNS(t *testing.T, name string, labels map[string]string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var ns corev1.Namespace
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &ns); err != nil {
		t.Fatal(err)
	}
	// A merge patch, not an update: the platform's controllers touch a new
	// namespace within seconds, and an update would conflict.
	before := ns.DeepCopy()
	if ns.Labels == nil {
		ns.Labels = map[string]string{}
	}
	for k, v := range labels {
		ns.Labels[k] = v
	}
	if err := k8sClient.Patch(ctx, &ns, client.MergeFrom(before)); err != nil {
		t.Fatalf("label namespace %s: %v", name, err)
	}
}

// TestGPUTeamStatus: a GPUTeam lists the namespaces that carry the team label
// with its value; with the organisation key off it shows no organisations;
// with the key set (restored afterwards) a team under two organisations lists
// both.
func TestGPUTeamStatus(t *testing.T) {
	teamKey, ok := paramValue(t, "teamLabel")
	if !ok || teamKey == "" {
		t.Fatal("the policy parameters carry no teamLabel: is the 0.2 step 5a install in place?")
	}
	suffix := strings.TrimPrefix(newTestNamespace(t, "tm"), "tm-")
	team := "e2e-" + suffix
	a, b := newTestNamespace(t, "team-a"), newTestNamespace(t, "team-b")
	labelNS(t, a, map[string]string{teamKey: team})
	labelNS(t, b, map[string]string{teamKey: team})

	teamObject(t, team)

	want := []string{a, b}
	slices.Sort(want)
	waitTeam := func(what string, check func(*v1alpha1.GPUTeam) bool) {
		t.Helper()
		poll(t, 2*time.Minute, what, func(ctx context.Context) (bool, string) {
			var got v1alpha1.GPUTeam
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: team}, &got); err != nil {
				return false, err.Error()
			}
			return check(&got), "status " + strings.Join(got.Status.Namespaces, ",") + " orgs " + strings.Join(got.Status.Organisations, ",")
		})
	}
	waitTeam("both namespaces listed, no organisations", func(g *v1alpha1.GPUTeam) bool {
		return slices.Equal(g.Status.Namespaces, want) && g.Status.NamespaceCount == 2 && g.Status.Organisations == nil
	})

	orgKey := "e2e.example.com/division"
	setParam(t, "organisationLabel", orgKey)
	labelNS(t, a, map[string]string{orgKey: "north"})
	labelNS(t, b, map[string]string{orgKey: "south"})
	waitTeam("both organisations listed", func(g *v1alpha1.GPUTeam) bool {
		return slices.Equal(g.Status.Organisations, []string{"north", "south"}) && slices.Equal(g.Status.Namespaces, want)
	})
}
