package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The service levels as the controller enforces them (step 7k1): no level,
// no GPU; a pool with a level opens to that level and every higher one; a
// grant beats the level; a level removed or lowered stops nothing.

// setLevel sets the level label of ns, as a cluster administrator does; ""
// removes it.
func setLevel(t *testing.T, ns, level string) {
	t.Helper()
	changeTeam(t, ns, func(l map[string]string) {
		if level == "" {
			delete(l, testLevelLabel)
			return
		}
		l[testLevelLabel] = level
	})
}

// goldPoolB makes pool b a pool of level gold, not default, until the test
// ends.
func goldPoolB(t *testing.T) {
	t.Helper()
	// A test before may have deleted the GPUPool, which the controller makes again.
	waitGPUPool(t, testPoolB, "GPUPool of pool b, enabled and default", func(gp *v1alpha1.GPUPool) bool {
		return gp.Spec.Enabled && gp.Spec.Default
	})
	t.Cleanup(func() { patchPoolSpec(t, testPoolB, map[string]any{"default": true, "level": nil}) })
	patchPoolSpec(t, testPoolB, map[string]any{"default": false, "level": "gold"})
}

// onPoolB asks for a size of pool b.
func onPoolB(g *v1alpha1.GPUReservation) {
	g.Spec.Pool, g.Spec.Memory = testPoolB, resource.MustParse("40Gi")
}

// poolAccessCondition is the PoolAccess condition, or nil.
func poolAccessCondition(g *v1alpha1.GPUReservation) *metav1.Condition {
	return meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionPoolAccess)
}

// poolAccessIs tells whether the PoolAccess condition has the status and
// reason.
func poolAccessIs(status metav1.ConditionStatus, reason string) func(*v1alpha1.GPUReservation) bool {
	return func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionPoolAccess, status, reason)
	}
}

// TestAdmitNoLevel: in a namespace with a team but no service level (an
// empty value) or a level that is not configured, a reservation is refused
// (Failed, NoLevel) and never admitted; a configured level re-evaluates it
// through the namespace watch.
func TestAdmitNoLevel(t *testing.T) {
	ns := teamNamespace(t, map[string]string{testTeamLabel: "nolevel-" + randomSuffix(t), testLevelLabel: ""})
	t.Cleanup(func() { deleteAssignments(ns) })
	ga := createAssignment(t, ns, "no-level", time.Hour)

	got := waitRefused(t, ga, v1alpha1.ReasonNoLevel)
	want := fmt.Sprintf("namespace %s has no GPU service level: ask a cluster administrator to set the label %s "+
		"(levels: default, gold, premium)", ns, testLevelLabel)
	if msg := reservedMessage(got); msg != want {
		t.Errorf("NoLevel message %q, want %q", msg, want)
	}
	if controllerutil.ContainsFinalizer(got, Finalizer) {
		t.Error("a reservation refused for its level carries the finalizer")
	}
	waitForEvent(t, got, corev1.EventTypeWarning, eventRejected)

	setLevel(t, ns, "silver")
	unknown := fmt.Sprintf("namespace %s has the GPU service level silver, which is not one of default, gold, premium: "+
		"ask a cluster administrator to set the label %s", ns, testLevelLabel)
	waitForAssignment(t, ga, "Failed NoLevel naming the level that is not configured", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed && reservedMessage(g) == unknown
	})
	assertNoClaim(t, ga)

	setLevel(t, ns, "gold")
	waitHeld(t, ga)
}

// TestBelowLevelWaits: a request for a pool of level gold from a namespace
// at level default waits Pending (PoolNotOpen, PoolAccess=False/BelowLevel,
// no claim); relabelled gold, the namespace's request is placed.
func TestBelowLevelWaits(t *testing.T) {
	serializeOff(t)
	goldPoolB(t)
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "below-level", time.Hour, onPoolB)

	got := waitForAssignment(t, ga, "Pending PoolNotOpen, PoolAccess=False/BelowLevel", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonPoolNotOpen) &&
			poolAccessIs(metav1.ConditionFalse, v1alpha1.ReasonBelowLevel)(g)
	})
	want := fmt.Sprintf("pool %s opens at level gold; namespace %s is at level default: ask an administrator to raise the level",
		testPoolB, ns)
	if msg := reservedMessage(got); !strings.Contains(msg, want) {
		t.Errorf("PoolNotOpen message %q does not contain %q", msg, want)
	}
	assertNoClaim(t, ga)
	waitForEvent(t, got, corev1.EventTypeWarning, eventPoolNotOpen)

	setLevel(t, ns, "gold")
	waitHeld(t, ga)
	waitForAssignment(t, ga, "PoolAccess=True/PoolOpen", poolAccessIs(metav1.ConditionTrue, v1alpha1.ReasonPoolOpen))
}

