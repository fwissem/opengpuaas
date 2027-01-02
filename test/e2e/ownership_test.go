package e2e

// No build tag, as realcard_test.go: make test-unit checks this without a
// cluster (ownership_unit_test.go).
//
// What the suite makes or changes of a cluster that others use too. Which object is
// meant is settled once, by its uid from the creation, on a real card from the start of
// the run (cardState.identify), or from the first read (shared): each later read, change and deletion wants that one. An object is
// the run's own when it carries the run's mark, and is deleted only while it does,
// by its uid. A change of a shared object is put back only while the object is
// the same one and still says what the suite wrote. What puts it back is
// registered before the write: one whose answer was lost may have been made.

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// runLabel marks what a run made; its value is one of this process alone.
const runLabel = "opengpuaas.io/e2e-run"

var runMark = rand.Text()

// errNotOurs is an object that is not, or no longer, the run's: it stays as it is.
var errNotOurs = errors.New("not of this run, left as it is")

// ownClient is what these helpers need of a cluster.
type ownClient interface {
	Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error
	Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error
	Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error
	Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error
	GroupVersionKindFor(obj runtime.Object) (schema.GroupVersionKind, error)
}

// again tries for about a minute. What a second try cannot change ends it.
func again(try func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for {
		err := try(ctx)
		if err == nil || errors.Is(err, errNotOurs) || apierrors.IsNotFound(err) || apierrors.IsInvalid(err) ||
			apierrors.IsForbidden(err) || apierrors.IsBadRequest(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(2 * time.Second):
		}
	}
}

func named(gvk schema.GroupVersionKind, obj client.Object) string {
	return gvk.Kind + " " + client.ObjectKeyFromObject(obj).String()
}

// metaOf is the metadata of the live object, nil when there is none. It reads no
// content, so none of a Secret.
func metaOf(ctx context.Context, c ownClient, obj client.Object) (*metav1.PartialObjectMetadata, string, error) {
	gvk, err := c.GroupVersionKindFor(obj)
	if err != nil {
		return nil, "", err
	}
	live := &metav1.PartialObjectMetadata{}
	live.SetGroupVersionKind(gvk)
	err = c.Get(ctx, client.ObjectKeyFromObject(obj), live)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, named(gvk, obj), nil
	}
	return live, named(gvk, obj), err
}

// made reports whether this run made the object.
func made(o metav1.Object) bool { return o.GetLabels()[runLabel] == runMark }

// createOwned creates objs with the run's mark. When one of them exists already it
// writes nothing. atEnd gets what deletes each, before it is created.
func createOwned(ctx context.Context, c ownClient, atEnd func(func() error), objs ...client.Object) error {
	for _, obj := range objs {
		live, name, err := metaOf(ctx, c, obj)
		if err != nil {
			return fmt.Errorf("look for %s before it is made: %w", name, err)
		}
		if live != nil {
			return fmt.Errorf("%s exists already: %w", name, errNotOurs)
		}
	}
	for _, obj := range objs {
		labels := map[string]string{}
		maps.Copy(labels, obj.GetLabels())
		labels[runLabel] = runMark
		obj.SetLabels(labels)
		var uid types.UID // unknown while, or when, the creation has no answer
		ours := func(live metav1.Object) bool { return made(live) && (uid == "" || live.GetUID() == uid) }
		atEnd(func() error { return deleteIf(c, obj, ours) }) //nolint:contextcheck // the end of a test has its own time
		if err := c.Create(ctx, obj); err != nil {
			return fmt.Errorf("create %s: %w", obj.GetName(), err)
		}
		uid = obj.GetUID()
	}
	return nil
}

// deleteIf deletes the live object that ours accepts, and no other that takes its
// name meanwhile. One that is gone is no error.
func deleteIf(c ownClient, obj client.Object, ours func(metav1.Object) bool, opts ...client.DeleteOption) error {
	return again(func(ctx context.Context) error {
		live, name, err := metaOf(ctx, c, obj)
		if err != nil {
			return fmt.Errorf("read %s before it is deleted: %w", name, err)
		}
		if live == nil {
			return nil
		}
		if !ours(live) {
			return fmt.Errorf("delete %s: %w", name, errNotOurs)
		}
		err = c.Delete(ctx, live, append(slices.Clone(opts), client.Preconditions{UID: &live.UID})...)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete %s: %w", name, err)
		}
		return nil
	})
}

// deleteSame deletes the object that obj was made or read as, and no other of its
// name: without a uid that is none.
func deleteSame(c ownClient, obj client.Object) error {
	uid := obj.GetUID()
	return deleteIf(c, obj, func(live metav1.Object) bool { return uid != "" && live.GetUID() == uid })
}

