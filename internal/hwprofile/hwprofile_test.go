package hwprofile

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// cluster holds the profiles of one API server; fail is what every write
// answers, readFail every read.
type cluster struct {
	objs           map[types.NamespacedName]*unstructured.Unstructured
	fail, readFail error
	reads, writes  int
}

func newCluster() *cluster {
	return &cluster{objs: map[types.NamespacedName]*unstructured.Unstructured{}}
}

func (c *cluster) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	c.reads++
	if c.readFail != nil {
		return c.readFail
	}
	u, ok := c.objs[key]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "hardwareprofiles"}, key.Name)
	}
	obj.(*unstructured.Unstructured).Object = u.DeepCopy().Object
	return nil
}

// store keeps what an API server would: the object after a trip through JSON.
func (c *cluster) store(obj client.Object) error {
	c.writes++
	if c.fail != nil {
		return c.fail
	}
	data, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	u := &unstructured.Unstructured{}
	if err := u.UnmarshalJSON(data); err != nil {
		return err
	}
	c.objs[client.ObjectKeyFromObject(u)] = u
	return nil
}

func (c *cluster) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	if _, ok := c.objs[client.ObjectKeyFromObject(obj)]; ok {
		return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "hardwareprofiles"}, obj.GetName())
	}
	return c.store(obj)
}

func (c *cluster) Update(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
	return c.store(obj)
}

func (c *cluster) enabled(name string) bool {
	u, ok := c.objs[types.NamespacedName{Namespace: "team", Name: name}]
	return ok && u.GetAnnotations()[DisabledAnnotation] != "true"
}

func reservation() *v1alpha1.GPUReservation {
	return &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "training", Namespace: "team", UID: "uid-1", Generation: 3},
		Spec:       v1alpha1.GPUReservationSpec{OpenShiftAI: true},
		Status:     v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved, ClaimName: "gpur-training"},
	}
}

func condition(r *v1alpha1.GPUReservation) (metav1.ConditionStatus, string) {
	c := meta.FindStatusCondition(r.Status.Conditions, v1alpha1.ConditionOpenShiftAIReady)
	if c == nil {
		return "", ""
	}
	return c.Status, c.Reason
}

// pass is one reconcile, in an open pool and a project without Kueue: the
// status it read back is the one it changes.
func pass(c *cluster, r *v1alpha1.GPUReservation, on bool) (time.Duration, error) {
	return passWith(c, r, Offer{On: on, PoolOpen: ptr.To(true), Kueue: ptr.To(false)})
}

func passWith(c *cluster, r *v1alpha1.GPUReservation, offer Offer) (time.Duration, error) {
	return Keep(context.Background(), c, r, r.Status.OpenShiftAIProfile, offer, []string{"nvidia.com/gpu"})
}

func want(t *testing.T, what string, r *v1alpha1.GPUReservation, status metav1.ConditionStatus, reason, profile string) {
	t.Helper()
	if s, got := condition(r); s != status || got != reason {
		t.Errorf("%s: condition %q %q, want %q %q", what, s, got, status, reason)
	}
	if r.Status.OpenShiftAIProfile != profile {
		t.Errorf("%s: status.openshiftAIProfile %q, want %q", what, r.Status.OpenShiftAIProfile, profile)
	}
}

