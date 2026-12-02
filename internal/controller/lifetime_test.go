package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Lifetime reservations (step 7k3): the activation of an approved request is
// decided under its pool's turn against the team's lifetime limit.

// lifetimeReader is a gateReader whose assignments all hold their claim, with
// the pools given; it never shows a Lifetime condition the reconciler wrote.
type lifetimeReader struct {
	gateReader
	pools []v1alpha1.GPUPool
}

func (l lifetimeReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c, ok := obj.(*resourcev1.ResourceClaim); ok {
		for i := range l.assignments {
			if a := &l.assignments[i]; a.Namespace == key.Namespace && ClaimName(a.Name) == key.Name {
				queueClaim(a, true).DeepCopyInto(c)
				return nil
			}
		}
	}
	return l.gateReader.Get(ctx, key, obj, opts...)
}

func (l lifetimeReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	switch l2 := list.(type) {
	case *v1alpha1.GPUPoolList:
		l2.Items = append(l2.Items, l.pools...)
		return nil
	case *v1alpha1.GPUTeamList:
		return nil
	}
	return l.gateReader.List(ctx, list, opts...)
}

// approvedLifetime is an approved Lifetime request of the team's namespace
// ns that holds its claim and is not active yet.
func approvedLifetime(name, pool, ns, team string, sec int) v1alpha1.GPUReservation {
	ga := queueAssignment(name, pool, sec, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	ga.Namespace = ns
	ga.Spec.Memory = resource.MustParse("20Gi")
	ga.Spec.Kind = v1alpha1.KindLifetime
	ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
	ga.Status.Team = team
	return ga
}

// TestLifetimeActivationConcurrent: eight approved Lifetime requests of one
// team, from two namespaces, race for a lifetime limit of 2 × 20Gi over a
// cache that never shows the activations. The pool's turn and the
// activations it records let exactly two through, with serialization on and
// off.
func TestLifetimeActivationConcurrent(t *testing.T) {
	const pool, team = "gate.example.com", "gate-team"
	limit := resource.MustParse("40Gi")
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("serialize %v", on), func(t *testing.T) {
			r := &GPUReservationReconciler{
				cfg:           Config{Pools: []string{pool}},
				queues:        newPoolQueues(on, 0),
				teamPublisher: NewTeamPublisher(nil, nil, types.NamespacedName{}),
				warned:        &sync.Map{},
			}
			reader := lifetimeReader{pools: []v1alpha1.GPUPool{{
				ObjectMeta: metav1.ObjectMeta{Name: pool},
				Spec:       v1alpha1.GPUPoolSpec{DeviceClassName: pool, Enabled: true, Default: true, LifetimeLimit: &limit},
			}}}
			for _, name := range []string{"gate-a", "gate-b"} {
				reader.namespaces = append(reader.namespaces, corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
					Name: name, Labels: map[string]string{teams.DefaultTeamKey: team},
				}})
			}
			for i := range 8 {
				reader.assignments = append(reader.assignments,
					approvedLifetime(fmt.Sprintf("life-%d", i), pool, reader.namespaces[i%2].Name, team, i))
			}
			r.client = reader
			var activated atomic.Int32
			var wg sync.WaitGroup
			for i := range reader.assignments {
				wg.Go(func() {
					ga := reader.assignments[i].DeepCopy()
					access, _, d, err := r.lifetimeTurn(context.Background(), ga)
					if err != nil {
						t.Errorf("take the pool's turn: %v", err)
						return
					}
					if !access.Open {
						t.Errorf("pool closed to the team: %s", access.Why)
						return
					}
					if d.Allowed {
						activated.Add(1)
					} else if d.Reason != v1alpha1.ReasonOverLifetimeLimit {
						t.Errorf("refusal reason %q, want %s", d.Reason, v1alpha1.ReasonOverLifetimeLimit)
					}
				})
			}
			wg.Wait()
			if n := activated.Load(); n != 2 {
				t.Errorf("activations = %d, want 2", n)
			}
		})
	}
}

