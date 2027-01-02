package portal

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/operator"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// fakePoolList is the list of the GPUPoolClasses with an administrator's token.
type fakePoolList struct {
	kube  *fakeKube
	err   error
	calls int
	// slow: no answer before the time of the read is over.
	slow bool
}

func (l *fakePoolList) List(ctx context.Context, token string) ([]v1alpha1.GPUPoolClass, error) {
	if l.slow {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	l.kube.mu.Lock()
	defer l.kube.mu.Unlock()
	l.calls++
	if l.err != nil {
		return nil, l.err
	}
	if token != tokenRoot {
		return nil, apierrors.NewUnauthorized("token")
	}
	var out []v1alpha1.GPUPoolClass
	for _, c := range l.kube.poolClasses {
		out = append(out, *c.DeepCopy())
	}
	return out, nil
}

// poolManagerRules make portal-admins cluster administrators, as far as the
// pages of the managed pools ask.
var poolManagerRules = []rule{
	{"group:portal-admins", "escalate", "rbac.authorization.k8s.io", "clusterroles", "", ""},
	{"group:portal-admins", "list", auth.APIGroup, "gpupoolclasses", "", ""},
	{"group:portal-admins", "create", auth.APIGroup, "gpupoolclasses", "", ""},
	{"group:portal-admins", "administer", auth.APIGroup, "gpupoolclasses", "admin", ""},
	{"group:portal-admins", "patch", auth.APIGroup, "gpupoolclasses", "", ""},
	{"group:portal-admins", "delete", auth.APIGroup, "gpupoolclasses", "", ""},
}

// newPoolServer is a server of an installation with managed pools, of which
// the running portal knows those named. root is a cluster administrator. The
// used names are those of newProposeSite: a.example.com.
func newPoolServer(t *testing.T, known ...string) (testServer, *fakePoolList) {
	t.Helper()
	s := newPoolServerWith(t, []string{"pool-a", "pool-b"}, known...)
	return s, s.srv.poolClasses.(*fakePoolList)
}

// newPoolServerWith is newPoolServer where all are the pools of the running
// portal, made by hand or managed.
func newPoolServerWith(t *testing.T, all []string, known ...string) testServer {
	t.Helper()
	s := newAdminServer(t)
	cfg := s.srv.cfg
	cfg.Pools, cfg.ManagedPools, cfg.ManagedPoolsSet = all, known, true
	srv, err := NewServer(cfg, s.srv.authn, s.srv.checker, s.srv.namespaces, s.srv.csrf, NewInventory(s.invr, cfg, s.srv.log, s.clk.Now), s.kube, s.srv.log)
	if err != nil {
		t.Fatal(err)
	}
	srv.now = s.clk.Now
	s.srv, s.handler = srv, srv.Handler()
	site := newProposeSite(t)
	setNested(site.install, map[string]any{"product": "productName"}, "status", "appliedSpec", "attributes")
	list := &fakePoolList{kube: s.kube}
	srv.SetPoolClasses(list, NewPoolProposer(list, &fakePoolInstall{obj: site.install}, judgeReader{s.kube, s.invr}, InventoryOptions(cfg)),
		NewPoolClassWriter(&fakePoolWrites{kube: s.kube}, s.kube, s.clk.Now))
	// The rules of the policy are the operator's own.
	for _, u := range operator.PoolClassProtection(operator.OperatorIdentity("operator", "uid-operator"), "") {
		guard := site.policy
		if u.GetKind() == guard.GetKind() {
			guard.Object["spec"] = u.Object["spec"]
		} else {
			site.binding.Object["spec"] = u.Object["spec"]
		}
	}
	s.kube.poolGuard = map[string]*unstructured.Unstructured{"ValidatingAdmissionPolicy": site.policy, "ValidatingAdmissionPolicyBinding": site.binding}
	s.kube.poolClasses = map[string]*v1alpha1.GPUPoolClass{}
	s.invr.poolClasses = s.kube.poolClasses
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, poolManagerRules...)
	s.sar.mu.Unlock()
	return s
}

// poolClass is the class of a pool on node-a and node-b, with a verdict of the
// operator on its present version.
func poolClass(name string, status metav1.ConditionStatus, reason, message string) *v1alpha1.GPUPoolClass {
	c := pools.NewPoolClass(name, "NVIDIA A100-SXM4-80GB", onNodes("node-a", "node-b"))
	c.UID, c.Generation, c.ResourceVersion = types.UID("uid-"+name), 2, "9"
	c.Finalizers = []string{pools.PoolClassFinalizer}
	c.Status.ObservedGeneration = 2
	c.Status.Conditions = []metav1.Condition{{Type: "Accepted", Status: status, Reason: reason, Message: message, ObservedGeneration: 2}}
	if status == metav1.ConditionTrue {
		c.Status.Accepted = &v1alpha1.PoolClassNodes{Nodes: []string{"node-a", "node-b"}}
	}
	return c
}

