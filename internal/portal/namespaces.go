package portal

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/sysns"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// ErrIncomplete is returned, wrapped, when a namespace listing could not
// check every namespace: an access review failed or the time ran out.
var ErrIncomplete = errors.New("namespace listing incomplete")

// Namespace is a namespace that the user has access to.
type Namespace struct {
	Name string `json:"name"`
	// Writable tells whether the user may create pods there, and so request
	// a GPU for it.
	Writable bool `json:"writable"`
	// NoTeam tells that the namespace has no team (the team label key absent
	// or empty): it is listed but cannot get GPUs (decision 44).
	NoTeam bool `json:"noTeam,omitempty"`
}

// MaxReviewedNamespaces caps the access reviews of one listing: every
// namespace with a team is reviewed, then the namespaces without one, by
// name, until the cap (decision 44); the listing says when it cut them.
const MaxReviewedNamespaces = 100

// Listing is a user's namespaces, whether the cap cut the ones without a
// team, and the team label keys the listing was made under, which the team
// view must resolve its teams with: they can differ from the keys read now
// when the listing is served from the cache while the keys cannot be read.
type Listing struct {
	Namespaces []Namespace
	Capped     bool
	Keys       teams.Keys
}

// listing is what the cache keeps of one listing.
type listing struct {
	namespaces []Namespace
	capped     bool
}

func (l listing) clone() listing {
	return listing{namespaces: slices.Clone(l.namespaces), capped: l.capped}
}

// Namespaces finds the namespaces of a user: the namespaces in which the
// user may create pods (writable) or, failing that, list pods (read only),
// those with a team (the team label key in force set, not empty) and, up to
// MaxReviewedNamespaces reviews in all, those without one outside the system
// namespaces (decision 44). Namespaces the user has no access to are left
// out, so their names are not disclosed.
//
// Every state-changing route must use UserNamespacesFresh, which reads no
// cache, so that a right revoked a moment ago no longer counts.
type Namespaces struct {
	reader  client.Reader
	checker *auth.Checker
	keys    KeysFunc
	// lastKeys are the keys last read, to serve a cached listing while the
	// keys cannot be read.
	lastKeys    atomic.Pointer[teams.Keys]
	concurrency int
	timeout     time.Duration
	cache       *auth.Cache[listing]
	flight      singleflight.Group
	// beforeFlight, nil in production, runs between the cache miss and the
	// start of the shared listing; tests set it before the first call only.
	beforeFlight func()
	// labelled is the namespaces with the team label key as the last listing
	// read them, for TeamNamespaces.
	labelled atomic.Pointer[labelledNamespaces]
	ttl      time.Duration
	now      func() time.Time
}

// NewNamespaces returns a namespace finder that lists namespaces through
// reader, keeps those with a team under the keys in force (read on every
// call by keys; nil: NewServer gives it the server's), runs at most concurrency
// access reviews at once, bounds one listing by timeout, and caches each
// user's answer for ttl (clock now, time.Now when nil).
func NewNamespaces(reader client.Reader, checker *auth.Checker, keys KeysFunc, concurrency int, ttl, timeout time.Duration, now func() time.Time) *Namespaces {
	if now == nil {
		now = time.Now
	}
	if concurrency < 1 {
		concurrency = 1
	}
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	return &Namespaces{
		reader:      reader,
		checker:     checker,
		keys:        keys,
		concurrency: concurrency,
		timeout:     timeout,
		cache:       auth.NewCache[listing](ttl, auth.DefaultCacheSize, now),
		ttl:         ttl,
		now:         now,
	}
}

// UserNamespaces returns the user's namespaces sorted by name, from the
// cache when it has them. When an access review fails or ctx ends, it
// returns an error wrapping ErrIncomplete and caches nothing.
func (n *Namespaces) UserNamespaces(ctx context.Context, id auth.Identity) ([]Namespace, error) {
	l, err := n.get(ctx, id, false)
	return l.Namespaces, err
}

// UserListing is UserNamespaces with whether the cap cut the namespaces
// without a team and the team label keys the listing was made under.
func (n *Namespaces) UserListing(ctx context.Context, id auth.Identity) (Listing, error) {
	return n.get(ctx, id, false)
}

