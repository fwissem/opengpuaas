package controller

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/notify"
)

// The reader only permits the named policy and its dedicated Lease. The
// writer cannot read, patch, delete or touch the leader election object.
type markerStore struct {
	*probePolicyReader
	lease         *coordinationv1.Lease
	writes        int
	race          bool
	replacePolicy bool
}

type markerWriter struct {
	client.Writer
	store *markerStore
}

func (s *markerStore) leaseKey() client.ObjectKey {
	return client.ObjectKey{Namespace: s.key.Namespace, Name: "opengpuaas-notification-test-" + string(s.cm.UID)}
}

func (s *markerStore) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.ConfigMap); ok {
		return s.probePolicyReader.Get(ctx, key, obj, opts...)
	}
	lease, ok := obj.(*coordinationv1.Lease)
	if !ok || key != s.leaseKey() {
		s.t.Fatal("unexpected marker read")
	}
	if s.lease == nil {
		return apierrors.NewNotFound(coordinationv1.Resource("leases"), key.Name)
	}
	s.lease.DeepCopyInto(lease)
	return nil
}

func (w markerWriter) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	return w.store.write(obj, true)
}

func (w markerWriter) Update(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
	return w.store.write(obj, false)
}

func (s *markerStore) write(obj client.Object, create bool) error {
	l, ok := obj.(*coordinationv1.Lease)
	if !ok || client.ObjectKeyFromObject(l) != s.leaseKey() || create != (s.lease == nil) {
		s.t.Fatal("unexpected marker write")
	}
	if create && l.ResourceVersion != "" || !create && (l.ResourceVersion == "" || l.ResourceVersion != s.lease.ResourceVersion) {
		s.t.Fatal("marker write missing compare-and-swap protection")
	}
	if l.Spec != (coordinationv1.LeaseSpec{}) || len(l.OwnerReferences) != 1 {
		s.t.Fatal("expected a dedicated marker with one owner and no election state")
	}
	owner := l.OwnerReferences[0]
	if owner.APIVersion != "v1" || owner.Kind != "ConfigMap" || owner.Name != s.key.Name || owner.UID != s.cm.UID || (owner.BlockOwnerDeletion != nil && *owner.BlockOwnerDeletion) {
		s.t.Fatal("wrong owner or unexpected deletion privilege")
	}
	s.writes++
	s.lease = l.DeepCopy()
	s.lease.ResourceVersion = strconv.Itoa(s.writes)
	if s.replacePolicy {
		s.cm.UID = "replaced-during-claim"
	}
	if s.race {
		// The competing worker committed the identical intent first.
		s.race = false
		if create {
			return apierrors.NewAlreadyExists(coordinationv1.Resource("leases"), l.Name)
		}
		return apierrors.NewConflict(coordinationv1.Resource("leases"), l.Name, errors.New("changed"))
	}
	return nil
}

func (s *markerStore) claim(tag string, want, failed bool) {
	s.t.Helper()
	policy := notificationPolicy{key: s.key, uid: string(s.cm.UID)}
	delete(s.cm.Data, "notificationEvents")
	if tag != "" {
		policy.events = []string{"idle_warning"}
		s.cm.Data["notificationEvents"] = "idle_warning"
	}
	got, err := claimNotificationMarker(s.t.Context(), s, markerWriter{store: s}, policy, tag)
	if got != want || (err != nil) != failed {
		s.t.Fatalf("claim=%t error=%t, want %t/%t", got, err != nil, want, failed)
	}
}

const testMarkerKey = "opengpuaas.io/notification-test-marker"

func TestNotificationMarkerRestartAndDisable(t *testing.T) {
	r, _ := probePolicyFixture(t)
	s := &markerStore{probePolicyReader: r}
	a, b := "v1:"+strings.Repeat("a", 64), "v1:"+strings.Repeat("b", 64)
	s.claim("", false, false)
	if s.writes != 0 {
		t.Fatal("disabled installation created a marker")
	}
	s.claim(a, true, false)
	if s.lease == nil || s.lease.Annotations[testMarkerKey] != a {
		t.Fatal("missing durable marker")
	}
	// A replacement worker sees only the API objects, never process state.
	fresh, _ := probePolicyFixture(t)
	fresh.cm.ResourceVersion = "43"
	next := &markerStore{probePolicyReader: fresh, lease: s.lease.DeepCopy(), writes: s.writes}
	next.claim(a, false, false)
	next.claim(b, true, false)
	next.claim(b, false, false)
	next.claim(a, true, false)
	next.claim("", false, false)
	next.claim("", false, false)
	next.claim(a, true, false)
	if next.writes != 5 {
		t.Fatal("unexpected writes for restart, rotation or disable")
	}
}

