//go:build !e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

// fakeCluster keeps objects as an API server does: a uid for each new one, a
// resourceVersion for each write, the two preconditions, and merge patches.
type fakeCluster struct {
	objs   map[string]map[string]any
	n      int
	writes []string
	lost   int    // this many answers to writes are lost, the writes made
	before func() // runs once, before the next write
	after  func() // runs once, after a write whose answer is lost
}

var errLostAnswer = errors.New("the connection was lost")

func (c *fakeCluster) GroupVersionKindFor(obj runtime.Object) (schema.GroupVersionKind, error) {
	return apiutil.GVKForObject(obj, clientgoscheme.Scheme)
}

func (c *fakeCluster) key(obj client.Object) string {
	gvk, err := c.GroupVersionKindFor(obj)
	if err != nil {
		panic(err)
	}
	return gvk.Kind + "/" + obj.GetNamespace() + "/" + obj.GetName()
}

func (c *fakeCluster) answer(name string) error {
	c.writes = append(c.writes, name)
	if c.lost > 0 {
		c.lost--
		if f := c.after; f != nil {
			c.after = nil
			f()
		}
		return errLostAnswer
	}
	return nil
}

func (c *fakeCluster) interfere() {
	if f := c.before; f != nil {
		c.before = nil
		f()
	}
}

// put stores an object as somebody else would; an existing one gets a new
// resourceVersion, a new one also a uid.
func (c *fakeCluster) put(key string, o map[string]any) {
	c.n++
	u := unstructured.Unstructured{Object: o}
	u.SetResourceVersion(strconv.Itoa(c.n))
	if u.GetUID() == "" {
		u.SetUID(types.UID("uid-" + strconv.Itoa(c.n)))
	}
	if c.objs == nil {
		c.objs = map[string]map[string]any{}
	}
	c.objs[key] = o
}

func (c *fakeCluster) load(key string, into client.Object) error {
	raw, err := json.Marshal(c.objs[key])
	if err != nil {
		return err
	}
	if u, ok := into.(*unstructured.Unstructured); ok {
		u.Object = nil
		return utiljson.Unmarshal(raw, &u.Object)
	}
	return json.Unmarshal(raw, into)
}

func (c *fakeCluster) Get(_ context.Context, k client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	gvk, err := c.GroupVersionKindFor(obj)
	if err != nil {
		return err
	}
	key := gvk.Kind + "/" + k.Namespace + "/" + k.Name
	if c.objs[key] == nil {
		return apierrors.NewNotFound(schema.GroupResource{Resource: gvk.Kind}, k.Name)
	}
	return c.load(key, obj)
}

func (c *fakeCluster) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	c.interfere()
	key := c.key(obj)
	if c.objs[key] != nil {
		return apierrors.NewAlreadyExists(schema.GroupResource{}, obj.GetName())
	}
	gvk, _ := c.GroupVersionKindFor(obj)
	obj.GetObjectKind().SetGroupVersionKind(gvk)
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	var o map[string]any
	if err := utiljson.Unmarshal(raw, &o); err != nil {
		return err
	}
	c.put(key, o)
	if err := c.answer("create " + key); err != nil {
		return err
	}
	return c.load(key, obj)
}

func (c *fakeCluster) Delete(_ context.Context, obj client.Object, opts ...client.DeleteOption) error {
	c.interfere()
	key := c.key(obj)
	if c.objs[key] == nil {
		return apierrors.NewNotFound(schema.GroupResource{}, obj.GetName())
	}
	o := (&client.DeleteOptions{}).ApplyOptions(opts)
	live := unstructured.Unstructured{Object: c.objs[key]}
	if o.Preconditions == nil || o.Preconditions.UID == nil {
		return errors.New("a delete without the uid")
	}
	if *o.Preconditions.UID != live.GetUID() {
		return apierrors.NewConflict(schema.GroupResource{}, obj.GetName(), errors.New("the uid"))
	}
	delete(c.objs, key)
	return c.answer("delete " + key)
}

func (c *fakeCluster) Patch(_ context.Context, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
	c.interfere()
	key := c.key(obj)
	raw, err := patch.Data(obj)
	if err != nil {
		return err
	}
	var p map[string]any
	if err := utiljson.Unmarshal(raw, &p); err != nil {
		return err
	}
	live := unstructured.Unstructured{Object: c.objs[key]}
	if rv, _, _ := unstructured.NestedString(p, "metadata", "resourceVersion"); rv != live.GetResourceVersion() {
		return apierrors.NewConflict(schema.GroupResource{}, obj.GetName(), errors.New("the resourceVersion"))
	}
	c.put(key, mergeJSON(c.objs[key], p))
	if err := c.answer("patch " + key); err != nil {
		return err
	}
	return c.load(key, obj)
}

