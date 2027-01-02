package operatorenvtest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"sync"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/operator"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/portal"
)

// The portal's writes of a managed pool against a real API server, with the
// policy that guards the kind in force.

const (
	labelerScope    = "role:opengpuaas-namespace-labeler:*"
	poolEditorScope = "role:opengpuaas-pool-editor:*"
	scopesExtra     = "scopes.authorization.openshift.io"

	poolAdminUser  = "envtest-pool-admin" // a cluster administrator (identitiesForPoolClasses)
	boundUser      = "envtest-bound-pool-editor"
	poolReaderUser = "envtest-portal-reader"

	tokenAdmin    = "token-of-the-administrator"
	tokenAdmin2   = "token-of-another-administrator"
	tokenBound    = "token-of-a-bound-person"
	tokenPoolOnly = "token-with-only-the-pool-scope"

	portalTrail = "opengpuaas.io/trail"
)

var (
	everyNode   = v1alpha1.PoolClassNodes{AllNodes: true}
	changedNote = portal.PoolNote{By: "root", What: "Nodes changed"}
)

func theNodes(names ...string) v1alpha1.PoolClassNodes { return v1alpha1.PoolClassNodes{Nodes: names} }

func noCheck(context.Context, *v1alpha1.GPUPoolClass) error { return nil }

func impersonating(user string, scopes ...string) *rest.Config {
	c := rest.CopyConfig(restCfg)
	c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:authenticated"}}
	if len(scopes) > 0 {
		c.Impersonate.Extra = map[string][]string{scopesExtra: scopes}
	}
	return c
}

func clientAs(t *testing.T, user string, scopes ...string) client.Client {
	t.Helper()
	c, err := client.New(impersonating(user, scopes...), client.Options{Scheme: admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// fault is what tokenGateway does to a write.
type fault int

const (
	passOn fault = iota
	// loseAnswer: the API server handles the request, its answer is lost.
	loseAnswer
	// loseRequest: the connection breaks before the API server.
	loseRequest
)

// tokenGateway stands where OpenShift's token check does: it knows a few
// bearer tokens and passes each request on as the token's user with the
// token's scopes. envtest has no OAuth server, and its static tokens carry no
// scopes. What it cannot show: OpenShift also takes from a scoped token every
// right the scopes do not name.
type tokenGateway struct {
	url string
	mu  sync.Mutex
	// on runs before a write is passed on, with its number.
	on     func(n int) fault
	writes int
}

func newTokenGateway(t *testing.T) *tokenGateway {
	t.Helper()
	g := &tokenGateway{}
	target, _, err := rest.DefaultServerUrlFor(restCfg)
	if err != nil {
		t.Fatal(err)
	}
	full := []string{"user:info", "user:check-access", labelerScope, poolEditorScope}
	proxies := map[string]*httputil.ReverseProxy{}
	for token, cfg := range map[string]*rest.Config{
		tokenAdmin:    impersonating(poolAdminUser, full...),
		tokenAdmin2:   impersonating(poolAdminUser, full...),
		tokenBound:    impersonating(boundUser, full...),
		tokenPoolOnly: impersonating(boundUser, "user:info", poolEditorScope),
	} {
		rt, err := rest.TransportFor(cfg)
		if err != nil {
			t.Fatal(err)
		}
		proxies["Bearer "+token] = &httputil.ReverseProxy{
			Rewrite: func(r *httputil.ProxyRequest) {
				r.SetURL(target)
				r.Out.Header.Del("Authorization")
			},
			Transport: rt,
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := proxies[r.Header.Get("Authorization")]
		if !ok {
			http.Error(w, "unknown token", http.StatusUnauthorized)
			return
		}
		do := passOn
		if r.Method != http.MethodGet {
			do = g.write()
		}
		switch do {
		case loseRequest:
			panic(http.ErrAbortHandler)
		case loseAnswer:
			p.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		p.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return g
}

func (g *tokenGateway) write() fault {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.writes++
	if g.on == nil {
		return passOn
	}
	return g.on(g.writes)
}

func (g *tokenGateway) client() portal.PoolClassClient {
	return portal.UserPoolClassClient(&rest.Config{Host: g.url})
}

// list lists the pools with token, as the pages will.
func (g *tokenGateway) list(t *testing.T, token string) error {
	t.Helper()
	c, err := client.New(&rest.Config{Host: g.url, BearerToken: token}, client.Options{Scheme: admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	return c.List(ctx, &v1alpha1.GPUPoolClassList{})
}

// during runs do with on before each of its writes, and returns how many
// writes were sent.
func (g *tokenGateway) during(on func(n int) fault, do func() error) (int, error) {
	g.mu.Lock()
	g.on, g.writes = on, 0
	g.mu.Unlock()
	err := do()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.on = nil
	return g.writes, err
}

// portalPools puts the policy, the roles and the users in place, and returns
// the gateway and the portal's writer. The roles are the scope role of the
// administrators' tokens, bound to boundUser by mistake, and the get of the
// portal's own account.
func portalPools(t *testing.T) (*tokenGateway, *portal.PoolClassWriter) {
	t.Helper()
	identitiesForPoolClasses(t)
	bind := func(role, user string, rules ...rbacv1.PolicyRule) {
		for _, obj := range []client.Object{
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: role}, Rules: rules},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role},
				RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
				Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}}},
		} {
			if err := admin.Create(ctx, obj); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = admin.Delete(context.Background(), obj) })
		}
	}
	group := []string{v1alpha1.GroupVersion.Group}
	losePoolGuard(t) // which refuses this binding
	bind(auth.PoolEditorRole, boundUser, operator.PoolEditorRole().Rules...)
	bind("envtest-portal-pool-reader", poolReaderUser, rbacv1.PolicyRule{APIGroups: group, Resources: []string{"gpupoolclasses"}, Verbs: []string{"get"}})
	protectPoolClasses(t)
	g := newTokenGateway(t)
	reader := clientAs(t, poolReaderUser)
	eventually(t, "the roles are in force", func() error {
		return errors.Join(g.list(t, tokenBound), client.IgnoreNotFound(reader.Get(ctx, client.ObjectKey{Name: "none"}, &v1alpha1.GPUPoolClass{})))
	})
	return g, portal.NewPoolClassWriter(g.client(), reader, time.Now)
}