func acceptedPool(name string) *v1alpha1.GPUPoolClass {
	return poolClass(name, metav1.ConditionTrue, pools.ReasonPoolAccepted, "Accepted.")
}

// openSettings are settings with which an accepted pool is open since before
// now.
func openSettings(name string, now time.Time) *v1alpha1.GPUPool {
	gp := gpuPool(name, true, "20Gi")
	gp.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{
		PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: "1", From: metav1.NewTime(now.Add(-time.Hour))}, EffectiveFrom: metav1.NewTime(now.Add(-time.Hour))}}
	return &gp
}

// TestPoolState: what the objects say, in the words of the page. What cannot be
// read is never taken for absent.
func TestPoolState(t *testing.T) {
	t.Parallel()
	const name = "a.example.com"
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	used := pools.UsedPoolNames{Found: true, Used: []pools.UsedPoolName{{Name: name, UID: "uid-a", Model: "NVIDIA L4"}, {Name: "by-hand"}}}
	accepted := func(change func(*v1alpha1.GPUPoolClass)) *v1alpha1.GPUPoolClass {
		c := acceptedPool(name)
		c.CreationTimestamp = metav1.NewTime(now.Add(-time.Hour))
		if change != nil {
			change(c)
		}
		return c
	}
	settings := func(change func(*v1alpha1.GPUPool)) *v1alpha1.GPUPool {
		gp := openSettings(name, now)
		if change != nil {
			change(gp)
		}
		return gp
	}
	gone := &metav1.Time{Time: now}
	for what, tc := range map[string]struct {
		o          poolObjects
		stage      poolStage
		word, text string
		warning    string
	}{
		"open":         {o: poolObjects{class: accepted(nil), settings: settings(nil)}, stage: poolIsOpen, word: "Open"},
		"no settings":  {o: poolObjects{class: accepted(nil)}, stage: poolIsClosed, word: "Ready and closed", text: "Nobody can reserve until you open it."},
		"switched off": {o: poolObjects{class: accepted(nil), settings: settings(func(gp *v1alpha1.GPUPool) { gp.Spec.Enabled = new(false) })}, stage: poolIsClosed, word: "Ready and closed", text: "Nobody can reserve until you open it."},
		"not said to be on": {o: poolObjects{class: accepted(nil), settings: settings(func(gp *v1alpha1.GPUPool) { gp.Spec.Enabled = nil })}, stage: poolIsClosed,
			word: "Ready and closed", text: "Nobody can reserve until you open it."},
		"on, without a price or a team": {o: poolObjects{class: accepted(nil), settings: settings(func(gp *v1alpha1.GPUPool) { gp.Status.AppliedPricing, gp.Spec.Default = nil, new(false) })},
			stage: poolIsClosed, word: "Switched on, not open yet", text: "No price is in force; for free use, the price is 0. No team has access."},
		"settings unread": {o: poolObjects{class: accepted(nil), settings: settings(nil), settingsUnread: true}, stage: poolIsAccepted, word: "Accepted", text: "Whether it is open cannot be read now. Load this page again."},
		"accepted with a warning": {o: poolObjects{class: poolClass(name, metav1.ConditionTrue, pools.ReasonUnprotectedDeviceClasses, "DeviceClass x gives its cards."), settings: settings(nil)},
			stage: poolIsOpen, word: "Open", warning: "DeviceClass x gives its cards."},

		"a version nobody looked at": {o: poolObjects{class: accepted(func(c *v1alpha1.GPUPoolClass) {
			c.Generation = 3
			c.ManagedFields = []metav1.ManagedFieldsEntry{{Time: &metav1.Time{Time: now.Add(-time.Minute)}}}
		}), settings: settings(nil)}, stage: poolWaits, word: "Being checked"},
		"an old condition under a new version": {o: poolObjects{class: accepted(func(c *v1alpha1.GPUPoolClass) {
			c.Generation, c.Status.ObservedGeneration = 3, 3
			c.ManagedFields = []metav1.ManagedFieldsEntry{{Time: &metav1.Time{Time: now.Add(-time.Minute)}}}
		}), settings: settings(nil)}, stage: poolWaits, word: "Being checked"},
		"just made": {o: poolObjects{class: accepted(func(c *v1alpha1.GPUPoolClass) {
			c.Status, c.CreationTimestamp = v1alpha1.GPUPoolClassStatus{}, metav1.NewTime(now.Add(-2*time.Minute))
		})}, stage: poolWaits, word: "Being checked"},
		"made, and nobody looks": {o: poolObjects{class: accepted(func(c *v1alpha1.GPUPoolClass) {
			c.Status, c.CreationTimestamp = v1alpha1.GPUPoolClassStatus{}, metav1.NewTime(now.Add(-2*time.Minute-time.Second))
		})}, stage: poolWaits, word: "Being checked", text: "OpenGPUaaS has not looked at this pool yet. Check that its operator runs."},
		"changed, and nobody looks": {o: poolObjects{class: accepted(func(c *v1alpha1.GPUPoolClass) {
			c.Generation = 3
			c.ManagedFields = []metav1.ManagedFieldsEntry{{Time: &metav1.Time{Time: now.Add(-time.Hour)}}, {Time: &metav1.Time{Time: now}, Subresource: "status"}}
		})}, stage: poolWaits, word: "Being checked", text: "OpenGPUaaS has not looked at this pool yet. Check that its operator runs."},
		"preparing":      {o: poolObjects{class: poolClass(name, metav1.ConditionFalse, pools.ReasonPoolPreparing, "Five minutes. Next: x.")}, stage: poolWaits, word: "Being prepared", text: "Five minutes. Next: x."},
		"refused":        {o: poolObjects{class: poolClass(name, metav1.ConditionFalse, pools.ReasonPoolNodeTaken, "Node n1 is in pool x.")}, stage: poolWaits, word: "Not accepted", text: "Node n1 is in pool x."},
		"in doubt":       {o: poolObjects{class: poolClass(name, metav1.ConditionUnknown, pools.ReasonPoolCardsBeingPublished, "Being published.")}, stage: poolWaits, word: "Being prepared", text: "Being published."},
		"a reason later": {o: poolObjects{class: poolClass(name, metav1.ConditionFalse, "SomethingNew", "New words.")}, stage: poolWaits, word: "Not known", text: "New words."},

		"asked to go": {o: poolObjects{class: accepted(func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = gone }), settings: settings(nil)}, stage: poolGoes, word: "Deletion asked",
			text: "A new request can still join the waiting list for a moment. It gets no GPU."},
		"going": {o: poolObjects{class: func() *v1alpha1.GPUPoolClass {
			c := poolClass(name, metav1.ConditionFalse, pools.ReasonPoolBeingRemoved, "2 reservations are left.")
			c.DeletionTimestamp, c.Generation = gone, 3
			return c
		}()}, stage: poolGoes, word: "Being removed", text: "2 reservations are left."},

		"removed":                            {o: poolObjects{used: used}, stage: poolIsGone, word: "Removed", text: "Prices, bills and history stay. The technical name is retired."},
		"removed, one of the lists is lost":  {o: poolObjects{used: pools.UsedPoolNames{Found: true, Garbled: true, Used: used.Used}}, stage: poolIsGone, word: "Removed", text: "Prices, bills and history stay. The technical name is retired."},
		"never there":                        {o: poolObjects{used: pools.UsedPoolNames{Found: true}}, stage: poolIsUnknown},
		"both lists of the names are lost":   {o: poolObjects{}, stage: poolIsUnread, word: "Not known now", text: "The state cannot be read now."},
		"made by hand":                       {o: poolObjects{name: "by-hand", used: used, settings: settings(nil)}, stage: poolIsUnknown},
		"settings from Git before the class": {o: poolObjects{used: pools.UsedPoolNames{Found: true}, settings: settings(nil)}, stage: poolIsUnknown},
		"class unread":                       {o: poolObjects{classUnread: true, used: used}, stage: poolIsUnread, word: "Not known now", text: "The state cannot be read now."},
		"class gone, names unread":           {o: poolObjects{usedUnread: true}, stage: poolIsUnread, word: "Not known now", text: "The state cannot be read now."},
		"class gone, names garbled":          {o: poolObjects{used: pools.UsedPoolNames{Garbled: true}}, stage: poolIsUnread, word: "Not known now", text: "The state cannot be read now."},
		"class gone, not in the list left":   {o: poolObjects{used: pools.UsedPoolNames{Found: true, Garbled: true}}, stage: poolIsUnread, word: "Not known now", text: "The state cannot be read now."},
	} {
		if tc.o.name == "" {
			tc.o.name = name
		}
		got := poolStateOf(tc.o, now)
		if got.Stage != tc.stage || got.Word != tc.word || got.Text != tc.text || got.Warning != tc.warning {
			t.Errorf("%s: %+v, want %v %q %q %q", what, got, tc.stage, tc.word, tc.text, tc.warning)
		}
	}
}