// ends keeps what a test would run at its end, last first.
type ends []func() error

func (e *ends) add(f func() error) { *e = append(*e, f) }

func (e *ends) run() error {
	var errs []error
	for _, f := range slices.Backward(*e) {
		errs = append(errs, f())
	}
	return errors.Join(errs...)
}

func configMap(name string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name}, Data: data}
}

const settingsKey = "ConfigMap/ns/settings"

func clusterWith(name string, labels map[string]any, data map[string]any) *fakeCluster {
	c := &fakeCluster{}
	c.put("ConfigMap/ns/"+name, map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"namespace": "ns", "name": name, "labels": labels}, "data": data})
	return c
}

func TestCreateOwned(t *testing.T) {
	tests := []struct {
		name    string
		cluster *fakeCluster
		then    func(c *fakeCluster) // after the objects were made
		err     error                // of the creation
		endErr  error
		left    []string // the objects after the end
		writes  int
	}{
		{name: "made and taken away", cluster: &fakeCluster{}, writes: 4},
		{name: "the second exists: nothing is written", cluster: clusterWith("two", nil, nil), err: errNotOurs, left: []string{"ConfigMap/ns/two"}},
		{name: "one of an interrupted run exists: nothing is written", cluster: clusterWith("one", map[string]any{runLabel: "ANOTHER"}, nil), err: errNotOurs, left: []string{"ConfigMap/ns/one"}},
		{name: "the answer to the first creation is lost", cluster: &fakeCluster{lost: 1}, err: errLostAnswer, writes: 2},
		{name: "somebody makes the first one meanwhile", cluster: func() *fakeCluster {
			c := &fakeCluster{}
			c.before = func() { c.put("ConfigMap/ns/one", configMapJSON("one", nil)) }
			return c
		}(), err: apierrors.NewAlreadyExists(schema.GroupResource{}, "one"), endErr: errNotOurs, left: []string{"ConfigMap/ns/one"}},
		{name: "one was replaced", cluster: &fakeCluster{}, then: func(c *fakeCluster) {
			c.put("ConfigMap/ns/one", configMapJSON("one", nil))
		}, endErr: errNotOurs, left: []string{"ConfigMap/ns/one"}, writes: 3},
		{name: "one was replaced by another with the run's label", cluster: &fakeCluster{}, then: func(c *fakeCluster) {
			c.put("ConfigMap/ns/one", mergeJSON(configMapJSON("one", nil), map[string]any{"metadata": map[string]any{"labels": map[string]any{runLabel: runMark}}}))
		}, endErr: errNotOurs, left: []string{"ConfigMap/ns/one"}, writes: 3},
		{name: "one is replaced between the last look and the deletion", cluster: &fakeCluster{}, then: func(c *fakeCluster) {
			c.before = func() { c.put("ConfigMap/ns/two", configMapJSON("two", nil)) }
		}, endErr: errNotOurs, left: []string{"ConfigMap/ns/two"}, writes: 3},
		{name: "the answer to a deletion is lost", cluster: &fakeCluster{}, then: func(c *fakeCluster) { c.lost = 1 }, writes: 4},
		{name: "one is gone already", cluster: &fakeCluster{}, then: func(c *fakeCluster) { delete(c.objs, "ConfigMap/ns/one") }, writes: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var end ends
				err := createOwned(t.Context(), tt.cluster, end.add, configMap("one", nil), configMap("two", nil))
				if (err == nil) != (tt.err == nil) || tt.err != nil && !errors.Is(err, tt.err) && !strings.Contains(err.Error(), tt.err.Error()) {
					t.Errorf("made with %v, want %v", err, tt.err)
				}
				if tt.then != nil {
					tt.then(tt.cluster)
				}
				if err := end.run(); !errors.Is(err, tt.endErr) {
					t.Errorf("ended with %v, want %v", err, tt.endErr)
				}
				if left := slices.Sorted(maps.Keys(tt.cluster.objs)); !slices.Equal(left, tt.left) {
					t.Errorf("left %v, want %v", left, tt.left)
				}
				if len(tt.cluster.writes) != tt.writes {
					t.Errorf("writes %v, want %d", tt.cluster.writes, tt.writes)
				}
			})
		})
	}
}

