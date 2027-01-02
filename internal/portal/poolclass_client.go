package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

const (
	// poolWriteTries bounds the tries of a write whose object moved.
	poolWriteTries = 3
	// poolWriteTimeout bounds one request, poolReadBackTimeout the read after
	// an answer was lost. That read comes on top of the request timeout of the
	// page (15 s by default): above 25 s the listener's WriteTimeout may close
	// the connection before the page says how the write ended.
	poolWriteTimeout    = 10 * time.Second
	poolReadBackTimeout = 5 * time.Second
)

// What a write of a managed pool can end with, besides nil (done) and the API
// server's own refusal.
var (
	// ErrPoolNotConfirmed: the answer was lost and the wanted state is not
	// seen. The write may still land.
	ErrPoolNotConfirmed = errors.New("the change of the pool is not confirmed")
	// ErrPoolMoving: the object moved at each try. Nothing was written.
	ErrPoolMoving = errors.New("the pool is changing")
	// ErrPoolChanged: not the pool, or not the version of it, that was confirmed.
	ErrPoolChanged = errors.New("the pool changed since the confirmation")
	// ErrPoolBeingDeleted: somebody asked for its deletion already.
	ErrPoolBeingDeleted = errors.New("the pool is being deleted")
	// ErrPoolUnreadable: it could not be read before the write. Nothing was
	// written.
	ErrPoolUnreadable = errors.New("the pool cannot be read")
	// ErrPoolGone: there is no pool of the name.
	ErrPoolGone = errors.New("the pool is gone")
	// ErrPoolExists: the name is taken by a pool with other content.
	ErrPoolExists = errors.New("a pool with this technical name exists already")
	// ErrPoolAsWanted: somebody else brought it to the wanted state already.
	// Nothing was written.
	ErrPoolAsWanted = errors.New("the pool is as wanted already")

	// errNotSent: the request never left the portal.
	errNotSent = errors.New("the request was not sent")
	// errNotProven: a success that does not show that the write was done.
	errNotProven = errors.New("the answer was a success without proof")
)

var poolClassResource = v1alpha1.GroupVersion.WithResource("gpupoolclasses")

// PoolClassClient writes the GPUPoolClasses with token, the administrator's
// own access token.
type PoolClassClient interface {
	Create(ctx context.Context, token string, pc *v1alpha1.GPUPoolClass) error
	Patch(ctx context.Context, token, name string, patch []byte) error
	Delete(ctx context.Context, token, name string, pre metav1.Preconditions) error
}

// UserPoolClassClient makes a dynamic client for each call from base without
// any of its credentials, as UserInstallObjectClient does, carrying token
// only. The token is never kept.
func UserPoolClassClient(base *rest.Config) PoolClassClient { return userPoolClasses{base: base} }

type userPoolClasses struct{ base *rest.Config }

// do runs one request with token, within poolWriteTimeout.
func (c userPoolClasses) do(ctx context.Context, token string, request func(context.Context, dynamic.ResourceInterface) error) error {
	if token == "" {
		// The anonymous copy would send the request unauthenticated.
		return fmt.Errorf("%w: no token of the administrator", errNotSent)
	}
	cfg := rest.AnonymousClientConfig(c.base)
	cfg.BearerToken = token
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper { return sentOnce{next} })
	dc, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("%w: client for the administrator's token: %w", errNotSent, err)
	}
	ctx, cancel := context.WithTimeout(ctx, poolWriteTimeout)
	defer cancel()
	return request(ctx, dc.Resource(poolClassResource))
}

// sentOnce takes out of the answers what makes a client send a request again
// by itself: Retry-After (client-go, up to ten times, also a write that was
// done) and Location (net/http follows a redirect, on 307 and 308 with the
// same write, and the administrator's token goes to the address it names).
// The writer must see the first answer.
type sentOnce struct{ next http.RoundTripper }