// Cached is the listing kept for id under the keys last read, without
// starting one: ok is false when none is kept. For a reader that must never
// fill the cache (the portal's version poll).
func (n *Namespaces) Cached(id auth.Identity) (Listing, bool) {
	keys := n.lastKeys.Load()
	if keys == nil {
		return Listing{}, false
	}
	l, ok := n.cache.Get(keys.Team + "\x00" + id.Key())
	if !ok {
		return Listing{}, false
	}
	l = l.clone()
	return Listing{Namespaces: l.namespaces, Capped: l.capped, Keys: *keys}, true
}

// UserNamespacesFresh is UserNamespaces without reading any cache, its own
// or the checker's; the answer is still stored.
func (n *Namespaces) UserNamespacesFresh(ctx context.Context, id auth.Identity) ([]Namespace, error) {
	l, err := n.get(ctx, id, true)
	return l.Namespaces, err
}

// get returns the listing and the keys it was made under.
func (n *Namespaces) get(ctx context.Context, id auth.Identity, fresh bool) (Listing, error) {
	if err := ctx.Err(); err != nil {
		return Listing{}, fmt.Errorf("%w: %w", ErrIncomplete, err)
	}
	if n.keys == nil {
		return Listing{}, fmt.Errorf("%w: no team label keys (a finder made without keys and not given the server's)", ErrIncomplete)
	}
	found := func(l listing, keys teams.Keys) Listing {
		l = l.clone()
		return Listing{Namespaces: l.namespaces, Capped: l.capped, Keys: keys}
	}
	// The cache and the shared listing are per team key: a key change is a
	// new listing.
	keys, err := n.keys(ctx)
	if err != nil {
		// A key read that fails does not hide the listing cached under the
		// keys last read; that listing expires with the cache.
		if last := n.lastKeys.Load(); last != nil && !fresh {
			if l, ok := n.cache.Get(last.Team + "\x00" + id.Key()); ok {
				return found(l, *last), nil
			}
		}
		return Listing{}, fmt.Errorf("%w: %w", ErrIncomplete, err)
	}
	n.lastKeys.Store(&keys)
	key := keys.Team + "\x00" + id.Key()
	flightKey := "cached\x00" + key
	if fresh {
		flightKey = "fresh\x00" + key
	} else if l, ok := n.cache.Get(key); ok {
		return found(l, keys), nil
	}
	// The shared listing runs detached from the first caller's
	// cancellation, under its own timeout; each caller waits on its own ctx.
	if n.beforeFlight != nil {
		n.beforeFlight()
	}
	ch := n.flight.DoChan(flightKey, func() (any, error) {
		// Look again: see Authenticator.authenticate in internal/auth/identity.go.
		if !fresh {
			if l, ok := n.cache.Get(key); ok {
				return l, nil
			}
		}
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), n.timeout)
		defer cancel()
		return n.find(fctx, id, keys, key, fresh)
	})
	select {
	case r := <-ch:
		if r.Err != nil {
			return Listing{}, r.Err
		}
		return found(r.Val.(listing), keys), nil
	case <-ctx.Done():
		return Listing{}, fmt.Errorf("%w: %w", ErrIncomplete, ctx.Err())
	}
}

