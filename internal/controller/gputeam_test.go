package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// testTeamKey is the team label key the suite's parameter ConfigMap carries
// (deploy/base/policies/params.yaml).
const testTeamKey = teams.DefaultTeamKey

// teamNamespace creates a namespace with the labels and, unless they set
// one, the first level.
func teamNamespace(t *testing.T, labels map[string]string) string {
	t.Helper()
	name := "team-ns-" + randomSuffix(t)
	all := map[string]string{testLevelLabel: testLevel}
	maps.Copy(all, labels)
	if err := adminClient.Create(testCtx(t), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: all}}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	return name
}

func labelNamespace(t *testing.T, name string, labels map[string]string) {
	t.Helper()
	ctx := testCtx(t)
	var ns corev1.Namespace
	if err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &ns); err != nil {
		t.Fatal(err)
	}
	ns.Labels = labels
	if err := adminClient.Update(ctx, &ns); err != nil {
		t.Fatal(err)
	}
}

func newGPUTeam(t *testing.T, name, team string, enabled bool) *v1alpha1.GPUTeam {
	t.Helper()
	gt := &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUTeamSpec{Team: team, Enabled: enabled}}
	if err := adminClient.Create(testCtx(t), gt); err != nil {
		t.Fatalf("create GPUTeam: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), gt) })
	return gt
}

// waitForTeam waits until check holds for the GPUTeam and returns it.
func waitForTeam(t *testing.T, name, what string, check func(*v1alpha1.GPUTeam) bool) *v1alpha1.GPUTeam {
	t.Helper()
	var got v1alpha1.GPUTeam
	eventually(t, 3*waitTimeout, what, func(ctx context.Context) (bool, string) {
		if err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &got); err != nil {
			return false, err.Error()
		}
		return check(&got), fmt.Sprintf("%+v", got.Status)
	})
	return &got
}

func listsExactly(want ...string) func(*v1alpha1.GPUTeam) bool {
	slices.Sort(want)
	return func(g *v1alpha1.GPUTeam) bool {
		return slices.Equal(g.Status.Namespaces, want) && int(g.Status.NamespaceCount) == len(want)
	}
}

func TestGPUTeamStatusListsNamespaces(t *testing.T) {
	suffix := randomSuffix(t)
	team, other := "vision-"+suffix, "other-"+suffix
	a := teamNamespace(t, map[string]string{testTeamKey: team})
	b := teamNamespace(t, map[string]string{testTeamKey: team})
	teamNamespace(t, map[string]string{testTeamKey: strings.ToUpper(team)}) // case-sensitive: another team
	teamNamespace(t, map[string]string{testTeamKey: ""})                    // empty value: no team
	teamNamespace(t, map[string]string{testTeamKey: other})                 // a team with no object
	newGPUTeam(t, team, team, true)

	got := waitForTeam(t, team, "status lists the two namespaces", listsExactly(a, b))
	for _, c := range []struct {
		typ    string
		status metav1.ConditionStatus
	}{
		{v1alpha1.GPUTeamNamespacesFound, metav1.ConditionTrue},
		{v1alpha1.GPUTeamUnique, metav1.ConditionTrue},
		{v1alpha1.GPUTeamNamespacesTruncated, metav1.ConditionFalse},
	} {
		if cond := meta.FindStatusCondition(got.Status.Conditions, c.typ); cond == nil || cond.Status != c.status {
			t.Errorf("condition %s = %v, want %s", c.typ, cond, c.status)
		}
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Errorf("observedGeneration %d, generation %d", got.Status.ObservedGeneration, got.Generation)
	}
	if got.Status.Organisations != nil {
		t.Errorf("organisations %v with the organisation key off", got.Status.Organisations)
	}

	// A namespace joining and one leaving republish.
	c := teamNamespace(t, map[string]string{testTeamKey: team})
	labelNamespace(t, a, nil)
	waitForTeam(t, team, "status follows the labels", listsExactly(b, c))

	// The controller creates no GPUTeam.
	var all v1alpha1.GPUTeamList
	if err := adminClient.List(testCtx(t), &all); err != nil {
		t.Fatal(err)
	}
	for _, o := range all.Items {
		if o.Name == other || o.Name == strings.ToUpper(team) {
			t.Errorf("the controller created GPUTeam %s", o.Name)
		}
	}
}

func TestGPUTeamStatusWithNoNamespaces(t *testing.T) {
	team := "empty-" + randomSuffix(t)
	newGPUTeam(t, team, team, true)
	got := waitForTeam(t, team, "NamespacesFound false", func(g *v1alpha1.GPUTeam) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.GPUTeamNamespacesFound)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonNoNamespaces
	})
	if got.Status.NamespaceCount != 0 || len(got.Status.Namespaces) != 0 {
		t.Errorf("status %+v", got.Status)
	}
}