func TestProfile(t *testing.T) {
	u := profileOf(reservation(), "gpur-training", []string{"nvidia.com/gpu", "example.com/t"}, true)
	got, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	const wantJSON = `{
		"apiVersion": "infrastructure.opendatahub.io/v1", "kind": "HardwareProfile",
		"metadata": {
			"name": "gpur-training", "namespace": "team",
			"labels": {"app.kubernetes.io/part-of": "opengpuaas"},
			"annotations": {
				"opendatahub.io/disabled": "false",
				"opendatahub.io/display-name": "GPU reservation training",
				"opendatahub.io/description": "Attaches the GPU of the reservation training of this project. CPU and memory are yours to choose.",
				"opendatahub.io/dashboard-feature-visibility": "[\"workbench\",\"model-serving\"]"
			},
			"ownerReferences": [{"apiVersion": "opengpuaas.io/v1alpha1", "kind": "GPUReservation", "name": "training", "uid": "uid-1", "controller": true}]
		},
		"spec": {
			"identifiers": [
				{"displayName": "CPU", "identifier": "cpu", "resourceType": "CPU", "minCount": 1, "defaultCount": 2},
				{"displayName": "Memory", "identifier": "memory", "resourceType": "Memory", "minCount": "2Gi", "defaultCount": "8Gi"}
			],
			"scheduling": {"type": "Node", "node": {"tolerations": [
				{"key": "nvidia.com/gpu", "operator": "Exists"}, {"key": "example.com/t", "operator": "Exists"}
			]}}
		}
	}`
	var g, w any
	if err := errors.Join(json.Unmarshal(got, &g), json.Unmarshal([]byte(wantJSON), &w)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("profile:\n%s", got)
	}
	// OpenShift AI refuses the scheduling type Node without a node.
	if _, ok := profileOf(reservation(), "gpur-training", nil, true).Object["spec"].(map[string]any)["scheduling"]; ok {
		t.Error("no toleration keys, and still a scheduling part")
	}
	if a := profileOf(reservation(), "gpur-training", nil, false).GetAnnotations()[DisabledAnnotation]; a != "true" {
		t.Errorf("a disabled profile says %q", a)
	}
}

// TestLifecycle: the name is in the stored status before the profile exists,
// and leaves it only after the profile is disabled; nothing is deleted.
func TestLifecycle(t *testing.T) {
	c, r := newCluster(), reservation()
	step := func(what string, on bool, status metav1.ConditionStatus, reason, profile string, enabled bool) {
		t.Helper()
		if _, err := pass(c, r, on); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		want(t, what, r, status, reason, profile)
		if c.enabled("gpur-training") != enabled {
			t.Errorf("%s: profile enabled %v, want %v", what, !enabled, enabled)
		}
	}
	const name = "gpur-training"
	step("first pass", true, metav1.ConditionFalse, v1alpha1.ReasonProfilePending, name, false)
	if len(c.objs) != 0 {
		t.Fatal("the profile exists before its name is stored")
	}
	step("read back", true, metav1.ConditionTrue, v1alpha1.ReasonProfileReady, name, true)

	r.Spec.OpenShiftAI = false
	step("unmarked", true, "", "", "", false)
	r.Spec.OpenShiftAI = true
	step("marked again", true, metav1.ConditionFalse, v1alpha1.ReasonProfilePending, name, false)
	step("marked again, read back", true, metav1.ConditionTrue, v1alpha1.ReasonProfileReady, name, true)

	r.Status.Phase = v1alpha1.PhaseExpired
	step("expired", true, metav1.ConditionFalse, v1alpha1.ReasonProfileEnded, "", false)
	r.Status.Phase = v1alpha1.PhaseReserved
	step("renewed", true, metav1.ConditionFalse, v1alpha1.ReasonProfilePending, name, false)
	step("renewed, read back", true, metav1.ConditionTrue, v1alpha1.ReasonProfileReady, name, true)

	step("option off", false, metav1.ConditionFalse, v1alpha1.ReasonOptionOff, "", false)
	step("option on", true, metav1.ConditionFalse, v1alpha1.ReasonProfilePending, name, false)
	step("option on, read back", true, metav1.ConditionTrue, v1alpha1.ReasonProfileReady, name, true)

	now := metav1.Now()
	r.DeletionTimestamp = &now
	step("being deleted", true, metav1.ConditionFalse, v1alpha1.ReasonProfileEnded, "", false)
	if len(c.objs) != 1 {
		t.Errorf("%d profiles left, want the disabled one: the owner reference deletes it", len(c.objs))
	}
}