func (o sentOnce) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := o.next.RoundTrip(r)
	if resp != nil {
		resp.Header.Del("Retry-After")
		resp.Header.Del("Location")
	}
	return resp, err
}

func (c userPoolClasses) Create(ctx context.Context, token string, pc *v1alpha1.GPUPoolClass) error {
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pc)
	if err != nil {
		return fmt.Errorf("%w: %w", errNotSent, err)
	}
	delete(obj, "status")
	return c.do(ctx, token, func(ctx context.Context, res dynamic.ResourceInterface) error {
		got, err := res.Create(ctx, &unstructured.Unstructured{Object: obj}, metav1.CreateOptions{FieldManager: eventComponent})
		return written(got, pc.Name, err)
	})
}

func (c userPoolClasses) Patch(ctx context.Context, token, name string, patch []byte) error {
	return c.do(ctx, token, func(ctx context.Context, res dynamic.ResourceInterface) error {
		got, err := res.Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: eventComponent})
		return written(got, name, err)
	})
}

// written is err, or errNotProven when the answer to a create or a patch is
// not the pool name with a UID: the API server returns the object it wrote.
func written(got *unstructured.Unstructured, name string, err error) error {
	if err == nil && (got.GroupVersionKind() != v1alpha1.GroupVersion.WithKind("GPUPoolClass") || got.GetName() != name || got.GetUID() == "") {
		return errNotProven
	}
	return err
}

func (c userPoolClasses) Delete(ctx context.Context, token, name string, pre metav1.Preconditions) error {
	return c.do(ctx, token, func(ctx context.Context, res dynamic.ResourceInterface) error {
		return res.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &pre})
	})
}

// PoolNote is what the trail says of a write: by whom, and what.
type PoolNote struct{ By, What string }

// ConfirmedPool is the pool a confirmation showed.
type ConfirmedPool struct {
	Name       string
	UID        types.UID
	Generation int64
}

// PoolCheck looks again, on the copy about to be written, at what the
// confirmation showed and at the administrator's rights. An error stops the
// write and is returned.
type PoolCheck func(ctx context.Context, pc *v1alpha1.GPUPoolClass) error

// PoolClassWriter makes the three writes of a managed pool: with the
// administrator's token, on nothing but the pool that was confirmed, and
// without a claim about a write whose answer was lost.
type PoolClassWriter struct {
	user PoolClassClient
	own  client.Reader
	now  func() time.Time
}

// NewPoolClassWriter returns a writer through user. own reads one class by
// name as the portal's own account, and must not be a cache: an old copy
// would tell a wrong end of a write.
func NewPoolClassWriter(user PoolClassClient, own client.Reader, now func() time.Time) *PoolClassWriter {
	return &PoolClassWriter{user: user, own: own, now: now}
}

// Create creates pc.
func (w *PoolClassWriter) Create(ctx context.Context, token string, pc *v1alpha1.GPUPoolClass, note PoolNote) error {
	entry := w.entry(note, 1)
	want := pc.DeepCopy()
	addTrail(want, entry)
	markWrite(ctx)
	err := w.user.Create(ctx, token, want)
	exists := apierrors.IsAlreadyExists(err)
	if !exists && !answerLost(err) {
		return err
	}
	got, readErr := w.readBack(ctx, pc.Name)
	same := readErr == nil && got.Spec.Model == want.Spec.Model && pools.SameNodes(nodesOf(got), nodesOf(want))
	switch {
	// Ours, also when a proxy sent the request again and found it there.
	case same && slices.Contains(trailOf(got), entry):
		if got.DeletionTimestamp != nil {
			return ErrPoolBeingDeleted
		}
		return nil
	case exists && same && got.DeletionTimestamp == nil:
		return ErrPoolAsWanted
	case exists && readErr != nil && apierrors.IsUnexpectedServerError(err):
		// A 409 of something else than the API server, which client-go calls
		// AlreadyExists: as text, so that nobody else does.
		return notConfirmed(errors.New(err.Error()), readErr)
	case exists:
		return ErrPoolExists
	}
	return notConfirmed(err, readErr)
}