func TestNotificationMarkerConflict(t *testing.T) {
	r, _ := probePolicyFixture(t)
	s := &markerStore{probePolicyReader: r}
	for _, c := range []string{"a", "b"} {
		tag := "v1:" + strings.Repeat(c, 64)
		s.race = true
		s.claim(tag, false, true)
		s.claim(tag, false, false)
	}
	if s.writes != 2 {
		t.Fatal("losing claimant overwrote winning marker")
	}
}

func TestNotificationMarkerRejectsForeignState(t *testing.T) {
	for _, reason := range []string{"missing UID", "wrong policy", "read failed", "owner", "no owner", "wrong kind", "name", "namespace", "deleting", "election", "malformed", "missing marker"} {
		t.Run(reason, func(t *testing.T) {
			r, _ := probePolicyFixture(t)
			s := &markerStore{probePolicyReader: r}
			s.claim("v1:"+strings.Repeat("a", 64), true, false)
			l := s.lease
			switch reason {
			case "missing UID":
				r.cm.UID = ""
			case "wrong policy":
				r.cm.Name = "unrelated"
			case "read failed":
				r.fail = true
			case "owner":
				l.OwnerReferences[0].UID = "other"
			case "no owner":
				l.OwnerReferences = nil
			case "wrong kind":
				l.OwnerReferences[0].Kind = "Secret"
			case "name":
				l.Name = "opengpuaas-controller-leader"
			case "namespace":
				l.Namespace = "other"
			case "deleting":
				now := metav1.Now()
				l.DeletionTimestamp = &now
			case "election":
				holder := "other"
				l.Spec.HolderIdentity = &holder
			case "malformed":
				l.Annotations[testMarkerKey] = "unrecognized"
			case "missing marker":
				delete(l.Annotations, testMarkerKey)
			}
			s.claim("v1:"+strings.Repeat("b", 64), false, true)
			s.claim("", false, true)
			if s.writes != 1 {
				t.Fatal("foreign state overwritten")
			}
		})
	}
}

func TestNotificationMarkerRejectsInvalidTag(t *testing.T) {
	r, _ := probePolicyFixture(t)
	s := &markerStore{probePolicyReader: r}
	for _, tag := range []string{"v1:", "v1:" + strings.Repeat("A", 64), "v1:" + strings.Repeat("g", 64), "v1:" + strings.Repeat("a", 65), "v2:" + strings.Repeat("a", 64)} {
		s.claim(tag, false, true)
	}
	if s.writes != 0 {
		t.Fatal("invalid tag persisted")
	}
}

func TestNotificationMarkerHooks(t *testing.T) {
	r, rec := probePolicyFixture(t)
	store := &markerStore{probePolicyReader: r}
	tp := new(TeamPublisher)
	tp.settings.Store(&Settings{notificationPolicyUID: string(r.cm.UID), NotificationEvents: []string{"expiry_soon", "idle_warning"}})
	r.cm.Data["notificationEvents"] = "idle_warning,expiry_soon"
	hooks := notificationTestHooks(tp, store, markerWriter{store: store}, r.key, rec)
	_, uid, ready := hooks.Events()
	if !ready {
		t.Fatal("no current settings")
	}
	if hooks.Claim == nil {
		t.Fatal("missing durable marker callback")
	}
	for i, want := range []bool{true, false} {
		got, err := hooks.Claim(t.Context(), uid, "v1:"+strings.Repeat("c", 64))
		if err != nil || got != want {
			t.Fatalf("unexpected claim %d", i)
		}
	}
	if len(rec.events) != 0 || store.writes != 1 {
		t.Fatal("claim must persist once without reporting delivery")
	}
}

func TestNotificationMarkerPolicyReplacedDuringWrite(t *testing.T) {
	r, _ := probePolicyFixture(t)
	store := &markerStore{probePolicyReader: r, replacePolicy: true}
	store.claim("v1:"+strings.Repeat("d", 64), false, true)
	if store.writes != 1 {
		t.Fatal("unexpected claim retry against replacement policy")
	}
}

