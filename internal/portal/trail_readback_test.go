package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

// lostKube is an API server whose answer to a write of the portal's account is
// err: the write was made when stored is set, and then somebody else did
// after. A read after the write that is out of its time, or readErr, fails.
type lostKube struct {
	*fakeKube
	stored  bool
	after   func(k *fakeKube)
	err     error
	readErr error
	// sent runs when the write has arrived.
	sent          func()
	writes, reads int
}

func (k *lostKube) write(obj client.Object, store func(client.Object) error) error {
	k.writes++
	if k.stored {
		// The client never sees what the API server made of the object.
		if err := store(obj.DeepCopyObject().(client.Object)); err != nil {
			return fmt.Errorf("the test's own write: %w", err)
		}
	}
	if k.after != nil {
		k.after(k.fakeKube)
	}
	if k.sent != nil {
		k.sent()
	}
	return k.err
}

func (k *lostKube) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	return k.write(obj, func(o client.Object) error { return k.fakeKube.Update(ctx, o, opts...) })
}

func (k *lostKube) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*corev1.Event); ok {
		return k.fakeKube.Create(ctx, obj, opts...)
	}
	return k.write(obj, func(o client.Object) error { return k.fakeKube.Create(ctx, o, opts...) })
}

func (k *lostKube) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if k.writes == 0 {
		return k.fakeKube.Get(ctx, key, obj, opts...)
	}
	k.reads++
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("the read back has no time limit")
	}
	if k.readErr != nil {
		return k.readErr
	}
	return k.fakeKube.Get(ctx, key, obj, opts...)
}

var errLost = errors.New("read tcp 10.1.2.3:443: connection reset by peer")

// adminObject is one kind of write through commitAdmin, and the stored object
// of that name.
type adminObject struct {
	name   string
	create bool
	// next is the object with its change, before the trail.
	next   func(s testServer) client.Object
	stored func(k *fakeKube) client.Object
	// other changes the spec of the stored object.
	other func(k *fakeKube)
	gone  func(k *fakeKube)
}

func adminObjects() []adminObject {
	pool := func(k *fakeKube) client.Object { return &k.gpuPools[0] }
	team := func(k *fakeKube) client.Object { return &k.gpuTeams[0] }
	otherTeam := func(k *fakeKube) { k.gpuTeams[0].Spec.Enabled = !k.gpuTeams[0].Spec.Enabled }
	noTeam := func(k *fakeKube) { k.gpuTeams = nil }
	return []adminObject{
		{name: "update GPUPool", next: func(s testServer) client.Object {
			gp := s.kube.pool("pool-a")
			gp.Spec.DisplayName = "Training"
			return gp
		}, stored: pool, other: func(k *fakeKube) { k.gpuPools[0].Spec.DisplayName = "Another" }, gone: func(k *fakeKube) { k.gpuPools = nil }},
		{name: "update GPUTeam", next: func(s testServer) client.Object {
			gt := s.kube.team("team-a")
			gt.Spec.Enabled = false
			return gt
		}, stored: team, other: otherTeam, gone: noTeam},
		{name: "create GPUTeam", create: true, next: func(s testServer) client.Object {
			s.kube.gpuTeams = nil
			return &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}, Spec: v1alpha1.GPUTeamSpec{Team: "team-a", Enabled: true}}
		}, stored: team, other: otherTeam, gone: noTeam},
	}
}

// commitLost runs commitAdmin on o through an API server that does as k says.
func commitLost(t *testing.T, o adminObject, k *lostKube) (done bool, rec *httptest.ResponseRecorder, obj client.Object, s testServer) {
	t.Helper()
	s = newWriteServer(t)
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a")}
	k.fakeKube = s.kube
	s.srv.kube = k
	obj = o.next(s)
	id := auth.Identity{User: "root"}
	addTrail(obj, s.srv.newTrailEntry(id, "a change", obj.GetGeneration()+1))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if k.sent != nil {
		k.sent = cancel
	}
	rec = httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/admin/pools/pool-a", nil).WithContext(ctx)
	done = s.srv.commitAdmin(rec, r, id, obj, o.create, routeAdminPools, "Back to the pools")
	return done, rec, obj, s
}

