package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

const (
	classPool  = "training.example.com"
	classToken = "administrators-token"
)

var (
	classGR   = schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "gpupoolclasses"}
	classNote = PoolNote{By: "root", What: "Nodes changed"}
	onAll     = v1alpha1.PoolClassNodes{AllNodes: true}
)

func onNodes(names ...string) v1alpha1.PoolClassNodes { return v1alpha1.PoolClassNodes{Nodes: names} }

// classStore is an API server with one GPUPoolClass at most, or none. It
// keeps the rules a write relies on: a UID or resourceVersion that is not the
// object's is a conflict, a change of the spec or a deletion raises the
// generation, and an object that something holds stays, being deleted.
// TestPoolClassWriter in operatorenvtest does the same with a real one.
type classStore struct {
	obj    *v1alpha1.GPUPoolClass
	rv     int
	held   bool
	writes int
	// before runs before each write, as another writer would.
	before func(try int)
	// lose is the answer given instead of the write's own; landed tells
	// whether the write is done all the same. after runs once it was lost.
	lose   error
	landed bool
	after  func()
	// readErr is the answer to a read after the first readsOK ones.
	readErr error
	readsOK int
	reads   int
	// ctxErr is what the context of the last read said.
	ctxErr error
}

func newClassStore(on v1alpha1.PoolClassNodes) *classStore {
	s := &classStore{}
	pc := pools.NewPoolClass(classPool, "NVIDIA L4", on)
	pc.UID, pc.Generation = "uid-1", 1
	s.put(pc)
	return s
}

func (s *classStore) put(pc *v1alpha1.GPUPoolClass) {
	s.rv++
	pc.ResourceVersion = string(rune('a' + s.rv))
	s.obj = pc
}

// status is a write that changes no decision, as the operator's report.
func (s *classStore) status() { s.put(s.obj.DeepCopy()) }

func (s *classStore) nodes(on v1alpha1.PoolClassNodes) {
	pc := s.obj.DeepCopy()
	pc.Spec.AllNodes, pc.Spec.Nodes = on.AllNodes, on.Nodes
	pc.Generation++
	s.put(pc)
}

func (s *classStore) deleting() {
	pc := s.obj.DeepCopy()
	pc.DeletionTimestamp = &metav1.Time{Time: time.Unix(1, 0)}
	pc.Generation++
	s.put(pc)
}

func (s *classStore) recreate() {
	pc := s.obj.DeepCopy()
	pc.UID, pc.Generation, pc.DeletionTimestamp = "uid-2", 1, nil
	s.put(pc)
}

func (s *classStore) Get(ctx context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	s.reads++
	s.ctxErr = ctx.Err()
	if s.readErr != nil && s.reads > s.readsOK {
		return s.readErr
	}
	if s.obj == nil || s.obj.Name != key.Name {
		return apierrors.NewNotFound(classGR, key.Name)
	}
	s.obj.DeepCopyInto(obj.(*v1alpha1.GPUPoolClass))
	return nil
}

func (s *classStore) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("the portal's account may not list the classes")
}

// write runs do as an API server would, with the faults of the test.
func (s *classStore) write(token string, do func() error) error {
	if token != classToken {
		return apierrors.NewUnauthorized("token")
	}
	s.writes++
	if s.before != nil {
		s.before(s.writes)
	}
	if s.lose == nil {
		return do()
	}
	if s.landed {
		if err := do(); err != nil {
			return err
		}
	}
	if s.after != nil {
		s.after()
	}
	return s.lose
}

type classUser struct{ *classStore }

func (u classUser) Create(_ context.Context, token string, pc *v1alpha1.GPUPoolClass) error {
	return u.write(token, func() error {
		if u.obj != nil {
			return apierrors.NewAlreadyExists(classGR, pc.Name)
		}
		pc = pc.DeepCopy()
		pc.UID, pc.Generation = "uid-new", 1
		u.put(pc)
		return nil
	})
}

func (u classUser) precondition(uid types.UID, rv string) error {
	switch {
	case u.obj == nil:
		return apierrors.NewNotFound(classGR, classPool)
	case uid != u.obj.UID || rv != u.obj.ResourceVersion:
		return apierrors.NewConflict(classGR, classPool, errors.New("precondition"))
	}
	return nil
}

