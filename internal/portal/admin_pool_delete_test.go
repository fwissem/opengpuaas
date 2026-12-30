package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

const (
	deletePath = "/admin/pools/" + nodesPool + "/delete"
	deleteLost = "It cannot be cancelled and cannot be undone."
)

// poolDeleteSite is a server with an accepted pool that nothing holds.
func poolDeleteSite(t *testing.T) testServer {
	t.Helper()
	s := poolNodesSite(t, "node-a")
	delete(s.kube.assignments, "team-b/runs")
	return s
}

func TestPoolDeleteConfirmation(t *testing.T) {
	t.Parallel()
	s := poolDeleteSite(t)
	failed := runningOn(s, "failed", nodesPool, "")
	failed.Status.Phase = v1alpha1.PhaseFailed // holds nothing
	s.kube.put(failed)
	rec := s.adminPost(t, deletePath, "root", url.Values{}, true)
	body := mainContent(rec.Body.String())
	text, confirm := textOf(body), hiddenFields(body)
	if rec.Code != http.StatusOK || confirm.Get(fieldConfirm) != confirmYes || confirm.Get(fieldSeenUID) != "uid-"+nodesPool || len(poolWrites(s).calls) != 0 {
		t.Fatalf("no confirmation: %d, writes %v\n%s", rec.Code, poolWrites(s).calls, text)
	}
	wantInOrder(t, "confirmation", text,
		"Delete pool SIM-A-80GB?", deleteLost,
		"The removal can wait without end: a GPU claim made outside OpenGPUaaS holds it until an administrator deletes that claim. This page cannot see such claims. The operator counts them after the deletion, and the page of the pool shows them.",
		"The technical name "+nodesPool+" is lost for ever, unless the pool was never accepted. A new pool can have the same display name.",
		"Prices, bills and history stay. Team grants remain recorded but no longer give access to this pool.",
		"If the pool is in a Git file, take it out of the file first, or a refused pool of the same name comes back.",
	)
	if strings.Contains(text, "0 claims") || !strings.Contains(body, `class="btn btn-danger">Delete the pool<`) || !strings.Contains(body, `<a href="/admin/pools/`+nodesPool+`">Cancel</a>`) {
		t.Errorf("claims counted, no red button, or no way back:\n%s", body)
	}
	// All of it is what was confirmed, that it cannot be undone too.
	if len(confirm[fieldSeen]) != 5 {
		t.Errorf("%d lines have a digest, want 5", len(confirm[fieldSeen]))
	}
}

// TestPoolDeleteWithBlockers: while a reservation holds the pool there is
// nothing to confirm, and nothing is sent. The page of the pool lists it.
func TestPoolDeleteWithBlockers(t *testing.T) {
	t.Parallel()
	for what, change := range map[string]func(*v1alpha1.GPUReservation){
		"runs":           func(*v1alpha1.GPUReservation) {},
		"waits":          func(ga *v1alpha1.GPUReservation) { ga.Status.Phase = v1alpha1.PhasePending },
		"not looked at":  func(ga *v1alpha1.GPUReservation) { ga.Status.Phase = "" },
		"ended":          func(ga *v1alpha1.GPUReservation) { ga.Status.Phase = v1alpha1.PhaseExpired },
		"being released": func(ga *v1alpha1.GPUReservation) { ga.Status.Phase = v1alpha1.PhaseReleasing },
	} {
		for _, when := range []string{"before the look", "after the look", "at the write"} {
			s := poolDeleteSite(t)
			ga := runningOn(s, "holds-it", nodesPool, "node-a")
			change(ga)
			form := url.Values{}
			w := poolWrites(s)
			writes := 0
			switch when {
			case "before the look":
				s.kube.put(ga)
			case "after the look":
				_, form, _ = askPool(t, s, deletePath, form)
				s.kube.put(ga)
			case "at the write": // the operator wrote too, so that the portal looks again
				_, form, _ = askPool(t, s, deletePath, form)
				w.before = func() { status(s); s.kube.put(ga) }
				writes = 1
			}
			text, confirm, code := askPool(t, s, deletePath, form)
			if code != http.StatusConflict || confirm.Get(fieldConfirm) != "" || len(w.calls) != writes || s.kube.poolClasses[nodesPool].DeletionTimestamp != nil ||
				!strings.Contains(text, "Pool SIM-A-80GB cannot be deleted yet. Nothing was changed.") || !strings.Contains(text, "team-b/holds-it") {
				t.Errorf("%s, %s: %d, writes %v\n%s", what, when, code, w.calls, text)
			}
		}
	}
	// Many: fifty, and how many more.
	s := poolDeleteSite(t)
	for i := range 60 {
		s.kube.put(runningOn(s, fmt.Sprintf("r-%02d", i), nodesPool, "node-a"))
	}
	if text, _, code := askPool(t, s, deletePath, url.Values{}); code != http.StatusConflict || !strings.Contains(text, "And 10 more") {
		t.Errorf("60 reservations: %d\n%s", code, text)
	}
}