// TestGPUTeamStatusTruncates lowers the publisher's limit (1024 namespaces
// are too slow to create): the list is cut, the count stays true.
func TestGPUTeamStatusTruncates(t *testing.T) {
	pub := testReconciler.teamPublisher
	pub.limit.Store(2)
	t.Cleanup(func() { pub.limit.Store(v1alpha1.MaxTeamNamespaces); pub.Notify() })
	team := "big-" + randomSuffix(t)
	for range 3 {
		teamNamespace(t, map[string]string{testTeamKey: team})
	}
	newGPUTeam(t, team, team, true)
	got := waitForTeam(t, team, "list truncated, count true", func(g *v1alpha1.GPUTeam) bool {
		return g.Status.NamespaceCount == 3 && len(g.Status.Namespaces) == 2
	})
	if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.GPUTeamNamespacesTruncated); c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonTooManyNamespaces {
		t.Errorf("NamespacesTruncated = %v", c)
	}
}

func TestGPUTeamUniqueIsFalseForDuplicates(t *testing.T) {
	suffix := randomSuffix(t)
	value := "Dup" + suffix // upper case: not a valid object name, so two objects may hold it
	ns := teamNamespace(t, map[string]string{testTeamKey: value})
	first, second := "dup1."+suffix, "dup2."+suffix
	newGPUTeam(t, first, value, true)
	newGPUTeam(t, second, value, false)
	for _, name := range []string{first, second} {
		got := waitForTeam(t, name, "Unique false on "+name, func(g *v1alpha1.GPUTeam) bool {
			c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.GPUTeamUnique)
			return c != nil && c.Status == metav1.ConditionFalse
		})
		c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.GPUTeamUnique)
		other := second
		if name == second {
			other = first
		}
		if c.Reason != v1alpha1.ReasonDuplicateTeam || !strings.Contains(c.Message, other) || strings.Contains(c.Message, name) {
			t.Errorf("Unique on %s: %s: %s, want it to name %s only", name, c.Reason, c.Message, other)
		}
		if !slices.Equal(got.Status.Namespaces, []string{ns}) {
			t.Errorf("namespaces of %s: %v", name, got.Status.Namespaces)
		}
	}
}

// restoreParams puts the team and organisation keys back when the test ends.
func restoreParams(t *testing.T) {
	t.Helper()
	var cm corev1.ConfigMap
	if err := adminClient.Get(testCtx(t), policyParamsKey, &cm); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{teams.ParamTeamLabel: cm.Data[teams.ParamTeamLabel], teams.ParamOrgLabel: cm.Data[teams.ParamOrgLabel]}
	t.Cleanup(func() {
		if err := patchParams(context.Background(), adminClient, want); err != nil {
			t.Errorf("restore the parameters: %v", err)
		}
		testReconciler.teamPublisher.Notify()
	})
}

// TestGPUTeamKeyChangeRepublishes: the keys are read live from the parameter
// ConfigMap. A new team key regroups the namespaces, an organisation key adds
// the organisations, an invalid key is ignored, and the old one stays.
func TestGPUTeamKeyChangeRepublishes(t *testing.T) {
	restoreParams(t)
	suffix := randomSuffix(t)
	team := "keys-" + suffix
	newKey, orgKey := "example.com/squad", "example.com/division"
	a := teamNamespace(t, map[string]string{testTeamKey: team, orgKey: "north"})
	b := teamNamespace(t, map[string]string{newKey: team, orgKey: "south"})
	newGPUTeam(t, team, team, true)
	waitForTeam(t, team, "listed by the default key", listsExactly(a))

	ctx := testCtx(t)
	if err := patchParams(ctx, adminClient, map[string]any{teams.ParamOrgLabel: orgKey}); err != nil {
		t.Fatal(err)
	}
	got := waitForTeam(t, team, "organisations listed", func(g *v1alpha1.GPUTeam) bool {
		return slices.Equal(g.Status.Organisations, []string{"north"})
	})
	if !listsExactly(a)(got) {
		t.Errorf("namespaces %v", got.Status.Namespaces)
	}

	if err := patchParams(ctx, adminClient, map[string]any{teams.ParamTeamLabel: newKey}); err != nil {
		t.Fatal(err)
	}
	got = waitForTeam(t, team, "regrouped by the new key", listsExactly(b))
	if !slices.Equal(got.Status.Organisations, []string{"south"}) {
		t.Errorf("organisations %v", got.Status.Organisations)
	}

	// An invalid key is refused: the last valid keys stay in force and
	// the publisher keeps working.
	if err := patchParams(ctx, adminClient, map[string]any{teams.ParamTeamLabel: "bad key!"}); err != nil {
		t.Fatal(err)
	}
	c := teamNamespace(t, map[string]string{newKey: team})
	waitForTeam(t, team, "last valid keys kept", listsExactly(b, c))
	want := teams.Keys{Team: newKey, Org: orgKey, Level: testLevelLabel}
	if k, ok := testReconciler.teamPublisher.Keys(); !ok || k != want {
		t.Errorf("keys %+v", k)
	}

	if err := patchParams(ctx, adminClient, map[string]any{teams.ParamTeamLabel: newKey, teams.ParamOrgLabel: ""}); err != nil {
		t.Fatal(err)
	}
	waitForTeam(t, team, "organisations gone with the key", func(g *v1alpha1.GPUTeam) bool { return g.Status.Organisations == nil })
}