// lifetimeReconciler is a reconciler over one pool of lifetime limit limit
// ("" for none) and the assignments given, with a recorder that keeps 16
// events.
func lifetimeReconciler(limit string, gas ...v1alpha1.GPUReservation) (*GPUReservationReconciler, *record.FakeRecorder) {
	const pool = "gate.example.com"
	gp := v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool},
		Spec: v1alpha1.GPUPoolSpec{DeviceClassName: pool, Enabled: true, Default: true}}
	if limit != "" {
		q := resource.MustParse(limit)
		gp.Spec.LifetimeLimit = &q
	}
	reader := lifetimeReader{pools: []v1alpha1.GPUPool{gp}, gateReader: gateReader{
		assignments: gas,
		namespaces: []corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{Name: "ns",
			Labels: map[string]string{teams.DefaultTeamKey: "gate-team"}}}},
	}}
	rec := record.NewFakeRecorder(16)
	return &GPUReservationReconciler{
		client: reader, recorder: rec, cfg: Config{Pools: []string{pool}},
		queues:        newPoolQueues(true, 0),
		teamPublisher: NewTeamPublisher(nil, nil, types.NamespacedName{}),
		warned:        &sync.Map{},
	}, rec
}

// recorded drains the events the recorder holds.
func recorded(rec *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// TestApplyLifetime: the Lifetime condition of each state of a request, the
// events, and what an activation changes in the status.
func TestApplyLifetime(t *testing.T) {
	ctx := context.Background()
	expires := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	request := func() *v1alpha1.GPUReservation {
		ga := approvedLifetime("life", "gate.example.com", "ns", "gate-team", 0)
		ga.Spec.Approval = nil
		ga.Status.ExpiresAt = &expires
		return &ga
	}
	lifetimeOf := func(ga *v1alpha1.GPUReservation) *metav1.Condition {
		return meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionLifetime)
	}

	t.Run("awaiting approval", func(t *testing.T) {
		r, _ := lifetimeReconciler("40Gi")
		ga := request()
		if err := r.applyLifetime(ctx, ga, ""); err != nil {
			t.Fatal(err)
		}
		c := lifetimeOf(ga)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.ReasonAwaitingApproval ||
			!strings.Contains(c.Message, "runs as Timed until "+expires.UTC().Format(time.RFC3339)) {
			t.Errorf("Lifetime = %+v", c)
		}
	})

	t.Run("withdrawn", func(t *testing.T) {
		r, _ := lifetimeReconciler("40Gi")
		ga := request()
		setCondition(ga, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonAwaitingApproval, "x")
		ga.Spec.Kind = v1alpha1.KindTimed
		if err := r.applyLifetime(ctx, ga, ""); err != nil {
			t.Fatal(err)
		}
		if c := lifetimeOf(ga); c != nil {
			t.Errorf("a Timed reservation keeps %+v", c)
		}
	})

	t.Run("refused", func(t *testing.T) {
		r, rec := lifetimeReconciler("40Gi")
		ga := request()
		ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "admin", Reason: "use a Timed one"}
		for range 2 {
			if err := r.applyLifetime(ctx, ga, ""); err != nil {
				t.Fatal(err)
			}
		}
		c := lifetimeOf(ga)
		if c == nil || c.Reason != v1alpha1.ReasonApprovalRefused || !strings.Contains(c.Message, "use a Timed one") ||
			strings.Contains(c.Message, "admin") {
			t.Errorf("Lifetime = %+v, want ApprovalRefused with the reason and no administrator", c)
		}
		if ev := recorded(rec); len(ev) != 1 || !strings.HasPrefix(ev[0], corev1.EventTypeWarning+" "+eventApprovalRefused) {
			t.Errorf("events %q, want one Warning %s", ev, eventApprovalRefused)
		}
		if ga.Status.ExpiresAt == nil || ga.Status.Phase != v1alpha1.PhaseReserved {
			t.Errorf("a refused request changed: %s", describe(ga))
		}
	})

	t.Run("approved while a rule is broken", func(t *testing.T) {
		r, _ := lifetimeReconciler("40Gi")
		ga := request()
		ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
		if err := r.applyLifetime(ctx, ga, "pool gate.example.com is switched off"); err != nil {
			t.Fatal(err)
		}
		if c := lifetimeOf(ga); c == nil || c.Reason != v1alpha1.ReasonNotRenewable ||
			!strings.Contains(c.Message, "pool gate.example.com is switched off") {
			t.Errorf("Lifetime = %+v", c)
		}
	})

	t.Run("approved over the limit", func(t *testing.T) {
		ga := request()
		ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
		r, rec := lifetimeReconciler("", *ga)
		if err := r.applyLifetime(ctx, ga, ""); err != nil {
			t.Fatal(err)
		}
		c := lifetimeOf(ga)
		if c == nil || c.Reason != v1alpha1.ReasonOverLifetimeLimit ||
			!strings.Contains(c.Message, "team gate-team is at its lifetime limit in pool gate.example.com") {
			t.Errorf("Lifetime = %+v", c)
		}
		if ev := recorded(rec); len(ev) != 1 || !strings.HasPrefix(ev[0], corev1.EventTypeWarning+" "+eventOverLifetimeLimit) {
			t.Errorf("events %q, want one Warning %s", ev, eventOverLifetimeLimit)
		}
		if ga.Status.ExpiresAt == nil || !ga.Status.ExpiresAt.Equal(&expires) {
			t.Errorf("expiresAt = %v, want it kept", ga.Status.ExpiresAt)
		}
	})

	t.Run("approved and activated from the Expired grace", func(t *testing.T) {
		ga := request()
		ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
		ga.Status.Phase = v1alpha1.PhaseExpired
		ga.Status.DeleteAfter = &metav1.Time{Time: time.Now().Add(time.Hour)}
		setCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed, "expired")
		r, rec := lifetimeReconciler("20Gi", *ga)
		if err := r.applyLifetime(ctx, ga, ""); err != nil {
			t.Fatal(err)
		}
		if !reservation.LifetimeActive(ga) || ga.Status.ExpiresAt != nil || ga.Status.DeleteAfter != nil ||
			ga.Status.Phase != v1alpha1.PhaseReserved ||
			!hasCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionFalse, v1alpha1.ReasonNoExpiry) {
			t.Errorf("after activation: %s", describe(ga))
		}
		if ev := recorded(rec); len(ev) != 1 || !strings.HasPrefix(ev[0], corev1.EventTypeNormal+" "+eventLifetimeActive) ||
			!strings.Contains(ev[0], "admin") {
			t.Errorf("events %q, want one Normal %s naming the approver", ev, eventLifetimeActive)
		}
	})
}

