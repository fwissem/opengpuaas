package controller

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The first decision of a new controller. A quota is counted from the
// controller's copy of the cluster and from what this process has just done
// itself (poolQueue). At an update of the Deployment, a deleted pod or a
// drained node, the new controller starts its copy while the old one still
// decides, so when it takes over, the copy may lack the last claims, and a
// team would get as many GPUs over its quota; or it still has claims already
// released, and a request that fits would be refused for good. So before its
// first decision a controller looks once at the counted kinds on the API
// server and waits until its copy has caught up with that look.
//
// That one look shows everything the old controller did, since a controller
// that is stopped ends its reconciles before it gives the lease up
// (controller-runtime, controllerManager.engageStopProcedure: the leader's
// runnables stop, then leaderElectionCancel; held by
// TestLeaseGivenUpAfterTheLastDecision). One that loses the lease (a cut
// network) exits at once, without waiting for them (OnStoppedLeading sets
// gracefulShutdownTimeout to 0), when it could not renew for 10 seconds, and
// the next one takes the lease after 15 at the earliest. What remains is a
// request the old controller had already sent and the API server carries out
// after that, up to its request timeout: one claim for each of its two workers
// at most, since a process that is gone sends no other.

const (
	// freshCopyWait is after how long a new controller that still waits for
	// its copy says so everywhere: in the log, by an alert and on each request.
	// It is also how long the first look is waited for; after it a new one is
	// taken, waited for twice as long, and so on. So one wrong look cannot
	// hold the controller back for ever, and a copy that is always late by the
	// same time still gets there.
	freshCopyWait = time.Minute
	// freshCopyRetry is when a request that met the wait is tried again, and
	// the least time between two looks.
	freshCopyRetry = time.Second
	// freshCopyLateRetry is freshCopyRetry after freshCopyWait.
	freshCopyLateRetry = 10 * time.Second
	// freshCopyTimeout bounds one look.
	freshCopyTimeout = 30 * time.Second
)

// errCopyBehind: this controller has just started and its copy of the cluster
// is older than the cluster. The request is neither placed nor refused.
var errCopyBehind = errors.New("this controller has just started and does not see the whole cluster yet")

// errCopyLate is errCopyBehind for longer than freshCopyWait.
var errCopyLate = fmt.Errorf("%w, for more than %s", errCopyBehind, freshCopyWait)

// copyLateText is what a request that waits for longer than that is told.
const copyLateText = "The GPU controller has started and does not see the whole cluster yet, so it places no new request. " +
	"This request goes on by itself. If this lasts, tell an administrator."

// countedKind is a kind the quota is counted from.
type countedKind struct {
	kind schema.GroupVersionKind
	list func() client.ObjectList
	opts []client.ListOption
}

// countedKinds are the claims (what is held), the reservations (whose, how
// much, and the active Lifetimes), the namespaces (which team), and the pools
// and teams (the limits).
var countedKinds = []countedKind{
	{resourcev1.SchemeGroupVersion.WithKind("ResourceClaim"), func() client.ObjectList { return &resourcev1.ResourceClaimList{} },
		[]client.ListOption{client.MatchingLabels{LabelPartOf: PartOfValue}}}, // the others are not ours
	{v1alpha1.GroupVersion.WithKind("GPUReservation"), func() client.ObjectList { return &v1alpha1.GPUReservationList{} }, nil},
	{corev1.SchemeGroupVersion.WithKind("Namespace"), func() client.ObjectList { return &corev1.NamespaceList{} }, nil},
	{v1alpha1.GroupVersion.WithKind("GPUPool"), func() client.ObjectList { return &v1alpha1.GPUPoolList{} }, nil},
	{v1alpha1.GroupVersion.WithKind("GPUTeam"), func() client.ObjectList { return &v1alpha1.GPUTeamList{} }, nil},
}

// freshCopy holds a new controller back until its copy is as new as the
// cluster was at its first look. A nil one never does.
type freshCopy struct {
	copied, live client.Reader
	now          func() time.Time

	mu      sync.Mutex // never held during a read
	done    bool
	looking bool      // one look at a time, by whoever set it
	looked  time.Time // when the last look began
	since   time.Time // when a look first did not pass
	told    time.Time // when the log last said so
	// Only who looks touches these. waits is what the copy has to catch up
	// with, by kind in the order of countedKinds; nil before a first look,
	// which began then and is waited for that long.
	waits []copyWaits
	began time.Time
	wait  time.Duration
}

// copyWaits is what the first look showed and the copy still lacks, with its
// version, and what the copy still has although it was gone at that look.
type copyWaits struct {
	lacks map[types.UID]string
	extra map[types.UID]bool
}

func newFreshCopy(copied, live client.Reader) *freshCopy {
	return &freshCopy{copied: copied, live: live, now: time.Now}
}