// TestGPUTeamControllerRights: the controller reads GPUTeams and writes their
// status, nothing else; and it lists the parameter ConfigMap by name only.
func TestGPUTeamControllerRights(t *testing.T) {
	team := "rights-" + randomSuffix(t)
	gt := newGPUTeam(t, team, team, true)
	ctrl := clientAs(t, controllerIdentity)
	ctx := testCtx(t)
	dry := client.DryRunAll
	rbacRefused := func(what string, err error) {
		t.Helper()
		if !apierrors.IsForbidden(err) || strings.Contains(err.Error(), "denied request") {
			t.Errorf("%s: got %v, want an RBAC refusal", what, err)
		}
	}

	var got v1alpha1.GPUTeam
	wantAllowed(t, "get", ctrl.Get(ctx, client.ObjectKeyFromObject(gt), &got))
	var list v1alpha1.GPUTeamList
	wantAllowed(t, "list", ctrl.List(ctx, &list))
	wantAllowed(t, "status patch", ctrl.Status().Patch(ctx, got.DeepCopy(), client.MergeFrom(&got), dry))
	rbacRefused("update of the spec", ctrl.Update(ctx, got.DeepCopy(), dry))
	rbacRefused("patch of the spec", ctrl.Patch(ctx, got.DeepCopy(), client.MergeFrom(&got), dry))
	rbacRefused("delete", ctrl.Delete(ctx, &got, dry))
	rbacRefused("create", ctrl.Create(ctx, &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: "made-by-controller"}, Spec: v1alpha1.GPUTeamSpec{Team: "made-by-controller", Enabled: true}}, dry))

	var cms corev1.ConfigMapList
	byName := &client.ListOptions{Namespace: policyParamsKey.Namespace, FieldSelector: fields.OneTermEqualSelector("metadata.name", policyParamsKey.Name)}
	wantAllowed(t, "list of the parameters by name", ctrl.List(ctx, &cms, byName))
	rbacRefused("list of every ConfigMap", ctrl.List(ctx, &cms, client.InNamespace(policyParamsKey.Namespace)))
}

// TestGPUTeamCRDRules pins the CRD's validation: the name equals the team
// when the value is a valid name, an upper-case team gets a free name, the
// team cannot change, the value has a pattern, and enabled defaults to true
// while false survives.
func TestGPUTeamCRDRules(t *testing.T) {
	ctx := testCtx(t)
	create := func(name, team string, enabled bool) error {
		gt := &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUTeamSpec{Team: team, Enabled: enabled}}
		err := adminClient.Create(ctx, gt)
		if err == nil {
			t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), gt) })
		}
		return err
	}
	suffix := randomSuffix(t)
	valid := "crd-" + suffix
	if err := create(valid, valid, true); err != nil {
		t.Errorf("name equal to team: %v", err)
	}
	err := create("crd-other-"+suffix, "crd-wrong-"+suffix, true)
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "metadata.name must equal spec.team") {
		t.Errorf("name different from a valid team: %v", err)
	}
	if err := create("crd-free."+suffix, "CRD_Free-"+suffix, true); err != nil {
		t.Errorf("upper-case team with a name that has a dot: %v", err)
	}
	// A free name never takes the name a lower-case team is forced to use.
	upper := "Vision" + suffix
	err = create(strings.ToLower(upper), upper, true)
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "must contain a dot") {
		t.Errorf("upper-case team named like its lower-case form: %v", err)
	}
	if err := create("crd-free-"+suffix, upper, true); !apierrors.IsInvalid(err) {
		t.Errorf("upper-case team with a name without a dot: %v", err)
	}
	for _, bad := range []string{"-lead", "trail-", "has space", "slash/ed", strings.Repeat("a", 64), ""} {
		if err := create("crd-bad-"+suffix, bad, true); !apierrors.IsInvalid(err) {
			t.Errorf("team %q: %v, want invalid", bad, err)
		}
	}

	var gt v1alpha1.GPUTeam
	if err := adminClient.Get(ctx, client.ObjectKey{Name: valid}, &gt); err != nil {
		t.Fatal(err)
	}
	gt.Spec.Team = "crd-moved-" + suffix
	if err := adminClient.Update(ctx, &gt); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "team is immutable") {
		t.Errorf("change of spec.team: %v", err)
	}

	off := "crd-off-" + suffix
	if err := create(off, off, false); err != nil {
		t.Fatal(err)
	}
	var offGot v1alpha1.GPUTeam
	if err := adminClient.Get(ctx, client.ObjectKey{Name: off}, &offGot); err != nil || offGot.Spec.Enabled {
		t.Errorf("enabled false became %v (%v)", offGot.Spec.Enabled, err)
	}
}

// TestGPUTeamEnabledDefaultsToTrue: a manifest that leaves enabled out is
// enabled (the typed client always sends the field).
func TestGPUTeamEnabledDefaultsToTrue(t *testing.T) {
	name := "dflt-" + randomSuffix(t)
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(), "kind": "GPUTeam",
		"metadata": map[string]any{"name": name}, "spec": map[string]any{"team": name},
	}}
	if err := adminClient.Create(testCtx(t), u); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), u) })
	var got v1alpha1.GPUTeam
	if err := adminClient.Get(testCtx(t), client.ObjectKey{Name: name}, &got); err != nil || !got.Spec.Enabled {
		t.Errorf("enabled = %v (%v), want the default true", got.Spec.Enabled, err)
	}
}