func (u classUser) Patch(_ context.Context, token, _ string, patch []byte) error {
	return u.write(token, func() error {
		var p struct {
			Metadata struct {
				UID             types.UID         `json:"uid"`
				ResourceVersion string            `json:"resourceVersion"`
				Annotations     map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec map[string]any `json:"spec"`
		}
		if err := json.Unmarshal(patch, &p); err != nil {
			return err
		}
		if err := u.precondition(p.Metadata.UID, p.Metadata.ResourceVersion); err != nil {
			return err
		}
		// A merge patch keeps what it does not name.
		on := v1alpha1.PoolClassNodes{AllNodes: u.obj.Spec.AllNodes, Nodes: u.obj.Spec.Nodes}
		if v, named := p.Spec["allNodes"]; named {
			on.AllNodes, _ = v.(bool)
		}
		if v, named := p.Spec["nodes"]; named {
			on.Nodes = nil
			list, _ := v.([]any)
			for _, n := range list {
				on.Nodes = append(on.Nodes, n.(string))
			}
		}
		if on.AllNodes == (len(on.Nodes) > 0) {
			return apierrors.NewInvalid(schema.GroupKind{Group: classGR.Group, Kind: "GPUPoolClass"}, classPool, nil)
		}
		u.obj = u.obj.DeepCopy()
		u.obj.Annotations = p.Metadata.Annotations
		u.nodes(on)
		return nil
	})
}

func (u classUser) Delete(_ context.Context, token, _ string, pre metav1.Preconditions) error {
	return u.write(token, func() error {
		if pre.UID == nil || pre.ResourceVersion == nil {
			return errors.New("a delete without its preconditions")
		}
		if err := u.precondition(*pre.UID, *pre.ResourceVersion); err != nil {
			return err
		}
		if u.held {
			u.deleting()
			return nil
		}
		u.obj = nil
		return nil
	})
}

func (s *classStore) writer() *PoolClassWriter {
	return NewPoolClassWriter(classUser{s}, s, func() time.Time { return time.Unix(1_800_000_000, 0) })
}

func (s *classStore) seen() ConfirmedPool {
	return ConfirmedPool{Name: s.obj.Name, UID: s.obj.UID, Generation: s.obj.Generation}
}

func fine(context.Context, *v1alpha1.GPUPoolClass) error { return nil }

func (s *classStore) onNow() v1alpha1.PoolClassNodes {
	return v1alpha1.PoolClassNodes{AllNodes: s.obj.Spec.AllNodes, Nodes: s.obj.Spec.Nodes}
}

// lostAnswers are the answers that do not tell whether the write was done.
var lostAnswers = map[string]error{
	"time-out of the client": context.DeadlineExceeded,
	"connection lost":        io.ErrUnexpectedEOF,
	"500":                    apierrors.NewInternalError(errors.New("x")),
	"503":                    apierrors.NewServiceUnavailable("x"),
	"504":                    apierrors.NewTimeoutError("x", 1),
	"408":                    &apierrors.StatusError{ErrStatus: metav1.Status{Code: http.StatusRequestTimeout}},
}

// clearAnswers are refusals: nothing was written, whatever a read says.
var clearAnswers = map[string]error{
	"401": apierrors.NewUnauthorized("x"),
	"403": apierrors.NewForbidden(classGR, classPool, errors.New("x")),
	"422": apierrors.NewInvalid(schema.GroupKind{}, classPool, nil),
	"429": apierrors.NewTooManyRequests("x", 1),
}

func TestChangePoolNodes(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ from, to v1alpha1.PoolClassNodes }{
		"every node to a list": {onAll, onNodes("node-a")},
		"a list to every node": {onNodes("node-a", "node-b"), onAll},
		"a shorter list":       {onNodes("node-a", "node-b"), onNodes("node-b")},
	} {
		s := newClassStore(c.from)
		if err := s.writer().ChangeNodes(t.Context(), classToken, s.seen(), c.to, classNote, fine); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !pools.SameNodes(s.onNow(), c.to) || s.writes != 1 {
			t.Errorf("%s: %+v after %d writes, want %+v after one", name, s.onNow(), s.writes, c.to)
		}
		trail := trailOf(s.obj)
		want := trailEntry{At: "2027-01-15T08:00:00Z", By: "root", What: "Nodes changed", Generation: s.obj.Generation}
		if len(trail) != 1 || trail[0] != want {
			t.Errorf("%s: trail %+v, want %+v", name, trail, want)
		}
	}
}

// TestPoolWriteRetries: only a status that moved lets the write go on, three
// times at most, and what the page showed is checked again each time.
func TestPoolWriteRetries(t *testing.T) {
	t.Parallel()
	revoked := errors.New("right revoked")
	for name, c := range map[string]struct {
		before func(*classStore, int)
		want   error
		writes int
	}{
		"the status moved once":  {func(s *classStore, n int) { moved(s, n, 1) }, nil, 2},
		"the status moved twice": {func(s *classStore, n int) { moved(s, n, 2) }, nil, 3},
		"the status moves always": {func(s *classStore, n int) { moved(s, n, 99) },
			ErrPoolMoving, 3},
		"other nodes meanwhile":       {func(s *classStore, _ int) { s.nodes(onNodes("node-z")) }, ErrPoolChanged, 1},
		"deleted and made again":      {func(s *classStore, _ int) { s.recreate() }, ErrPoolChanged, 1},
		"being deleted meanwhile":     {func(s *classStore, _ int) { s.deleting() }, ErrPoolBeingDeleted, 1},
		"gone meanwhile":              {func(s *classStore, _ int) { s.obj = nil }, ErrPoolGone, 1},
		"right revoked, status moved": {func(s *classStore, _ int) { s.status() }, revoked, 1},
	} {
		for op, run := range map[string]func(*PoolClassWriter, ConfirmedPool, func(context.Context, *v1alpha1.GPUPoolClass) error) error{
			"change": func(w *PoolClassWriter, seen ConfirmedPool, check func(context.Context, *v1alpha1.GPUPoolClass) error) error {
				return w.ChangeNodes(t.Context(), classToken, seen, onNodes("node-a"), classNote, check)
			},
			"delete": func(w *PoolClassWriter, seen ConfirmedPool, check func(context.Context, *v1alpha1.GPUPoolClass) error) error {
				return w.Delete(t.Context(), classToken, seen, check)
			},
		} {
			s := newClassStore(onAll)
			seen := s.seen()
			s.before = func(n int) { c.before(s, n) }
			checks := 0
			check := func(_ context.Context, pc *v1alpha1.GPUPoolClass) error {
				checks++
				if pc.ResourceVersion != s.obj.ResourceVersion {
					t.Errorf("%s, %s: checked an old copy", op, name)
				}
				if errors.Is(c.want, revoked) && checks > 1 {
					return revoked
				}
				return nil
			}
			if err := run(s.writer(), seen, check); !errors.Is(err, c.want) {
				t.Errorf("%s, %s: %v, want %v", op, name, err, c.want)
			}
			if s.writes != c.writes {
				t.Errorf("%s, %s: %d writes, want %d", op, name, s.writes, c.writes)
			}
		}
	}
}