// TestCommitAdminReadsBackALostAnswer (scenario 9): after an answer that
// proves nothing the portal looks whether its write was made, and says "done"
// for exactly that write only.
func TestCommitAdminReadsBackALostAnswer(t *testing.T) {
	t.Parallel()
	for _, o := range adminObjects() {
		for _, tc := range []struct {
			name string
			kube func() *lostKube
			done bool
			// updateOnly: a create names no object that was there before.
			updateOnly bool
		}{
			{"stored", func() *lostKube { return &lostKube{stored: true} }, true, false},
			{"stored, 5xx", func() *lostKube {
				return &lostKube{stored: true, err: apierrors.NewInternalError(errors.New("etcd: request timed out"))}
			}, true, false},
			{"stored, the request's time is over", func() *lostKube {
				return &lostKube{stored: true, err: context.DeadlineExceeded, sent: func() {}}
			}, true, false},
			{"stored, then the controller wrote", func() *lostKube {
				return &lostKube{stored: true, after: func(k *fakeKube) {
					st := o.stored(k)
					st.SetResourceVersion("99")
					st.SetFinalizers([]string{"example.com/held"})
				}}
			}, true, false},
			{"not stored", func() *lostKube { return &lostKube{} }, false, false},
			{"other content", func() *lostKube { return &lostKube{stored: true, after: o.other} }, false, false},
			{"another object under the name", func() *lostKube {
				return &lostKube{stored: true, after: func(k *fakeKube) { o.stored(k).SetUID("00000000-0000-4000-8000-0000000000ff") }}
			}, false, true},
			{"an answer without a UID", func() *lostKube {
				return &lostKube{stored: true, after: func(k *fakeKube) { o.stored(k).SetUID("") }}
			}, false, false},
			{"being deleted", func() *lostKube {
				return &lostKube{stored: true, after: func(k *fakeKube) {
					o.stored(k).SetDeletionTimestamp(&metav1.Time{Time: time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)})
				}}
			}, false, false},
			{"gone", func() *lostKube { return &lostKube{stored: true, after: o.gone} }, false, false},
			{"the read fails too", func() *lostKube {
				return &lostKube{stored: true, readErr: apierrors.NewForbidden(gpuPoolResource, "pool-a", errors.New("system:serviceaccount:here"))}
			}, false, false},
			{"the same spec without our entry", func() *lostKube {
				return &lostKube{stored: true, after: func(k *fakeKube) { o.stored(k).SetAnnotations(nil) }}
			}, false, false},
		} {
			if tc.updateOnly && o.create {
				continue
			}
			t.Run(o.name+", "+tc.name, func(t *testing.T) {
				t.Parallel()
				k := tc.kube()
				if k.err == nil {
					k.err = errLost
				}
				done, rec, obj, s := commitLost(t, o, k)
				if k.writes != 1 || k.reads != 1 {
					t.Errorf("%d writes and %d reads after them, want one each", k.writes, k.reads)
				}
				if done != tc.done {
					t.Fatalf("done %v, want %v: %s", done, tc.done, textOf(rec.Body.String()))
				}
				body := textOf(rec.Body.String())
				if tc.done {
					if rec.Body.Len() != 0 {
						t.Errorf("a page was written for a write that is done: %s", body)
					}
					if obj.GetUID() == "" || obj.GetUID() != o.stored(s.kube).GetUID() {
						t.Errorf("UID %q for the event, want the stored one", obj.GetUID())
					}
					return
				}
				if rec.Code != http.StatusBadGateway || !strings.Contains(body, "Change not confirmed. Open the page in a minute before you try again.") {
					t.Errorf("%d %s, want 502 that says the change is not confirmed", rec.Code, body)
				}
				for _, not := range []string{"10.1.2.3", "serviceaccount", "could not be made", "Nothing was"} {
					if strings.Contains(body, not) {
						t.Errorf("the page says %q: %s", not, body)
					}
				}
				var line map[string]any
				if err := json.Unmarshal(s.logs.Bytes(), &line); err != nil {
					t.Fatalf("want one line in the log: %v\n%s", err, s.logs.String())
				}
				verb, kind, _ := strings.Cut(o.name, " ")
				for key, want := range map[string]string{"msg": "admin write not confirmed: it may have been made", "admin": "root", "verb": verb,
					"resource": strings.ToLower(kind) + "s", "object": obj.GetName(), "what": "a change", "path": "/admin/pools/pool-a", "error": k.err.Error()} {
					if line[key] != want {
						t.Errorf("the log says %s %v, want %s", key, line[key], want)
					}
				}
			})
		}
	}
}