// TestOpenGPUaaSOrganisationLabelDiffersFromTeamLabel pins the CRD rule, by
// dry run so that no installation resource is left behind.
func TestOpenGPUaaSOrganisationLabelDiffersFromTeamLabel(t *testing.T) {
	ctx := testCtx(t)
	mk := func(team, org string) *v1alpha1.OpenGPUaaS {
		return &v1alpha1.OpenGPUaaS{
			ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName},
			Spec:       v1alpha1.OpenGPUaaSSpec{Pools: []string{testDeviceClass}, TeamLabel: team, OrganisationLabel: org},
		}
	}
	dry := client.DryRunAll
	for name, c := range map[string]struct {
		team, org string
		ok        bool
	}{
		"defaults":                {"", "", true},
		"organisation set":        {"example.com/team", "example.com/org", true},
		"organisation is team":    {"example.com/team", "example.com/team", false},
		"organisation is default": {"", "opengpuaas.io/team", false},
	} {
		if c.team != "" {
			continue
		}
		// An explicit empty team label is the default too (the typed client omits it).
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": v1alpha1.GroupVersion.String(), "kind": "OpenGPUaaS",
			"metadata": map[string]any{"name": v1alpha1.OpenGPUaaSName},
			"spec":     map[string]any{"pools": []any{testDeviceClass}, "teamLabel": "", "organisationLabel": c.org},
		}}
		if err := adminClient.Create(ctx, u, dry); c.ok && err != nil || !c.ok && !apierrors.IsInvalid(err) {
			t.Errorf("%s with an explicit empty teamLabel: %v, want ok=%v", name, err, c.ok)
		}
	}
	for name, c := range map[string]struct {
		team, org string
		ok        bool
	}{
		"defaults":                {"", "", true},
		"organisation set":        {"example.com/team", "example.com/org", true},
		"organisation is team":    {"example.com/team", "example.com/team", false},
		"organisation is default": {"", "opengpuaas.io/team", false},
	} {
		err := adminClient.Create(ctx, mk(c.team, c.org), dry)
		if c.ok && err != nil || !c.ok && !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v, want ok=%v", name, err, c.ok)
		}
	}
}

// TestGPUTeamPublisherWaitsForValidKeys: with a parameter ConfigMap, no
// default key stands in. Unreadable keys (an invalid value, or no ConfigMap)
// publish nothing and Keys reports false; once the value is fixed the
// publisher publishes.
func TestGPUTeamPublisherWaitsForValidKeys(t *testing.T) {
	ctx := testCtx(t)
	suffix := randomSuffix(t)
	key := types.NamespacedName{Namespace: policyParamsKey.Namespace, Name: "teams-keys-" + suffix}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Data:       map[string]string{teams.ParamTeamLabel: "bad key!"},
	}
	// A publisher of its own, reading and writing as the administrator; the
	// suite's publisher keeps running, so the GPUTeam below is not its to wait for.
	p := NewTeamPublisher(nil, adminClient, key)
	p.reader = adminClient

	if err := p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Keys(); ok {
		t.Fatal("keys readable with no ConfigMap")
	}
	if err := adminClient.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), cm) })
	if err := p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	if k, ok := p.Keys(); ok {
		t.Fatalf("keys %+v readable from an invalid value", k)
	}

	// Nothing is published while unreadable: a team only this publisher
	// could have written (its status is already right for the real keys, so
	// it is made wrong by hand).
	team := "wait-" + suffix
	ns := teamNamespace(t, map[string]string{testTeamKey: team})
	newGPUTeam(t, team, team, true)
	waitForTeam(t, team, "the suite's publisher lists the namespace", listsExactly(ns))
	var gt v1alpha1.GPUTeam
	if err := adminClient.Get(ctx, client.ObjectKey{Name: team}, &gt); err != nil {
		t.Fatal(err)
	}
	before := gt.DeepCopy()
	gt.Status.NamespaceCount = 99
	if err := adminClient.Status().Patch(ctx, &gt, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
	if err := p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	if err := adminClient.Get(ctx, client.ObjectKey{Name: team}, &gt); err != nil || gt.Status.NamespaceCount != 99 {
		t.Errorf("an unreadable publisher wrote the status: %+v (%v)", gt.Status, err)
	}

	cm.Data[teams.ParamTeamLabel] = testTeamKey
	if err := adminClient.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if err := p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	if k, ok := p.Keys(); !ok || k.Team != testTeamKey {
		t.Fatalf("keys %+v, %v after the fix", k, ok)
	}
	if err := adminClient.Get(ctx, client.ObjectKey{Name: team}, &gt); err != nil || gt.Status.NamespaceCount != 1 {
		t.Errorf("the fixed publisher did not publish: %+v (%v)", gt.Status, err)
	}
}