func TestNotReservedYet(t *testing.T) {
	c, r := newCluster(), reservation()
	r.Status.Phase, r.Status.ClaimName = v1alpha1.PhasePending, ""
	if _, err := pass(c, r, true); err != nil {
		t.Fatal(err)
	}
	want(t, "pending", r, metav1.ConditionFalse, v1alpha1.ReasonProfileNotReserved, "")
	if c.reads+c.writes != 0 {
		t.Error("a pending reservation touches the vendor's kind")
	}
}

// TestPoolAndProject: a pool that is not open, or a project of Kueue, takes the
// profile away as an unmark does, with its own reason, and gives it back.
func TestPoolAndProject(t *testing.T) {
	yes, no := ptr.To(true), ptr.To(false)
	good := Offer{On: true, PoolOpen: yes, Kueue: no}
	const name = "gpur-training"
	for _, tt := range []struct {
		what   string
		offer  Offer
		reason string
	}{
		{"pool not open", Offer{On: true, PoolOpen: no, Kueue: no}, v1alpha1.ReasonProfilePoolNotOpen},
		{"pool not open, project unread", Offer{On: true, PoolOpen: no}, v1alpha1.ReasonProfilePoolNotOpen},
		{"Kueue", Offer{On: true, PoolOpen: yes, Kueue: yes}, v1alpha1.ReasonKueueProject},
		{"Kueue, pool unread", Offer{On: true, Kueue: yes}, v1alpha1.ReasonKueueProject},
		{"both", Offer{On: true, PoolOpen: no, Kueue: yes}, v1alpha1.ReasonProfilePoolNotOpen},
		{"option off, pool open", Offer{PoolOpen: yes, Kueue: no}, v1alpha1.ReasonOptionOff},
		{"option off, nothing read", Offer{}, v1alpha1.ReasonOptionOff},
		{"option off, pool not open", Offer{PoolOpen: no, Kueue: no}, v1alpha1.ReasonOptionOff},
	} {
		t.Run(tt.what, func(t *testing.T) {
			// From the start: OpenShift AI's kind is never touched.
			c, r := newCluster(), reservation()
			r.Status.Phase, r.Status.ClaimName = v1alpha1.PhasePending, ""
			if _, err := passWith(c, r, tt.offer); err != nil {
				t.Fatal(err)
			}
			want(t, "while it waits", r, metav1.ConditionFalse, tt.reason, "")
			r.Status.Phase, r.Status.ClaimName = v1alpha1.PhaseReserved, name
			for range 2 {
				if wait, err := passWith(c, r, tt.offer); err != nil || wait != 0 {
					t.Fatalf("wait %v, error %v", wait, err)
				}
			}
			want(t, "from the start", r, metav1.ConditionFalse, tt.reason, "")
			if c.reads+c.writes != 0 {
				t.Errorf("%d reads, %d writes", c.reads, c.writes)
			}

			for range 2 {
				if _, err := passWith(c, r, good); err != nil {
					t.Fatal(err)
				}
			}
			want(t, "opened", r, metav1.ConditionTrue, v1alpha1.ReasonProfileReady, name)

			// Taken out, and OpenShift AI refuses the write.
			c.fail = errors.New("no")
			if wait, err := passWith(c, r, tt.offer); err == nil || wait <= 0 {
				t.Errorf("wait %v, error %v: want both", wait, err)
			}
			want(t, "taken out, not disabled yet", r, metav1.ConditionFalse, tt.reason, name)
			c.fail = nil
			if _, err := passWith(c, r, tt.offer); err != nil {
				t.Fatal(err)
			}
			want(t, "taken out", r, metav1.ConditionFalse, tt.reason, "")
			if c.enabled(name) || len(c.objs) != 1 {
				t.Errorf("enabled %v, %d profiles: want one, disabled", c.enabled(name), len(c.objs))
			}

			// Expired there, then renewed: still nothing.
			r.Status.Phase = v1alpha1.PhaseExpired
			if _, err := passWith(c, r, tt.offer); err != nil {
				t.Fatal(err)
			}
			want(t, "expired", r, metav1.ConditionFalse, v1alpha1.ReasonProfileEnded, "")
			r.Status.Phase = v1alpha1.PhaseReserved
			if _, err := passWith(c, r, tt.offer); err != nil {
				t.Fatal(err)
			}
			want(t, "renewed", r, metav1.ConditionFalse, tt.reason, "")

			for range 2 {
				if _, err := passWith(c, r, good); err != nil {
					t.Fatal(err)
				}
			}
			want(t, "opened again", r, metav1.ConditionTrue, v1alpha1.ReasonProfileReady, name)
			if !c.enabled(name) {
				t.Error("opened again: the profile is still disabled")
			}
		})
	}
}