// shared is one object of the cluster, whatever has its name later.
type shared struct {
	c    ownClient
	obj  client.Object
	name string
	uid  types.UID // of obj, or of the first read when obj has none
}

func same(c ownClient, obj client.Object) *shared { return &shared{c: c, obj: obj, uid: obj.GetUID()} }

// into reads the object as it is now: an error when another one has its name.
func (s *shared) into(ctx context.Context, live client.Object) error {
	gvk, err := s.c.GroupVersionKindFor(s.obj)
	if err != nil {
		return err
	}
	s.name = named(gvk, s.obj)
	live.GetObjectKind().SetGroupVersionKind(gvk)
	if err := s.c.Get(ctx, client.ObjectKeyFromObject(s.obj), live); err != nil {
		return fmt.Errorf("read %s: %w", s.name, err)
	}
	if s.uid = cmp.Or(s.uid, live.GetUID()); s.uid != live.GetUID() {
		return fmt.Errorf("%s was replaced by another one: %w", s.name, errNotOurs)
	}
	return nil
}

// stays is into for an object that is to stay: an error also when it is being deleted.
func (s *shared) stays(ctx context.Context, live client.Object) error {
	err := s.into(ctx, live)
	if err == nil && live.GetDeletionTimestamp() != nil {
		err = fmt.Errorf("%s is being deleted: %w", s.name, errNotOurs)
	}
	return err
}

// stillThere reads obj into live, and is an error unless it is the one that obj says, by
// its uid, and is to stay.
func stillThere(c ownClient, obj, live client.Object) error {
	return again(func(ctx context.Context) error { return same(c, obj).stays(ctx, live) })
}

// write sends the merge patch, which the API server refuses when anybody wrote
// since live was read. live is then the answer.
func (s *shared) write(ctx context.Context, live *unstructured.Unstructured, patch map[string]any, opts ...client.PatchOption) error {
	body, metadata := maps.Clone(patch), map[string]any{}
	if m, ok := patch["metadata"].(map[string]any); ok {
		maps.Copy(metadata, m)
	}
	metadata["resourceVersion"] = live.GetResourceVersion()
	body["metadata"] = metadata
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if err := s.c.Patch(ctx, live, client.RawPatch(types.MergePatchType, raw), opts...); err != nil {
		return fmt.Errorf("change %s: %w", s.name, err)
	}
	return nil
}

// plain is a patch as the API server reads it.
func plain(patch map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(patch)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, utiljson.Unmarshal(raw, &out)
}

// valuesAt is what live has where patch writes, nil where it has nothing: the
// patch that puts live back.
func valuesAt(live, patch map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range patch {
		now := live[k]
		inNow, isMap := now.(map[string]any)
		if inPatch, ok := v.(map[string]any); ok && (isMap || now == nil) {
			out[k] = valuesAt(inNow, inPatch)
		} else {
			out[k] = now
		}
	}
	return out
}

// mergeJSON is what the merge patch p makes of o.
func mergeJSON(o, p map[string]any) map[string]any {
	out := maps.Clone(o)
	if out == nil {
		out = map[string]any{}
	}
	for k, v := range p {
		old, _ := out[k].(map[string]any)
		if m, ok := v.(map[string]any); ok {
			out[k] = mergeJSON(old, m)
		} else if out[k] = v; v == nil {
			delete(out, k)
		}
	}
	return out
}

// changeSame sends the merge patch to the object that was read as obj: the one with its
// uid and generation, so the same spec, and not being deleted. The API server refuses it
// when anybody wrote since the last look, and each try looks again. Another generation is
// taken only when a write sent here had no answer and the whole spec is what it asked for.
// obj is then the answer.
func changeSame(c ownClient, obj client.Object, patch map[string]any, opts ...client.PatchOption) error {
	wrote, err := plain(patch)
	if err != nil {
		return err
	}
	s := same(c, obj)
	if s.uid == "" {
		return fmt.Errorf("%s was never read: %w", obj.GetName(), errNotOurs)
	}
	var asked any // the spec after a write that had no answer
	return again(func(ctx context.Context) error {
		live := &unstructured.Unstructured{}
		if err := s.stays(ctx, live); err != nil {
			return err
		}
		if live.GetGeneration() != obj.GetGeneration() {
			if asked == nil || !reflect.DeepEqual(live.Object["spec"], asked) {
				return fmt.Errorf("%s was changed by somebody else: %w", s.name, errNotOurs)
			}
		} else if !reflect.DeepEqual(valuesAt(live.Object, wrote), wrote) {
			want := mergeJSON(live.Object, wrote)["spec"]
			if err := s.write(ctx, live, wrote, opts...); err != nil {
				if !apierrors.IsConflict(err) {
					asked = want
				}
				return err
			}
		}
		return runtime.DefaultUnstructuredConverter.FromUnstructured(live.Object, obj)
	})
}