// TestPoolHeldWhileTheClusterIsSlow: the list for the form of the nodes may use
// up the time of the page. What holds the pool is read before it.
func TestPoolHeldWhileTheClusterIsSlow(t *testing.T) {
	t.Parallel()
	s := poolNodesSite(t, "node-a")
	s.srv.cfg.RequestTimeout = 500 * time.Millisecond
	s.srv.poolJudge.classes.(*fakePoolList).slow = true
	text, _, code := askPool(t, s, deletePath, url.Values{})
	if code != http.StatusConflict || !strings.Contains(text, "team-b/runs") || strings.Contains(text, reservationsUnread) {
		t.Errorf("%d\n%s", code, text)
	}
}

// TestPoolUnknownEndIsLogged: a write that may have been made is not logged as
// one that was not, and the log says which one on which pool, and what it was
// about as the audit line of a confirmed one: after a deletion nothing else does.
func TestPoolUnknownEndIsLogged(t *testing.T) {
	t.Parallel()
	for verb, tc := range map[string]struct {
		path, uid string
		form      url.Values
		about     map[string]string
	}{
		"create": {routeAdminNewPool, "", newPoolForm(formPoolName, "third.example.com", formPoolNodes, poolNodesChosen, formPoolNode, "node-b"),
			map[string]string{"model": newPoolCard, "nodes": "node-b"}},
		"patch":  {nodesPath, "uid-" + nodesPool, nodesForm("node-b"), map[string]string{"nodes": "node-b", "before": "node-a", "inForce": "node-a"}},
		"delete": {deletePath, "uid-" + nodesPool, url.Values{}, map[string]string{"model": newPoolCard, "nodes": "node-a", "inForce": "node-a"}},
	} {
		s := poolDeleteSite(t)
		_, form, _ := askPool(t, s, tc.path, tc.form)
		poolWrites(s).err = errors.New("the answer was lost")
		_, _, code := askPool(t, s, tc.path, form)
		var line map[string]any
		for l := range strings.Lines(s.logs.String()) {
			if strings.Contains(l, "admin write not confirmed") {
				if err := json.Unmarshal([]byte(l), &line); err != nil {
					t.Fatal(err)
				}
			}
		}
		if code != http.StatusBadGateway || strings.Contains(s.logs.String(), "was not written") || line["admin"] != "root" || line["verb"] != verb || line["resource"] != "gpupoolclasses" || line["uid"] != tc.uid {
			t.Errorf("%s: %d, logged %v", verb, code, line)
		}
		for field, want := range tc.about {
			if line[field] != want {
				t.Errorf("%s: %s logged as %v, want %s", verb, field, line[field], want)
			}
		}
	}
}