func configMapJSON(name string, data map[string]any) map[string]any {
	return map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"namespace": "ns", "name": name}, "data": data}
}

// TestOwnedObjectIsMarkedFirst: the label is on the object that is created, beside
// its own labels, and what deletes it is registered before.
func TestOwnedObjectIsMarkedFirst(t *testing.T) {
	c, registered := &fakeCluster{}, false
	obj := configMap("one", nil)
	obj.Labels = map[string]string{"mine": "true"}
	c.before = func() {
		if !registered {
			t.Error("created before its deletion was registered")
		}
	}
	if err := createOwned(t.Context(), c, func(func() error) { registered = true }, obj); err != nil {
		t.Fatal(err)
	}
	live := unstructured.Unstructured{Object: c.objs["ConfigMap/ns/one"]}
	if got := live.GetLabels(); !maps.Equal(got, map[string]string{"mine": "true", runLabel: runMark}) {
		t.Errorf("labels %v", got)
	}
}

func TestChangeShared(t *testing.T) {
	set := func(c *fakeCluster, key string, v any) {
		c.put(settingsKey, mergeJSON(c.objs[settingsKey], map[string]any{"data": map[string]any{key: v}}))
	}
	replace := func(c *fakeCluster) { c.put(settingsKey, configMapJSON("settings", map[string]any{"a": "new"})) }
	end := func(c *fakeCluster) {
		c.put(settingsKey, mergeJSON(c.objs[settingsKey], map[string]any{"metadata": map[string]any{"deletionTimestamp": "2027-01-02T12:00:00Z"}}))
	}
	old := map[string]any{"a": "old", "other": "1"}
	tests := []struct {
		name   string
		uid    types.UID      // of the object that the run knows
		patch  map[string]any // of data
		lost   int
		before func(c *fakeCluster) // just before the write
		then   func(c *fakeCluster) // after it
		always bool
		ending bool // from the start
		err    error
		endErr error
		want   map[string]any // the data after the end
	}{
		{name: "put back", patch: map[string]any{"a": "new"}, want: old},
		{name: "a new key goes again", patch: map[string]any{"b": "new"}, want: old},
		{name: "a removed key comes back", patch: map[string]any{"a": nil}, want: old},
		{name: "the same value", patch: map[string]any{"a": "old"}, want: old},
		{name: "the answer is lost", patch: map[string]any{"a": "new"}, lost: 1, want: old},
		{name: "another key changed meanwhile stays", patch: map[string]any{"a": "new"},
			before: func(c *fakeCluster) { set(c, "other", "2") }, then: func(c *fakeCluster) { set(c, "third", "3") },
			want: map[string]any{"a": "old", "other": "2", "third": "3"}},
		{name: "the key changed before the write", patch: map[string]any{"a": "new"}, before: func(c *fakeCluster) { set(c, "a", "theirs") },
			err: errNotOurs, endErr: errNotOurs, want: map[string]any{"a": "theirs", "other": "1"}},
		{name: "the key changed later", patch: map[string]any{"a": "new"}, then: func(c *fakeCluster) { set(c, "a", "theirs") },
			endErr: errNotOurs, want: map[string]any{"a": "theirs", "other": "1"}},
		{name: "the key changed later on the simulated cluster", patch: map[string]any{"a": "new"}, always: true,
			then: func(c *fakeCluster) { set(c, "a", "ours too") }, want: old},
		{name: "already put back", patch: map[string]any{"a": "new"}, then: func(c *fakeCluster) { set(c, "a", "old") }, want: old},
		{name: "replaced before the write", patch: map[string]any{"a": "new"}, before: replace, err: errNotOurs, endErr: errNotOurs, want: map[string]any{"a": "new"}},
		{name: "replaced later with the same value", patch: map[string]any{"a": "new"}, then: replace, endErr: errNotOurs, want: map[string]any{"a": "new"}},
		{name: "the one of the start of the run", uid: "uid-1", patch: map[string]any{"a": "new"}, want: old},
		{name: "replaced since the start of the run", uid: "uid-0", patch: map[string]any{"a": "new"}, err: errNotOurs, want: old},
		{name: "being deleted", patch: map[string]any{"a": "new"}, ending: true, err: errNotOurs, want: old},
		{name: "being deleted just before the write", patch: map[string]any{"a": "new"}, before: end, err: errNotOurs, want: old},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := clusterWith("settings", nil, maps.Clone(old))
				c.lost = tt.lost
				if tt.ending {
					end(c)
				}
				if tt.before != nil {
					c.before = func() { tt.before(c) }
				}
				var end ends
				settings := configMap("settings", nil)
				settings.UID = tt.uid
				err := changeShared(c, end.add, settings, tt.always, func(*unstructured.Unstructured) map[string]any {
					return map[string]any{"data": tt.patch}
				})
				if !errors.Is(err, tt.err) {
					t.Errorf("changed with %v, want %v", err, tt.err)
				}
				if tt.err == nil && tt.patch["a"] == "new" && c.objs[settingsKey]["data"].(map[string]any)["a"] != "new" {
					t.Errorf("the change was not made: %v", c.objs[settingsKey])
				}
				if tt.then != nil {
					tt.then(c)
				}
				if err := end.run(); !errors.Is(err, tt.endErr) {
					t.Errorf("ended with %v, want %v", err, tt.endErr)
				}
				if got := c.objs[settingsKey]["data"]; !reflect.DeepEqual(got, tt.want) {
					t.Errorf("data %v, want %v", got, tt.want)
				}
			})
		})
	}
}