// TestCommitAdminClearRefusalsAreNotReadBack: the API server's own no is
// believed, with today's pages.
func TestCommitAdminClearRefusalsAreNotReadBack(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		code int
		text string
	}{
		{"conflict", apierrors.NewConflict(gpuPoolResource, "pool-a", errors.New("modified")), http.StatusConflict, changedTitle},
		{"invalid", apierrors.NewInvalid(v1alpha1.GroupVersion.WithKind("GPUPool").GroupKind(), "pool-a", nil), http.StatusUnprocessableEntity, invalidTitle},
		{"forbidden", apierrors.NewForbidden(gpuPoolResource, "pool-a", errors.New("no")), http.StatusBadGateway, "Change not made"},
		{"too many requests", apierrors.NewTooManyRequests("slow down", 1), http.StatusBadGateway, "the cluster is busy"},
		{"not found", apierrors.NewNotFound(gpuPoolResource, "pool-a"), http.StatusNotFound, ""},
	} {
		for _, o := range adminObjects() {
			t.Run(o.name+", "+tc.name, func(t *testing.T) {
				t.Parallel()
				k := &lostKube{err: tc.err}
				done, rec, _, _ := commitLost(t, o, k)
				if done || rec.Code != tc.code || !strings.Contains(textOf(rec.Body.String()), tc.text) || k.reads != 0 {
					t.Errorf("done %v, %d reads, %d %s, want %d with %q and no read", done, k.reads, rec.Code, textOf(rec.Body.String()), tc.code, tc.text)
				}
			})
		}
	}
}

// TestALostAnswerThroughThePages: the pages behind commitAdmin end as after an
// ordinary save, with the event on the stored object.
func TestALostAnswerThroughThePages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, path string
		form       func(s testServer) map[string][]string
		kind       string
	}{
		{"settings of a pool", "/admin/pools/pool-a", func(testServer) map[string][]string {
			return poolSave("7", "enabled", "on", "teamQuota", "40")
		}, kindGPUPool},
		{"first save of a team", "/admin/teams/team-a/pools/pool-a", func(testServer) map[string][]string {
			return teamSave("", "access", "on", "quota", "5")
		}, kindGPUTeam},
		{"a decision on a Lifetime request", "/admin/approvals/team-b/wanted/refuse", func(s testServer) map[string][]string {
			form := decisionForm(waitingLifetimeRequest(s, "team-b", "wanted"))
			form.Set(formReason, "a reason")
			return form
		}, kindGPUReservation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			form := tc.form(s)
			s.srv.kube = &lostKube{fakeKube: s.kube, stored: true, err: errLost}
			rec := s.adminPost(t, tc.path, "root", form, true)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("%d %s, want 303", rec.Code, textOf(mainContent(rec.Body.String())))
			}
			if len(s.kube.recorded) != 1 || s.kube.recorded[0].InvolvedObject.Kind != tc.kind || s.kube.recorded[0].InvolvedObject.UID == "" {
				t.Errorf("events %+v, want one on the stored %s", s.kube.recorded, tc.kind)
			}
		})
	}
}

// TestAdminAuditEndsBeforeTheAnswerIsCutOff: the event after a write ends before
// the listener stops writing, also when the write and the look for it took all
// their time, so that the browser gets its answer.
func TestAdminAuditEndsBeforeTheAnswerIsCutOff(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	limit := s.srv.cfg.RequestTimeout
	for what, tc := range map[string]struct{ used, most time.Duration }{
		"early":             {0, eventTimeout},
		"after both limits": {limit + poolReadBackTimeout, WriteTimeout - limit - poolReadBackTimeout - time.Second},
		"nearly at the end": {WriteTimeout - 2*time.Second, time.Second},
	} {
		k := &slowAudit{Kube: s.kube}
		s.srv.kube = k
		start := time.Now()
		ctx, cancel := context.WithDeadline(t.Context(), start.Add(limit-tc.used))
		s.srv.adminAudit(ctx, auth.Identity{User: "root"}, verbUpdate, resourceGPUPools, "", "pool-a", clusterRef(kindGPUPool, s.kube.pool("pool-a")), reasonAdminPoolSaved, "saved")
		cancel()
		if left := k.event.Sub(start); left <= tc.most-500*time.Millisecond || left > tc.most+500*time.Millisecond {
			t.Errorf("%s: the event may take until %s after the write, want %s", what, left, tc.most)
		}
	}
}

// TestAdminSectionOfTheNewPoolPage: a refusal on the page that creates a pool
// keeps the Pools entry of the menu current.
func TestAdminSectionOfTheNewPoolPage(t *testing.T) {
	t.Parallel()
	if got := adminSection("/admin/new-pool?model=A"); got != "pools" {
		t.Errorf("section %q, want pools", got)
	}
}

// TestTwoWritesInOneSecondAreTwoEntries: the read back must not take the same
// change from another tab for its own.
func TestTwoWritesInOneSecondAreTwoEntries(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	entry := func(at time.Time) trailEntry {
		s.srv.now = func() time.Time { return at }
		return s.srv.newTrailEntry(auth.Identity{User: "root"}, "a change", 2)
	}
	first, second := entry(now), entry(now.Add(time.Millisecond))
	if first == second {
		t.Errorf("both entries are %+v", first)
	}
	if got := trailTime(second.At); got != "2026-12-30T10:00:00Z" {
		t.Errorf("the pages show %q, want whole seconds", got)
	}
}