func moved(s *classStore, try, times int) {
	if try <= times {
		s.status()
	}
}

// TestPoolWriteOfAnOldPage: what the confirmation showed is compared before
// the first write; nothing is sent.
func TestPoolWriteOfAnOldPage(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		do   func(*classStore)
		want error
	}{
		"other nodes":            {func(s *classStore) { s.nodes(onNodes("node-z")) }, ErrPoolChanged},
		"deleted and made again": {(*classStore).recreate, ErrPoolChanged},
		"being deleted":          {(*classStore).deleting, ErrPoolBeingDeleted},
		"gone":                   {func(s *classStore) { s.obj = nil }, ErrPoolGone},
		"cannot be read":         {func(s *classStore) { s.readErr = io.ErrUnexpectedEOF }, ErrPoolUnreadable},
	} {
		s := newClassStore(onAll)
		seen := s.seen()
		c.do(s)
		if err := s.writer().ChangeNodes(t.Context(), classToken, seen, onNodes("node-a"), classNote, fine); !errors.Is(err, c.want) {
			t.Errorf("change, %s: %v, want %v", name, err, c.want)
		}
		if err := s.writer().Delete(t.Context(), classToken, seen, fine); !errors.Is(err, c.want) {
			t.Errorf("delete, %s: %v, want %v", name, err, c.want)
		}
		if s.writes != 0 {
			t.Errorf("%s: %d writes", name, s.writes)
		}
	}
	s := newClassStore(onNodes("node-a", "node-b"))
	if err := s.writer().ChangeNodes(t.Context(), classToken, s.seen(), onNodes("node-b", "node-a"), classNote, fine); !errors.Is(err, ErrPoolAsWanted) || s.writes != 0 {
		t.Errorf("the same nodes: %v after %d writes, want %v and none", err, s.writes, ErrPoolAsWanted)
	}
}

// TestPoolChangeAnswerLost: after an answer that says nothing the pool is
// read again, and only the wanted state on the confirmed pool, written by this
// request, is called done.
func TestPoolChangeAnswerLost(t *testing.T) {
	t.Parallel()
	for answer, lost := range lostAnswers {
		for name, c := range map[string]struct {
			landed bool
			after  func(*classStore)
			want   error
		}{
			"done":                                  {true, nil, nil},
			"not done":                              {false, nil, ErrPoolNotConfirmed},
			"done, then the status moved":           {true, (*classStore).status, nil},
			"done, then other nodes":                {true, func(s *classStore) { s.nodes(onNodes("node-z")) }, ErrPoolNotConfirmed},
			"not done, the same nodes from another": {false, func(s *classStore) { s.nodes(onNodes("node-a")) }, ErrPoolNotConfirmed},
			"done, then being deleted":              {true, (*classStore).deleting, ErrPoolNotConfirmed},
			"done, then made again":                 {true, (*classStore).recreate, ErrPoolNotConfirmed},
			"gone":                                  {true, func(s *classStore) { s.obj = nil }, ErrPoolNotConfirmed},
			"the read fails too":                    {true, func(s *classStore) { s.readErr = io.ErrUnexpectedEOF }, ErrPoolNotConfirmed},
		} {
			s := newClassStore(onAll)
			s.lose, s.landed = lost, c.landed
			s.after = func() {
				if c.after != nil {
					c.after(s)
				}
			}
			err := s.writer().ChangeNodes(t.Context(), classToken, s.seen(), onNodes("node-a"), classNote, fine)
			if !errors.Is(err, c.want) {
				t.Errorf("%s, %s: %v, want %v", answer, name, err, c.want)
			}
			if s.writes != 1 {
				t.Errorf("%s, %s: written %d times", answer, name, s.writes)
			}
			if err != nil && !errors.Is(err, lost) {
				t.Errorf("%s, %s: %v does not keep its cause for the log", answer, name, err)
			}
		}
	}
}