// TestChangeSame: only the object that was read, as it was asked for, is changed; one
// that took its name, or that somebody changed meanwhile, is never written.
func TestChangeSame(t *testing.T) {
	const key = "Deployment/ns/one"
	deployment := func() map[string]any {
		return map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"namespace": "ns", "name": "one", "generation": int64(1)}, "spec": map[string]any{"replicas": int64(1)}}
	}
	edit := func(patch map[string]any) func(c *fakeCluster) {
		return func(c *fakeCluster) { c.put(key, mergeJSON(c.objs[key], patch)) }
	}
	replace := func(c *fakeCluster) { c.put(key, deployment()) }
	ending := edit(map[string]any{"metadata": map[string]any{"deletionTimestamp": "2027-01-02T12:00:00Z"}})
	asAsked := map[string]any{"replicas": int64(3)}
	pause := edit(map[string]any{"metadata": map[string]any{"generation": int64(2)}, "spec": map[string]any{"paused": true}})
	for _, tt := range []struct {
		name         string
		then, before func(c *fakeCluster) // after the read, and just before the write
		lost         int
		after        func(c *fakeCluster) // after the write without an answer
		writes       int
		err          error
	}{
		{name: "as it was read", writes: 1},
		{name: "as it is asked for already", then: edit(map[string]any{"spec": asAsked})},
		{name: "only its status changed", before: edit(map[string]any{"status": map[string]any{"replicas": int64(1)}}), writes: 1},
		{name: "the answer is lost", lost: 1, writes: 1},
		{name: "the answer is lost, and the change counts as a new spec", lost: 1, after: edit(map[string]any{"metadata": map[string]any{"generation": int64(2)}}), writes: 1},
		{name: "the answer is lost, and somebody changes the rest of the spec", lost: 1, after: pause, writes: 1, err: errNotOurs},
		{name: "the answer is lost, and it is being deleted", lost: 1, after: ending, writes: 1, err: errNotOurs},
		{name: "the answer is lost, and it is replaced", lost: 1, after: replace, writes: 1, err: errNotOurs},
		{name: "replaced", then: replace, err: errNotOurs},
		{name: "replaced just before the write", before: replace, err: errNotOurs},
		{name: "changed", then: pause, err: errNotOurs},
		{name: "changed just before the write", before: pause, err: errNotOurs},
		{name: "changed to what is asked for, with the rest of the spec", then: func(c *fakeCluster) { pause(c); edit(map[string]any{"spec": asAsked})(c) }, err: errNotOurs},
		{name: "changed by somebody to just what is asked for", then: edit(map[string]any{"metadata": map[string]any{"generation": int64(2)}, "spec": asAsked}), err: errNotOurs},
		{name: "being deleted", then: ending, err: errNotOurs},
		{name: "being deleted, as it is asked for", then: func(c *fakeCluster) { edit(map[string]any{"spec": asAsked})(c); ending(c) }, err: errNotOurs},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := &fakeCluster{lost: tt.lost}
				c.put(key, deployment())
				var obj appsv1.Deployment
				if err := c.Get(t.Context(), client.ObjectKey{Namespace: "ns", Name: "one"}, &obj); err != nil {
					t.Fatal(err)
				}
				if tt.then != nil {
					tt.then(c)
				}
				if tt.before != nil {
					c.before = func() { tt.before(c) }
				}
				if tt.after != nil {
					c.after = func() { tt.after(c) }
				}
				err := changeSame(c, &obj, map[string]any{"spec": map[string]any{"replicas": 3}})
				if !errors.Is(err, tt.err) || len(c.writes) != tt.writes {
					t.Errorf("%v, writes %v, want %v and %d", err, c.writes, tt.err, tt.writes)
				}
				if replicas, _, _ := unstructured.NestedInt64(c.objs[key], "spec", "replicas"); tt.err == nil && replicas != 3 {
					t.Errorf("replicas %d", replicas)
				}
				if tt.err == nil && ptr.Deref(obj.Spec.Replicas, 0) != 3 {
					t.Errorf("the answer is %+v", obj.Spec)
				}
			})
		})
	}
	if c := clusterWith("settings", nil, nil); !errors.Is(changeSame(c, configMap("settings", nil), map[string]any{"data": nil}), errNotOurs) || len(c.writes) > 0 {
		t.Errorf("an object that was never read: writes %v", c.writes)
	}
}