// TestGPUTeamOrganisationsTruncates lowers the limit: the list is cut, the
// count stays true and the condition says so.
func TestGPUTeamOrganisationsTruncates(t *testing.T) {
	restoreParams(t)
	pub := testReconciler.teamPublisher
	pub.orgLimit.Store(1)
	t.Cleanup(func() { pub.orgLimit.Store(v1alpha1.MaxTeamOrganisations); pub.Notify() })
	orgKey := "example.com/division"
	team := "orgs-" + randomSuffix(t)
	teamNamespace(t, map[string]string{testTeamKey: team, orgKey: "north"})
	teamNamespace(t, map[string]string{testTeamKey: team, orgKey: "south"})
	newGPUTeam(t, team, team, true)
	if err := patchParams(testCtx(t), adminClient, map[string]any{teams.ParamOrgLabel: orgKey}); err != nil {
		t.Fatal(err)
	}
	got := waitForTeam(t, team, "organisations truncated, count true", func(g *v1alpha1.GPUTeam) bool {
		return g.Status.OrganisationCount == 2 && len(g.Status.Organisations) == 1
	})
	if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.GPUTeamOrganisationsTruncated); c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonTooManyOrganisations {
		t.Errorf("OrganisationsTruncated = %v", c)
	}
}

// concurrentReader is a parameter ConfigMap reader that records how many Gets
// run at once; each waits a moment for a second one to arrive.
type concurrentReader struct {
	client.Reader
	delay          time.Duration
	inflight, peak atomic.Int32
}

func (r *concurrentReader) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	n := r.inflight.Add(1)
	defer r.inflight.Add(-1)
	for {
		p := r.peak.Load()
		if n <= p || r.peak.CompareAndSwap(p, n) {
			break
		}
	}
	time.Sleep(r.delay)
	obj.(*corev1.ConfigMap).Data = map[string]string{teams.ParamTeamLabel: testTeamKey, teams.ParamNewPoolsDefault: "false"}
	return nil
}

// TestReadSettingsParsesLevels: the levels and their Timed durations are read
// with the keys, each keeping its last valid value when invalid (none at
// first), and never holding back the keys.
func TestReadSettingsParsesLevels(t *testing.T) {
	r := &paramsReader{data: map[string]string{teams.ParamTeamLabel: testTeamKey}}
	p := NewTeamPublisher(nil, nil, policyParamsKey)
	p.reader = r
	ctx := testCtx(t)
	if !p.readSettings(ctx) {
		t.Fatal("valid keys without levels were not stored")
	}
	if s := p.Settings(); s.Levels != nil || len(s.Reservation.Timed) != 0 {
		t.Errorf("no levels configured: %+v", s)
	}

	r.data = map[string]string{teams.ParamTeamLabel: testTeamKey, teams.ParamLevels: "default,gold",
		"timedDefault.default": "72h", "timedMaximum.default": "720h", "timedMaximum.gold": "1440h"}
	p.readSettings(ctx)
	s := p.Settings()
	if !slices.Equal(s.Levels, teams.Levels{"default", "gold"}) {
		t.Errorf("levels %v", s.Levels)
	}
	// The minimum duration absent: its default (decision 66).
	if got := s.Reservation.Timed["gold"]; got != (reservation.Timed{Maximum: 1440 * time.Hour, Minimum: reservation.DefaultMinimumDuration}) {
		t.Errorf("gold %+v", got)
	}

	// An invalid levels value keeps the last valid levels; the keys follow the read.
	r.data[teams.ParamLevels] = "default,default"
	r.data[teams.ParamOrgLabel] = "example.com/org"
	p.readSettings(ctx)
	if s := p.Settings(); !slices.Equal(s.Levels, teams.Levels{"default", "gold"}) || s.Keys.Org != "example.com/org" {
		t.Errorf("after an invalid levels value: levels %v, keys %+v", s.Levels, s.Keys)
	}
	// A new level with an invalid duration: levels and durations both keep
	// their last value, never one from each version of the ConfigMap.
	r.data[teams.ParamLevels] = "default,gold,premium"
	r.data["timedMaximum.premium"] = "forever"
	p.readSettings(ctx)
	if s := p.Settings(); !slices.Equal(s.Levels, teams.Levels{"default", "gold"}) || len(s.Reservation.Timed) != 2 {
		t.Errorf("after a new level with an invalid duration: levels %v, durations %v", s.Levels, s.Reservation.Timed)
	}
	delete(r.data, "timedMaximum.premium")
	// An invalid duration keeps the last valid durations.
	r.data[teams.ParamLevels] = "default,gold"
	r.data["timedMaximum.gold"] = "a month"
	p.readSettings(ctx)
	if got := p.Settings().Reservation.Timed["gold"]; got.Maximum != 1440*time.Hour {
		t.Errorf("after an invalid duration: gold %+v", got)
	}
	// The level key is one of the keys: one that is also the team key is
	// refused, so the last valid level key stays.
	r.data[teams.ParamLevelLabel] = testLevelLabel
	if !p.readSettings(ctx) || p.Settings().Keys.Level != testLevelLabel {
		t.Errorf("the level key was not read: %+v", p.Settings().Keys)
	}
	r.data[teams.ParamLevelLabel] = testTeamKey
	if !p.readSettings(ctx) || p.Settings().Keys.Level != testLevelLabel {
		t.Errorf("a level key equal to the team key replaced the keys: %+v", p.Settings().Keys)
	}

	// The level key is read on its own (7k2): a valid one is in force, and
	// an invalid one keeps the last valid level key without touching the
	// team keys, so a typo there stops only what depends on the level.
	r.data[teams.ParamLevelLabel] = teams.DefaultLevelKey
	if !p.readSettings(ctx) || p.Settings().Keys.Level != teams.DefaultLevelKey {
		t.Errorf("level key %q, want %s", p.Settings().Keys.Level, teams.DefaultLevelKey)
	}
	r.data[teams.ParamLevelLabel] = "bad key!"
	r.data[teams.ParamOrgLabel] = "example.com/division"
	if !p.readSettings(ctx) {
		t.Fatal("an invalid level key made the settings unreadable")
	}
	if s := p.Settings(); s.Keys.Level != teams.DefaultLevelKey || s.Keys.Org != "example.com/division" {
		t.Errorf("after an invalid level key: keys %+v; want the last level key and the new organisation key", s.Keys)
	}
}