func TestPoolDeleteAnswerLost(t *testing.T) {
	t.Parallel()
	for answer, lost := range lostAnswers {
		for name, c := range map[string]struct {
			landed, held bool
			after        func(*classStore)
			want         error
		}{
			"gone":                    {true, false, nil, nil},
			"being deleted":           {true, true, nil, nil},
			"gone, and made again":    {true, true, (*classStore).recreate, nil},
			"not done":                {false, false, nil, ErrPoolNotConfirmed},
			"not done, status moved":  {false, false, (*classStore).status, ErrPoolNotConfirmed},
			"the read fails too":      {true, false, func(s *classStore) { s.readErr = io.ErrUnexpectedEOF }, ErrPoolNotConfirmed},
			"the read is not allowed": {true, false, func(s *classStore) { s.readErr = clearAnswers["403"] }, ErrPoolNotConfirmed},
		} {
			s := newClassStore(onAll)
			s.lose, s.landed, s.held = lost, c.landed, c.held
			s.after = func() {
				if c.after != nil {
					c.after(s)
				}
			}
			if err := s.writer().Delete(t.Context(), classToken, s.seen(), fine); !errors.Is(err, c.want) {
				t.Errorf("%s, %s: %v, want %v", answer, name, err, c.want)
			}
			if s.writes != 1 {
				t.Errorf("%s, %s: written %d times", answer, name, s.writes)
			}
		}
	}
}

// TestPoolDeleteReadBack: a delete that got a success is read back, and says
// "done" only of a pool that is gone, being deleted, or made again.
func TestPoolDeleteReadBack(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		held    bool
		readErr error
		want    error
	}{
		"gone":           {},
		"being deleted":  {held: true},
		"the read fails": {readErr: io.ErrUnexpectedEOF, want: ErrPoolNotConfirmed},
	} {
		s := newClassStore(onAll)
		s.held, s.readErr, s.readsOK = c.held, c.readErr, 1
		if err := s.writer().Delete(t.Context(), classToken, s.seen(), fine); !errors.Is(err, c.want) || s.reads != 2 || s.writes != 1 {
			t.Errorf("%s: %v after %d reads and %d writes, want %v after two and one", name, err, s.reads, s.writes, c.want)
		}
	}
}

func TestCreatePool(t *testing.T) {
	t.Parallel()
	want := pools.NewPoolClass(classPool, "NVIDIA L4", onNodes("node-a"))
	there := func(model string, on v1alpha1.PoolClassNodes) *classStore {
		s := newClassStore(on)
		s.obj.Spec.Model = model
		return s
	}
	for name, c := range map[string]struct {
		store  *classStore
		lose   error
		landed bool
		after  func(*classStore)
		want   error
	}{
		"new":                                {store: &classStore{}},
		"the same pool from another":         {store: there("NVIDIA L4", onNodes("node-a")), want: ErrPoolAsWanted},
		"another card model":                 {store: there("NVIDIA T4", onNodes("node-a")), want: ErrPoolExists},
		"other nodes":                        {store: there("NVIDIA L4", onAll), want: ErrPoolExists},
		"answer lost, done":                  {store: &classStore{}, lose: io.EOF, landed: true},
		"answer lost, not done":              {store: &classStore{}, lose: io.EOF, want: ErrPoolNotConfirmed},
		"answer lost, another's is there":    {store: there("NVIDIA L4", onNodes("node-a")), lose: io.EOF, want: ErrPoolNotConfirmed},
		"answer lost, done, being deleted":   {store: &classStore{}, lose: io.EOF, landed: true, after: (*classStore).deleting, want: ErrPoolBeingDeleted},
		"answer lost, done, then changed":    {store: &classStore{}, lose: io.EOF, landed: true, after: func(s *classStore) { s.nodes(onAll) }, want: ErrPoolNotConfirmed},
		"answer lost, the read fails too":    {store: &classStore{readErr: io.EOF}, lose: io.EOF, landed: true, want: ErrPoolNotConfirmed},
		"there already, the read fails":      {store: func() *classStore { s := there("NVIDIA L4", onAll); s.readErr = io.EOF; return s }(), want: ErrPoolExists},
		"sent twice below us, ours is there": {store: &classStore{}, lose: apierrors.NewAlreadyExists(classGR, classPool), landed: true},
	} {
		s := c.store
		s.lose, s.landed = c.lose, c.landed
		s.after = func() {
			if c.after != nil {
				c.after(s)
			}
		}
		if err := s.writer().Create(t.Context(), classToken, want, classNote); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
		if s.writes != 1 {
			t.Errorf("%s: written %d times", name, s.writes)
		}
	}
	if len(want.Annotations) != 0 {
		t.Error("the caller's object got the trail")
	}
	s := there("NVIDIA L4", onNodes("node-a"))
	s.deleting()
	if err := s.writer().Create(t.Context(), classToken, want, classNote); !errors.Is(err, ErrPoolExists) {
		t.Errorf("a pool of the name is being deleted: %v, want %v", err, ErrPoolExists)
	}
}

// TestPoolWriteRefused: a clear refusal is passed on and nothing is read back.
func TestPoolWriteRefused(t *testing.T) {
	t.Parallel()
	for name, refusal := range clearAnswers {
		s := newClassStore(onAll)
		s.lose = refusal
		seen := s.seen()
		for op, err := range map[string]error{
			"create": s.writer().Create(t.Context(), classToken, pools.NewPoolClass("new.example.com", "NVIDIA L4", onAll), classNote),
			"change": s.writer().ChangeNodes(t.Context(), classToken, seen, onNodes("node-a"), classNote, fine),
			"delete": s.writer().Delete(t.Context(), classToken, seen, fine),
		} {
			if !errors.Is(err, refusal) || errors.Is(err, ErrPoolNotConfirmed) {
				t.Errorf("%s, %s: %v, want the refusal", op, name, err)
			}
		}
		if s.reads != 2 || s.writes != 3 {
			t.Errorf("%s: %d reads and %d writes, want one read before the change and the delete, and three writes", name, s.reads, s.writes)
		}
	}
}