// TestOneObjectToTheEnd: from its creation to its deletion only the object that the run
// made is read, changed and deleted. One that took its name is none of that.
func TestOneObjectToTheEnd(t *testing.T) {
	const key = "ConfigMap/ns/one"
	replace := func(c *fakeCluster) { c.put(key, configMapJSON("one", map[string]any{"of": "another"})) }
	for _, tt := range []struct {
		name          string
		first, second func(c *fakeCluster) // after the creation, and after the early release
		readErr       error
		endErrs       [2]error // of the early release and of the cleanup
		left          bool
	}{
		{name: "itself"},
		{name: "replaced before the first read", first: replace, readErr: errNotOurs, endErrs: [2]error{errNotOurs, errNotOurs}, left: true},
		{name: "replaced after the early release", second: replace, endErrs: [2]error{nil, errNotOurs}, left: true},
		{name: "being deleted", first: func(c *fakeCluster) {
			c.put(key, mergeJSON(c.objs[key], map[string]any{"metadata": map[string]any{"deletionTimestamp": "2027-01-02T12:00:00Z"}}))
		}, readErr: errNotOurs},
		{name: "gone", first: func(c *fakeCluster) { delete(c.objs, key) }, readErr: apierrors.NewNotFound(schema.GroupResource{Resource: "ConfigMap"}, "one")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, obj := &fakeCluster{}, configMap("one", nil)
				if err := c.Create(t.Context(), obj); err != nil || obj.UID == "" {
					t.Fatalf("%v, uid %q", err, obj.UID)
				}
				step := func(f func(c *fakeCluster)) {
					if f != nil {
						f(c)
					}
				}
				step(tt.first)
				err := same(c, obj).stays(t.Context(), &corev1.ConfigMap{})
				if (err == nil) != (tt.readErr == nil) || err != nil && !errors.Is(err, tt.readErr) && !(apierrors.IsNotFound(err) && apierrors.IsNotFound(tt.readErr)) {
					t.Errorf("read: %v, want %v", err, tt.readErr)
				}
				early := deleteSame(c, obj)
				step(tt.second)
				if end := deleteSame(c, obj); !errors.Is(early, tt.endErrs[0]) || !errors.Is(end, tt.endErrs[1]) {
					t.Errorf("released with %v, cleaned up with %v, want %v", early, end, tt.endErrs)
				}
				if data := c.objs[key]["data"]; (c.objs[key] != nil) != tt.left || tt.left && !reflect.DeepEqual(data, map[string]any{"of": "another"}) {
					t.Errorf("left %v, want the other one %v", c.objs[key], tt.left)
				}
			})
		})
	}
	if c := clusterWith("settings", nil, nil); !errors.Is(deleteSame(c, configMap("settings", nil)), errNotOurs) || c.objs[settingsKey] == nil {
		t.Error("an object without a uid stands for any")
	}
}

// TestChangeSharedRefusesWithoutWrite: an object that is absent, or that has not
// what the suite changes, is refused and nothing is written.
func TestChangeSharedRefusesWithoutWrite(t *testing.T) {
	for name, c := range map[string]*fakeCluster{"absent": {}, "without it": clusterWith("settings", nil, nil)} {
		t.Run(name, func(t *testing.T) {
			var end ends
			err := changeShared(c, end.add, configMap("settings", nil), false, func(*unstructured.Unstructured) map[string]any { return nil })
			if err == nil || len(c.writes) > 0 || len(end) > 0 {
				t.Errorf("%v, writes %v, %d for the end; want an error and neither", err, c.writes, len(end))
			}
		})
	}
}

