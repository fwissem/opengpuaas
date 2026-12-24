package controller

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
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

// decide returns nil when a decision may be taken now (check), and makes r read
// the copy again if it read from the API server until now: what the controller
// remembers of its own claims and activations (poolQueue, forgetActivation) is
// dropped once its reads show them, so it goes with the copy only.
func (r *GPUReservationReconciler) decide(ctx context.Context) error {
	if err := r.fresh.check(ctx); err != nil {
		return err
	}
	if l, ok := r.client.(liveReads); ok {
		r.client = l.Client
	}
	return nil
}

// passed tells, without a read, whether the copy can be counted on; if not,
// again is when to ask next.
func (f *freshCopy) passed() (ok bool, again time.Duration) {
	if f == nil {
		return true, 0
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	again, _ = f.held()
	return f.done, again
}

// copyRetry is when to try again what err, an errCopyBehind, held back.
func copyRetry(err error) time.Duration {
	if errors.Is(err, errCopyLate) {
		return freshCopyLateRetry
	}
	return freshCopyRetry
}

// copyBehind returns when to try a request again that err, an errCopyBehind,
// held back. After freshCopyWait it also says so on the request, but only on
// one that holds nothing: the claims the copy lacks may belong to reservations
// that run, so the API server is asked, once per request.
func (r *GPUReservationReconciler) copyBehind(ctx context.Context, ga *v1alpha1.GPUReservation, err error) time.Duration {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	switch {
	case !errors.Is(err, errCopyLate),
		c != nil && (c.Status == metav1.ConditionTrue || c.Message == copyLateText),
		ga.Status.Phase != "" && ga.Status.Phase != v1alpha1.PhasePending,
		OnWaitingList(ga): // keeps its reason and its place
		return copyRetry(err)
	}
	var claim resourcev1.ResourceClaim
	if gerr := r.apiReader.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}, &claim); apierrors.IsNotFound(gerr) {
		r.setPending(ga, v1alpha1.ReasonQueued, copyLateText)
	}
	return copyRetry(err)
}

// whileBehind prepares a reconcile while the copy is behind. A reservation
// that holds a GPU, or whose claim exists, is judged from the API server, not
// from the copy: r reads there from now on. One that holds a GPU is left
// alone (act false) unless it is deleted, edited or expired: its status, its
// hold and what is billed must not follow an old copy.
func (r *GPUReservationReconciler) whileBehind(ctx context.Context, ga *v1alpha1.GPUReservation) (act bool, err error) {
	key := client.ObjectKeyFromObject(ga)
	asked := func() bool {
		return !ga.DeletionTimestamp.IsZero() || !isReserved(ga) || ga.Generation != ga.Status.ObservedGeneration || isExpired(ga, time.Now())
	}
	if !asked() {
		return false, nil
	}
	if ga.DeletionTimestamp.IsZero() && !isReserved(ga) {
		var claim resourcev1.ResourceClaim
		err := r.client.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}, &claim)
		if apierrors.IsNotFound(err) {
			return true, nil // a request; copyBehind asks before it says anything
		}
		if err != nil {
			return false, fmt.Errorf("get the claim of %s: %w", key, err)
		}
	}
	r.readLive()
	if err := r.client.Get(ctx, key, ga); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return asked(), nil
}

// readLive makes r read what a reservation is judged by from the API server,
// until decide says that the copy can be counted on.
func (r *GPUReservationReconciler) readLive() {
	if _, live := r.client.(liveReads); !live {
		r.client = liveReads{Client: r.client, live: r.apiReader}
	}
}

// liveReads is a client that reads what a reservation is judged by from the
// API server: the countedKinds, the devices, and the class of a managed pool.
// Everything else it reads from
// the copy.
type liveReads struct {
	client.Client
	live client.Reader
}