// TestUnreadChangesNothing: a pool or a namespace that cannot be read leaves
// profile, status and condition as they are, and is looked at again.
func TestUnreadChangesNothing(t *testing.T) {
	for what, offer := range map[string]Offer{
		"pool": {On: true, Kueue: ptr.To(false)}, "namespace": {On: true, PoolOpen: ptr.To(true)}, "both": {On: true},
	} {
		c, r := newCluster(), reservation()
		if wait, err := passWith(c, r, offer); err != nil || wait <= 0 {
			t.Errorf("%s: wait %v, error %v: want to look again", what, wait, err)
		}
		want(t, what+", at first", r, "", "", "")
		for range 2 {
			if _, err := pass(c, r, true); err != nil {
				t.Fatal(err)
			}
		}
		before, reads, writes := r.DeepCopy(), c.reads, c.writes
		if wait, err := passWith(c, r, offer); err != nil || wait <= 0 {
			t.Errorf("%s: wait %v, error %v: want to look again", what, wait, err)
		}
		if !reflect.DeepEqual(before, r) || !c.enabled("gpur-training") || c.reads != reads || c.writes != writes {
			t.Errorf("%s: changed something: %+v", what, r.Status)
		}
		// What is known without it still counts.
		r.Spec.OpenShiftAI = false
		if _, err := passWith(c, r, offer); err != nil {
			t.Fatal(err)
		}
		want(t, what+", unmarked", r, "", "", "")
		if c.enabled("gpur-training") {
			t.Errorf("%s: unmarked, and still offered", what)
		}
	}
}

// TestUnmarkedCostsNothing: a reservation without the mark never reads or
// writes OpenShift AI's kind, which the cluster may not have.
func TestUnmarkedCostsNothing(t *testing.T) {
	c, r := newCluster(), reservation()
	r.Spec.OpenShiftAI = false
	for _, on := range []bool{true, false} {
		if wait, err := pass(c, r, on); err != nil || wait != 0 {
			t.Fatalf("wait %v, error %v", wait, err)
		}
		want(t, "unmarked", r, "", "", "")
	}
	if c.reads+c.writes != 0 {
		t.Errorf("%d reads, %d writes", c.reads, c.writes)
	}
}

// TestSteady: a profile as it should be is read and not written; one changed
// by hand is put right, whatever else was added to it.
func TestSteady(t *testing.T) {
	c, r := newCluster(), reservation()
	for range 5 {
		if _, err := pass(c, r, true); err != nil {
			t.Fatal(err)
		}
	}
	if c.writes != 1 {
		t.Fatalf("%d writes in five passes, want 1", c.writes)
	}
	key := types.NamespacedName{Namespace: "team", Name: "gpur-training"}
	good := c.objs[key].DeepCopy()

	changes := map[string]func(u *unstructured.Unstructured){
		"disabled": func(u *unstructured.Unstructured) {
			a := u.GetAnnotations()
			a[DisabledAnnotation] = "true"
			u.SetAnnotations(a)
		},
		"a device count": func(u *unstructured.Unstructured) {
			ids, _, _ := unstructured.NestedSlice(u.Object, "spec", "identifiers")
			ids = append(ids, map[string]any{"displayName": "GPU", "identifier": "nvidia.com/gpu", "minCount": int64(1), "defaultCount": int64(1)})
			_ = unstructured.SetNestedSlice(u.Object, ids, "spec", "identifiers")
		},
		"a dra part": func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "t", "spec", "dra", "resourceClaimTemplateName")
		},
	}
	for what, change := range changes {
		c.objs[key] = good.DeepCopy()
		change(c.objs[key])
		if _, err := pass(c, r, true); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if !reflect.DeepEqual(c.objs[key].Object, good.Object) {
			t.Errorf("%s: not put right: %v", what, c.objs[key].Object)
		}
	}

	// The dashboard's own annotation is no reason to write.
	a := good.GetAnnotations()
	a["opendatahub.io/modified-date"] = "2026-12-22T00:00:00Z"
	c.objs[key] = good.DeepCopy()
	c.objs[key].SetAnnotations(a)
	before := c.writes
	if _, err := pass(c, r, true); err != nil || c.writes != before {
		t.Errorf("wrote for an annotation that is not ours: %v", err)
	}
}