// TestReadSettingsIsSerialised: the team publisher and, through
// NewPoolsDefault, the sizes publisher both call readSettings, which writes
// badKeys, badDefault and the keys-changed notification. The reads must not
// overlap (no cgo on the laptop, so -race is not available: the peak of
// simultaneous Gets stands in for it).
func TestReadSettingsIsSerialised(t *testing.T) {
	r := &concurrentReader{delay: 100 * time.Millisecond}
	p := NewTeamPublisher(nil, nil, policyParamsKey)
	p.reader = r
	ctx := testCtx(t)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, call := range []func(){
		func() { p.readSettings(ctx) },
		func() { p.NewPoolsDefault(ctx) },
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			call()
		}()
	}
	close(start)
	wg.Wait()
	if got := r.peak.Load(); got != 1 {
		t.Errorf("%d reads of the parameter ConfigMap ran at once, want them one after the other", got)
	}
	if got, ok := p.NewPoolsDefault(ctx); !ok || got {
		t.Errorf("NewPoolsDefault = %v, want false (the value read)", got)
	}
}

// poolUsage is the usage entry of a pool in a GPUTeam's status, or nil.
func poolUsage(g *v1alpha1.GPUTeam, pool string) *v1alpha1.PoolUsage {
	for i := range g.Status.Usage {
		if g.Status.Usage[i].Pool == pool {
			return &g.Status.Usage[i]
		}
	}
	return nil
}

// TestGPUTeamStatusUsage: the status gives, per listed pool, the team's
// access, limit and claim-based usage with the namespaces that hold memory
// or are capped, and overQuota while the team holds more than a limit;
// reservations and claims coming and going republish it.
func TestGPUTeamStatusUsage(t *testing.T) {
	serializeOff(t)
	team := newTeamName(t)
	ns := namespaceOfTeam(t, team)
	setTeamPools(t, team, teamPool(testDeviceClass, "20Gi", ns, "20Gi"))
	ga := createAssignment(t, ns, "held", time.Hour)
	waitHeld(t, ga)

	used := func(q string) func(*v1alpha1.GPUTeam) bool {
		return func(g *v1alpha1.GPUTeam) bool {
			u := poolUsage(g, testDeviceClass)
			return u != nil && u.Used.Cmp(resource.MustParse(q)) == 0
		}
	}
	got := waitForTeam(t, team, "usage of 20Gi", used("20Gi"))
	a := poolUsage(got, testDeviceClass)
	if !a.Open || a.Access != v1alpha1.UsageAccessDefault || a.Limit == nil || a.Limit.String() != "20Gi" {
		t.Errorf("usage of %s = %+v, want open, Default, limit 20Gi", testDeviceClass, a)
	}
	if len(a.Namespaces) != 1 || a.Namespaces[0].Namespace != ns || a.Namespaces[0].Used.String() != "20Gi" ||
		a.Namespaces[0].Cap == nil || a.Namespaces[0].Cap.String() != "20Gi" {
		t.Errorf("namespaces of %s = %+v, want %s holding 20Gi, capped at 20Gi", testDeviceClass, a.Namespaces, ns)
	}
	if b := poolUsage(got, testPoolB); b == nil || !b.Open || b.Limit != nil || !b.Used.IsZero() || len(b.Namespaces) != 0 {
		t.Errorf("usage of %s = %+v, want open, no limit, nothing held", testPoolB, b)
	}
	if got.Status.OverQuota {
		t.Error("overQuota at the limit, want false (over is strictly more)")
	}

	setTeamPools(t, team, teamPool(testDeviceClass, "10Gi"))
	waitForTeam(t, team, "overQuota once the limit is lowered",
		func(g *v1alpha1.GPUTeam) bool { return g.Status.OverQuota })

	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatal(err)
	}
	waitForTeam(t, team, "nothing held and not over once released", func(g *v1alpha1.GPUTeam) bool {
		return used("0")(g) && !g.Status.OverQuota
	})
}

// TestTeamRank: the rank of the team views (status, metrics) is the team's
// highest namespace level, the first level when none has a configured one,
// and AnyLevel for a team with no namespace: the team view judges the pools
// and never answers NoLevel.
func TestTeamRank(t *testing.T) {
	levels := teams.Levels{"default", "gold", "premium"}
	for _, tc := range []struct {
		name   string
		levels []string
		want   int
	}{
		{"no namespace", nil, pools.AnyLevel},
		{"namespaces without a configured level", []string{"", "silver"}, 0},
		{"a gold namespace", []string{"default", "gold"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := teamRank(levels, tc.levels); got != tc.want {
				t.Errorf("teamRank(%q) = %d, want %d", tc.levels, got, tc.want)
			}
		})
	}
}