// TestActiveLifetimeNeverExpires: applyExpiry gives an active Lifetime no
// deletion date and Expired=False/NoExpiry, applyDuration sets no expiry,
// and nothing is due for deletion.
func TestActiveLifetimeNeverExpires(t *testing.T) {
	r := newGraceReconciler(0)
	ga := approvedLifetime("life", "gate.example.com", "ns", "gate-team", 0)
	setCondition(&ga, v1alpha1.ConditionLifetime, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive, "active")
	ga.Spec.Duration = &metav1.Duration{Duration: time.Second}
	orig := ga.DeepCopy()
	if pending := r.applyDuration(context.Background(), &ga, &corev1.Namespace{}, true); pending != nil || ga.Status.ExpiresAt != nil {
		t.Errorf("applyDuration on an active Lifetime: pending %v, expiresAt %v", pending, ga.Status.ExpiresAt)
	}
	r.applyExpiry(&ga, false)
	if ga.Status.DeleteAfter != nil || ga.Status.Phase != v1alpha1.PhaseReserved ||
		!hasCondition(&ga, v1alpha1.ConditionExpired, metav1.ConditionFalse, v1alpha1.ReasonNoExpiry) {
		t.Errorf("applyExpiry on an active Lifetime: %s", describe(&ga))
	}
	if dueForDeletion(orig, &ga, time.Now().Add(1000*time.Hour)) {
		t.Error("an active Lifetime is due for deletion")
	}
}

// The envtest scenarios. A namespace made by newNamespace is its own team,
// outside the bindings of gpureservation-policy, so the tests write
// spec.approval as a cluster administrator would.

// lifetimeKind makes the request a Lifetime one.
func lifetimeKind(g *v1alpha1.GPUReservation) { g.Spec.Kind = v1alpha1.KindLifetime }

