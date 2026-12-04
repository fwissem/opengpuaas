package portal

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// fakeReader lists namespaces, honouring the label selector.
type fakeReader struct {
	mu         sync.Mutex
	namespaces []corev1.Namespace
	err        error
	lists      int
}

func (f *fakeReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("not implemented")
}

func (f *fakeReader) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	if f.err != nil {
		return f.err
	}
	o := (&client.ListOptions{}).ApplyOptions(opts)
	if pl, ok := list.(*metav1.PartialObjectMetadataList); ok {
		if pl.GroupVersionKind().Kind != "NamespaceList" {
			return errors.New("unexpected metadata list type")
		}
		pl.Items = nil
		for _, ns := range f.namespaces {
			if o.LabelSelector == nil || o.LabelSelector.Matches(labelSet(ns.Labels)) {
				pl.Items = append(pl.Items, metav1.PartialObjectMetadata{ObjectMeta: *ns.ObjectMeta.DeepCopy()})
			}
		}
		return nil
	}
	nl, ok := list.(*corev1.NamespaceList)
	if !ok {
		return errors.New("unexpected list type")
	}
	nl.Items = nil
	for _, ns := range f.namespaces {
		if o.LabelSelector == nil || o.LabelSelector.Matches(labelSet(ns.Labels)) {
			nl.Items = append(nl.Items, ns)
		}
	}
	return nil
}

type labelSet map[string]string

func (l labelSet) Has(k string) bool   { _, ok := l[k]; return ok }
func (l labelSet) Get(k string) string { return l[k] }
func (l labelSet) Lookup(k string) (string, bool) {
	v, ok := l[k]
	return v, ok
}

func namespace(name string, labels map[string]string) corev1.Namespace {
	return corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

// rule is one permission granted by fakeSAR to subject: a user name, or
// "group:" and a group name.
type rule struct {
	subject, verb, group, resource, subresource, namespace string
}

// fakeSAR grants the listed rules and denies the rest, matching the
// review's user and each of its groups; failNamespaces answer with an
// error.
type fakeSAR struct {
	mu             sync.Mutex
	rules          []rule
	failNamespaces []string
	calls          int
	// reviews are the resource attributes asked, in order.
	reviews []authorizationv1.ResourceAttributes
	// named are rules that hold for one object name only.
	named []namedRule
}

// namedRule is a rule on the object name only.
type namedRule struct {
	rule
	name string
}

// grantNamed adds a rule for one object name.
func (f *fakeSAR) grantNamed(r rule, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.named = append(f.named, namedRule{r, name})
}

// count returns how many reviews of verb on gpureservations named name in
// ns were made.
func (f *fakeSAR) countReviews(verb, ns, name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, ra := range f.reviews {
		if ra.Verb == verb && ra.Group == auth.APIGroup && ra.Resource == "gpureservations" && ra.Namespace == ns && ra.Name == name {
			n++
		}
	}
	return n
}

// revoke removes a rule.
func (f *fakeSAR) revoke(r rule) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = slices.DeleteFunc(f.rules, func(x rule) bool { return x == r })
}

// asked reports whether a review of verb on gpureservations named name in ns
// was made.
func (f *fakeSAR) asked(verb, ns, name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.reviews, func(ra authorizationv1.ResourceAttributes) bool {
		return ra.Verb == verb && ra.Group == auth.APIGroup && ra.Resource == "gpureservations" && ra.Namespace == ns && ra.Name == name
	})
}

func (f *fakeSAR) Create(_ context.Context, sar *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	ra := sar.Spec.ResourceAttributes
	if slices.Contains(f.failNamespaces, ra.Namespace) {
		return nil, errors.New("api unavailable")
	}
	subjects := []string{sar.Spec.User}
	for _, g := range sar.Spec.Groups {
		subjects = append(subjects, "group:"+g)
	}
	f.reviews = append(f.reviews, *ra)
	out := sar.DeepCopy()
	for _, s := range subjects {
		r := rule{s, ra.Verb, ra.Group, ra.Resource, ra.Subresource, ra.Namespace}
		if slices.Contains(f.rules, r) || (ra.Name != "" && slices.Contains(f.named, namedRule{r, ra.Name})) {
			out.Status.Allowed = true
		}
	}
	return out, nil
}