// TestLabelsOfOthersStay: a label beside the suite's is not removed with it, when
// the object had no labels before.
func TestLabelsOfOthersStay(t *testing.T) {
	c := clusterWith("settings", nil, nil)
	label := func(key string) map[string]any {
		return map[string]any{"metadata": map[string]any{"labels": map[string]any{key: "true"}}}
	}
	var end ends
	if err := changeShared(c, end.add, configMap("settings", nil), false, func(*unstructured.Unstructured) map[string]any { return label("ours") }); err != nil {
		t.Fatal(err)
	}
	c.put(settingsKey, mergeJSON(c.objs[settingsKey], label("theirs")))
	if err := end.run(); err != nil {
		t.Fatal(err)
	}
	live := unstructured.Unstructured{Object: c.objs[settingsKey]}
	if got := live.GetLabels(); !maps.Equal(got, map[string]string{"theirs": "true"}) {
		t.Errorf("labels %v, want only theirs", got)
	}
}

func TestKeepShared(t *testing.T) {
	parts := func(live *unstructured.Unstructured) map[string]any {
		return map[string]any{"data": live.Object["data"]}
	}
	change := func(c *fakeCluster) {
		c.put(settingsKey, mergeJSON(c.objs[settingsKey], map[string]any{"data": map[string]any{"a": nil, "b": "new", "deep": map[string]any{"x": "2", "y": "3"}}}))
	}
	old := map[string]any{"a": "old", "deep": map[string]any{"x": "1", "z": "0"}}
	tests := []struct {
		name string
		then func(c *fakeCluster)
		ours error
		err  error
		back bool
	}{
		{name: "nothing changed", then: func(*fakeCluster) {}, ours: errors.New("not asked"), back: true},
		{name: "put back at every depth", then: change, back: true},
		{name: "somebody else changed it", then: change, ours: errors.New("theirs"), err: errNotOurs},
		{name: "replaced", then: func(c *fakeCluster) { c.put(settingsKey, configMapJSON("settings", nil)) }, err: errNotOurs},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := clusterWith("settings", nil, mergeJSON(nil, old))
				var end ends
				if err := keepShared(c, end.add, configMap("settings", nil), parts, func(_, _ *unstructured.Unstructured) error { return tt.ours }); err != nil {
					t.Fatal(err)
				}
				tt.then(c)
				if err := end.run(); !errors.Is(err, tt.err) {
					t.Errorf("ended with %v, want %v", err, tt.err)
				}
				if got := c.objs[settingsKey]["data"]; reflect.DeepEqual(got, old) != tt.back {
					t.Errorf("data %v, put back %v", got, tt.back)
				}
			})
		})
	}
}

// TestKeepSharedWantsTheOneOfTheStart: another one of its name, or one that is being
// deleted, is refused before the product changes it for the suite.
func TestKeepSharedWantsTheOneOfTheStart(t *testing.T) {
	for _, tt := range []struct {
		name   string
		uid    types.UID
		ending bool
		err    error
	}{
		{name: "the one of the start", uid: "uid-1"},
		{name: "replaced since", uid: "uid-0", err: errNotOurs},
		{name: "being deleted", uid: "uid-1", ending: true, err: errNotOurs},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := clusterWith("settings", nil, map[string]any{"a": "old"})
			if tt.ending {
				c.put(settingsKey, mergeJSON(c.objs[settingsKey], map[string]any{"metadata": map[string]any{"deletionTimestamp": "2027-01-02T12:00:00Z"}}))
			}
			settings := configMap("settings", nil)
			settings.UID = tt.uid
			if err := stillThere(c, settings, &corev1.ConfigMap{}); !errors.Is(err, tt.err) {
				t.Errorf("still there: %v, want %v", err, tt.err)
			}
			var end ends
			err := keepShared(c, end.add, settings, nil, nil)
			if !errors.Is(err, tt.err) || (len(end) == 1) != (tt.err == nil) || len(c.writes) != 0 {
				t.Errorf("%v with %d ends and the writes %v, want %v", err, len(end), c.writes, tt.err)
			}
		})
	}
}

