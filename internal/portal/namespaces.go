package portal

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

// Namespace is an opted-in namespace the user has access to.
type Namespace struct {
	Name string `json:"name"`
	// Writable tells whether the user may create pods there, and so request
	// a GPU for it.
	Writable bool `json:"writable"`
}

// Namespaces finds the namespaces of a user: the opted-in namespaces in
// which the user may create pods (writable) or, failing that, list pods
// (read only). Opted-in namespaces the user has no access to are left out,
// so their names are not disclosed.
type Namespaces struct {
	reader      client.Reader
	checker     *auth.Checker
	label       string
	concurrency int
	cache       *auth.Cache[[]Namespace]
	flight      singleflight.Group
}

// NewNamespaces returns a namespace finder that lists namespaces through
// reader, keeps those labelled label=OptInValue, runs at most concurrency
// access reviews at once, and caches each user's answer for ttl (clock now,
// time.Now when nil).
func NewNamespaces(reader client.Reader, checker *auth.Checker, label string, concurrency int, ttl time.Duration, now func() time.Time) *Namespaces {
	if concurrency < 1 {
		concurrency = 1
	}
	return &Namespaces{
		reader:      reader,
		checker:     checker,
		label:       label,
		concurrency: concurrency,
		cache:       auth.NewCache[[]Namespace](ttl, auth.DefaultCacheSize, now),
	}
}

// UserNamespaces returns the user's namespaces sorted by name. An access
// review that fails counts as denied; the answer is then not cached, so the
// next request asks again.
func (n *Namespaces) UserNamespaces(ctx context.Context, id auth.Identity) ([]Namespace, error) {
	key := id.Key()
	if list, ok := n.cache.Get(key); ok {
		return slices.Clone(list), nil
	}
	v, err, _ := n.flight.Do(key, func() (any, error) {
		return n.find(ctx, id, key)
	})
	if err != nil {
		return nil, err
	}
	return slices.Clone(v.([]Namespace)), nil
}

func (n *Namespaces) find(ctx context.Context, id auth.Identity, key string) ([]Namespace, error) {
	var list corev1.NamespaceList
	if err := n.reader.List(ctx, &list, client.MatchingLabels{n.label: OptInValue}); err != nil {
		return nil, fmt.Errorf("list namespaces: %w", err)
	}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		// The selector already filters; checking again guards against a
		// reader that ignores it.
		if list.Items[i].Labels[n.label] == OptInValue {
			names = append(names, list.Items[i].Name)
		}
	}
	slices.Sort(names)

	type answer struct {
		visible, writable, failed bool
	}
	answers := make([]answer, len(names))
	sem := make(chan struct{}, n.concurrency)
	var wg sync.WaitGroup
	for i, ns := range names {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			write, err := n.checker.CanCreatePods(ctx, id, ns)
			if err != nil {
				answers[i].failed = true
			}
			if write {
				answers[i] = answer{visible: true, writable: true}
				return
			}
			read, err := n.checker.Can(ctx, id, "list", "", "pods", ns, "")
			if err != nil {
				answers[i].failed = true
			}
			answers[i].visible = read
		}()
	}
	wg.Wait()

	result := []Namespace{}
	failed := false
	for i, a := range answers {
		failed = failed || a.failed
		if a.visible {
			result = append(result, Namespace{Name: names[i], Writable: a.writable})
		}
	}
	if !failed {
		n.cache.Set(key, result)
	}
	return result, nil
}