func TestPoolDeleteWrite(t *testing.T) {
	t.Parallel()
	page := "/admin/pools/" + nodesPool
	for what, tc := range map[string]struct {
		change func(testServer, *fakePoolWrites)
		code   int
		flash  string
		page   string
		to     string
		writes int
	}{
		"asked": {code: 303, flash: "pool-deletion-asked", to: page, writes: 1},
		"never taken by the operator, so gone at once": {change: func(s testServer, _ *fakePoolWrites) { s.kube.poolClasses[nodesPool].Finalizers = nil },
			code: 303, flash: "pool-deleted", to: routeAdminPools, writes: 1},
		"gone at once, and that cannot be read": {change: func(s testServer, w *fakePoolWrites) {
			s.kube.poolClasses[nodesPool].Finalizers = nil
			w.after = func(*v1alpha1.GPUPoolClass) { s.kube.poolGuardErr = errors.New("no") }
		}, code: 303, flash: "pool-deletion-asked", to: page, writes: 1},
		"event lost": {change: func(s testServer, _ *fakePoolWrites) { s.srv.kube = noEvents{s.srv.kube} }, code: 303, flash: "pool-deletion-asked", to: page, writes: 1},
		"the operator reported meanwhile": {change: func(s testServer, w *fakePoolWrites) { w.before = func() { w.before = nil; status(s) } },
			code: 303, flash: "pool-deletion-asked", to: page, writes: 2},
		"it moves always": {change: func(s testServer, w *fakePoolWrites) { w.before = func() { status(s) } },
			code: 409, page: "The pool is changing. Nothing was changed. Try again.", writes: 3},
		"another administrator changed the nodes": {change: func(s testServer, w *fakePoolWrites) {
			w.before = func() { status(s); s.kube.poolClasses[nodesPool].Generation++ }
		}, code: 409, page: "Nothing was changed. Look at it again.", writes: 1},
		"made again meanwhile": {change: func(s testServer, w *fakePoolWrites) {
			w.before = func() { status(s); s.kube.poolClasses[nodesPool].UID = "uid-2" }
		}, code: 409, page: "Nothing was changed. Look at it again.", writes: 1},
		"somebody was quicker": {change: func(s testServer, w *fakePoolWrites) {
			w.before = func() { status(s); s.kube.poolClasses[nodesPool].DeletionTimestamp = &metav1.Time{Time: s.clk.Now()} }
		}, code: 303, to: page, writes: 1},
		"the right goes meanwhile": {change: func(s testServer, w *fakePoolWrites) {
			w.before = func() { status(s); revokeAll(s, poolManagerRules[5]) }
		}, code: 403, page: "You may not do this any more. Nothing was changed.", writes: 1},
		"the reservations unread meanwhile": {change: func(s testServer, w *fakePoolWrites) {
			w.before = func() {
				status(s)
				s.kube.listErrs = map[string]error{"*v1alpha1.GPUReservationList": errors.New("no")}
			}
		}, code: 503, page: "The reservations cannot be read now. Nothing was changed. Try again.", writes: 1},
		"the answer lost, and it goes": {change: func(_ testServer, w *fakePoolWrites) { w.err, w.lands = context.DeadlineExceeded, true },
			code: 303, flash: "pool-deletion-asked", to: page, writes: 1},
		"the answer lost, and it stands": {change: func(_ testServer, w *fakePoolWrites) { w.err = errors.New("dial secret-host") },
			code: 502, page: "Change not confirmed. Open the page of the pool in a minute before you try again.", writes: 1},
		"the answer lost, and it cannot be read": {change: func(s testServer, w *fakePoolWrites) {
			w.err, w.lands = context.DeadlineExceeded, true
			w.after = func(*v1alpha1.GPUPoolClass) { s.kube.poolClassErr = errors.New("dial secret-host") }
		}, code: 502, page: "Change not confirmed.", writes: 1},
		"a success, and it stands": {change: func(_ testServer, w *fakePoolWrites) {
			w.after = func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = nil }
		}, code: 502, page: "Change not confirmed.", writes: 1},
		"a proxy says not found": {change: func(_ testServer, w *fakePoolWrites) {
			w.err = &apierrors.StatusError{ErrStatus: metav1.Status{Code: http.StatusNotFound, Reason: metav1.StatusReasonNotFound}}
		}, code: 502, writes: 1},
	} {
		s := poolDeleteSite(t)
		_, form, _ := askPool(t, s, deletePath, url.Values{})
		w := poolWrites(s)
		if tc.change != nil {
			tc.change(s, w)
		}
		rec := s.adminPost(t, deletePath, "root", form, true)
		text := textOf(mainContent(rec.Body.String()))
		if rec.Code != tc.code || flashOf(rec) != tc.flash || !strings.Contains(text, tc.page) || rec.Header().Get("Location") != tc.to || strings.Contains(text, "secret-host") || len(w.calls) != tc.writes {
			t.Errorf("%s: %d %q to %q, writes %v, want %d %q to %q, %q\n%s", what, rec.Code, flashOf(rec), rec.Header().Get("Location"), w.calls, tc.code, tc.flash, tc.to, tc.page, text)
		}
		if events := len(s.kube.recorded); what != "event lost" && (events == 1) != (tc.flash != "") {
			t.Errorf("%s: %d events", what, events)
		}
	}
	s := poolDeleteSite(t)
	_, form, _ := askPool(t, s, deletePath, url.Values{})
	if _, _, code := askPool(t, s, deletePath, form); code != http.StatusSeeOther {
		t.Fatalf("not deleted: %d", code)
	}
	if ev := s.kube.recorded; len(ev) != 1 || ev[0].Reason != reasonAdminPoolDeleted || ev[0].InvolvedObject.UID != "uid-"+nodesPool || !strings.Contains(ev[0].Message, "root") {
		t.Errorf("events %+v", ev)
	}
	// Pressed twice: it goes already. Later: it was removed.
	if rec := s.adminPost(t, deletePath, "root", form, true); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != page || flashOf(rec) != "" || len(poolWrites(s).calls) != 1 {
		t.Errorf("the second press: %d, writes %v", rec.Code, poolWrites(s).calls)
	}
	for _, u := range s.kube.poolGuard {
		a := u.GetAnnotations()
		a[pools.AnnotationUsedPoolNames] = `[{"name":"` + nodesPool + `","uid":"uid-` + nodesPool + `"}]`
		u.SetAnnotations(a)
	}
	delete(s.kube.poolClasses, nodesPool)
	if rec := s.adminPost(t, deletePath, "root", form, true); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != page {
		t.Errorf("after the removal: %d", rec.Code)
	}
}