func (f *fakeSAR) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

var (
	// defaultKeys are the team label keys of deploy/base: the default team key,
	// organisations off.
	defaultKeys KeysFunc = func(context.Context) (teams.Keys, error) { return teams.Keys{Team: teams.DefaultTeamKey}, nil }
	alice                = auth.Identity{User: "alice", Groups: []string{"team-b-devs", "system:authenticated"}}
)

// fixture is a cluster with three namespaces with a team (team-a, team-b,
// team-c, each its own team), one whose team label is empty (other) and one
// without it (plain); alice may create pods in team-b
// through her group team-b-devs and
// list pods in team-c herself; the group portal-admins holds the admin
// marker. As the aggregated edit and view roles give them, team-b-devs may
// create, patch, delete, get and list GPUReservations in team-b, and alice list
// them in team-c.
func fixture() (*fakeReader, *fakeSAR) {
	reader := &fakeReader{namespaces: []corev1.Namespace{
		namespace("team-c", teamed("team-c")),
		namespace("team-b", teamed("team-b")),
		namespace("team-a", teamed("team-a")),
		namespace("other", map[string]string{teams.DefaultTeamKey: ""}),
		namespace("plain", nil),
	}}
	sar := &fakeSAR{rules: []rule{
		{"group:team-b-devs", "create", "", "pods", "", "team-b"},
		{"alice", "list", "", "pods", "", "team-c"},
		{"alice", "create", "", "pods", "", "other"},
		{"group:portal-admins", auth.AdminVerb, auth.APIGroup, "gpureservations", "admin", ""},
		{"group:team-b-devs", "create", auth.APIGroup, "gpureservations", "", "team-b"},
		{"group:team-b-devs", "patch", auth.APIGroup, "gpureservations", "", "team-b"},
		{"group:team-b-devs", "update", auth.APIGroup, "gpureservations", "", "team-b"},
		{"group:team-b-devs", "delete", auth.APIGroup, "gpureservations", "", "team-b"},
		{"group:team-b-devs", "list", auth.APIGroup, "gpureservations", "", "team-b"},
		{"group:team-b-devs", "get", auth.APIGroup, "gpureservations", "", "team-b"},
		{"alice", "list", auth.APIGroup, "gpureservations", "", "team-c"},
		{"alice", "create", auth.APIGroup, "gpureservations", "", "other"},
	}}
	return reader, sar
}

// Tokens known to fakeTokens.
const (
	tokenAlice   = "sha256~alice-0123456789"
	tokenRoot    = "sha256~root-0123456789"
	tokenMallory = "sha256~mallory-0123456789"
)

// fakeTokens resolves the test tokens; err makes every review fail and
// revoked tokens are no longer authenticated.
type fakeTokens struct {
	mu      sync.Mutex
	err     error
	revoked map[string]bool
	calls   int
}

func (f *fakeTokens) Create(_ context.Context, tr *authenticationv1.TokenReview, _ metav1.CreateOptions) (*authenticationv1.TokenReview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	users := map[string]authenticationv1.UserInfo{
		tokenAlice:   {Username: alice.User, Groups: alice.Groups},
		tokenRoot:    {Username: "root", Groups: []string{"portal-admins", "system:authenticated"}},
		tokenMallory: {Username: "mallory", Groups: []string{"system:authenticated"}},
	}
	// tokenAlice-<n> are further tokens of alice (other logins).
	if strings.HasPrefix(tr.Spec.Token, tokenAlice+"-") {
		users[tr.Spec.Token] = users[tokenAlice]
	}
	out := tr.DeepCopy()
	if u, ok := users[tr.Spec.Token]; ok && !f.revoked[tr.Spec.Token] {
		out.Status.Authenticated = true
		out.Status.User = u
	}
	return out, nil
}

// teamed are the labels of a namespace in team, under the default key, at
// the first service level.
func teamed(team string) map[string]string {
	return map[string]string{teams.DefaultTeamKey: team, teams.DefaultLevelKey: "default"}
}