// approvedAtCreation makes it a Lifetime approved from the start, as only a
// cluster administrator may create it.
func approvedAtCreation(g *v1alpha1.GPUReservation) {
	lifetimeKind(g)
	g.Spec.Approval = approvalOf(v1alpha1.DecisionApproved, "")
}

func approvalOf(d v1alpha1.ApprovalDecision, reason string) *v1alpha1.Approval {
	return &v1alpha1.Approval{Decision: d, By: "envtest-admin", Reason: reason}
}

// decide writes an administrator's decision on the request.
func decide(t *testing.T, ga *v1alpha1.GPUReservation, a *v1alpha1.Approval) {
	t.Helper()
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) { g.Spec.Approval = a }); err != nil {
		t.Fatalf("decide on %s: %v", ga.Name, err)
	}
}

// setLifetimeLimit sets the team's lifetime limit in the test pool, with a
// team quota ("" for none).
func setLifetimeLimit(t *testing.T, team, quota, limit string) {
	t.Helper()
	tp := teamPool(testDeviceClass, quota)
	l := resource.MustParse(limit)
	tp.LifetimeLimit = &l
	setTeamPools(t, team, tp)
}

// waitLifetime waits for the Lifetime condition with the status and reason.
func waitLifetime(t *testing.T, ga *v1alpha1.GPUReservation, status metav1.ConditionStatus, reason string) *v1alpha1.GPUReservation {
	t.Helper()
	return waitForAssignment(t, ga, "Lifetime="+string(status)+"/"+reason, func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionLifetime, status, reason)
	})
}

// wantNeverExpires checks the status of an active Lifetime.
func wantNeverExpires(t *testing.T, g *v1alpha1.GPUReservation) {
	t.Helper()
	if g.Status.ExpiresAt != nil || g.Status.DeleteAfter != nil || g.Status.Phase != v1alpha1.PhaseReserved ||
		!hasCondition(g, v1alpha1.ConditionExpired, metav1.ConditionFalse, v1alpha1.ReasonNoExpiry) {
		t.Errorf("active Lifetime: %s expiresAt=%v deleteAfter=%v, want Reserved, no dates, Expired=False/NoExpiry",
			describe(g), g.Status.ExpiresAt, g.Status.DeleteAfter)
	}
}

// TestLifetimeRunsTimedUntilApproved: a Lifetime request is placed at once
// and runs as Timed (an expiry, AwaitingApproval); approved within the limit
// it becomes active and loses its expiry.
func TestLifetimeRunsTimedUntilApproved(t *testing.T) {
	ns := newNamespace(t, true)
	setLifetimeLimit(t, ns, "", "40Gi")
	ga := reserve(t, createAssignment(t, ns, "requested", time.Hour, lifetimeKind))
	got := waitLifetime(t, ga, metav1.ConditionFalse, v1alpha1.ReasonAwaitingApproval)
	if got.Status.ExpiresAt == nil || !strings.Contains(meta.FindStatusCondition(got.Status.Conditions,
		v1alpha1.ConditionLifetime).Message, "runs as Timed until "+got.Status.ExpiresAt.UTC().Format(time.RFC3339)) {
		t.Errorf("a request: %s, want an expiry the condition names", describe(got))
	}

	decide(t, ga, approvalOf(v1alpha1.DecisionApproved, ""))
	wantNeverExpires(t, waitLifetime(t, ga, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive))
	waitForEvent(t, ga, corev1.EventTypeNormal, eventLifetimeActive)
}

// TestLifetimeRefusedKeepsTimed: a refusal leaves the reservation running as
// Timed with its expiry, with the reason and one Warning event.
func TestLifetimeRefusedKeepsTimed(t *testing.T) {
	ns := newNamespace(t, true)
	setLifetimeLimit(t, ns, "", "40Gi")
	ga := reserve(t, createAssignment(t, ns, "refused", time.Hour, lifetimeKind))
	before := waitLifetime(t, ga, metav1.ConditionFalse, v1alpha1.ReasonAwaitingApproval)

	decide(t, ga, approvalOf(v1alpha1.DecisionRefused, "use a Timed one"))
	got := waitLifetime(t, ga, metav1.ConditionFalse, v1alpha1.ReasonApprovalRefused)
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionLifetime).Message; !strings.Contains(msg, "use a Timed one") {
		t.Errorf("refusal message %q does not give the reason", msg)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved || !got.Status.ExpiresAt.Equal(before.Status.ExpiresAt) {
		t.Errorf("refused: %s, want Reserved with the expiry %s", describe(got), before.Status.ExpiresAt)
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, eventApprovalRefused)
	if n := countEvents(t, ga, corev1.EventTypeWarning, eventApprovalRefused); n != 1 {
		t.Errorf("%s events = %d, want 1", eventApprovalRefused, n)
	}
}