// TestNameTaken: a profile somebody else made, or of another reservation, is
// left exactly as it is, on the way in and on the way out. One that has lost
// the product's label is not repaired, but taken out of OpenShift AI: its owner
// says whose it is.
func TestNameTaken(t *testing.T) {
	other := reservation()
	other.UID = "uid-2"
	unlabelled := profileOf(reservation(), "gpur-training", nil, true)
	unlabelled.SetLabels(nil)
	byHand := profileOf(reservation(), "gpur-training", nil, true)
	byHand.SetOwnerReferences(nil)
	for what, theirs := range map[string]*unstructured.Unstructured{
		"by hand": byHand, "of another reservation": profileOf(other, "gpur-training", nil, true), "without the label": unlabelled,
	} {
		c, r := newCluster(), reservation()
		if err := c.store(theirs); err != nil {
			t.Fatal(err)
		}
		c.writes = 0
		var wait time.Duration
		for range 3 {
			var err error
			if wait, err = pass(c, r, true); err != nil {
				t.Fatal(err)
			}
		}
		want(t, what, r, metav1.ConditionFalse, v1alpha1.ReasonProfileNameTaken, "gpur-training")
		if wait == 0 {
			t.Errorf("%s: nothing looks again once the name is free", what)
		}
		r.Spec.OpenShiftAI = false
		if _, err := pass(c, r, true); err != nil {
			t.Fatal(err)
		}
		want(t, what+", unmarked", r, "", "", "")
		if what == "without the label" {
			if c.enabled("gpur-training") {
				t.Errorf("%s: still offered, and no reservation names it", what)
			}
			continue
		}
		if c.writes != 0 {
			t.Errorf("%s: %d writes on somebody else's profile", what, c.writes)
		}
	}
}

// TestWriteFails: a refused write is told and retried, and the name stays in
// the status for as long as an enabled profile may exist.
func TestWriteFails(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "hardwareprofiles"}, "gpur-training", errors.New("no right, secret-detail"))
	c, r := newCluster(), reservation()
	if _, err := pass(c, r, true); err != nil {
		t.Fatal(err)
	}
	c.fail = forbidden
	wait, err := pass(c, r, true)
	if err == nil || wait <= 0 {
		t.Errorf("wait %v, error %v: want both", wait, err)
	}
	want(t, "create refused", r, metav1.ConditionFalse, v1alpha1.ReasonProfileWriteFailed, "gpur-training")
	msg := meta.FindStatusCondition(r.Status.Conditions, v1alpha1.ConditionOpenShiftAIReady).Message
	if !strings.Contains(msg, "Forbidden") || strings.Contains(msg, "secret-detail") {
		t.Errorf("message %q: want the reason of the API server, not its text", msg)
	}

	c.fail = nil
	if _, err := pass(c, r, true); err != nil {
		t.Fatal(err)
	}
	want(t, "written at last", r, metav1.ConditionTrue, v1alpha1.ReasonProfileReady, "gpur-training")
}