// TestLevelLoweredKeepsRunning: a reservation placed at level gold keeps its
// device when its namespace is lowered to default (PoolAccess=False/
// BelowLevel) or loses its level (NoLevel); its renewal waits, nothing is
// deleted, and the level back applies the renewal.
func TestLevelLoweredKeepsRunning(t *testing.T) {
	goldPoolB(t)
	ns := newNamespace(t, true)
	setLevel(t, ns, "gold")
	created := createAssignment(t, ns, "gold-held", time.Hour, onPoolB)
	reserveOn(t, created, "gpu-0-partition-0")
	ga := waitForAssignment(t, created, "PoolAccess=True/PoolOpen", poolAccessIs(metav1.ConditionTrue, v1alpha1.ReasonPoolOpen))

	keeps := func(what string, g *v1alpha1.GPUReservation) {
		t.Helper()
		if g.Status.Phase != v1alpha1.PhaseReserved || g.Status.Device != ga.Status.Device ||
			!g.Status.ExpiresAt.Equal(ga.Status.ExpiresAt) || !controllerutil.ContainsFinalizer(g, Finalizer) {
			t.Errorf("%s: %s, want Reserved as before", what, describe(g))
		}
		if _, err := getClaim(testCtx(t), g); err != nil {
			t.Errorf("%s: claim: %v", what, err)
		}
	}
	setLevel(t, ns, testLevel)
	keeps("level lowered", waitForAssignment(t, ga, "PoolAccess=False/BelowLevel",
		poolAccessIs(metav1.ConditionFalse, v1alpha1.ReasonBelowLevel)))
	setLevel(t, ns, "")
	keeps("level removed", waitForAssignment(t, ga, "PoolAccess=False/NoLevel",
		poolAccessIs(metav1.ConditionFalse, v1alpha1.ReasonNoLevel)))

	before, err := getAssignment(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatalf("edit duration: %v", err)
	}
	got := waitForAssignment(t, ga, "renewal pending without a level", func(g *v1alpha1.GPUReservation) bool {
		c := poolAccessCondition(g)
		return g.Generation > before.Generation && g.Status.ObservedGeneration == g.Generation &&
			c != nil && strings.Contains(c.Message, "renewal pending")
	})
	keeps("renewal without a level", got)

	setLevel(t, ns, "gold")
	renewed := before.CreationTimestamp.Add(2 * time.Hour)
	waitForAssignment(t, ga, "PoolAccess=True and the renewal applied", func(g *v1alpha1.GPUReservation) bool {
		return poolAccessIs(metav1.ConditionTrue, v1alpha1.ReasonPoolOpen)(g) &&
			g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(renewed) && g.Status.Phase == v1alpha1.PhaseReserved
	})
}

// TestGrantBeatsLevel: a grant (access On) opens a pool of a level above the
// namespace's; no level beats the grant.
func TestGrantBeatsLevel(t *testing.T) {
	serializeOff(t)
	goldPoolB(t)
	team := newTeamName(t)
	setTeamPools(t, team, v1alpha1.TeamPool{Pool: testPoolB, Access: v1alpha1.PoolAccessOn})
	ns := namespaceOfTeam(t, team)
	ga := createAssignment(t, ns, "granted-below", time.Hour, onPoolB)
	waitHeld(t, ga)
	got := waitForAssignment(t, ga, "PoolAccess=True/PoolOpen", poolAccessIs(metav1.ConditionTrue, v1alpha1.ReasonPoolOpen))
	if msg := poolAccessCondition(got).Message; !strings.Contains(msg, v1alpha1.UsageAccessGranted) {
		t.Errorf("PoolAccess message %q does not say Granted", msg)
	}

	setLevel(t, ns, "")
	waitForAssignment(t, ga, "PoolAccess=False/NoLevel despite the grant", poolAccessIs(metav1.ConditionFalse, v1alpha1.ReasonNoLevel))
}