// TestPoolReadFailureIsNoAnswer: what the API server says to the portal's own
// read is never taken for its answer to the administrator's write, and never
// names the portal's account to him.
func TestPoolReadFailureIsNoAnswer(t *testing.T) {
	t.Parallel()
	const account = "system:serviceaccount:opengpuaas:portal"
	for name, readErr := range map[string]error{
		"401": apierrors.NewUnauthorized(account + " is not known"),
		"403": apierrors.NewForbidden(classGR, classPool, errors.New(`User "`+account+`" cannot get it`)),
		"404": apierrors.NewNotFound(classGR, classPool),
	} {
		for op, run := range map[string]func(*PoolClassWriter, ConfirmedPool) error{
			"create": func(w *PoolClassWriter, _ ConfirmedPool) error {
				return w.Create(t.Context(), classToken, pools.NewPoolClass(classPool, "NVIDIA L4", onAll), classNote)
			},
			"change": func(w *PoolClassWriter, seen ConfirmedPool) error {
				return w.ChangeNodes(t.Context(), classToken, seen, onNodes("node-a"), classNote, fine)
			},
			"delete": func(w *PoolClassWriter, seen ConfirmedPool) error {
				return w.Delete(t.Context(), classToken, seen, fine)
			},
		} {
			for when, want := range map[string]error{"before the write": ErrPoolUnreadable, "after a lost answer": ErrPoolNotConfirmed} {
				before := when == "before the write"
				if before && (op == "create" || name == "404") || !before && op == "delete" && name == "404" {
					continue // no read, or one that tells: the pool is gone
				}
				s := newClassStore(onAll)
				s.lose, s.readErr = io.ErrUnexpectedEOF, readErr
				if !before && op != "create" {
					s.readsOK = 1
				}
				err := run(s.writer(), s.seen())
				if !errors.Is(err, want) {
					t.Errorf("%s, read %s %s: %v, want %v", op, name, when, err, want)
				}
				if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) || apierrors.IsNotFound(err) {
					t.Errorf("%s, read %s %s: %v passes for the answer to the write", op, name, when, err)
				}
				if msg := apiMessage(err); strings.Contains(msg, account) {
					t.Errorf("%s, read %s %s: names the portal's account: %s", op, name, when, msg)
				}
			}
		}
	}
}

// TestPoolReadBackOutlivesTheRequest: the time-out that lost the answer does
// not end the read that tells what happened.
func TestPoolReadBackOutlivesTheRequest(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	s := newClassStore(onAll)
	s.lose, s.landed, s.after = context.Canceled, true, cancel
	if err := s.writer().ChangeNodes(ctx, classToken, s.seen(), onNodes("node-a"), classNote, fine); err != nil || s.ctxErr != nil || s.reads != 2 {
		t.Errorf("%v after %d reads, the last one's context: %v; want done after two", err, s.reads, s.ctxErr)
	}
}

// TestPoolWritesMarkTheRequest: each write marks its request, as every write
// of the portal does.
func TestPoolWritesMarkTheRequest(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(context.Context, *PoolClassWriter, ConfirmedPool) error{
		"create": func(ctx context.Context, w *PoolClassWriter, _ ConfirmedPool) error {
			return w.Create(ctx, classToken, pools.NewPoolClass(classPool, "NVIDIA L4", onAll), classNote)
		},
		"change": func(ctx context.Context, w *PoolClassWriter, seen ConfirmedPool) error {
			return w.ChangeNodes(ctx, classToken, seen, onNodes("node-a"), classNote, fine)
		},
		"delete": func(ctx context.Context, w *PoolClassWriter, seen ConfirmedPool) error {
			return w.Delete(ctx, classToken, seen, fine)
		},
	} {
		s := newClassStore(onAll)
		mark := &writeMark{}
		s.before = func(int) {
			if !mark.wrote.Load() {
				t.Errorf("%s: not marked before the write", name)
			}
		}
		_ = run(context.WithValue(t.Context(), writeMarkKey{}, mark), s.writer(), s.seen())
		if s.writes == 0 {
			t.Errorf("%s: no write", name)
		}
	}
}