// TestDisableFails: a profile that is no longer to be offered says why at
// once, also while OpenShift AI refuses to disable it: the helper believes
// the condition. The name stays until the profile is disabled: the operator
// counts it.
func TestDisableFails(t *testing.T) {
	now := metav1.Now()
	for _, end := range []struct {
		what, reason string
		change       func(r *v1alpha1.GPUReservation, on *bool)
	}{
		{"option off", v1alpha1.ReasonOptionOff, func(_ *v1alpha1.GPUReservation, on *bool) { *on = false }},
		{"expired", v1alpha1.ReasonProfileEnded, func(r *v1alpha1.GPUReservation, _ *bool) { r.Status.Phase = v1alpha1.PhaseExpired }},
		{"deleted", v1alpha1.ReasonProfileEnded, func(r *v1alpha1.GPUReservation, _ *bool) { r.DeletionTimestamp = &now }},
		{"unmarked", v1alpha1.ReasonNotMarked, func(r *v1alpha1.GPUReservation, _ *bool) { r.Spec.OpenShiftAI = false }},
		{"no GPU any more", v1alpha1.ReasonProfileNotReserved, func(r *v1alpha1.GPUReservation, _ *bool) { r.Status.Phase = v1alpha1.PhaseFailed }},
	} {
		for call, fail := range map[string]func(c *cluster, err error){
			"write": func(c *cluster, err error) { c.fail = err },
			"read":  func(c *cluster, err error) { c.readFail = err },
		} {
			t.Run(end.what+", "+call, func(t *testing.T) {
				c, r, on := newCluster(), reservation(), true
				for range 2 {
					if _, err := pass(c, r, on); err != nil {
						t.Fatal(err)
					}
				}
				end.change(r, &on)
				fail(c, apierrors.NewForbidden(schema.GroupResource{Resource: "hardwareprofiles"}, "gpur-training", errors.New("secret-detail")))
				for range 2 {
					if wait, err := pass(c, r, on); err == nil || wait <= 0 {
						t.Errorf("wait %v, error %v: want both", wait, err)
					}
					want(t, "refused", r, metav1.ConditionFalse, end.reason, "gpur-training")
				}
				msg := meta.FindStatusCondition(r.Status.Conditions, v1alpha1.ConditionOpenShiftAIReady).Message
				if !strings.Contains(msg, "Forbidden") || strings.Contains(msg, "secret-detail") {
					t.Errorf("message %q: want the failure, by the API server's reason", msg)
				}
				fail(c, nil)
				if wait, err := pass(c, r, on); err != nil || wait != 0 {
					t.Errorf("wait %v, error %v", wait, err)
				}
				if r.Status.OpenShiftAIProfile != "" || c.enabled("gpur-training") {
					t.Errorf("status %q, enabled %v: want neither", r.Status.OpenShiftAIProfile, c.enabled("gpur-training"))
				}
			})
		}
	}
}

// TestDisableTouchesNothingElse: what the policy no longer admits, a toleration
// it does not know or a field somebody added, must not keep a profile offered.
func TestDisableTouchesNothingElse(t *testing.T) {
	c, r := newCluster(), reservation()
	for range 2 {
		if _, err := pass(c, r, true); err != nil {
			t.Fatal(err)
		}
	}
	key := types.NamespacedName{Namespace: "team", Name: "gpur-training"}
	spec := map[string]any{"identifiers": []any{map[string]any{"identifier": "example.com/x"}}}
	c.objs[key].Object["spec"] = spec
	want := c.objs[key].DeepCopy()
	a := want.GetAnnotations()
	a[DisabledAnnotation] = "true"
	want.SetAnnotations(a)
	if _, err := pass(c, r, false); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.objs[key].Object, want.Object) {
		t.Errorf("disabled as\n%v\nwant\n%v", c.objs[key].Object, want.Object)
	}
	before := c.writes
	r.Status.OpenShiftAIProfile = "gpur-training" // the status of that pass was lost
	if _, err := pass(c, r, false); err != nil || c.writes != before {
		t.Errorf("a disabled profile written again: %v", err)
	}
}