func TestPoolDeleteGuards(t *testing.T) {
	t.Parallel()
	for what, tc := range map[string]struct {
		change func(testServer)
		code   int
	}{
		"no cluster administrator any more": {func(s testServer) { revokeAll(s, poolManagerRules[0]) }, 403},
		"the right to delete is gone":       {func(s testServer) { revokeAll(s, poolManagerRules[5]) }, 403},
		"the marker is gone":                {func(s testServer) { revokeAll(s, poolManagerRules[3]) }, 403},
		"the reviews fail":                  {func(s testServer) { s.sar.mu.Lock(); s.sar.failNamespaces = []string{""}; s.sar.mu.Unlock() }, 503},
		"the protection sees no deletion": {func(s testServer) {
			setNested(s.kube.poolGuard["ValidatingAdmissionPolicy"], []any{map[string]any{"apiGroups": []any{"opengpuaas.io"}, "apiVersions": []any{"*"}, "operations": []any{"CREATE", "UPDATE"}, "resources": []any{"gpupoolclasses"}}},
				"spec", "matchConstraints", "resourceRules")
		}, 503},
		"the reservations unread": {func(s testServer) {
			s.kube.listErrs = map[string]error{"*v1alpha1.GPUReservationList": errors.New("no")}
		}, 503},
		"the pool unread":  {func(s testServer) { s.kube.poolClassErr = errors.New("no") }, 503},
		"the pool is gone": {func(s testServer) { delete(s.kube.poolClasses, nodesPool) }, 404},
		"the pool goes":    {func(s testServer) { s.kube.poolClasses[nodesPool].DeletionTimestamp = &metav1.Time{Time: s.clk.Now()} }, 303},
		"another pool":     {func(s testServer) { s.kube.poolClasses[nodesPool].UID = "uid-2" }, 200},
		"another version":  {func(s testServer) { s.kube.poolClasses[nodesPool].Generation++ }, 200},
	} {
		s := poolDeleteSite(t)
		_, form, _ := askPool(t, s, deletePath, url.Values{})
		tc.change(s)
		text, _, code := askPool(t, s, deletePath, form)
		if code != tc.code || len(poolWrites(s).calls) != 0 || code == http.StatusOK && !strings.Contains(text, changedSinceMark) {
			t.Errorf("%s: %d, want %d, writes %v\n%s", what, code, tc.code, poolWrites(s).calls, text)
		}
		if text, confirm, code := askPool(t, s, deletePath, url.Values{}); tc.code == http.StatusForbidden && (code != tc.code || confirm.Get(fieldConfirm) != "") {
			t.Errorf("%s: asked to confirm: %d\n%s", what, code, text)
		}
	}
	s := poolDeleteSite(t)
	for _, user := range []string{"alice", "mallory"} {
		if rec := s.adminPost(t, deletePath, user, url.Values{}, true); !isNotFoundPage(rec) {
			t.Errorf("%s: %d", user, rec.Code)
		}
	}
	button := `action="` + deletePath + `"`
	if body := s.do("GET", "/admin/pools/"+nodesPool, "root").Body.String(); !strings.Contains(body, button) {
		t.Error("no way to delete the pool")
	}
	// Who may change a pool and not delete it is offered only that.
	revokeAll(s, poolManagerRules[5])
	if body := s.do("GET", "/admin/pools/"+nodesPool, "root").Body.String(); strings.Contains(body, button) || !strings.Contains(body, nodesPath) {
		t.Error("a deletion is offered to who may not, or the nodes are not")
	}
	site := managedPoolSite(t)
	if body := site.do("GET", "/admin/pools/old.example.com", "root").Body.String(); strings.Contains(body, `/delete"`) {
		t.Error("offered for a pool that goes")
	}
}