// TestLifetimeActivatedNeverExpires: with grace 0, an active Lifetime stays
// Reserved past the end its duration would have given, with no dates; one
// approved during its Expired grace becomes Reserved.
func TestLifetimeActivatedNeverExpires(t *testing.T) {
	testReconciler.setExpiryGrace(0)
	t.Cleanup(func() { testReconciler.setExpiryGrace(DefaultExpiryGrace) })
	ns := newNamespace(t, true)
	setLifetimeLimit(t, ns, "", "40Gi")
	const d = 20 * time.Second
	ga := reserve(t, createAssignment(t, ns, "forever", d, approvedAtCreation))
	active := waitLifetime(t, ga, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive)
	time.Sleep(time.Until(active.CreationTimestamp.Add(d + 5*time.Second)))
	got, err := getAssignment(testCtx(t), ga)
	if err != nil {
		t.Fatalf("an active Lifetime past its duration: %v", err)
	}
	wantNeverExpires(t, got)

	testReconciler.setExpiryGrace(time.Hour)
	late := reserve(t, createAssignment(t, ns, "late", 10*time.Second, lifetimeKind))
	waitForAssignment(t, late, "phase Expired with a deletion date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.DeleteAfter != nil
	})
	decide(t, late, approvalOf(v1alpha1.DecisionApproved, ""))
	wantNeverExpires(t, waitForAssignment(t, late, "active and Reserved", func(g *v1alpha1.GPUReservation) bool {
		return reservation.LifetimeActive(g) && g.Status.Phase == v1alpha1.PhaseReserved
	}))
}

// TestLifetimeLimitZeroWaits: approved with no lifetime limit (0), the
// reservation keeps running as Timed with OverLifetimeLimit; the limit raised,
// it becomes active.
func TestLifetimeLimitZeroWaits(t *testing.T) {
	ns := newNamespace(t, true)
	ga := reserve(t, createAssignment(t, ns, "waits", time.Hour, approvedAtCreation))
	got := waitLifetime(t, ga, metav1.ConditionFalse, v1alpha1.ReasonOverLifetimeLimit)
	msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionLifetime).Message
	if !strings.Contains(msg, "lifetime limit in pool "+testDeviceClass) || !strings.Contains(msg, "would bring them to 20Gi") {
		t.Errorf("OverLifetimeLimit message %q", msg)
	}
	if got.Status.ExpiresAt == nil || got.Status.Phase != v1alpha1.PhaseReserved {
		t.Errorf("over the limit: %s, want Reserved with an expiry", describe(got))
	}
	waitForEvent(t, ga, corev1.EventTypeWarning, eventOverLifetimeLimit)

	setLifetimeLimit(t, ns, "", "20Gi")
	wantNeverExpires(t, waitLifetime(t, ga, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive))
}

// TestLifetimeCountsInTeamQuota: an active Lifetime counts against the team
// quota like any holding: 20Gi Lifetime and 20Gi Timed fill 40Gi, and a
// third request is refused OverQuota.
func TestLifetimeCountsInTeamQuota(t *testing.T) {
	serializeOff(t)
	team := newTeamName(t)
	setLifetimeLimit(t, team, "40Gi", "40Gi")
	ns := namespaceOfTeam(t, team)
	life := createAssignment(t, ns, "life", time.Hour, approvedAtCreation)
	waitHeld(t, life)
	waitLifetime(t, life, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive)
	waitHeld(t, createAssignment(t, ns, "timed", time.Hour))
	waitOverQuota(t, createAssignment(t, ns, "third", time.Hour), "it holds 40Gi of 40Gi")
}