// TestPoolStateNamesEveryReason: a reason that the judge or the operator can
// give, and that the page does not know, is a page to look at again.
func TestPoolStateNamesEveryReason(t *testing.T) {
	t.Parallel()
	var found []string
	for _, dir := range []string{"../pools", "../operator"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatal(err, len(files))
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			src, err := os.ReadFile(file) // #nosec G304 -- a source file of this repository
			if err != nil {
				t.Fatal(err)
			}
			f, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				spec, ok := n.(*ast.ValueSpec)
				if !ok {
					return true
				}
				for i, id := range spec.Names {
					// The operator's own ones are of the verdict when they name the class.
					ofPool := dir == "../pools" && (strings.HasPrefix(id.Name, "ReasonPool") || id.Name == "ReasonUnprotectedDeviceClasses") || id.Name == "ReasonPoolDeviceClassChanged"
					if !ofPool || i >= len(spec.Values) {
						continue
					}
					switch v := spec.Values[i].(type) {
					case *ast.BasicLit:
						s, err := strconv.Unquote(v.Value)
						if err != nil {
							t.Fatal(err)
						}
						found = append(found, s)
					case *ast.SelectorExpr:
						known := map[string]string{"ReasonWrittenUnprotected": pools.ReasonPoolUnprotectedWrite, "ReasonUsedNamesLost": pools.ReasonPoolNamesLost}
						if known[v.Sel.Name] == "" && dir == "../pools" {
							t.Errorf("%s = %s: say here what it is", id.Name, v.Sel.Name)
						}
						found = append(found, known[v.Sel.Name])
					}
				}
				return true
			})
		}
	}
	found = slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(found))), func(r string) bool { return r == "" })
	if len(found) < 20 {
		t.Fatalf("only %d reasons found: %v", len(found), found)
	}
	for _, reason := range found {
		c := poolClass("a.example.com", metav1.ConditionFalse, reason, "The words of "+reason+".")
		got := poolStateOf(poolObjects{name: c.Name, class: c}, time.Now())
		if got.Word == "Not known" || got.Word == "" || got.Text != "The words of "+reason+"." {
			t.Errorf("%s: %+v", reason, got)
		}
	}
}