var closeForm = regexp.MustCompile(`(?s)<form method="post" action="/admin/pools/pool-a"[^>]*id="close".*?</form>`)

// TestPoolCloseButtonPostsTheStoredSettings: closing changes the switch and
// nothing else, through the confirmation of the settings that exists.
func TestPoolCloseButtonPostsTheStoredSettings(t *testing.T) {
	t.Parallel()
	site := func(change func(*v1alpha1.GPUPool)) testServer {
		s, _ := newPoolServer(t, "pool-a")
		s.kube.poolClasses["pool-a"] = acceptedPool("pool-a")
		gp := openSettings("pool-a", s.clk.Now())
		if change != nil {
			change(gp)
		}
		s.kube.gpuPools = []v1alpha1.GPUPool{*gp}
		return s
	}
	form := func(s testServer) url.Values {
		return hiddenFields(closeForm.FindString(s.do("GET", "/admin/pools/pool-a", "root").Body.String()))
	}
	odd, limit := resource.MustParse("1500Mi"), resource.MustParse("40Gi")
	for what, change := range map[string]func(*v1alpha1.GPUPool){
		"plain":    nil,
		"no quota": func(gp *v1alpha1.GPUPool) { gp.Spec.TeamQuota = nil },
		"everything set": func(gp *v1alpha1.GPUPool) {
			gp.Spec.DisplayName, gp.Spec.TeamQuota, gp.Spec.LifetimeLimit, gp.Spec.Level, gp.Spec.Default = "Training", &odd, &limit, "gold", new(false)
			gp.Spec.WholeCardOnlyCards = []string{"card-1"}
		},
		"whole cards": func(gp *v1alpha1.GPUPool) { gp.Spec.Mode, gp.Spec.StrictOrder = v1alpha1.PoolModeWholeCard, true },
	} {
		s := site(change)
		want := s.kube.gpuPools[0].Spec.DeepCopy()
		want.Enabled = new(false)
		text, confirm, code := askPool(t, s, "/admin/pools/pool-a", form(s))
		if code != http.StatusOK || !strings.Contains(text, "no new reservation in it for any team; running reservations keep running.") || len(s.kube.writes) != 0 {
			t.Fatalf("%s: no confirmation: %d\n%s", what, code, text)
		}
		if _, _, code := askPool(t, s, "/admin/pools/pool-a", confirm); code != http.StatusSeeOther {
			t.Errorf("%s: not closed: %d", what, code)
		}
		if got := s.kube.pool("pool-a").Spec; !equality.Semantic.DeepEqual(got, *want) {
			t.Errorf("%s: stored %+v\nwant %+v", what, got, *want)
		}
		if got := form(s); len(got) != 0 {
			t.Errorf("%s: a closed pool can be closed: %v", what, got)
		}
	}
	// Whoever holds it: closing is what the page advises then. A portal
	// administrator may close, as on Pools and cards.
	s := site(nil)
	s.kube.put(runningOn(s, "runs", "pool-a", "node-a"))
	if text, _, code := askPool(t, s, "/admin/pools/pool-a/delete", url.Values{}); code != http.StatusConflict || !strings.Contains(text, "Close the pool first: nothing new comes in. Closing does not end what stands below.") {
		t.Errorf("an open pool that is held: %d\n%s", code, text)
	}
	revokeAll(s, poolManagerRules...)
	if len(form(s)) == 0 {
		t.Error("a portal administrator cannot close it")
	}
	s.kube.listErrs = map[string]error{"*v1alpha1.GPUTeamList": errors.New("no")}
	if len(form(s)) != 0 {
		t.Error("offered although the settings were not read")
	}
	// A pool that the running portal does not know has no settings route.
	s = poolDeleteSite(t)
	s.kube.gpuPools = []v1alpha1.GPUPool{*openSettings(nodesPool, s.clk.Now())}
	if body := s.do("GET", "/admin/pools/"+nodesPool, "root").Body.String(); strings.Contains(body, `id="close"`) {
		t.Error("offered where its route does not know the pool")
	}
}