// TestPoolUsagesListsOwnNamespacesOnly: a GPUTeam's cap on a namespace
// outside its team is ignored, so the status lists only the team's own
// namespaces.
func TestPoolUsagesListsOwnNamespacesOnly(t *testing.T) {
	const pool = "usage.example.com"
	objs := []v1alpha1.GPUTeam{{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha"},
		Spec: v1alpha1.GPUTeamSpec{Team: "alpha", Enabled: true, Pools: []v1alpha1.TeamPool{teamPool(pool,
			"", "own", "20Gi", "foreign", "10Gi")}},
	}}
	u := teamUsage{catalog: pools.NewCatalog([]string{pool}, nil, nil, pools.CatalogOptions{NewPoolsDefault: true})}
	member := func(ns string) bool { return ns == "own" }
	usage, _ := poolUsages("alpha", teams.Lookup(objs, "alpha"), u, pools.AnyLevel, member)
	if len(usage) != 1 || len(usage[0].Namespaces) != 1 || usage[0].Namespaces[0].Namespace != "own" {
		t.Errorf("usage = %+v, want only namespace own listed", usage)
	}
}

// TestPoolUsagesLifetime: the status gives the team's lifetime limit (0 when
// none is set) and what its active Lifetimes hold, and overQuota also when
// they hold more than the limit, within the team quota.
func TestPoolUsagesLifetime(t *testing.T) {
	const pool = "usage.example.com"
	tp := teamPool(pool, "100Gi")
	limit := resource.MustParse("20Gi")
	tp.LifetimeLimit = &limit
	objs := []v1alpha1.GPUTeam{{ObjectMeta: metav1.ObjectMeta{Name: "alpha"},
		Spec: v1alpha1.GPUTeamSpec{Team: "alpha", Enabled: true, Pools: []v1alpha1.TeamPool{tp}}}}
	life := func(ns string) quota.Holding {
		return quota.Holding{Namespace: ns, Memory: resource.MustParse("20Gi"), Lifetime: true}
	}
	timed := quota.Holding{Namespace: "own", Memory: resource.MustParse("20Gi")}
	member := func(string) bool { return true }
	for _, c := range []struct {
		name       string
		policy     []v1alpha1.GPUTeam
		held, life []quota.Holding // by claim; the active Lifetimes by status
		limit, use string
		over       bool
	}{
		{"none set", nil, []quota.Holding{timed}, nil, "0", "0", false},
		{"within", objs, []quota.Holding{timed, life("own")}, []quota.Holding{life("own")}, "20Gi", "20Gi", false},
		// The other's claim is being made again: it still holds the limit.
		{"over the lifetime limit", objs, []quota.Holding{timed, life("own")}, []quota.Holding{life("own"), life("other")},
			"20Gi", "40Gi", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := teamUsage{
				catalog:  pools.NewCatalog([]string{pool}, nil, nil, pools.CatalogOptions{NewPoolsDefault: true}),
				held:     map[string]map[string][]quota.Holding{pool: {"alpha": c.held}},
				lifetime: map[string]map[string][]quota.Holding{pool: {"alpha": c.life}},
			}
			usage, over := poolUsages("alpha", teams.Lookup(c.policy, "alpha"), u, pools.AnyLevel, member)
			if len(usage) != 1 || usage[0].LifetimeLimit == nil || usage[0].LifetimeUsed == nil {
				t.Fatalf("usage = %+v, want the lifetime figures", usage)
			}
			pu := usage[0]
			if pu.LifetimeLimit.Cmp(resource.MustParse(c.limit)) != 0 || pu.LifetimeUsed.Cmp(resource.MustParse(c.use)) != 0 || over != c.over {
				t.Errorf("lifetime %s of %s, over %v; want %s of %s, over %v",
					pu.LifetimeUsed.String(), pu.LifetimeLimit.String(), over, c.use, c.limit, c.over)
			}
		})
	}
}

// TestReadSettingsRetention: billingRetentionMonths is read live; absent it
// is the default, out of range or not a number it keeps the last valid
// value.
func TestReadSettingsRetention(t *testing.T) {
	r := &paramsReader{data: map[string]string{teams.ParamTeamLabel: testTeamKey}}
	p := NewTeamPublisher(nil, nil, policyParamsKey)
	p.reader = r
	ctx := testCtx(t)
	for _, step := range []struct {
		value string
		want  int
	}{
		{"", billing.DefaultRetentionMonths},
		{"24", 24},
		{"1", 24},
		{"121", 24},
		{"thirteen", 24},
		{"2", 2},
		{"120", 120},
	} {
		if step.value == "" {
			delete(r.data, billing.ParamRetentionMonths)
		} else {
			r.data[billing.ParamRetentionMonths] = step.value
		}
		p.readSettings(ctx)
		if got := p.Settings().RetentionMonths; got != step.want {
			t.Errorf("%s=%q: retention %d, want %d", billing.ParamRetentionMonths, step.value, got, step.want)
		}
	}
}