func TestOnlyWriters(t *testing.T) {
	at := func(second int64) *metav1.Time { return &metav1.Time{Time: time.Unix(second, 0)} }
	entry := func(manager, sub string, when *metav1.Time) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{Manager: manager, Operation: metav1.ManagedFieldsOperationUpdate, Subresource: sub, Time: when}
	}
	before := &metav1.ObjectMeta{ManagedFields: []metav1.ManagedFieldsEntry{entry("operator", "", at(10)), entry("controller", "status", at(10))}}
	tests := []struct {
		name string
		add  []metav1.ManagedFieldsEntry
		ok   bool
	}{
		{name: "nobody", add: before.ManagedFields, ok: true},
		{name: "the portal, and the controller its status", add: []metav1.ManagedFieldsEntry{entry("operator", "", at(10)), entry("portal", "", at(20)), entry("controller", "status", at(30))}, ok: true},
		{name: "somebody new", add: []metav1.ManagedFieldsEntry{entry("operator", "", at(10)), entry("kubectl-edit", "", at(20))}},
		{name: "one of before, again", add: []metav1.ManagedFieldsEntry{entry("operator", "", at(20))}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := onlyWriters(&metav1.ObjectMeta{ManagedFields: tt.add}, before, "portal"); (err == nil) != tt.ok {
				t.Errorf("%v, want none: %v", err, tt.ok)
			}
		})
	}
}

func TestTrailOnlyOf(t *testing.T) {
	entry := func(by, at string) string { return `{"at":"` + at + `","by":"` + by + `","what":"price"}` }
	ours := func(user string) bool { return user == "tester" }
	old := "[" + entry("owner", "1") + "]"
	for _, tt := range []struct {
		name, raw string
		ok        bool
	}{
		{"none", "", true},
		{"ours beside the old one", "[" + entry("owner", "1") + "," + entry("tester", "2") + "]", true},
		{"a new one of somebody else", "[" + entry("tester", "2") + "," + entry("owner", "3") + "]", false},
		{"no trail", "x", false},
	} {
		if err := trailOnlyOf(tt.raw, old, ours); (err == nil) != tt.ok {
			t.Errorf("%s: %v, want none: %v", tt.name, err, tt.ok)
		}
	}
}