// changeShared sends the merge patch that change makes of the live object (nil
// when the object has not what the suite changes), and
// gives atEnd what puts the old values back. That leaves alone an object that was
// replaced since obj was read, when it has a uid, or since the first look, or that no
// longer says what was written here, unless always is set: for
// the simulated driver's cluster, and for an object that is the run's own. One that is
// being deleted is not changed.
func changeShared(c ownClient, atEnd func(func() error), obj client.Object, always bool, change func(live *unstructured.Unstructured) map[string]any) error {
	s := same(c, obj)
	var before, wrote map[string]any
	if err := again(func(ctx context.Context) (err error) {
		live := &unstructured.Unstructured{}
		if err := s.stays(ctx, live); err != nil {
			return err
		}
		patch := change(live)
		if patch == nil {
			return fmt.Errorf("%s has not what the suite changes: %w", s.name, errNotOurs)
		}
		if wrote, err = plain(patch); err != nil {
			return err
		}
		before = valuesAt(live.Object, wrote)
		return nil
	}); err != nil {
		return err
	}
	atEnd(func() error {
		return again(func(ctx context.Context) error {
			live := &unstructured.Unstructured{}
			if err := s.into(ctx, live); err != nil {
				return fmt.Errorf("put back %v: %w", before, err)
			}
			now := valuesAt(live.Object, wrote)
			if reflect.DeepEqual(now, before) {
				return nil
			}
			if !always && !reflect.DeepEqual(now, wrote) {
				return fmt.Errorf("%s was %v, the suite wrote %v and it is now %v: %w", s.name, before, wrote, now, errNotOurs)
			}
			return s.write(ctx, live, before)
		})
	})
	return again(func(ctx context.Context) error {
		live := &unstructured.Unstructured{}
		if err := s.stays(ctx, live); err != nil {
			return err
		}
		now := valuesAt(live.Object, wrote)
		if reflect.DeepEqual(now, wrote) {
			return nil // also when the answer to the write was lost
		}
		if !reflect.DeepEqual(now, before) {
			return fmt.Errorf("%s was %v and is %v before the suite wrote: %w", s.name, before, now, errNotOurs)
		}
		if err := s.write(ctx, live, wrote); err != nil {
			return err
		}
		wrote = valuesAt(live.Object, wrote) // as the API server keeps it
		return nil
	})
}

// changeMade changes obj until the end when it is there, and reports whether it is: with
// oursOnly, as on a real card, only one that this run made. It changes the one that it saw.
func changeMade(c ownClient, atEnd func(func() error), obj client.Object, oursOnly bool, patch map[string]any) (there bool, err error) {
	var live *metav1.PartialObjectMetadata
	name := ""
	if err := again(func(ctx context.Context) (err error) {
		live, name, err = metaOf(ctx, c, obj)
		return err
	}); err != nil {
		return false, err
	}
	if live == nil {
		return false, nil
	}
	if oursOnly && (!made(live) || live.UID == "" || live.DeletionTimestamp != nil) {
		return true, fmt.Errorf("%s is not of this run, has no uid or is being deleted: %w", name, errNotOurs)
	}
	obj.SetUID(live.UID)
	// Whoever changed the run's own object since, the portal for instance.
	return true, changeShared(c, atEnd, obj, true, func(*unstructured.Unstructured) map[string]any { return patch })
}

// undo is the merge patch that makes live what before was, at every depth.
func undo(live, before map[string]any) map[string]any {
	out := map[string]any{}
	for k := range live {
		if _, ok := before[k]; !ok {
			out[k] = nil
		}
	}
	for k, old := range before {
		now, same := live[k]
		inOld, ok := old.(map[string]any)
		inNow, isMap := now.(map[string]any)
		switch {
		case same && reflect.DeepEqual(now, old):
		case ok && isMap:
			out[k] = undo(inNow, inOld)
		default:
			out[k] = old
		}
	}
	return out
}