// TestGPUTeamStatusLevel: the team's access in its status follows its
// highest namespace level: a gold pool is BelowLevel for a team at default,
// Level once one of its namespaces is gold, and NoLevel when none has one.
func TestGPUTeamStatusLevel(t *testing.T) {
	goldPoolB(t)
	team := newTeamName(t)
	teamNamespace(t, map[string]string{testTeamKey: team})
	newGPUTeam(t, team, team, true)
	access := func(want string) func(*v1alpha1.GPUTeam) bool {
		return func(g *v1alpha1.GPUTeam) bool {
			u := poolUsage(g, testPoolB)
			return u != nil && u.Access == want && u.Open == (want == v1alpha1.UsageAccessLevel)
		}
	}
	waitForTeam(t, team, "pool b BelowLevel", access(v1alpha1.UsageAccessBelowLevel))
	teamNamespace(t, map[string]string{testTeamKey: team, testLevelLabel: "gold"})
	waitForTeam(t, team, "pool b opened by the gold namespace", access(v1alpha1.UsageAccessLevel))
	if u := poolUsage(waitForTeam(t, team, "pool a Default", func(g *v1alpha1.GPUTeam) bool {
		u := poolUsage(g, testDeviceClass)
		return u != nil && u.Access == v1alpha1.UsageAccessDefault
	}), testDeviceClass); !u.Open {
		t.Errorf("default pool closed to a team with levels: %+v", u)
	}
}

// paramsWithLevels are policy parameters with valid keys, levels and Timed
// durations.
func paramsWithLevels() map[string]string {
	return map[string]string{teams.ParamTeamLabel: testTeamKey, teams.ParamLevelLabel: testLevelLabel,
		teams.ParamLevels: "default,gold", "timedDefault.default": "72h", "timedMaximum.default": "720h",
		"timedDefault.gold": "72h", "timedMaximum.gold": "720h"}
}

// TestReadSettingsRequeuesOnLevels: the level key is one of the keys, and a
// change of the key, of the levels or of their Timed durations re-evaluates
// every reservation (keysChanged); a read that changes nothing does not.
func TestReadSettingsRequeuesOnLevels(t *testing.T) {
	r := &paramsReader{data: paramsWithLevels()}
	p := NewTeamPublisher(nil, nil, policyParamsKey)
	p.reader = r
	ctx := testCtx(t)
	changed := func() bool {
		select {
		case <-p.keysChanged:
			return true
		default:
			return false
		}
	}
	if !p.readSettings(ctx) || !changed() {
		t.Fatal("the first valid read sent no keys-changed event")
	}
	if k, _ := p.Keys(); k.Level != testLevelLabel {
		t.Errorf("level key %q, want %q", k.Level, testLevelLabel)
	}
	p.readSettings(ctx)
	if changed() {
		t.Error("a read that changes nothing sent a keys-changed event")
	}
	for _, tc := range []struct {
		name   string
		change func(map[string]string)
		levels teams.Levels
	}{
		{"level key", func(d map[string]string) { d[teams.ParamLevelLabel] = "example.com/level" }, teams.Levels{"default", "gold"}},
		{"levels", func(d map[string]string) { d[teams.ParamLevels] = "default" }, teams.Levels{"default"}},
		{"timed durations", func(d map[string]string) { d["timedMaximum.gold"] = "1440h" }, teams.Levels{"default", "gold"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r.data = paramsWithLevels()
			p.readSettings(ctx)
			changed()
			tc.change(r.data)
			p.readSettings(ctx)
			if !changed() {
				t.Errorf("a change of the %s sent no keys-changed event", tc.name)
			}
			if got := p.Settings().Levels; !slices.Equal(got, tc.levels) {
				t.Errorf("levels %v, want %v", got, tc.levels)
			}
		})
	}
}

// TestNoParamsDefaultLevels: with no parameter ConfigMap the controller uses
// the default level key and levels, as it uses the default team key.
func TestNoParamsDefaultLevels(t *testing.T) {
	s := NewTeamPublisher(nil, nil, types.NamespacedName{}).Settings()
	if s.Keys.Level != teams.DefaultLevelKey || !slices.Equal(s.Levels, teams.DefaultLevels()) {
		t.Errorf("no parameters: level key %q, levels %v; want %q and %v", s.Keys.Level, s.Levels,
			teams.DefaultLevelKey, teams.DefaultLevels())
	}
}