// blockingReservations are reservations of pool-a in every state, and one of
// another pool.
func blockingReservations(now time.Time) []v1alpha1.GPUReservation {
	one := func(name string, change func(*v1alpha1.GPUReservation)) v1alpha1.GPUReservation {
		ga := reservedAssignment("team-b", name, now.Add(-time.Hour), now.Add(time.Hour))
		ga.UID = types.UID("uid-" + name)
		change(ga)
		return *ga
	}
	phase := func(p v1alpha1.GPUReservationPhase) func(*v1alpha1.GPUReservation) {
		return func(ga *v1alpha1.GPUReservation) { ga.Status.Phase = p }
	}
	return []v1alpha1.GPUReservation{
		one("waits", phase(v1alpha1.PhasePending)),
		one("not-looked-at", phase("")),
		one("runs", phase(v1alpha1.PhaseReserved)),
		one("ended", phase(v1alpha1.PhaseExpired)),
		one("for-ever", func(ga *v1alpha1.GPUReservation) {
			ga.Spec.Kind, ga.Spec.Approval = v1alpha1.KindLifetime, &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved}
			ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionLifetime, Status: metav1.ConditionTrue})
		}),
		one("leaves", phase(v1alpha1.PhaseReleasing)),
		one("deleted", func(ga *v1alpha1.GPUReservation) { ga.DeletionTimestamp = &metav1.Time{Time: now} }),
		one("deleted-and-waiting", func(ga *v1alpha1.GPUReservation) {
			ga.DeletionTimestamp, ga.Status.Phase = &metav1.Time{Time: now}, v1alpha1.PhasePending
		}),
		one("failed", phase(v1alpha1.PhaseFailed)),
		one("elsewhere", func(ga *v1alpha1.GPUReservation) { ga.Spec.Pool = "pool-b" }),
	}
}