// ChangeNodes makes to the node choice of the pool seen.
func (w *PoolClassWriter) ChangeNodes(
	ctx context.Context, token string, seen ConfirmedPool, to v1alpha1.PoolClassNodes, note PoolNote, check PoolCheck,
) error {
	entry := w.entry(note, seen.Generation+1)
	done := func(got *v1alpha1.GPUPoolClass, err error) bool {
		return err == nil && got.UID == seen.UID && got.DeletionTimestamp == nil && pools.SameNodes(nodesOf(got), to) && slices.Contains(trailOf(got), entry)
	}
	return w.write(ctx, seen, check, done, func(cur *v1alpha1.GPUPoolClass) error {
		if pools.SameNodes(nodesOf(cur), to) {
			return ErrPoolAsWanted
		}
		patch, err := poolNodesPatch(cur, to, entry)
		if err != nil {
			return err
		}
		markWrite(ctx)
		return w.user.Patch(ctx, token, seen.Name, patch)
	})
}

// Delete asks for the deletion of the pool seen. Done is asked: what still
// holds the pool keeps it, being deleted. The client says nothing about the
// body of a success, so the pool is read back after each one.
func (w *PoolClassWriter) Delete(ctx context.Context, token string, seen ConfirmedPool, check PoolCheck) error {
	done := func(got *v1alpha1.GPUPoolClass, err error) bool {
		return poolGone(err, seen.Name) || err == nil && (got.UID != seen.UID || got.DeletionTimestamp != nil)
	}
	return w.write(ctx, seen, check, done, func(cur *v1alpha1.GPUPoolClass) error {
		markWrite(ctx)
		if err := w.user.Delete(ctx, token, seen.Name, metav1.Preconditions{UID: &cur.UID, ResourceVersion: &cur.ResourceVersion}); err != nil {
			return err
		}
		return errNotProven
	})
}

// write runs send on the pool seen, read fresh, and again when the object
// moved meanwhile in nothing but its status. After an answer that was lost or
// proves nothing, done judges what is read back; the write is not sent again.
func (w *PoolClassWriter) write(
	ctx context.Context, seen ConfirmedPool, check PoolCheck, done func(*v1alpha1.GPUPoolClass, error) bool, send func(*v1alpha1.GPUPoolClass) error,
) error {
	for range poolWriteTries {
		cur, err := w.read(ctx, seen.Name)
		switch {
		case poolGone(err, seen.Name):
			return ErrPoolGone
		case err != nil:
			return fmt.Errorf("%w: %s", ErrPoolUnreadable, readFailure(err))
		case cur.UID != seen.UID:
			return ErrPoolChanged
		// Before the generation, which a deletion raises too.
		case cur.DeletionTimestamp != nil:
			return ErrPoolBeingDeleted
		case cur.Generation != seen.Generation:
			return ErrPoolChanged
		}
		if err := check(ctx, cur); err != nil {
			return err
		}
		err = send(cur)
		switch {
		case uidRefused(err) || poolGone(err, seen.Name):
			continue // the next read tells what moved
		case !answerLost(err):
			return err
		}
		got, readErr := w.readBack(ctx, seen.Name)
		if done(got, readErr) {
			return nil
		}
		return notConfirmed(err, readErr)
	}
	return ErrPoolMoving
}

func (w *PoolClassWriter) read(ctx context.Context, name string) (*v1alpha1.GPUPoolClass, error) {
	pc := &v1alpha1.GPUPoolClass{}
	return pc, w.own.Get(ctx, client.ObjectKey{Name: name}, pc)
}

// readBack reads in its own time: the request's may be what ran out. An object
// without a UID is no answer of the API server and proves nothing, least of all
// that the pool with the UID looked for is gone.
func (w *PoolClassWriter) readBack(ctx context.Context, name string) (*v1alpha1.GPUPoolClass, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), poolReadBackTimeout)
	defer cancel()
	pc, err := w.read(ctx, name)
	if err == nil && pc.UID == "" {
		err = errNotProven
	}
	return pc, err
}