// TestAdmitSettingsUnreadable: admit never decides on levels it cannot read:
// a levels key missing, levels invalid from the first read or a level key
// missing make the request wait (SettingsUnreadable); readable levels refuse
// a namespace without one (NoLevel) and admit one with a level.
func TestAdmitSettingsUnreadable(t *testing.T) {
	without := func(keys ...string) map[string]string {
		d := paramsWithLevels()
		for _, k := range keys {
			delete(d, k)
		}
		return d
	}
	invalid := paramsWithLevels()
	invalid[teams.ParamLevels] = "default,default"
	for _, tc := range []struct {
		name   string
		data   map[string]string
		level  string
		reason string
	}{
		{"levels key missing", without(teams.ParamLevels), testLevel, v1alpha1.ReasonSettingsUnreadable},
		{"levels invalid at the first read", invalid, testLevel, v1alpha1.ReasonSettingsUnreadable},
		{"level key missing", without(teams.ParamLevelLabel), testLevel, v1alpha1.ReasonSettingsUnreadable},
		{"no level on the namespace", paramsWithLevels(), "", v1alpha1.ReasonNoLevel},
		{"a level", paramsWithLevels(), testLevel, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewTeamPublisher(nil, nil, policyParamsKey)
			p.reader = &paramsReader{data: tc.data}
			if !p.readSettings(testCtx(t)) {
				t.Fatal("the team keys were not read")
			}
			ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns",
				Labels: map[string]string{testTeamKey: "ns", testLevelLabel: tc.level}}}
			r := &GPUReservationReconciler{client: namespaceGetter{ns: ns}, teamPublisher: p,
				cfg: Config{MaxDuration: 168 * time.Hour, Pools: []string{testDeviceClass}}}
			ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
				Spec: v1alpha1.GPUReservationSpec{Pool: testDeviceClass, Duration: &metav1.Duration{Duration: time.Hour}}}
			reason, msg, err := r.admit(testCtx(t), ga)
			if err != nil || reason != tc.reason {
				t.Errorf("admit = %q, %q, %v; want %q", reason, msg, err, tc.reason)
			}
		})
	}
}

// rejections is the count of opengpuaas_requests_rejected_total for the reason.
func rejections(t *testing.T, reason string) float64 {
	t.Helper()
	var m dto.Metric
	if err := requestsRejected.WithLabelValues(reason).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// TestPoolNotOpenCountsACauseChange: a request that waits for its pool is
// announced and counted again when the cause changes (NotGranted, then
// BelowLevel, then NoLevel), and not when the same cause is judged again.
func TestPoolNotOpenCountsACauseChange(t *testing.T) {
	rec := record.NewFakeRecorder(8)
	r := &GPUReservationReconciler{recorder: rec}
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec: v1alpha1.GPUReservationSpec{Pool: testPoolB}}
	setCondition(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonPoolNotOpen, "waits")
	setCondition(ga, v1alpha1.ConditionPoolAccess, metav1.ConditionFalse, v1alpha1.UsageAccessNotGranted, "waits")
	f := pools.LevelFacts{Namespace: "ns", Level: testLevel, PoolLevel: "gold", Key: testLevelLabel}
	for _, why := range []string{v1alpha1.UsageAccessBelowLevel, v1alpha1.UsageAccessNoLevel} {
		before, events := rejections(t, why), len(rec.Events)
		r.poolNotOpen(ga, pools.Access{Why: why}, f)
		if got := rejections(t, why); got != before+1 || len(rec.Events) != events+1 {
			t.Errorf("cause %s: %g rejections (was %g), %d events (was %d); want one more of each", why, got, before,
				len(rec.Events), events)
		}
		// The verdict as applyPoolRules writes it; the same cause again is no news.
		setCondition(ga, v1alpha1.ConditionPoolAccess, metav1.ConditionFalse, why, "waits")
		before, events = rejections(t, why), len(rec.Events)
		r.poolNotOpen(ga, pools.Access{Why: why}, f)
		if got := rejections(t, why); got != before || len(rec.Events) != events {
			t.Errorf("cause %s again: counted or announced a second time", why)
		}
	}
}

// TestReadSettingsKeepsLevelKey: a level key removed from the parameters
// keeps the last valid one, as an invalid one does; the levels stay enforced.
func TestReadSettingsKeepsLevelKey(t *testing.T) {
	r := &paramsReader{data: paramsWithLevels()}
	p := NewTeamPublisher(nil, nil, policyParamsKey)
	p.reader = r
	ctx := testCtx(t)
	p.readSettings(ctx)
	delete(r.data, teams.ParamLevelLabel)
	if !p.readSettings(ctx) || p.Settings().Keys.Level != testLevelLabel {
		t.Errorf("after the level key was removed: keys %+v, want the level key %q kept", p.Settings().Keys, testLevelLabel)
	}
}