// TestGrantable: the script runs only on the administrators' binding of the start of the
// run, or on one that the run made where there was none.
func TestGrantable(t *testing.T) {
	binding := func(uid types.UID, users ...string) *rbacv1.ClusterRoleBinding {
		b := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: adminBinding, UID: uid, Labels: map[string]string{"app.kubernetes.io/part-of": "opengpuaas"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: adminRole},
		}
		for _, u := range users {
			b.Subjects = append(b.Subjects, rbacv1.Subject{Kind: rbacv1.UserKind, Name: u})
		}
		return b
	}
	with := func(b *rbacv1.ClusterRoleBinding, change func(b *rbacv1.ClusterRoleBinding)) *rbacv1.ClusterRoleBinding {
		change(b)
		return b
	}
	ending := func(b *rbacv1.ClusterRoleBinding) { b.DeletionTimestamp = ptr.To(metav1.Now()) }
	role := func(b *rbacv1.ClusterRoleBinding) { b.RoleRef.Name = "view" }
	label := func(b *rbacv1.ClusterRoleBinding) { b.Labels["app.kubernetes.io/part-of"] = "other" }
	none, one, going := &cardState{}, &cardState{}, &cardState{}
	one.keep(binding("1", "owner"))
	going.keep(with(binding("1", "owner"), ending))
	for _, tt := range []struct {
		name  string
		start *cardState
		live  *rbacv1.ClusterRoleBinding
		made  types.UID
		ok    bool
	}{
		{"the one of the start", one, binding("1", "owner"), "", true},
		{"the one of the start, a second grant", one, binding("1", "owner", "tester-2"), "", true},
		{"none, and none at the start", none, nil, "", true},
		{"a second grant on the one that the first made", none, binding("2", "tester-2"), "2", true},
		{"the one that was made went with its last subject", none, nil, "2", true},
		{"another one came after that", none, binding("3", "tester-2"), "2", false},
		{"one that came later", none, binding("2", "owner"), "", false},
		{"one without a uid", none, binding("", "owner"), "", false},
		{"replaced, with the same subjects", one, binding("2", "owner"), "", false},
		{"the one of the start is gone", one, nil, "", false},
		{"being deleted", one, with(binding("1", "owner"), ending), "", false},
		{"being deleted at the start, and now gone", going, nil, "", false},
		{"being deleted at the start, and now another one", going, binding("2", "owner"), "", false},
		{"another role", one, with(binding("1", "owner"), role), "", false},
		{"another label", one, with(binding("1", "owner"), label), "", false},
		{"no label", none, with(binding("2", "tester-2"), func(b *rbacv1.ClusterRoleBinding) { b.Labels = nil }), "2", false},
		{"it names the user already", one, binding("1", "owner", "tester"), "", false},
		{"it names nobody", one, binding("1"), "", false},
	} {
		if err := tt.start.grantable(tt.live, tt.made, "tester"); (err == nil) != tt.ok || err != nil && !errors.Is(err, errNotOurs) {
			t.Errorf("%s: %v, want none: %v", tt.name, err, tt.ok)
		}
	}

	script, err := os.ReadFile("../../scripts/grant-admin.sh")
	if err != nil || !strings.Contains(string(script), `echo "added $kind $name to $binding"`) {
		t.Errorf("grant-admin.sh does not say what it added any more: %v", err)
	}
	const added = "+ oc adm policy\nadded User tester to opengpuaas-admins\n"
	for _, tt := range []struct {
		name, out string
		live      *rbacv1.ClusterRoleBinding
		want      bool
	}{
		{"the script says so", added, binding("2", "tester"), true},
		{"and then failed at the label", added + "could not label", with(binding("2", "tester"), label), true},
		{"no answer to the script", "could not add User tester", binding("2", "tester"), false},
		{"another user", "added User tester-2 to opengpuaas-admins\n", binding("2", "tester"), false},
		{"made by somebody else meanwhile", added, binding("2", "owner", "tester"), false},
		{"being deleted", added, with(binding("2", "tester"), ending), false},
		{"none", added, nil, false},
	} {
		if got := madeByGrant(tt.out, tt.live, "tester"); got != tt.want {
			t.Errorf("made by the grant, %s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

// secondRead is a fakeCluster where something happens just before the second read.
type secondRead struct {
	*fakeCluster
	reads int
	noUID bool // the first read has no uid
	then  func()
}

func (c *secondRead) Get(ctx context.Context, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c.reads++; c.reads == 2 && c.then != nil {
		c.then()
	}
	err := c.fakeCluster.Get(ctx, k, obj, opts...)
	if c.reads == 1 && c.noUID {
		obj.SetUID("")
	}
	return err
}

// TestChangeMade: the object that was judged to be the run's own is the one that is
// changed and put back, and none that took its name between the two reads.
func TestChangeMade(t *testing.T) {
	ours, theirs := map[string]any{runLabel: runMark}, map[string]any{runLabel: "another run"}
	old, asked := map[string]any{"a": "old"}, map[string]any{"a": "new"}
	for _, tt := range []struct {
		name     string
		labels   map[string]any // nil: there is none
		fake     bool           // the simulated driver
		replaced bool
		noUID    bool // in the first read
		ending   bool
		there    bool
		writes   int // with what puts it back
		err      error
	}{
		{name: "the run's own", labels: ours, there: true, writes: 2},
		{name: "replaced between the two reads", labels: ours, replaced: true, there: true, err: errNotOurs},
		{name: "read without a uid, then replaced", labels: ours, noUID: true, replaced: true, there: true, err: errNotOurs},
		{name: "being deleted", labels: ours, ending: true, there: true, err: errNotOurs},
		{name: "another run's", labels: theirs, there: true, err: errNotOurs},
		{name: "another run's, simulated", labels: theirs, fake: true, there: true, writes: 2},
		{name: "none"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &secondRead{fakeCluster: &fakeCluster{}, noUID: tt.noUID}
			if tt.labels != nil {
				c.fakeCluster = clusterWith("settings", tt.labels, maps.Clone(old))
			}
			if tt.ending {
				c.put(settingsKey, mergeJSON(c.objs[settingsKey], map[string]any{"metadata": map[string]any{"deletionTimestamp": "2027-01-02T12:00:00Z"}}))
			}
			if tt.replaced {
				c.then = func() {
					c.put(settingsKey, mergeJSON(c.objs[settingsKey], map[string]any{"metadata": map[string]any{"uid": "uid-new"}}))
				}
			}
			var end ends
			there, err := changeMade(c, end.add, configMap("settings", nil), !tt.fake, map[string]any{"data": asked})
			if there != tt.there || !errors.Is(err, tt.err) {
				t.Errorf("there %v, %v, want %v, %v", there, err, tt.there, tt.err)
			}
			if tt.writes > 0 && !reflect.DeepEqual(c.objs[settingsKey]["data"], asked) {
				t.Errorf("the change was not made: %v", c.objs[settingsKey])
			}
			if err := end.run(); err != nil {
				t.Errorf("put back: %v", err)
			}
			if len(c.writes) != tt.writes || tt.there && !reflect.DeepEqual(c.objs[settingsKey]["data"], old) {
				t.Errorf("wrote %v, want %d writes and the old data: %v", c.writes, tt.writes, c.objs[settingsKey])
			}
		})
	}
}