// TestRefreshFails: an offered profile that cannot be read or repaired stays
// offered: unreadable is not "no".
func TestRefreshFails(t *testing.T) {
	c, r := newCluster(), reservation()
	for range 2 {
		if _, err := pass(c, r, true); err != nil {
			t.Fatal(err)
		}
	}
	key := types.NamespacedName{Namespace: "team", Name: "gpur-training"}
	unstructured.RemoveNestedField(c.objs[key].Object, "spec", "scheduling")
	for call, fail := range map[string]func(err error){
		"write": func(err error) { c.fail = err },
		"read":  func(err error) { c.readFail = err },
	} {
		fail(errors.New("timeout"))
		if wait, err := pass(c, r, true); err == nil || wait <= 0 {
			t.Errorf("%s: wait %v, error %v: want both", call, wait, err)
		}
		want(t, call, r, metav1.ConditionTrue, v1alpha1.ReasonProfileReady, "gpur-training")
		fail(nil)
	}
	if _, err := pass(c, r, true); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := unstructured.NestedMap(c.objs[key].Object, "spec", "scheduling"); !ok {
		t.Error("not repaired once it could be written")
	}
}

// TestKindGone: with OpenShift AI's kind gone there is no profile left to
// disable. One that was offered counts as unreadable: the operator sees that
// the kind is gone, and switches the profiles off.
func TestKindGone(t *testing.T) {
	c, r := newCluster(), reservation()
	r.Status.OpenShiftAIProfile = "gpur-training"
	c.readFail = &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "infrastructure.opendatahub.io", Kind: "HardwareProfile"}}
	if _, err := pass(c, r, false); err != nil {
		t.Fatal(err)
	}
	want(t, "off", r, metav1.ConditionFalse, v1alpha1.ReasonOptionOff, "")
	r.Status.OpenShiftAIProfile = "gpur-training"
	if _, err := pass(c, r, true); err == nil {
		t.Error("on, without the kind: want an error to retry")
	}
	want(t, "on, never written", r, metav1.ConditionFalse, v1alpha1.ReasonProfileWriteFailed, "gpur-training")

	gone := c.readFail
	c, r = newCluster(), reservation()
	for range 2 {
		if _, err := pass(c, r, true); err != nil {
			t.Fatal(err)
		}
	}
	c.readFail = gone
	if _, err := pass(c, r, true); err == nil {
		t.Error("offered, without the kind: want an error to retry")
	}
	want(t, "offered before", r, metav1.ConditionTrue, v1alpha1.ReasonProfileReady, "gpur-training")
}

// TestCrash: whatever the pass that is lost, the stored status names every
// profile that may be enabled.
func TestCrash(t *testing.T) {
	c, r := newCluster(), reservation()
	lost := func(on bool) { // the pass runs, its status is never stored
		if _, err := pass(c, r.DeepCopy(), on); err != nil {
			t.Fatal(err)
		}
		if c.enabled("gpur-training") && r.Status.OpenShiftAIProfile == "" {
			t.Fatal("an enabled profile that no status names")
		}
	}
	for _, on := range []bool{true, true, false, true, false} {
		lost(on)
		lost(on)
		if _, err := pass(c, r, on); err != nil {
			t.Fatal(err)
		}
		lost(on)
	}
}

// TestOtherClaim: a stored name that is no longer the claim's is disabled
// before the new one is named.
func TestOtherClaim(t *testing.T) {
	c, r := newCluster(), reservation()
	for range 2 {
		if _, err := pass(c, r, true); err != nil {
			t.Fatal(err)
		}
	}
	r.Status.ClaimName = "gpur-new"
	for range 3 {
		if _, err := pass(c, r, true); err != nil {
			t.Fatal(err)
		}
	}
	if c.enabled("gpur-training") || !c.enabled("gpur-new") {
		t.Error("want the old profile disabled and the new one enabled")
	}
	want(t, "new claim", r, metav1.ConditionTrue, v1alpha1.ReasonProfileReady, "gpur-new")
}