func classNow(t *testing.T, name string) *v1alpha1.GPUPoolClass {
	t.Helper()
	pc := &v1alpha1.GPUPoolClass{}
	if err := admin.Get(ctx, client.ObjectKey{Name: name}, pc); err != nil {
		t.Fatal(err)
	}
	return pc
}

func confirmedPool(pc *v1alpha1.GPUPoolClass) portal.ConfirmedPool {
	return portal.ConfirmedPool{Name: pc.Name, UID: pc.UID, Generation: pc.Generation}
}

// poolNodesNow says the node choice of a pool in a few words.
func poolNodesNow(t *testing.T, name string) string {
	t.Helper()
	pc := &v1alpha1.GPUPoolClass{}
	switch err := admin.Get(ctx, client.ObjectKey{Name: name}, pc); {
	case apierrors.IsNotFound(err):
		return "gone"
	case err != nil:
		t.Fatal(err)
	case pc.Spec.AllNodes:
		return "every node"
	}
	// The builder sorts them.
	return strings.Join(pools.NewPoolClass(name, realModel, theNodes(pc.Spec.Nodes...)).Spec.Nodes, " ")
}

// freshPool makes a pool as the portal does, removed at the end whatever
// holds it.
func freshPool(t *testing.T, w *portal.PoolClassWriter, name string, on v1alpha1.PoolClassNodes) *v1alpha1.GPUPoolClass {
	t.Helper()
	dropPoolAtEnd(t, name)
	if err := w.Create(ctx, tokenAdmin, pools.NewPoolClass(name, realModel, on), portal.PoolNote{By: "root", What: "Pool created"}); err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return classNow(t, name)
}

func dropPoolAtEnd(t *testing.T, name string) {
	t.Helper()
	t.Cleanup(func() {
		_ = mergePatch(opClient, name, `{"metadata":{"finalizers":null}}`)
		_ = client.IgnoreNotFound(admin.Delete(context.Background(), newPoolClass(name)))
	})
}

func holdPool(t *testing.T, name string) {
	t.Helper()
	if err := mergePatch(opClient, name, `{"metadata":{"finalizers":["`+operator.PoolClassFinalizer+`"]}}`); err != nil {
		t.Errorf("the operator takes its hold: %v", err)
	}
}