func (l liveReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	switch obj.(type) {
	case *resourcev1.ResourceClaim, *v1alpha1.GPUReservation, *corev1.Namespace, *v1alpha1.GPUPool, *v1alpha1.GPUTeam, *v1alpha1.GPUPoolClass:
		return l.live.Get(ctx, key, obj, opts...)
	}
	return l.Client.Get(ctx, key, obj, opts...)
}

func (l liveReads) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	asked := (&client.ListOptions{}).ApplyOptions(opts)
	index := asked.FieldSelector
	if index == nil {
		index = fields.Everything()
	}
	switch into := list.(type) {
	case *resourcev1.ResourceClaimList:
		// As the copy: ours only.
		return l.live.List(ctx, list, append(opts, client.MatchingLabels{LabelPartOf: PartOfValue})...)
	case *corev1.NamespaceList, *v1alpha1.GPUPoolList, *resourcev1.ResourceSliceList:
		return l.live.List(ctx, list, opts...)
	// The fields these are listed by are indexes of the copy, which the API
	// server does not know (SetupWithManager).
	case *v1alpha1.GPUReservationList:
		asked.FieldSelector = nil
		err := l.live.List(ctx, list, asked)
		into.Items = slices.DeleteFunc(into.Items, func(g v1alpha1.GPUReservation) bool {
			return !index.Matches(fields.Set{gpuReservationPoolField: g.Spec.Pool, gpuReservationTeamField: g.Status.Team})
		})
		return err
	case *v1alpha1.GPUTeamList:
		asked.FieldSelector = nil
		err := l.live.List(ctx, list, asked)
		into.Items = slices.DeleteFunc(into.Items, func(t v1alpha1.GPUTeam) bool {
			return !index.Matches(fields.Set{gpuTeamTeamField: t.Spec.Team})
		})
		return err
	}
	return l.Client.List(ctx, list, opts...)
}

// onceListed is rd, for a count over a whole pool: when rd reads from the API
// server (liveReads), the claims and the namespaces come from one list of each,
// made when the first is asked for, not from one read for each reservation.
func onceListed(ctx context.Context, rd client.Client) client.Reader {
	live, ok := rd.(liveReads)
	if !ok {
		return rd
	}
	return listedReads{Reader: live,
		claims: sync.OnceValues(func() (map[client.ObjectKey]*resourcev1.ResourceClaim, error) {
			var list resourcev1.ResourceClaimList
			err := live.List(ctx, &list)
			byKey := make(map[client.ObjectKey]*resourcev1.ResourceClaim, len(list.Items))
			for i := range list.Items {
				byKey[client.ObjectKeyFromObject(&list.Items[i])] = &list.Items[i]
			}
			return byKey, err
		}),
		namespaces: sync.OnceValues(func() (map[client.ObjectKey]*corev1.Namespace, error) {
			var list corev1.NamespaceList
			err := live.List(ctx, &list)
			byKey := make(map[client.ObjectKey]*corev1.Namespace, len(list.Items))
			for i := range list.Items {
				byKey[client.ObjectKeyFromObject(&list.Items[i])] = &list.Items[i]
			}
			return byKey, err
		}),
	}
}

// listedReads is the reader of onceListed.
type listedReads struct {
	client.Reader
	claims     func() (map[client.ObjectKey]*resourcev1.ResourceClaim, error)
	namespaces func() (map[client.ObjectKey]*corev1.Namespace, error)
}

func (l listedReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	switch into := obj.(type) {
	case *resourcev1.ResourceClaim:
		byKey, err := l.claims()
		if err != nil {
			return err
		}
		c, ok := byKey[key]
		if !ok {
			return apierrors.NewNotFound(resourcev1.Resource("resourceclaims"), key.Name)
		}
		c.DeepCopyInto(into)
		return nil
	case *corev1.Namespace:
		byKey, err := l.namespaces()
		if err != nil {
			return err
		}
		n, ok := byKey[key]
		if !ok {
			return apierrors.NewNotFound(corev1.Resource("namespaces"), key.Name)
		}
		n.DeepCopyInto(into)
		return nil
	}
	return l.Reader.Get(ctx, key, obj, opts...)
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