func TestPoolBlockers(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	rows, more := poolBlockers(blockingReservations(now), "pool-a")
	var got []string
	for _, r := range rows {
		got = append(got, fmt.Sprintf("%s/%s: %s: %s", r.Namespace, r.Name, r.Now, r.Do))
	}
	want := []string{
		"team-b/for-ever: running, no end date: its user or you release it",
		"team-b/ended: running, ends 2026-12-30 13:00 UTC: wait, or release it",
		"team-b/runs: running, ends 2026-12-30 13:00 UTC: wait, or release it",
		"team-b/not-looked-at: waiting: its user or you withdraw it",
		"team-b/waits: waiting: its user or you withdraw it",
		"team-b/deleted: being released: wait",
		"team-b/deleted-and-waiting: being released: wait",
		"team-b/leaves: being released: wait",
	}
	if !slices.Equal(got, want) || more != 0 {
		t.Errorf("%d more:\n%s\nwant\n%s", more, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var many []v1alpha1.GPUReservation
	for i := range 60 {
		ga := reservedAssignment("team-b", fmt.Sprintf("r-%02d", i), now, now.Add(time.Hour))
		many = append(many, *ga)
	}
	if rows, more := poolBlockers(many, "pool-a"); len(rows) != 50 || more != 10 || rows[49].Name != "r-49" {
		t.Errorf("%d rows and %d more", len(rows), more)
	}
}

// TestPoolBlockersAgreeWithTheOperatorsCount: the page lists what the operator
// counts, as far as it can see it: not the claims made outside a reservation.
func TestPoolBlockersAgreeWithTheOperatorsCount(t *testing.T) {
	t.Parallel()
	all := blockingReservations(time.Now())
	count, err := pools.CountRemoval("pool-a", all, nil)
	if err != nil {
		t.Fatal(err)
	}
	by := map[poolHold]int{}
	rows, _ := poolBlockers(all, "pool-a")
	for _, r := range rows {
		by[r.kind]++
	}
	if by[holdEndless] != count.NoEndDate || by[holdRunning] != count.Running-count.NoEndDate || by[holdReleasing] != count.Releasing || by[holdWaiting] != count.Waiting {
		t.Errorf("the page has %v, the operator counts %+v", by, count)
	}
	if count.NoEndDate == 0 || count.Running == count.NoEndDate || count.Releasing == 0 || count.Waiting == 0 || count.Failed == 0 {
		t.Errorf("a state is missing: %+v", count)
	}
}

// poolPageText is the text of the page of name as root reads it.
func poolPageText(t *testing.T, s testServer, name string) string {
	t.Helper()
	rec := s.do("GET", "/admin/pools/"+name, "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: %d\n%s", name, rec.Code, mainContent(rec.Body.String()))
	}
	return textOf(mainContent(rec.Body.String()))
}

func TestPoolPageRights(t *testing.T) {
	t.Parallel()
	const (
		notYou  = "Only a cluster administrator creates a pool, changes its nodes or deletes it."
		session = "Sign out and sign in again to create a pool, change its nodes or delete it. If this stays, the role opengpuaas-pool-editor is missing from the cluster."
		unknown = "Your rights cannot be checked now, so you cannot create a pool, change its nodes or delete it here."
	)
	page := func(s testServer, scopes []string) string {
		id := auth.Identity{User: "root", Groups: []string{"portal-admins"}}
		if scopes != nil {
			id.Extra = map[string][]string{"scopes.authorization.openshift.io": scopes}
		}
		r := httptest.NewRequest("GET", "/admin/pools/pool-a", nil)
		r.Header.Set(auth.DefaultTokenHeader, tokenRoot)
		r.SetPathValue("pool", "pool-a")
		rec := httptest.NewRecorder()
		s.srv.handleAdminPoolPage(rec, r.WithContext(auth.WithIdentity(r.Context(), id)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%d", rec.Code)
		}
		return textOf(mainContent(rec.Body.String()))
	}
	for what, tc := range map[string]struct {
		change func(testServer)
		scopes []string
		want   string
	}{
		"a cluster administrator":                 {},
		"with a session that has the role":        {scopes: auth.ParseScopes(auth.PoolScopes)},
		"with a session from before":              {scopes: auth.ParseScopes(auth.DefaultRequiredScopes), want: session},
		"with an empty list of scopes":            {scopes: []string{}, want: session},
		"a portal administrator":                  {change: func(s testServer) { revokeAll(s, poolManagerRules...) }, want: notYou},
		"with an old session too":                 {change: func(s testServer) { revokeAll(s, poolManagerRules...) }, scopes: []string{"user:info"}, want: notYou},
		"somebody the pool role was bound to":     {change: func(s testServer) { revokeAll(s, poolManagerRules[0]) }, want: notYou},
		"without the marker":                      {change: func(s testServer) { revokeAll(s, poolManagerRules[3]) }, want: notYou},
		"without the right on the kind":           {change: func(s testServer) { revokeAll(s, poolManagerRules[1]) }, want: notYou},
		"the reviews fail while the page is made": {change: func(s testServer) { s.sar.mu.Lock(); s.sar.failNamespaces = []string{""}; s.sar.mu.Unlock() }, want: unknown},
	} {
		s, _ := newPoolServer(t, "pool-a")
		s.kube.poolClasses["pool-a"] = acceptedPool("pool-a")
		if tc.change != nil {
			tc.change(s)
		}
		got := page(s, tc.scopes)
		for _, sentence := range []string{notYou, session, unknown} {
			if strings.Contains(got, sentence) != (sentence == tc.want) {
				t.Errorf("%s: %q on the page: %v\n%s", what, sentence, sentence != tc.want, got)
			}
		}
	}
	// Nobody but a portal administrator learns that the address exists.
	s, _ := newPoolServer(t, "pool-a")
	s.kube.poolClasses["pool-a"] = acceptedPool("pool-a")
	for _, user := range []string{"alice", "mallory"} {
		for _, name := range []string{"pool-a", "not-there"} {
			if rec := s.do("GET", "/admin/pools/"+name, user); !isNotFoundPage(rec) {
				t.Errorf("%s reads %s: %d", user, name, rec.Code)
			}
		}
	}
}

// TestPoolPageOfAPortalAdministrator: who is no cluster administrator closes an
// open pool, and is offered neither its nodes nor its deletion. The words say
// the same as the buttons.
func TestPoolPageOfAPortalAdministrator(t *testing.T) {
	t.Parallel()
	for _, cluster := range []bool{true, false} {
		s, _ := newPoolServer(t, "pool-a")
		s.kube.poolClasses["pool-a"] = acceptedPool("pool-a")
		s.kube.gpuPools = []v1alpha1.GPUPool{*openSettings("pool-a", s.clk.Now())}
		if !cluster {
			revokeAll(s, poolManagerRules...)
		}
		body := mainContent(s.do("GET", "/admin/pools/pool-a", "root").Body.String())
		for part, want := range map[string]bool{
			`id="close"`: true, ">Close the pool<": true, "Closing stops new reservations": true, "The portal asks first.": true,
			`id="nodes"`: cluster, `/delete"`: cluster, "Deleting cannot be undone.": cluster, "<h2>Close or delete</h2>": cluster,
			"<h2>Close</h2>": !cluster, "Only a cluster administrator creates a pool, changes its nodes or deletes it.": !cluster,
		} {
			if strings.Contains(body, part) != want {
				t.Errorf("a cluster administrator %t: %q on the page %t, want %t", cluster, part, !want, want)
			}
		}
	}
}

func revokeAll(s testServer, rules ...rule) {
	for _, r := range rules {
		s.sar.revoke(r)
	}
}

// TestPoolPageOfAPoolThePortalDoesNotKnowYet: a pool that was just created, or
// is still being prepared, is found here by anybody who comes later. What the
// other pages refuse for it has no link yet.
func TestPoolPageOfAPoolThePortalDoesNotKnowYet(t *testing.T) {
	t.Parallel()
	s, _ := newPoolServer(t)
	s.kube.poolClasses["new.example.com"] = poolClass("new.example.com", metav1.ConditionFalse, pools.ReasonPoolPreparing, "This takes about five minutes.")
	body := mainContent(s.do("GET", "/admin/pools/new.example.com", "root").Body.String())
	text := textOf(body)
	for _, want := range []string{"NVIDIA A100-SXM4-80GB", "Being prepared", "This takes about five minutes.", "new.example.com", "The portal does not have the forms of this pool yet. Load this page again in a moment."} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	for _, link := range []string{`href="/admin/pools#pool-`, `href="/admin/teams-namespaces`} {
		if strings.Contains(body, link) {
			t.Errorf("a link to a page that does not know the pool: %s", link)
		}
	}
	for name, want := range map[string]int{"a.example.com": http.StatusOK, "never.example.com": http.StatusNotFound, "Not_A_Name": http.StatusNotFound} {
		if rec := s.do("GET", "/admin/pools/"+name, "root"); rec.Code != want {
			t.Errorf("%s: %d, want %d", name, rec.Code, want)
		}
	}
	if got := textOf(mainContent(s.do("GET", "/admin/pools/never.example.com", "root").Body.String())); !strings.Contains(got, "There is no managed pool of this name.") {
		t.Errorf("a name nobody used: %s", got)
	}
	if got := poolPageText(t, s, "a.example.com"); !strings.Contains(got, "Removed") || !strings.Contains(got, "NVIDIA L4") || strings.Contains(got, "Next steps") {
		t.Errorf("a removed pool: %s", got)
	}
}

func TestPoolPageSteps(t *testing.T) {
	t.Parallel()
	s, _ := newPoolServer(t, "pool-a")
	s.kube.poolClasses["pool-a"] = acceptedPool("pool-a")
	body := mainContent(s.do("GET", "/admin/pools/pool-a", "root").Body.String())
	if text := textOf(body); !strings.Contains(text, "Ready and closed") || !strings.Contains(text, "Load this page again") || strings.Contains(body, `href="/admin/pools#pool-pool-a"`) {
		t.Errorf("no settings yet: %s", text)
	}
	gp := openSettings("pool-a", s.clk.Now())
	gp.Spec.DisplayName, gp.Spec.Enabled, gp.Spec.Default, gp.Status.AppliedPricing = "Training <b>", nil, nil, nil
	s.kube.gpuPools = []v1alpha1.GPUPool{*gp}
	body = mainContent(s.do("GET", "/admin/pools/pool-a", "root").Body.String())
	text := textOf(body)
	for _, want := range []string{"Training <b>", "Ready and closed", "Needed; 0 = free. No price is in force yet.", "Needed. No team can use it yet.", "A team can have a limit of its own.", "Closed until you open it.", "You can stop here"} {
		if !strings.Contains(html.UnescapeString(text), want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	for _, want := range []string{`href="/admin/pools#pool-pool-a"`, `href="/admin/teams-namespaces#teams"`} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in\n%s", want, body)
		}
	}
	s.kube.gpuPools = []v1alpha1.GPUPool{*openSettings("pool-a", s.clk.Now())}
	text = poolPageText(t, s, "pool-a")
	for _, want := range []string{"State Open", "A price is in force.", "A team can use it.", "Switched on."} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	// Switched on before it has a price: it needs nobody to open it.
	s.kube.gpuPools[0].Status.AppliedPricing = nil
	if text = poolPageText(t, s, "pool-a"); !strings.Contains(text, "It is switched on: it opens by itself when nothing is missing any more.") || strings.Contains(text, "You can stop here") {
		t.Errorf("switched on without a price:\n%s", text)
	}
	s.kube.gpuPools = []v1alpha1.GPUPool{*openSettings("pool-a", s.clk.Now())}
	// What cannot be read is said, never shown as missing.
	s.kube.listErrs = map[string]error{"*v1alpha1.GPUTeamList": errors.New("no")}
	text = poolPageText(t, s, "pool-a")
	if !strings.Contains(text, "Whether it is open cannot be read now.") || strings.Contains(text, "No team can use it yet.") || strings.Contains(text, "State Open") {
		t.Errorf("the teams cannot be read:\n%s", text)
	}
	s.kube.poolClassErr = errors.New("no")
	if text = poolPageText(t, s, "pool-a"); !strings.Contains(text, "The state cannot be read now.") || strings.Contains(text, "Removed") {
		t.Errorf("the class cannot be read:\n%s", text)
	}
}

// TestPoolPageStepsOfSettingsMadeFirst: settings can be there before the running
// portal knows the pool, from Git for example. The page says what they say: such
// a pool opens by itself.
func TestPoolPageStepsOfSettingsMadeFirst(t *testing.T) {
	t.Parallel()
	const name = "new.example.com"
	s, _ := newPoolServer(t)
	s.kube.gpuPools = []v1alpha1.GPUPool{*openSettings(name, s.clk.Now())}
	for state, c := range map[string]*v1alpha1.GPUPoolClass{
		"Being prepared": poolClass(name, metav1.ConditionFalse, pools.ReasonPoolPreparing, "Five minutes."), "Open": acceptedPool(name),
	} {
		s.kube.poolClasses[name] = c
		body := mainContent(s.do("GET", "/admin/pools/"+name, "root").Body.String())
		text := textOf(body)
		for _, want := range []string{"State " + state, "A price is in force.", "A team can use it.", "Switched on."} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: no %q in\n%s", state, want, text)
			}
		}
		for _, wrong := range []string{"No price is in force yet.", "No team can use it yet.", "Closed until you open it.", "You can stop here", "come after the preparation"} {
			if strings.Contains(text, wrong) {
				t.Errorf("%s: the page says %q", state, wrong)
			}
		}
		if strings.Contains(body, `href="/admin/pools#pool-`) {
			t.Errorf("%s: a link to a form that is not there yet", state)
		}
		if opens := strings.Contains(text, "Nothing else is missing: it opens by itself"); opens != (state == "Being prepared") {
			t.Errorf("%s: it opens by itself is said: %v", state, opens)
		}
	}
}