// moveStatus is a report of the operator: it changes no decision.
func moveStatus(t *testing.T, name string, n int) {
	t.Helper()
	patch := client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"status":{"observedGeneration":%d}}`, n))
	if err := opClient.Status().Patch(ctx, newPoolClass(name), patch); err != nil {
		t.Errorf("the operator reports: %v", err)
	}
}

// TestPoolClassPortalTokens: which token may do what. A person somebody bound
// to the scope role by mistake gets nothing with a token of his own, but does
// get through with a portal token used outside the portal: the marker he then
// holds is all the policy asks for. That is the risk the role carries; the
// day the policy closes it, this test says so.
func TestPoolClassPortalTokens(t *testing.T) {
	g, w := portalPools(t)
	c := g.client()
	for _, tt := range []struct {
		name, token string
		may         bool
	}{
		{"administrator", tokenAdmin, true},
		{"bound person with a portal token, the known gap", tokenBound, true},
		{"bound person, token with only the pool scope", tokenPoolOnly, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const name, made = "tokens.example.com", "tokens-made.example.com"
			pc := freshPool(t, w, name, everyNode)
			dropPoolAtEnd(t, made)
			for _, try := range []struct {
				what string
				err  error
			}{
				{"create", c.Create(ctx, tt.token, pools.NewPoolClass(made, realModel, everyNode))},
				{"patch", c.Patch(ctx, tt.token, name, []byte(someNodes))},
				{"delete", c.Delete(ctx, tt.token, name, metav1.Preconditions{UID: &pc.UID})},
			} {
				if tt.may && try.err != nil {
					t.Errorf("%s: %v, want done", try.what, try.err)
				}
				if !tt.may && refusedByPoolClassPolicy(try.err) != nil {
					t.Errorf("%s: %v, want refused by the policy", try.what, try.err)
				}
			}
			if err := g.list(t, tt.token); err != nil {
				t.Errorf("list: %v", err)
			}
		})
	}

	t.Run("bound person, own token", func(t *testing.T) {
		const name = "own-token.example.com"
		freshPool(t, w, name, everyNode)
		own := clientAs(t, boundUser)
		for what, err := range map[string]error{
			"create": own.Create(ctx, newPoolClass("own-token-made.example.com")),
			"patch":  mergePatch(own, name, someNodes),
			"delete": own.Delete(ctx, newPoolClass(name)),
		} {
			if err := refusedByPoolClassPolicy(err); err != nil {
				t.Errorf("%s: %v", what, err)
			}
		}
	})

	t.Run("nothing but the spec and the trail", func(t *testing.T) {
		const name = "fields.example.com"
		pc := freshPool(t, w, name, everyNode)
		for who, token := range map[string]string{"administrator": tokenAdmin, "bound person": tokenBound} {
			for what, patch := range map[string]string{
				"label":      `{"metadata":{"labels":{"example.com/a":"b"}}}`,
				"annotation": `{"metadata":{"annotations":{"example.com/a":"b"}}}`,
				"our hold":   `{"metadata":{"finalizers":["` + operator.PoolClassFinalizer + `"]}}`,
				"a hold":     `{"metadata":{"finalizers":["example.com/hold"]}}`,
				"owner":      `{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"Namespace","name":"default","uid":"00000000-0000-0000-0000-000000000001"}]}}`,
			} {
				if err := refusedByPoolClassPolicy(c.Patch(ctx, token, name, []byte(patch))); err != nil {
					t.Errorf("%s, %s: %v", who, what, err)
				}
			}
			for what, change := range map[string]func(*v1alpha1.GPUPoolClass){
				"label": func(pc *v1alpha1.GPUPoolClass) { pc.Labels = map[string]string{"example.com/a": "b"} },
				"hold":  func(pc *v1alpha1.GPUPoolClass) { pc.Finalizers = []string{operator.PoolClassFinalizer} },
			} {
				made := pools.NewPoolClass("fields-made.example.com", realModel, everyNode)
				change(made)
				if err := refusedByPoolClassPolicy(c.Create(ctx, token, made)); err != nil {
					t.Errorf("%s, create with a %s: %v", who, what, err)
				}
			}
			// The main resource drops a status: it answers, and nothing changes.
			if err := c.Patch(ctx, token, name, []byte(`{"status":{"observedGeneration":7}}`)); err != nil {
				t.Errorf("%s, a status on the main resource: %v", who, err)
			}
		}
		if now := classNow(t, name); now.ResourceVersion != pc.ResourceVersion {
			t.Errorf("the pool was written: %+v", now)
		}
		status := client.RawPatch(types.MergePatchType, []byte(`{"status":{"observedGeneration":7}}`))
		if err := clientAs(t, boundUser, labelerScope, poolEditorScope).Status().Patch(ctx, newPoolClass(name), status); !apierrors.IsForbidden(err) {
			t.Errorf("the status by the bound person: %v, want refused", err)
		}
	})
}

// TestPoolClassWriter: the writer's rules hold on a real API server, with its
// own conflicts, generations and deletions.
func TestPoolClassWriter(t *testing.T) {
	g, w := portalPools(t)
	change := func(token string, seen *v1alpha1.GPUPoolClass, to v1alpha1.PoolClassNodes) func() error {
		return func() error { return w.ChangeNodes(ctx, token, confirmedPool(seen), to, changedNote, noCheck) }
	}
	remove := func(seen *v1alpha1.GPUPoolClass) func() error {
		return func() error { return w.Delete(ctx, tokenAdmin, confirmedPool(seen), noCheck) }
	}

	t.Run("create", func(t *testing.T) {
		const name = "create.example.com"
		pc := freshPool(t, w, name, theNodes("node-b", "node-a"))
		if got := poolNodesNow(t, name); got != "node-a node-b" || pc.Generation != 1 || len(pc.Labels) != 0 {
			t.Errorf("created: nodes %q, generation %d, labels %v", got, pc.Generation, pc.Labels)
		}
		if !strings.Contains(pc.Annotations[portalTrail], "Pool created") {
			t.Errorf("trail %q", pc.Annotations[portalTrail])
		}
		other := portal.PoolNote{By: "other", What: "Pool created"}
		if err := w.Create(ctx, tokenAdmin2, pools.NewPoolClass(name, realModel, theNodes("node-a", "node-b")), other); !errors.Is(err, portal.ErrPoolAsWanted) {
			t.Errorf("the same pool again: %v", err)
		}
		if err := w.Create(ctx, tokenAdmin2, pools.NewPoolClass(name, "NVIDIA L4", everyNode), other); !errors.Is(err, portal.ErrPoolExists) {
			t.Errorf("another pool of the name: %v", err)
		}
		if err := w.Create(ctx, tokenAdmin, pools.NewPoolClass("no-node.example.com", realModel, theNodes()), other); !apierrors.IsInvalid(err) {
			t.Errorf("no node chosen: %v, want refused by the kind", err)
		}
	})

	t.Run("nodes both ways", func(t *testing.T) {
		const name = "both-ways.example.com"
		freshPool(t, w, name, everyNode)
		for _, to := range []v1alpha1.PoolClassNodes{theNodes("node-a", "node-b"), theNodes("node-b"), everyNode, theNodes("node-c")} {
			if err := change(tokenAdmin, classNow(t, name), to)(); err != nil {
				t.Errorf("to %+v: %v", to, err)
			}
			pc := classNow(t, name)
			if !pools.SameNodes(v1alpha1.PoolClassNodes{AllNodes: pc.Spec.AllNodes, Nodes: pc.Spec.Nodes}, to) {
				t.Errorf("nodes %+v, want %+v", pc.Spec, to)
			}
			if want := fmt.Sprintf(`"generation":%d}]`, pc.Generation); !strings.HasSuffix(pc.Annotations[portalTrail], want) {
				t.Errorf("the trail does not end with generation %d: %s", pc.Generation, pc.Annotations[portalTrail])
			}
		}
		if err := change(tokenAdmin, classNow(t, name), theNodes())(); !apierrors.IsInvalid(err) {
			t.Errorf("no node chosen: %v, want refused by the kind", err)
		}
	})

	// A looks at the pool; something happens before A's write, or while it is
	// on its way.
	for name, tt := range map[string]struct {
		happens func(t *testing.T, name string)
		want    error
		left    string
	}{
		"other nodes": {func(t *testing.T, name string) {
			if err := mergePatch(admin, name, `{"spec":{"allNodes":null,"nodes":["node-z"]}}`); err != nil {
				t.Error(err)
			}
		}, portal.ErrPoolChanged, "node-z"},
		"deleted and made again": {func(t *testing.T, name string) {
			if err := errors.Join(admin.Delete(ctx, newPoolClass(name)), admin.Create(ctx, newPoolClass(name))); err != nil {
				t.Error(err)
			}
		}, portal.ErrPoolChanged, "every node"},
		"being deleted": {func(t *testing.T, name string) {
			holdPool(t, name)
			if err := admin.Delete(ctx, newPoolClass(name)); err != nil {
				t.Error(err)
			}
		}, portal.ErrPoolBeingDeleted, "every node"},
		"gone": {func(t *testing.T, name string) {
			if err := admin.Delete(ctx, newPoolClass(name)); err != nil {
				t.Error(err)
			}
		}, portal.ErrPoolGone, "gone"},
	} {
		slug := strings.ReplaceAll(name, " ", "-")
		for op, run := range map[string]func(*v1alpha1.GPUPoolClass) func() error{
			"change": func(seen *v1alpha1.GPUPoolClass) func() error { return change(tokenAdmin, seen, theNodes("node-a")) },
			"delete": remove,
		} {
			t.Run(name+" before the "+op, func(t *testing.T) {
				pool := slug + "-before-" + op + ".example.com"
				seen := freshPool(t, w, pool, everyNode)
				tt.happens(t, pool)
				if sent, err := g.during(nil, run(seen)); !errors.Is(err, tt.want) || sent != 0 {
					t.Errorf("%v after %d writes, want %v and none", err, sent, tt.want)
				}
				if got := poolNodesNow(t, pool); got != tt.left {
					t.Errorf("left: %s, want %s", got, tt.left)
				}
			})
			t.Run(name+" during the "+op, func(t *testing.T) {
				pool := slug + "-during-" + op + ".example.com"
				seen := freshPool(t, w, pool, everyNode)
				sent, err := g.during(func(n int) fault {
					if n == 1 {
						tt.happens(t, pool)
					}
					return passOn
				}, run(seen))
				if !errors.Is(err, tt.want) || sent != 1 {
					t.Errorf("%v after %d writes, want %v after one", err, sent, tt.want)
				}
				if got := poolNodesNow(t, pool); got != tt.left {
					t.Errorf("left: %s, want %s", got, tt.left)
				}
			})
		}
	}

	t.Run("the status moves", func(t *testing.T) {
		for op, tt := range map[string]struct {
			run  func(*v1alpha1.GPUPoolClass) func() error
			left string
		}{
			"change": {func(seen *v1alpha1.GPUPoolClass) func() error { return change(tokenAdmin, seen, theNodes("node-a")) }, "node-a"},
			"delete": {remove, "gone"},
		} {
			for times, want := range map[int]error{1: nil, 2: nil, 9: portal.ErrPoolMoving} {
				pool := fmt.Sprintf("status-%s-%d.example.com", op, times)
				seen := freshPool(t, w, pool, everyNode)
				sent, err := g.during(func(n int) fault {
					if n <= times {
						moveStatus(t, pool, n)
					}
					return passOn
				}, tt.run(seen))
				left := tt.left
				if want != nil {
					left = "every node"
				}
				if got := poolNodesNow(t, pool); !errors.Is(err, want) || sent != min(times+1, 3) || got != left {
					t.Errorf("%s, moved %d times: %v after %d writes, left %s; want %v, left %s", op, times, err, sent, got, want, left)
				}
			}
		}
	})

	t.Run("answers lost", func(t *testing.T) {
		for how, f := range map[string]fault{"answer": loseAnswer, "request": loseRequest} {
			want := map[fault]error{loseRequest: portal.ErrPoolNotConfirmed}[f]
			for op, prepare := range map[string]func(name string) func() error{
				"create": func(name string) func() error {
					dropPoolAtEnd(t, name)
					return func() error {
						return w.Create(ctx, tokenAdmin, pools.NewPoolClass(name, realModel, everyNode), changedNote)
					}
				},
				"change": func(name string) func() error {
					return change(tokenAdmin, freshPool(t, w, name, everyNode), theNodes("node-a"))
				},
				"delete": func(name string) func() error { return remove(freshPool(t, w, name, everyNode)) },
				"delete of a held pool": func(name string) func() error {
					freshPool(t, w, name, everyNode)
					holdPool(t, name)
					return remove(classNow(t, name))
				},
			} {
				do := prepare("lost-" + how + "-" + strings.ReplaceAll(op, " ", "-") + ".example.com")
				if sent, err := g.during(func(int) fault { return f }, do); !errors.Is(err, want) || sent != 1 {
					t.Errorf("%s lost, %s: %v after %d writes, want %v after one", how, op, err, sent, want)
				}
			}
		}
	})

	t.Run("two administrators at once", func(t *testing.T) {
		both := func(a, b func() error) (errA, errB error) {
			var wg sync.WaitGroup
			wg.Go(func() { errA = a() })
			wg.Go(func() { errB = b() })
			wg.Wait()
			return errA, errB
		}
		for i := range 10 {
			name := fmt.Sprintf("two-%d.example.com", i)
			dropPoolAtEnd(t, name)
			create := func(token, by, node string) func() error {
				return func() error {
					return w.Create(ctx, token, pools.NewPoolClass(name, realModel, theNodes(node)), portal.PoolNote{By: by, What: "Pool created"})
				}
			}
			a, b := both(create(tokenAdmin, "a", "node-a"), create(tokenAdmin2, "b", "node-b"))
			if (a == nil) == (b == nil) || !errors.Is(errors.Join(a, b), portal.ErrPoolExists) {
				t.Errorf("create: %v and %v, want one done and the other told", a, b)
			}
			seen := classNow(t, name)
			a, b = both(change(tokenAdmin, seen, theNodes("node-c")), change(tokenAdmin2, seen, theNodes("node-d")))
			if (a == nil) == (b == nil) || !errors.Is(errors.Join(a, b), portal.ErrPoolChanged) {
				t.Errorf("change: %v and %v, want one done and the other told", a, b)
			}
			want := "node-d"
			if a == nil {
				want = "node-c"
			}
			if got := poolNodesNow(t, name); got != want {
				t.Errorf("nodes %s, want %s, those of the change that was called done", got, want)
			}
		}
	})
}

// TestPoolProposer: the portal's reads against a real API server give the judge
// what the operator gives it. An object that is not there is told by the API
// server's own answer: the OpenGPUaaS first, then the policy and its binding.
func TestPoolProposer(t *testing.T) {
	identitiesForPoolClasses(t)
	judgeRig(t)
	rec.Kube = rec.Kube.(installedKube).Kube // no OpenGPUaaS for the operator either; judgeRig puts it back
	g := newTokenGateway(t)
	cfg := &rest.Config{Host: g.url}
	p := portal.NewPoolProposer(portal.UserPoolClassLister(cfg), portal.UserInstallObjectClient(cfg), admin, inventory.Options{})

	const name = "proposed.example.com"
	got, err := p.Propose(ctx, tokenAdmin, pools.PoolCandidate{Name: name, Model: realModel, Nodes: everyNode})
	if err != nil {
		t.Fatal(err)
	}
	createdPoolClass(t, name)
	judge(t)
	cond := meta.FindStatusCondition(judged(t, name).Status.Conditions, operator.ConditionPoolAccepted)
	if cond == nil || got.Verdict.Reason != operator.ReasonPoolWaitingForInstall || cond.Reason != got.Verdict.Reason || cond.Message != got.Verdict.Message {
		t.Errorf("proposed: %+v\noperator: %+v", got.Verdict, cond)
	}

	change := pools.PoolCandidate{UID: judged(t, name).UID, Name: name, Nodes: theNodes("judge-node")}
	loseProtection(t)
	if got, err := p.Propose(ctx, tokenAdmin, change); err != nil || got.Verdict.Reason != operator.ReasonPoolNamesLost {
		t.Errorf("without the policy: %+v, %v", got.Verdict, err)
	}

	// Refused, or unknown to the API server: no verdict.
	for _, token := range []string{tokenPoolOnly, "unknown"} {
		var none *pools.NoVerdictError
		if got, err := p.Propose(ctx, token, change); !errors.As(err, &none) || got.Verdict.Reason != "" {
			t.Errorf("token %s: %+v, %v", token, got.Verdict, err)
		}
	}
	settleJudge(t)
}