// entry is the trail entry of note as addTrail stores it. Its time is exact:
// it tells a write of ours from the same one of somebody in the same second.
func (w *PoolClassWriter) entry(note PoolNote, generation int64) trailEntry {
	return trailEntry{
		At: w.now().UTC().Format(time.RFC3339Nano), By: shorten(note.By, trailByMax), What: shorten(note.What, trailWhatMax), Generation: generation,
	}
}

func nodesOf(pc *v1alpha1.GPUPoolClass) v1alpha1.PoolClassNodes {
	return v1alpha1.PoolClassNodes{AllNodes: pc.Spec.AllNodes, Nodes: pc.Spec.Nodes}
}

// poolNodesPatch is the merge patch of cur to the choice to. It names both
// fields: one left out would stay, and the kind refuses both together. The
// UID and resourceVersion bind it to the copy that was checked, so that the
// trail loses no entry of another writer either.
func poolNodesPatch(cur *v1alpha1.GPUPoolClass, to v1alpha1.PoolClassNodes, entry trailEntry) ([]byte, error) {
	next := cur.DeepCopy()
	addTrail(next, entry)
	want := pools.NewPoolClass(cur.Name, cur.Spec.Model, to)
	spec := map[string]any{"allNodes": nil, "nodes": nil}
	if want.Spec.AllNodes {
		spec["allNodes"] = true
	}
	if len(want.Spec.Nodes) > 0 {
		spec["nodes"] = want.Spec.Nodes
	}
	b, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"uid": cur.UID, "resourceVersion": cur.ResourceVersion,
			"annotations": map[string]string{annotationTrail: next.Annotations[annotationTrail]},
		},
		"spec": spec,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNotSent, err)
	}
	return b, nil
}

// poolGone tells whether err is the API server's word that there is no pool
// name.
func poolGone(err error, name string) bool {
	return notThere(err, poolClassResource.GroupResource(), name)
}

// notThere tells whether err is the API server's word that there is no object
// name of this resource. client-go makes a NotFound of any 404, also of a
// proxy's or of a server that does not know the kind: those say nothing.
func notThere(err error, resource schema.GroupResource, name string) bool {
	var st apierrors.APIStatus
	if !apierrors.IsNotFound(err) || apierrors.IsUnexpectedServerError(err) || !errors.As(err, &st) {
		return false
	}
	d := st.Status().Details
	return d != nil && d.Group == resource.Group && d.Kind == resource.Resource && d.Name == name
}

// answerLost tells whether err leaves open what the API server did: no
// answer, or one that is no refusal (a 5xx can come after the write).
func answerLost(err error) bool {
	if err == nil || errors.Is(err, errNotSent) || errors.Is(err, ErrPoolAsWanted) {
		return false
	}
	var st apierrors.APIStatus
	if !errors.As(err, &st) {
		return true
	}
	code := st.Status().Code
	return code < http.StatusBadRequest || code >= http.StatusInternalServerError || code == http.StatusRequestTimeout
}

// notConfirmed keeps the cause, and for the log why the read back failed.
func notConfirmed(err, readErr error) error {
	if readErr == nil {
		return fmt.Errorf("%w: %w", ErrPoolNotConfirmed, err)
	}
	return fmt.Errorf("%w: %w (read back: %s)", ErrPoolNotConfirmed, err, readFailure(readErr))
}

// readFailure says why a read by the portal's own account failed. It is text
// only: wrapped, a 401, 403 or 404 of that read would pass for the answer to
// the administrator's write. Of the API server's answer it gives the reason,
// not the sentence, which names the portal's account.
func readFailure(err error) string {
	if reason := apierrors.ReasonForError(err); reason != metav1.StatusReasonUnknown {
		return string(reason)
	}
	return err.Error()
}