func (n *Namespaces) find(ctx context.Context, id auth.Identity, keys teams.Keys, key string, fresh bool) (listing, error) {
	// Every namespace, read once: the ones with the key are kept for
	// TeamNamespaces; the ones with a team are all reviewed, then the ones
	// without (the key absent or empty) outside the system namespaces, by
	// name, up to the cap (decision 44).
	list := namespaceMetadata()
	if err := n.reader.List(ctx, list); err != nil {
		return listing{}, fmt.Errorf("list namespaces: %w", err)
	}
	var labelled []metav1.PartialObjectMetadata
	var teamed, unteamed []string
	for i := range list.Items {
		item := &list.Items[i]
		if _, ok := item.Labels[keys.Team]; ok {
			labelled = append(labelled, *item)
		}
		switch {
		case keys.TeamOf(item.Labels) != "":
			teamed = append(teamed, item.Name)
		case !sysns.IsSystem(item.Name):
			unteamed = append(unteamed, item.Name)
		}
	}
	n.storeLabelled(keys, labelled)
	slices.Sort(teamed)
	slices.Sort(unteamed)
	budget := max(MaxReviewedNamespaces-len(teamed), 0)
	capped := len(unteamed) > budget
	if capped {
		unteamed = unteamed[:budget]
	}
	names := slices.Concat(teamed, unteamed)
	firstUnteamed := len(teamed)

	can := n.checker.Can
	if fresh {
		can = n.checker.CanFresh
	}
	type answer struct {
		visible, writable bool
		err               error
	}
	answers := make([]answer, len(names))
	sem := make(chan struct{}, n.concurrency)
	var wg sync.WaitGroup
	var stopped error
launch:
	for i, ns := range names {
		if err := ctx.Err(); err != nil {
			stopped = err
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			stopped = ctx.Err()
			break launch
		}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			write, err := can(ctx, id, "create", "", "pods", ns, "")
			if err != nil {
				answers[i].err = err
				return
			}
			if write {
				answers[i] = answer{visible: true, writable: true}
				return
			}
			read, err := can(ctx, id, "list", "", "pods", ns, "")
			answers[i] = answer{visible: read, err: err}
		}()
	}
	wg.Wait()
	if stopped != nil {
		return listing{}, fmt.Errorf("%w: %w", ErrIncomplete, stopped)
	}

	result := listing{namespaces: []Namespace{}, capped: capped}
	for i, a := range answers {
		if a.err != nil {
			return listing{}, fmt.Errorf("%w: namespace %s: %w", ErrIncomplete, names[i], a.err)
		}
		if a.visible {
			result.namespaces = append(result.namespaces, Namespace{Name: names[i], Writable: a.writable, NoTeam: i >= firstUnteamed})
		}
	}
	slices.SortFunc(result.namespaces, func(a, b Namespace) int { return strings.Compare(a.Name, b.Name) })
	n.cache.Set(key, result)
	return result, nil
}

// labelledNamespaces is the metadata of the namespaces that carry the team
// label key, read at one time under one key.
type labelledNamespaces struct {
	key   string
	metas []metav1.ObjectMeta
	at    time.Time
}

func (n *Namespaces) storeLabelled(keys teams.Keys, items []metav1.PartialObjectMetadata) []metav1.ObjectMeta {
	metas := objectMetas(items)
	n.labelled.Store(&labelledNamespaces{key: keys.Team, metas: metas, at: n.now()})
	return metas
}

// freshLabelled returns the snapshot's metadata when it is of this key and younger
// than the cache TTL.
func (n *Namespaces) freshLabelled(keys teams.Keys) ([]metav1.ObjectMeta, bool) {
	l := n.labelled.Load()
	if l == nil || l.key != keys.Team {
		return nil, false
	}
	age := n.now().Sub(l.at)
	return l.metas, age >= 0 && age < n.ttl
}

// TeamNamespaces returns the metadata of the namespaces that carry the team
// label key, as the last listing read them when that was less than the cache
// TTL ago under the same key, else listed (and kept; callers share one list
// per key). It is what the teammates view joins; the slice is shared and must
// not be changed.
func (n *Namespaces) TeamNamespaces(ctx context.Context, keys teams.Keys) ([]metav1.ObjectMeta, error) {
	if metas, ok := n.freshLabelled(keys); ok {
		return metas, nil
	}
	ch := n.flight.DoChan("labelled\x00"+keys.Team, func() (any, error) {
		// Look again: see get.
		if metas, ok := n.freshLabelled(keys); ok {
			return metas, nil
		}
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), n.timeout)
		defer cancel()
		list := namespaceMetadata()
		if err := n.reader.List(fctx, list, client.HasLabels{keys.Team}); err != nil {
			return nil, fmt.Errorf("list namespaces: %w", err)
		}
		return n.storeLabelled(keys, list.Items), nil
	})
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.([]metav1.ObjectMeta), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// namespaceMetadata is an empty list of the namespaces' metadata: a list
// that carries labels and names and none of the rest of each namespace.
func namespaceMetadata() *metav1.PartialObjectMetadataList {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("NamespaceList"))
	return list
}

// objectMetas is the metadata of the items of a namespace metadata list.
func objectMetas(items []metav1.PartialObjectMetadata) []metav1.ObjectMeta {
	metas := make([]metav1.ObjectMeta, len(items))
	for i := range items {
		metas[i] = items[i].ObjectMeta
	}
	return metas
}