// TestPoolWriteSentOnce: an answer that asks to come back later (Retry-After)
// does not make the client below the writer send a write again: the writer
// would judge the second answer, and call a change that was done "changed".
func TestPoolWriteSentOnce(t *testing.T) {
	t.Parallel()
	for _, code := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		for op, run := range map[string]func(*PoolClassWriter, ConfirmedPool) error{
			"create": func(w *PoolClassWriter, _ ConfirmedPool) error {
				return w.Create(t.Context(), classToken, pools.NewPoolClass(classPool, "NVIDIA L4", onNodes("node-a")), classNote)
			},
			"change": func(w *PoolClassWriter, seen ConfirmedPool) error {
				return w.ChangeNodes(t.Context(), classToken, seen, onNodes("node-a"), classNote, fine)
			},
			"delete": func(w *PoolClassWriter, seen ConfirmedPool) error {
				return w.Delete(t.Context(), classToken, seen, fine)
			},
		} {
			s := newClassStore(onAll)
			s.held = true
			seen := s.seen()
			if op == "create" {
				s.obj = nil
			}
			var sent atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// A 503 can come after the write, a 429 is a refusal.
				if sent.Add(1) == 1 && code == http.StatusServiceUnavailable {
					body, _ := io.ReadAll(r.Body)
					if err := overHTTP(r.Context(), s, r.Method, body); err != nil {
						t.Errorf("%s: %v", op, err)
					}
				}
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(code)
			}))
			err := run(NewPoolClassWriter(UserPoolClassClient(&rest.Config{Host: api.URL}), s, time.Now), seen)
			api.Close()
			if n := sent.Load(); n != 1 {
				t.Errorf("%s, %d: sent %d times, want once", op, code, n)
			}
			if code == http.StatusServiceUnavailable && err != nil {
				t.Errorf("%s, %d after the write: %v, want done", op, code, err)
			}
			if code == http.StatusTooManyRequests && !apierrors.IsTooManyRequests(err) {
				t.Errorf("%s, %d: %v, want the refusal", op, code, err)
			}
		}
	}
}

// TestPoolWriteFollowsNoRedirect: an answer that sends the client elsewhere
// is no reason to send the write again, nor to give the administrator's token
// to another address.
func TestPoolWriteFollowsNoRedirect(t *testing.T) {
	t.Parallel()
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		t.Errorf("%s reached the other address, with %q", r.Method, r.Header.Get("Authorization"))
	}))
	defer other.Close()
	for _, code := range []int{301, 302, 303, 307, 308} {
		var sent atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sent.Add(1)
			http.Redirect(w, r, other.URL+r.URL.Path, code)
		}))
		c := UserPoolClassClient(&rest.Config{Host: api.URL})
		for op, run := range map[string]func(*PoolClassWriter, ConfirmedPool) error{
			"create": func(w *PoolClassWriter, _ ConfirmedPool) error {
				return w.Create(t.Context(), classToken, pools.NewPoolClass("new.example.com", "NVIDIA L4", onAll), classNote)
			},
			"change": func(w *PoolClassWriter, seen ConfirmedPool) error {
				return w.ChangeNodes(t.Context(), classToken, seen, onNodes("node-a"), classNote, fine)
			},
			"delete": func(w *PoolClassWriter, seen ConfirmedPool) error {
				return w.Delete(t.Context(), classToken, seen, fine)
			},
		} {
			sent.Store(0)
			s := newClassStore(onAll)
			err := run(NewPoolClassWriter(c, s, time.Now), s.seen())
			if !errors.Is(err, ErrPoolNotConfirmed) || sent.Load() != 1 {
				t.Errorf("%s, %d: %v after %d requests, want %v after one", op, code, err, sent.Load(), ErrPoolNotConfirmed)
			}
		}
		api.Close()
	}
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("%d requests to the other address", n)
	}
}

// TestPoolGoneOnlyWhenSaid: only the API server's NotFound for this very pool
// tells that it is gone. A 404 without that, of a proxy or of a server that
// does not know the kind, says nothing about it.
func TestPoolGoneOnlyWhenSaid(t *testing.T) {
	t.Parallel()
	notFound := func(of schema.GroupResource, name string) string {
		status := apierrors.NewNotFound(of, name).Status()
		status.APIVersion, status.Kind = "v1", "Status"
		b, err := json.Marshal(status)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for name, c := range map[string]struct {
		contentType, body string
		gone              bool
	}{
		"for this pool":     {"application/json", notFound(classGR, classPool), true},
		"for another pool":  {"application/json", notFound(classGR, "other.example.com"), false},
		"for another kind":  {"application/json", notFound(schema.GroupResource{Group: classGR.Group, Resource: "gpupools"}, classPool), false},
		"for another group": {"application/json", notFound(schema.GroupResource{Group: "example.com", Resource: classGR.Resource}, classPool), false},
		"plain":             {"text/plain", "404 page not found", false},
		"a page of a proxy": {"text/html", "<html>Not Found</html>", false},
	} {
		// The errors as the two clients make them of the answer: the one that
		// reads puts the name it asked for into the error of a plain 404.
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", c.contentType)
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, c.body)
		}))
		answer := UserPoolClassClient(&rest.Config{Host: api.URL}).Patch(t.Context(), classToken, classPool, []byte(`{}`))
		read := classReader(t, api.URL).Get(t.Context(), client.ObjectKey{Name: classPool}, &v1alpha1.GPUPoolClass{})
		api.Close()
		if !apierrors.IsNotFound(answer) || !apierrors.IsNotFound(read) {
			t.Fatalf("%s: %v and %v, want two of 404", name, answer, read)
		}
		pick := func(ifGone, ifNot error) error {
			if c.gone {
				return ifGone
			}
			return ifNot
		}

		s := newClassStore(onAll)
		s.lose, s.readErr, s.readsOK = io.ErrUnexpectedEOF, read, 1
		if err, want := s.writer().Delete(t.Context(), classToken, s.seen(), fine), pick(nil, ErrPoolNotConfirmed); !errors.Is(err, want) {
			t.Errorf("%s, read back after a lost delete: %v, want %v", name, err, want)
		}
		s = newClassStore(onAll)
		s.readErr = read
		if err, want := s.writer().Delete(t.Context(), classToken, s.seen(), fine), pick(ErrPoolGone, ErrPoolUnreadable); !errors.Is(err, want) || s.writes != 0 {
			t.Errorf("%s, read before the write: %v after %d writes, want %v and none", name, err, s.writes, want)
		}
		// The write's own answer: only a pool that is gone is read again, and
		// here it is still there each time.
		s = newClassStore(onAll)
		s.lose = answer
		writes := 1
		if c.gone {
			writes = poolWriteTries
		}
		if err, want := s.writer().Delete(t.Context(), classToken, s.seen(), fine), pick(ErrPoolMoving, answer); !errors.Is(err, want) || s.writes != writes {
			t.Errorf("%s, answer to the write: %v after %d writes, want %v after %d", name, err, s.writes, want, writes)
		}
	}
}