// keepShared gives atEnd what makes the parts of the object, which the product
// changes for the suite, what they were. ours judges the object before that, with
// the one of the start.
func keepShared(c ownClient, atEnd func(func() error), obj client.Object, parts func(live *unstructured.Unstructured) map[string]any, ours func(live, before *unstructured.Unstructured) error) error {
	s, before := same(c, obj), &unstructured.Unstructured{}
	if err := again(func(ctx context.Context) error { return s.stays(ctx, before) }); err != nil {
		return err
	}
	atEnd(func() error {
		return again(func(ctx context.Context) error {
			live := &unstructured.Unstructured{}
			if err := s.into(ctx, live); err != nil {
				return err
			}
			back := undo(parts(live), parts(before))
			if len(back) == 0 {
				return nil
			}
			if err := ours(live, before); err != nil {
				return fmt.Errorf("%s is not put back: %w: %w", s.name, errNotOurs, err)
			}
			return s.write(ctx, live, back)
		})
	})
	return nil
}

// onlyWriters is an error when anybody but the writers changed the object, its
// status aside, since before: the API server keeps the time of each one's last
// change.
func onlyWriters(live, before metav1.Object, writers ...string) error {
	type writer struct {
		manager, operation string
		at                 int64
	}
	writersOf := func(o metav1.Object) (out []writer) {
		for _, f := range o.GetManagedFields() {
			if f.Subresource == "" {
				w := writer{manager: f.Manager, operation: string(f.Operation)}
				if f.Time != nil {
					w.at = f.Time.Unix()
				}
				out = append(out, w)
			}
		}
		return out
	}
	known := writersOf(before)
	for _, w := range writersOf(live) {
		if !slices.Contains(writers, w.manager) && !slices.Contains(known, w) {
			return fmt.Errorf("%s changed it too, at %s", w.manager, time.Unix(w.at, 0).UTC())
		}
	}
	return nil
}

// trailEntry is one change that an administrator made in the portal.
type trailEntry struct {
	At, By, What string
	Generation   int64
}

func readTrail(raw string) ([]trailEntry, error) {
	if raw == "" {
		return nil, nil
	}
	var entries []trailEntry
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("%q is not a trail: %w", raw, err)
	}
	return entries, nil
}

// trailOnlyOf is an error when a trail has an entry that is not in before and not
// of one of the suite's administrators.
func trailOnlyOf(raw, before string, ours func(user string) bool) error {
	entries, err := readTrail(raw)
	old, oldErr := readTrail(before)
	if err := errors.Join(err, oldErr); err != nil {
		return err
	}
	for _, e := range entries {
		if !ours(e.By) && !slices.Contains(old, e) {
			return fmt.Errorf("%s changed it in the portal at %s", e.By, e.At)
		}
	}
	return nil
}

// The binding that scripts/grant-admin.sh manages, and its role.
const (
	adminBinding = "opengpuaas-admins"
	adminRole    = "opengpuaas-admin"
)

func namesUser(crb *rbacv1.ClusterRoleBinding, user string) bool {
	return crb != nil && slices.ContainsFunc(crb.Subjects, func(s rbacv1.Subject) bool { return s.Kind == rbacv1.UserKind && s.Name == user })
}

// grantable is an error unless the script may add user to the administrators' binding,
// which is live now (nil: none). Only the one of the start of the run may be changed or,
// when there was none, the one that an earlier grant of this run made. The script also
// writes the label, which nothing would put back, so it must be there.
func (s *cardState) grantable(live *rbacv1.ClusterRoleBinding, made types.UID, user string) error {
	was := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: adminBinding}}
	why := ""
	switch {
	case live == nil && !s.had(was):
		return nil
	case live == nil:
		why = "was there when the run began and is gone"
	case live.DeletionTimestamp != nil:
		why = "is being deleted"
	case live.UID == "" || live.UID != cmp.Or(s.uids[sharedKey(was)], made):
		why = "is not the one of the start of the run, nor made by it"
	case live.RoleRef != rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: adminRole}:
		why = "is of another role"
	case live.Labels["app.kubernetes.io/part-of"] != "opengpuaas":
		why = "has not the label app.kubernetes.io/part-of=opengpuaas"
	case len(live.Subjects) == 0 || namesUser(live, user):
		why = "names " + user + " already, or nobody"
	default:
		return nil
	}
	return fmt.Errorf("ClusterRoleBinding %s %s, nothing was changed: %w", adminBinding, why, errNotOurs)
}

// madeByGrant reports whether the script, whose output is out, made the binding for user
// where there was none: it says that it added user, and live names nobody else. Without
// its word nobody can tell.
func madeByGrant(out string, live *rbacv1.ClusterRoleBinding, user string) bool {
	return namesUser(live, user) && len(live.Subjects) == 1 && live.DeletionTimestamp == nil &&
		strings.Contains(out, "added User "+user+" to "+adminBinding)
}