// TestReadSettingsCreationLimit (decision 32): reservationCreationsPerHour is
// read live; absent it is 30, 0 is no limit, out of range or not a number it
// keeps the last valid value.
func TestReadSettingsCreationLimit(t *testing.T) {
	if got := NewTeamPublisher(nil, nil, policyParamsKey).Settings().CreationsPerHour; got != reservation.DefaultCreationsPerHour {
		t.Errorf("before any read: %d, want %d", got, reservation.DefaultCreationsPerHour)
	}
	r := &paramsReader{data: map[string]string{teams.ParamTeamLabel: testTeamKey}}
	p := NewTeamPublisher(nil, nil, policyParamsKey)
	p.reader = r
	ctx := testCtx(t)
	for _, step := range []struct {
		value string
		want  int
	}{
		{"", reservation.DefaultCreationsPerHour},
		{"3", 3},
		{"1001", 3},
		{"-1", 3},
		{"thirty", 3},
		{"0", 0},
		{"1000", 1000},
	} {
		if step.value == "" {
			delete(r.data, reservation.ParamCreationsPerHour)
		} else {
			r.data[reservation.ParamCreationsPerHour] = step.value
		}
		p.readSettings(ctx)
		if got := p.Settings().CreationsPerHour; got != step.want {
			t.Errorf("%s=%q: limit %d, want %d", reservation.ParamCreationsPerHour, step.value, got, step.want)
		}
	}
}

// TestReadSettingsDecision85: billingPauseWhileCardUnhealthy and
// reservationDurationFrom are read live; absent both are off (today's
// behaviour); an invalid value keeps the last valid one.
func TestReadSettingsDecision85(t *testing.T) {
	if s := NewTeamPublisher(nil, nil, policyParamsKey).Settings(); s.PauseWhileCardUnhealthy || s.DurationFromReserved {
		t.Errorf("before any read: %+v, want both off", s)
	}
	r := &paramsReader{data: map[string]string{teams.ParamTeamLabel: testTeamKey}}
	p := NewTeamPublisher(nil, nil, policyParamsKey)
	p.reader = r
	ctx := testCtx(t)
	for _, step := range []struct {
		pause, from                 string
		wantPause, wantFromReserved bool
	}{
		{"", "", false, false},
		{"true", "Reserved", true, true},
		{"yes", "reserved", true, true},
		{"false", "Creation", false, false},
		{"1", "Placement", false, false},
	} {
		r.data[billing.ParamPauseWhileCardUnhealthy], r.data[reservation.ParamDurationFrom] = step.pause, step.from
		p.readSettings(ctx)
		if s := p.Settings(); s.PauseWhileCardUnhealthy != step.wantPause || s.DurationFromReserved != step.wantFromReserved {
			t.Errorf("%q, %q: pause %v, from Reserved %v; want %v, %v", step.pause, step.from, s.PauseWhileCardUnhealthy,
				s.DurationFromReserved, step.wantPause, step.wantFromReserved)
		}
	}
}

// TestReadSettingsOpenShiftAIProfiles (decision 102): openShiftAIProfiles is
// read live, absent it is off, an invalid value keeps the last valid one, and
// a change has every reservation looked at again: its profile is enabled or
// disabled then, not at the next event.
func TestReadSettingsOpenShiftAIProfiles(t *testing.T) {
	r := &paramsReader{data: map[string]string{teams.ParamTeamLabel: testTeamKey}}
	p := NewTeamPublisher(nil, nil, policyParamsKey)
	p.reader = r
	ctx := testCtx(t)
	for i, step := range []struct {
		value      string
		want, wake bool
	}{
		{"", false, true}, // the first read of the keys
		{"", false, false},
		{"true", true, true},
		{"yes", true, false},
		{"true", true, false},
		{"false", false, true},
	} {
		r.data[hwprofile.ParamProfiles] = step.value
		p.readSettings(ctx)
		wake := false
		select {
		case <-p.keysChanged:
			wake = true
		default:
		}
		if got := p.Settings().OpenShiftAIProfiles; got != step.want || wake != step.wake {
			t.Errorf("step %d, %q: on %v, reservations looked at %v, want %v and %v", i, step.value, got, wake, step.want, step.wake)
		}
	}
}

// TestReadSettingsSwitchGPUStack (decision 90): switchGPUStack is read live;
// absent it is off (only the phases are published); an invalid value keeps
// the last valid one; a change calls the publisher back.
func TestReadSettingsSwitchGPUStack(t *testing.T) {
	if NewTeamPublisher(nil, nil, policyParamsKey).Settings().SwitchGPUStack {
		t.Error("before any read: the switch is on")
	}
	r := &paramsReader{data: map[string]string{teams.ParamTeamLabel: testTeamKey}}
	p := NewTeamPublisher(nil, nil, policyParamsKey)
	p.reader = r
	calls := 0
	p.settingChanged = func() { calls++ }
	ctx := testCtx(t)
	for _, step := range []struct {
		value     string
		want      bool
		wantCalls int
	}{
		{"", false, 1}, // the first read
		{"true", true, 2},
		{"yes", true, 2},
		{"true", true, 2},
		{"false", false, 3},
	} {
		r.data[pools.ParamSwitchGPUStack] = step.value
		p.readSettings(ctx)
		if got := p.Settings().SwitchGPUStack; got != step.want || calls != step.wantCalls {
			t.Errorf("%q: switch %v after %d calls, want %v after %d", step.value, got, calls, step.want, step.wantCalls)
		}
	}
}