// TestPoolPageNeverCertainWithoutReading: a price whose currency is not known
// is not a missing one, and settings that cannot be read do not say that nobody
// can reserve.
func TestPoolPageNeverCertainWithoutReading(t *testing.T) {
	t.Parallel()
	s, _ := newPoolServer(t, "pool-a")
	s.kube.poolClasses["pool-a"] = acceptedPool("pool-a")
	gp := openSettings("pool-a", s.clk.Now())
	gp.Status.AppliedPricing[0].CurrencyUnread = true
	s.kube.gpuPools = []v1alpha1.GPUPool{*gp}
	text := poolPageText(t, s, "pool-a")
	if !strings.Contains(text, "Price The currency of its price is not known yet.") || strings.Contains(text, "No price is in force yet.") || strings.Contains(text, "Set a price") {
		t.Errorf("the currency is not known:\n%s", text)
	}
	s.kube.gpuPools = []v1alpha1.GPUPool{*openSettings("pool-a", s.clk.Now())}
	s.kube.listErrs = map[string]error{"*v1alpha1.GPUTeamList": errors.New("no")}
	if text = poolPageText(t, s, "pool-a"); strings.Contains(text, "nobody can reserve") {
		t.Errorf("the settings cannot be read:\n%s", text)
	}
}

// TestPoolPageShowsWantedAndInForce: after a refused change the old nodes stay
// in force, and the page says both.
func TestPoolPageShowsWantedAndInForce(t *testing.T) {
	t.Parallel()
	s, _ := newPoolServer(t, "pool-a")
	c := acceptedPool("pool-a")
	s.kube.poolClasses["pool-a"] = c
	if text := poolPageText(t, s, "pool-a"); !strings.Contains(text, "Nodes node-a, node-b") || strings.Contains(text, "In force") {
		t.Errorf("the same nodes:\n%s", text)
	}
	refused := poolClass("pool-a", metav1.ConditionFalse, pools.ReasonPoolNodeTaken, "Node node-c is in pool x.")
	refused.Spec.Nodes, refused.Status.Accepted = []string{"node-a", "node-b", "node-c"}, c.Status.Accepted
	s.kube.poolClasses["pool-a"] = refused
	if text := poolPageText(t, s, "pool-a"); !strings.Contains(text, "Wanted: node-a, node-b, node-c") || !strings.Contains(text, "In force: node-a, node-b") {
		t.Errorf("a refused change:\n%s", text)
	}
	refused.Spec.Nodes, refused.Spec.AllNodes = nil, true
	if text := poolPageText(t, s, "pool-a"); !strings.Contains(text, "Wanted: every node with this card, also nodes added later") {
		t.Errorf("every node:\n%s", text)
	}
	refused.Status.Accepted = nil
	if text := poolPageText(t, s, "pool-a"); !strings.Contains(text, "In force: none") {
		t.Errorf("nothing accepted yet:\n%s", text)
	}
	// Both lists are there in full, so the difference can be found.
	refused.Spec.AllNodes, refused.Spec.Nodes = false, nil
	for i := range 30 {
		refused.Spec.Nodes = append(refused.Spec.Nodes, fmt.Sprintf("node-%02d", i))
	}
	refused.Status.Accepted = &v1alpha1.PoolClassNodes{Nodes: refused.Spec.Nodes[:20]}
	if text := poolPageText(t, s, "pool-a"); !strings.Contains(text, "All 30 nodes") || !strings.Contains(text, "All 20 nodes") {
		t.Errorf("a long list in force:\n%s", text)
	}
}