func TestNotificationMarkerStalePolicy(t *testing.T) {
	for _, change := range []string{"replacement", "disabled", "deleting", "invalid", "different selection", "missing UID"} {
		t.Run(change, func(t *testing.T) {
			r, rec := probePolicyFixture(t)
			tp := new(TeamPublisher)
			tp.settings.Store(&Settings{notificationPolicyUID: string(r.cm.UID), NotificationEvents: []string{"idle_warning"}})
			r.cm.Data["notificationEvents"] = "idle_warning"
			store := &markerStore{probePolicyReader: r}
			hooks := notificationTestHooks(tp, store, markerWriter{store: store}, r.key, rec)
			_, uid, ready := hooks.Events()
			if !ready {
				t.Fatal("missing initial policy")
			}
			if ok, err := hooks.Claim(t.Context(), uid, "v1:"+strings.Repeat("a", 64)); !ok || err != nil {
				t.Fatal("initial claim failed")
			}
			finish, ok := hooks.Begin(t.Context(), uid)
			if !ok || finish == nil {
				t.Fatal("initial policy not pinned")
			}
			switch change {
			case "replacement":
				r.cm.UID = "new-policy-uid"
			case "disabled":
				delete(r.cm.Data, "notificationEvents")
			case "deleting":
				now := metav1.Now()
				r.cm.DeletionTimestamp = &now
			case "invalid":
				r.cm.Data["notificationEvents"] = "unknown"
			case "different selection":
				r.cm.Data["notificationEvents"] = "stop_time"
			case "missing UID":
				uid = ""
			}
			if change != "missing UID" {
				finish(t.Context(), notify.ResultSent)
				if len(rec.events) != 0 {
					t.Fatal("stale result emitted")
				}
			}
			if f, ok := hooks.Begin(t.Context(), uid); ok || f != nil {
				t.Fatal("stale dispatch allowed")
			}
			if won, err := hooks.Claim(t.Context(), uid, "v1:"+strings.Repeat("b", 64)); won || err == nil || store.writes != 1 {
				t.Fatal("stale configuration changed marker")
			}
		})
	}
}

func TestNotificationMarkerStaleDisable(t *testing.T) {
	r, rec := probePolicyFixture(t)
	store := &markerStore{probePolicyReader: r}
	store.claim("v1:"+strings.Repeat("a", 64), true, false)
	tp := new(TeamPublisher)
	tp.settings.Store(&Settings{notificationPolicyUID: string(r.cm.UID)})
	hooks := notificationTestHooks(tp, store, markerWriter{store: store}, r.key, rec)
	_, uid, ready := hooks.Events()
	if !ready {
		t.Fatal("empty list should be ready")
	}
	for _, expected := range []string{uid, "", "replacement"} {
		if ok, err := hooks.Claim(t.Context(), expected, ""); ok || err == nil || store.writes != 1 {
			t.Fatal("stale opt-out cleared enabled marker")
		}
	}
	r.cm.UID = "replacement"
	delete(r.cm.Data, "notificationEvents")
	if ok, err := hooks.Claim(t.Context(), uid, ""); ok || err == nil || store.writes != 1 {
		t.Fatal("old policy cleared replacement marker")
	}
}

type markerSuccessorWriter struct {
	markerWriter
}

func (w markerSuccessorWriter) Update(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
	if obj.GetResourceVersion() != w.store.lease.ResourceVersion {
		w.store.t.Fatal("stale writer omitted observed revision")
	}
	w.store.cm.Data["notificationEvents"] = "request_served"
	w.store.lease.ResourceVersion = "2"
	w.store.lease.Annotations[testMarkerKey] = "v1:" + strings.Repeat("b", 64)
	return apierrors.NewConflict(coordinationv1.Resource("leases"), obj.GetName(), errors.New("changed"))
}

func TestNotificationMarkerDisableLosesToSuccessor(t *testing.T) {
	r, _ := probePolicyFixture(t)
	store := &markerStore{probePolicyReader: r}
	store.claim("v1:"+strings.Repeat("a", 64), true, false)
	delete(r.cm.Data, "notificationEvents")
	policy := notificationPolicy{key: r.key, uid: string(r.cm.UID)}
	w := markerSuccessorWriter{markerWriter{store: store}}
	if ok, err := claimNotificationMarker(t.Context(), store, w, policy, ""); ok || err == nil {
		t.Fatal("concurrent change must abort disarm")
	}
	if store.lease.Annotations[testMarkerKey] != "v1:"+strings.Repeat("b", 64) || store.writes != 1 {
		t.Fatal("lost successor marker")
	}
}