// check returns nil once the copy can be counted on, then always, without a
// read. Until then, however long, it returns errCopyBehind (errCopyLate after
// freshCopyWait), or the error of a read: a decision on a copy known to be old
// would give a team more than its quota. It looks at most once per
// freshCopyRetry for the whole controller; whoever asks in between, or while
// another looks, is told errCopyBehind at once.
func (f *freshCopy) check(ctx context.Context) error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	if f.done {
		f.mu.Unlock()
		return nil
	}
	every, held := f.held()
	if f.looking || !f.looked.IsZero() && f.now().Sub(f.looked) < every {
		f.mu.Unlock()
		return held
	}
	f.looking, f.looked = true, f.now()
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.looking = false
		f.mu.Unlock()
	}()

	if f.waits == nil {
		f.began, f.wait = f.now(), max(freshCopyWait, 2*f.wait)
	}
	lookCtx, cancel := context.WithTimeout(ctx, freshCopyTimeout)
	defer cancel()
	behind, err := f.look(lookCtx)
	if f.now().Sub(f.began) >= f.wait {
		f.waits = nil // the next look starts again
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	log := logf.FromContext(ctx)
	if err == nil && behind == "" {
		if !f.since.IsZero() {
			log.Info("the copy of the cluster is complete; requests are decided", "waited", f.now().Sub(f.since).String())
		}
		f.done = true
		return nil
	}
	if f.since.IsZero() {
		f.since, f.told = f.now(), f.now()
		log.Info("this controller has just started and its copy of the cluster is behind; no request is placed or refused until it is not",
			"behind", behind, "error", err)
	}
	if _, held = f.held(); f.now().Sub(f.told) >= freshCopyWait {
		f.told = f.now()
		log.Error(errors.Join(held, err), "no new request is placed; releases, renewals and expiry go on. If this lasts, restart the controller",
			"behind", behind, "waited", f.now().Sub(f.since).String())
	}
	if err != nil {
		return fmt.Errorf("compare the controller's copy with the cluster before the first decision: %w", err)
	}
	return held
}

// held is how often to look while the copy is behind, and what a request is
// told. f.mu is held.
func (f *freshCopy) held() (time.Duration, error) {
	if !f.since.IsZero() && f.now().Sub(f.since) >= freshCopyWait {
		return freshCopyLateRetry, errCopyLate
	}
	return freshCopyRetry, errCopyBehind
}

// run looks until the copy is complete, also when no request asks, and keeps
// the metric of the alert OpenGPUaaSRequestsHeld. It starts with the lead.
func (f *freshCopy) run(ctx context.Context) error {
	for {
		if f.check(ctx) == nil {
			requestsHeld.Set(0)
			return nil
		}
		requestsHeld.Set(1)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(freshCopyRetry):
		}
	}
}

// copyBehind sets the state of a request held back by err, an errCopyBehind,
// and returns when to try it again.
func (r *GPUReservationReconciler) copyBehind(ga *v1alpha1.GPUReservation, err error) time.Duration {
	if !errors.Is(err, errCopyLate) {
		return freshCopyRetry
	}
	// A member of the waiting list keeps its reason and its place.
	if !OnWaitingList(ga) {
		r.setPending(ga, v1alpha1.ReasonQueued, copyLateText)
	}
	return freshCopyLateRetry
}

// look compares the copy with the first look at the cluster and names an
// object the copy has to catch up with, "" when there is none. It waits for
// what the copy lacks, or has in an older version: a claim not counted gives a
// GPU too many. And for what it has too much, gone before the look: a claim
// still counted refuses a request that fits, for good. What changed since the
// first look is not waited for, or a busy cluster would hold the controller
// back for ever; the old controller did nothing after it.
func (f *freshCopy) look(ctx context.Context) (behind string, err error) {
	// run is no reconcile: a panic there would stop the whole controller.
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	first := f.waits == nil
	still := make([]copyWaits, len(countedKinds))
	for n, k := range countedKinds {
		if !first && len(f.waits[n].lacks) == 0 && len(f.waits[n].extra) == 0 {
			continue
		}
		still[n] = copyWaits{lacks: map[types.UID]string{}, extra: map[types.UID]bool{}}
		live := &metav1.PartialObjectMetadataList{}
		live.SetGroupVersionKind(k.kind.GroupVersion().WithKind(k.kind.Kind + "List"))
		if first || len(f.waits[n].lacks) > 0 {
			if err := f.live.List(ctx, live, k.opts...); err != nil {
				if meta.IsNoMatchError(err) {
					continue // not installed: nothing is counted from it
				}
				return "", fmt.Errorf("list %s: %w", k.kind.Kind, err)
			}
		}
		list := k.list()
		if err := f.copied.List(ctx, list, append([]client.ListOption{client.UnsafeDisableDeepCopy}, k.opts...)...); err != nil {
			return "", fmt.Errorf("list %s in the copy: %w", k.kind.Kind, err)
		}
		copied := map[types.UID]metav1.Object{}
		if err := meta.EachListItem(list, func(o runtime.Object) error {
			m, err := meta.Accessor(o)
			if err == nil {
				copied[m.GetUID()] = m
			}
			return err
		}); err != nil {
			return "", err
		}
		name := func(o metav1.Object) string {
			return k.kind.Kind + " " + types.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()}.String()
		}
		shown := make(map[types.UID]bool, len(live.Items))
		for i := range live.Items {
			o := &live.Items[i]
			shown[o.UID] = true
			want := o.ResourceVersion
			if !first {
				var ok bool
				if want, ok = f.waits[n].lacks[o.UID]; !ok {
					continue // it was there, or came after the first look
				}
			}
			if have := copied[o.UID]; have == nil || olderVersion(have.GetResourceVersion(), want) {
				still[n].lacks[o.UID] = want
				behind = name(o)
			}
		}
		for uid, o := range copied {
			gone := !first && f.waits[n].extra[uid]
			if first {
				// Not in the look, and not made or changed after it.
				gone = !shown[uid] && !olderVersion(live.ResourceVersion, o.GetResourceVersion())
			}
			if gone {
				still[n].extra[uid] = true
				behind = name(o) + " (gone)"
			}
		}
	}
	f.waits = still
	return behind, nil
}

// olderVersion tells whether resource version a is older than b, of the same
// kind. The API server numbers them upwards; one that is no number is only
// compared for being the same.
func olderVersion(a, b string) bool {
	x, errx := strconv.ParseUint(a, 10, 64)
	y, erry := strconv.ParseUint(b, 10, 64)
	if errx != nil || erry != nil {
		return a != b
	}
	return x < y
}