// TestLifetimeLimitLoweredFlags: a lifetime limit lowered below what the
// active Lifetimes hold stops nothing; they are flagged
// WithinQuota=False/OverLifetimeLimit and still never expire.
func TestLifetimeLimitLoweredFlags(t *testing.T) {
	team := newTeamName(t)
	setLifetimeLimit(t, team, "", "40Gi")
	ns := namespaceOfTeam(t, team)
	gas := []*v1alpha1.GPUReservation{
		reserve(t, createAssignment(t, ns, "first", time.Hour, approvedAtCreation)),
		reserve(t, createAssignment(t, ns, "second", time.Hour, approvedAtCreation)),
	}
	for _, ga := range gas {
		waitLifetime(t, ga, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive)
	}
	setLifetimeLimit(t, team, "", "20Gi")
	for _, ga := range gas {
		got := waitForAssignment(t, ga, "WithinQuota=False/OverLifetimeLimit", func(g *v1alpha1.GPUReservation) bool {
			return hasCondition(g, v1alpha1.ConditionWithinQuota, metav1.ConditionFalse, v1alpha1.ReasonOverLifetimeLimit)
		})
		if msg := withinQuota(got).Message; !strings.Contains(msg, "lifetime limit of 20Gi") || !strings.Contains(msg, "never expires") {
			t.Errorf("WithinQuota message %q", msg)
		}
		wantNeverExpires(t, got)
		if !reservation.LifetimeActive(got) {
			t.Errorf("no longer active after the limit was lowered: %s", describe(got))
		}
	}
}

// The guard of controller-restrictions-assignments.
const lifetimeDeleteDenial = "the GPU portal controller never deletes an active Lifetime reservation"

// TestControllerCannotDeleteActiveLifetime: the controller may not delete an
// active Lifetime even when its stored status says Expired with a deletion
// date, as a stolen token could write it. The running controller rewrites
// such a status at once, so the forged status and the delete are tried again
// until the delete meets the forged status.
func TestControllerCannotDeleteActiveLifetime(t *testing.T) {
	controller := clientAs(t, controllerIdentity)
	ns := newNamespace(t, true)
	setLifetimeLimit(t, ns, "", "40Gi")
	ga := reserve(t, createAssignment(t, ns, "active", time.Hour, approvedAtCreation))
	waitLifetime(t, ga, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive)

	last := errors.New("the forged status was never stored")
	for range 20 {
		ctx := testCtx(t)
		cur, err := getAssignment(ctx, ga)
		if err != nil {
			t.Fatal(err)
		}
		cur.Status.Phase = v1alpha1.PhaseExpired
		cur.Status.DeleteAfter = &metav1.Time{Time: time.Now().Add(-time.Minute).Truncate(time.Second)}
		setCondition(cur, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonDurationElapsed, "forged")
		if err := k8sClient.Status().Update(ctx, cur); err != nil {
			continue // the controller wrote first
		}
		last = controller.Delete(ctx, cur.DeepCopy(), client.DryRunAll)
		if last != nil && strings.Contains(last.Error(), lifetimeDeleteDenial) {
			break
		}
		if last == nil {
			t.Fatal("the controller may delete an active Lifetime")
		}
	}
	wantDenied(t, "the controller deletes an active Lifetime stored as Expired", last, lifetimeDeleteDenial)
}

// TestControllerDeletesExpiredUnactivatedLifetime: an approved Lifetime that
// was never activated (no lifetime limit) expires as Timed, and the
// controller may delete it at its deletion date.
func TestControllerDeletesExpiredUnactivatedLifetime(t *testing.T) {
	controller := clientAs(t, controllerIdentity)
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "unactivated", time.Second, approvedAtCreation)
	got := waitForAssignment(t, ga, "phase Expired with a deletion date, not active", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.DeleteAfter != nil &&
			meta.IsStatusConditionTrue(g.Status.Conditions, v1alpha1.ConditionExpired)
	})
	if reservation.LifetimeActive(got) {
		t.Fatalf("activated with no lifetime limit: %s", describe(got))
	}
	wantAllowed(t, "the controller deletes an expired, unactivated Lifetime", controller.Delete(testCtx(t), got.DeepCopy(), client.DryRunAll))
}