func TestPoolPageShowsAWarningAsOne(t *testing.T) {
	t.Parallel()
	s, _ := newPoolServer(t, "pool-a")
	s.kube.poolClasses["pool-a"] = poolClass("pool-a", metav1.ConditionTrue, pools.ReasonUnprotectedDeviceClasses, "DeviceClass <b>x</b> gives its cards.")
	body := mainContent(s.do("GET", "/admin/pools/pool-a", "root").Body.String())
	if !strings.Contains(body, `<div class="alert alert-warning" role="status">Warning: DeviceClass &lt;b&gt;x&lt;/b&gt; gives its cards.</div>`) {
		t.Errorf("no warning:\n%s", body)
	}
}

// TestPoolPageYAML: the file for Git is the one the write sends, whatever the
// object holds besides, and no markup of it reaches the page.
func TestPoolPageYAML(t *testing.T) {
	t.Parallel()
	s, _ := newPoolServer(t)
	c := acceptedPool("a.example.com")
	c.Spec.Model = "<script>alert(1)</script>"
	c.Annotations = map[string]string{annotationTrail: `[{"at":"2026-01-01T00:00:00Z","by":"root","what":"x","generation":1}]`}
	s.kube.poolClasses[c.Name] = c
	want, err := pools.PoolClassYAML(c)
	if err != nil {
		t.Fatal(err)
	}
	body := mainContent(s.do("GET", "/admin/pools/a.example.com", "root").Body.String())
	_, rest, _ := strings.Cut(body, `id="yaml" tabindex="0">`)
	got, _, _ := strings.Cut(rest, "</pre>")
	if html.UnescapeString(got) != want || !strings.Contains(body, `data-copy="yaml"`) {
		t.Errorf("the page has\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(body, "<script>") {
		t.Error("markup came through")
	}
}

// TestPoolPageBlockers: what still holds a pool is listed while it is closed or
// goes, not on the page of an open one.
func TestPoolPageBlockers(t *testing.T) {
	t.Parallel()
	s, _ := newPoolServer(t, "pool-a")
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "runs", now.Add(-time.Hour), now.Add(time.Hour)))
	s.kube.poolClasses["pool-a"] = acceptedPool("pool-a")
	s.kube.gpuPools = []v1alpha1.GPUPool{*openSettings("pool-a", now)}
	const title = "What still holds it"
	if text := poolPageText(t, s, "pool-a"); strings.Contains(text, title) {
		t.Errorf("an open pool:\n%s", text)
	}
	s.kube.gpuPools[0].Spec.Enabled = new(false)
	body := mainContent(s.do("GET", "/admin/pools/pool-a", "root").Body.String())
	if !strings.Contains(textOf(body), title) || !strings.Contains(textOf(body), "team-b/runs") || !strings.Contains(body, `href="/admin?namespace=team-b"`) {
		t.Errorf("a closed pool:\n%s", body)
	}
	s.kube.gpuPools[0].Spec.Enabled = new(true)
	s.kube.poolClasses["pool-a"].DeletionTimestamp = &metav1.Time{Time: now}
	if text := poolPageText(t, s, "pool-a"); !strings.Contains(text, "Deletion asked") || !strings.Contains(text, "team-b/runs") {
		t.Errorf("a pool that goes:\n%s", text)
	}
	s.kube.reservationsListErr = errors.New("no")
	if text := poolPageText(t, s, "pool-a"); !strings.Contains(text, "The reservations cannot be read now.") {
		t.Errorf("reservations unread:\n%s", text)
	}
}