// classReader reads the classes as cmd/portal's own client does.
func classReader(t *testing.T, url string) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(v1alpha1.GroupVersion.WithKind("GPUPoolClass"), meta.RESTScopeRoot)
	c, err := client.New(&rest.Config{Host: url}, client.Options{Scheme: scheme, Mapper: mapper})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestPoolStrangeSuccess: a success that is not the API server's own answer to
// this write proves nothing. What is read back tells whether it was done.
func TestPoolStrangeSuccess(t *testing.T) {
	t.Parallel()
	const object = `{"apiVersion":"%s","kind":"%s","metadata":{"name":"%s"}}`
	group := v1alpha1.GroupVersion.String()
	for name, answer := range map[string]struct {
		code int
		body string
	}{
		"a failure":     {200, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403}`},
		"a success":     {200, `{"apiVersion":"v1","kind":"Status","status":"Success"}`},
		"another kind":  {200, fmt.Sprintf(object, group, "GPUPool", classPool)},
		"another group": {200, fmt.Sprintf(object, "example.com/v1", "GPUPoolClass", classPool)},
		"another pool":  {200, fmt.Sprintf(object, group, "GPUPoolClass", "other.example.com")},
		"no UID":        {200, fmt.Sprintf(object, group, "GPUPoolClass", classPool)},
		"a page":        {200, "<html></html>"},
		"nothing":       {200, ""},
		"no content":    {204, ""},
	} {
		for _, landed := range []bool{false, true} {
			for op, run := range map[string]func(*PoolClassWriter, ConfirmedPool) error{
				"create": func(w *PoolClassWriter, _ ConfirmedPool) error {
					return w.Create(t.Context(), classToken, pools.NewPoolClass(classPool, "NVIDIA L4", onNodes("node-a")), classNote)
				},
				"change": func(w *PoolClassWriter, seen ConfirmedPool) error {
					return w.ChangeNodes(t.Context(), classToken, seen, onNodes("node-a"), classNote, fine)
				},
				"delete": func(w *PoolClassWriter, seen ConfirmedPool) error {
					return w.Delete(t.Context(), classToken, seen, fine)
				},
			} {
				s := newClassStore(onAll)
				seen := s.seen()
				if op == "create" {
					s.obj = nil
				}
				var sent atomic.Int32
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					sent.Add(1)
					if body, _ := io.ReadAll(r.Body); landed {
						if err := overHTTP(r.Context(), s, r.Method, body); err != nil {
							t.Errorf("%s: %v", op, err)
						}
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(answer.code)
					_, _ = io.WriteString(w, answer.body)
				}))
				err := run(NewPoolClassWriter(UserPoolClassClient(&rest.Config{Host: api.URL}), s, time.Now), seen)
				api.Close()
				var want error
				if !landed {
					want = ErrPoolNotConfirmed
				}
				if !errors.Is(err, want) || sent.Load() != 1 {
					t.Errorf("%s, %s, done %t: %v after %d requests, want %v after one", op, name, landed, err, sent.Load(), want)
				}
			}
		}
	}
}

// TestPoolReadBackWithoutUID: an object without a UID is no answer of the API
// server, so it proves neither that a pool was made nor that one is gone.
func TestPoolReadBackWithoutUID(t *testing.T) {
	t.Parallel()
	for op, run := range map[string]func(*PoolClassWriter, ConfirmedPool) error{
		"create": func(w *PoolClassWriter, _ ConfirmedPool) error {
			return w.Create(t.Context(), classToken, pools.NewPoolClass(classPool, "NVIDIA L4", onAll), classNote)
		},
		"delete": func(w *PoolClassWriter, seen ConfirmedPool) error {
			return w.Delete(t.Context(), classToken, seen, fine)
		},
	} {
		s := newClassStore(onAll)
		seen := s.seen()
		s.lose, s.landed = io.EOF, op == "create"
		s.after = func() { s.obj.UID = "" }
		if op == "create" {
			s.obj = nil
		}
		if err := run(NewPoolClassWriter(classUser{s}, s, time.Now), seen); !errors.Is(err, ErrPoolNotConfirmed) {
			t.Errorf("%s: %v, want not confirmed", op, err)
		}
	}
}

// TestCreatePoolPlainConflict: a 409 that is not the API server's word says
// that the name is taken only when the pool is seen.
func TestCreatePoolPlainConflict(t *testing.T) {
	t.Parallel()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "conflict", http.StatusConflict) }))
	defer api.Close()
	for name, c := range map[string]struct {
		store *classStore
		want  error
	}{
		"the read fails": {&classStore{readErr: io.EOF}, ErrPoolNotConfirmed},
		"no such pool":   {&classStore{}, ErrPoolNotConfirmed},
		"another pool":   {newClassStore(onAll), ErrPoolExists},
	} {
		w := NewPoolClassWriter(UserPoolClassClient(&rest.Config{Host: api.URL}), c.store, time.Now)
		err := w.Create(t.Context(), classToken, pools.NewPoolClass(classPool, "NVIDIA L4", onNodes("node-a")), classNote)
		if !errors.Is(err, c.want) || apierrors.IsAlreadyExists(err) {
			t.Errorf("%s: %v, want %v and nothing that reads as the API server's own", name, err, c.want)
		}
	}
}

// overHTTP does in s what a request asks for.
func overHTTP(ctx context.Context, s *classStore, method string, body []byte) error {
	u := classUser{s}
	switch method {
	case http.MethodPost:
		pc := &v1alpha1.GPUPoolClass{}
		return errors.Join(json.Unmarshal(body, pc), u.Create(ctx, classToken, pc))
	case http.MethodPatch:
		return u.Patch(ctx, classToken, classPool, body)
	}
	var opts metav1.DeleteOptions
	if err := json.Unmarshal(body, &opts); err != nil {
		return err
	}
	return u.Delete(ctx, classToken, classPool, *opts.Preconditions)
}

// TestUserPoolClassClient: what goes over the wire, with whose token and in
// what time. The portal's own credentials never go with it, neither its token,
// nor the file of it that a pod has, nor another name.
func TestUserPoolClassClient(t *testing.T) {
	t.Parallel()
	var got []string
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("the-portals-own-file"), 0o600); err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if as := r.Header.Get("Impersonate-User"); as != "" {
			t.Errorf("%s: as %s", r.Method, as)
		}
		got = append(got, strings.TrimSpace(r.Method+" "+r.URL.String()+" "+r.Header.Get("Content-Type")+" "+r.Header.Get("Authorization")+" "+string(body)))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"apiVersion":"opengpuaas.io/v1alpha1","kind":"GPUPoolClass","metadata":{"name":"`+classPool+`","uid":"u"}}`)
	}))
	defer api.Close()
	c := UserPoolClassClient(&rest.Config{Host: api.URL, BearerToken: "the-portals-own", BearerTokenFile: file,
		Impersonate: rest.ImpersonationConfig{UserName: "someone"},
		// The one place of a rest.Config that sees each request's context.
		Proxy: func(r *http.Request) (*url.URL, error) {
			if end, ok := r.Context().Deadline(); !ok || time.Until(end) > poolWriteTimeout {
				t.Errorf("%s: ends at %v (%t), want within %v", r.Method, end, ok, poolWriteTimeout)
			}
			return nil, nil
		}})

	uid, rv := types.UID("u"), "7"
	if err := c.Create(t.Context(), classToken, pools.NewPoolClass(classPool, "NVIDIA L4", onAll)); err != nil {
		t.Errorf("create: %v", err)
	}
	if err := c.Patch(t.Context(), classToken, classPool, []byte(`{"spec":{}}`)); err != nil {
		t.Errorf("patch: %v", err)
	}
	if err := c.Delete(t.Context(), classToken, classPool, metav1.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
		t.Errorf("delete: %v", err)
	}
	const path = "/apis/opengpuaas.io/v1alpha1/gpupoolclasses"
	const auth = " Bearer " + classToken
	want := []string{
		"POST " + path + "?fieldManager=" + eventComponent + " application/json" + auth +
			` {"apiVersion":"opengpuaas.io/v1alpha1","kind":"GPUPoolClass","metadata":{"name":"` + classPool + `"},"spec":{"allNodes":true,"model":"NVIDIA L4"}}`,
		"PATCH " + path + "/" + classPool + "?fieldManager=" + eventComponent + " application/merge-patch+json" + auth + ` {"spec":{}}`,
		"DELETE " + path + "/" + classPool + " application/json" + auth +
			` {"kind":"DeleteOptions","apiVersion":"v1","preconditions":{"uid":"u","resourceVersion":"7"}}`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestUserPoolClassClientWithoutToken: nothing is sent, and the writer says so
// instead of "not confirmed".
func TestUserPoolClassClientWithoutToken(t *testing.T) {
	t.Parallel()
	sent := 0
	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent++ }))
	defer api.Close()
	c := UserPoolClassClient(&rest.Config{Host: api.URL})
	s := newClassStore(onAll)
	w := NewPoolClassWriter(c, s, time.Now)
	for name, err := range map[string]error{
		"create": w.Create(t.Context(), "", pools.NewPoolClass(classPool, "NVIDIA L4", onAll), classNote),
		"change": w.ChangeNodes(t.Context(), "", s.seen(), onNodes("node-a"), classNote, fine),
		"delete": w.Delete(t.Context(), "", s.seen(), fine),
	} {
		if err == nil || errors.Is(err, ErrPoolNotConfirmed) {
			t.Errorf("%s: %v, want a plain refusal", name, err)
		}
	}
	if sent != 0 {
		t.Errorf("%d requests without a token", sent)
	}
}
