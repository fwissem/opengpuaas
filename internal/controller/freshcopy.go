package controller

import (
	"context"
	"errors"
	"fmt"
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
// team would get as many GPUs over its quota. So before its first decision a
// controller reads the counted kinds once from the API server and waits until
// its copy is at least as new.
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
// after that: up to its request timeout, and only one claim, since a process
// that is gone sends no other.

const (
	// freshCopyWait is how long a new controller waits for its copy at most.
	// A copy that is still behind then is broken for everything else too;
	// deciding on it is better than placing nobody.
	freshCopyWait = time.Minute
	// freshCopyRetry is when a request that met the wait is tried again.
	freshCopyRetry = time.Second
	// freshCopyTimeout bounds one look.
	freshCopyTimeout = 30 * time.Second
)

// errCopyBehind: this controller has just started and its copy of the cluster
// is older than the cluster. The request is neither placed nor refused.
var errCopyBehind = errors.New("this controller has just started and does not see the whole cluster yet")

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
		[]client.ListOption{client.MatchingLabels{LabelPartOf: PartOfValue}}}, // the copy holds no other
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

	mu    sync.Mutex
	done  bool
	since time.Time // of the first look that found the copy behind
	// want is what the first look showed and the copy still lacks, by kind (in
	// the order of countedKinds) and UID, with its version; nil before.
	want []map[types.UID]string
}

func newFreshCopy(copied, live client.Reader) *freshCopy {
	return &freshCopy{copied: copied, live: live, now: time.Now}
}

// check returns nil once the copy can be counted on, then always, without a
// read. Until then it returns errCopyBehind, or the error of a read, however
// often that fails.
func (f *freshCopy) check(ctx context.Context) error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, freshCopyTimeout)
	defer cancel()
	behind, err := f.behind(ctx)
	if err != nil {
		return fmt.Errorf("compare the controller's copy with the cluster before the first decision: %w", err)
	}
	log := logf.FromContext(ctx)
	if behind != "" {
		if f.since.IsZero() {
			f.since = f.now()
			log.Info("this controller has just started and its copy of the cluster is behind; no request is placed or refused until it is not",
				"missing", behind, "waitsAtMost", freshCopyWait.String())
		}
		if f.now().Sub(f.since) < freshCopyWait {
			return errCopyBehind
		}
		log.Error(errCopyBehind, "the copy is still behind; requests are decided on it now, and a team may get more than its quota",
			"missing", behind, "waited", freshCopyWait.String())
	} else if !f.since.IsZero() {
		log.Info("the copy of the cluster is complete; requests are decided", "waited", f.now().Sub(f.since).String())
	}
	f.done = true
	return nil
}

// behind names an object the first look showed and that the copy has not, or
// in an older version; "" when there is none. What changed since that look is
// not waited for, or a busy cluster would hold the controller back for ever:
// the old controller did nothing after it. Nor is an object deleted since,
// which a second look tells. One the copy still has although it is gone only
// counts for too much, until the copy sees it go.
func (f *freshCopy) behind(ctx context.Context) (string, error) {
	missing, still := "", make([]map[types.UID]string, len(countedKinds))
	for n, k := range countedKinds {
		if f.want != nil && len(f.want[n]) == 0 {
			continue
		}
		live := &metav1.PartialObjectMetadataList{}
		live.SetGroupVersionKind(k.kind.GroupVersion().WithKind(k.kind.Kind + "List"))
		if err := f.live.List(ctx, live, k.opts...); err != nil {
			if meta.IsNoMatchError(err) {
				continue // not installed: nothing is counted from it
			}
			return "", fmt.Errorf("list %s: %w", k.kind.Kind, err)
		}
		copied := k.list()
		if err := f.copied.List(ctx, copied, client.UnsafeDisableDeepCopy); err != nil {
			return "", fmt.Errorf("list %s in the copy: %w", k.kind.Kind, err)
		}
		versions := make(map[types.UID]string, len(live.Items))
		if err := meta.EachListItem(copied, func(o runtime.Object) error {
			m, err := meta.Accessor(o)
			if err == nil {
				versions[m.GetUID()] = m.GetResourceVersion()
			}
			return err
		}); err != nil {
			return "", err
		}
		still[n] = map[types.UID]string{}
		for i := range live.Items {
			o := &live.Items[i]
			want := o.ResourceVersion
			if f.want != nil {
				var ok bool
				if want, ok = f.want[n][o.UID]; !ok {
					continue
				}
			}
			if have, ok := versions[o.UID]; !ok || olderVersion(have, want) {
				still[n][o.UID] = want
				missing = k.kind.Kind + " " + client.ObjectKeyFromObject(o).String()
			}
		}
	}
	f.want = still
	return missing, nil
}

// olderVersion tells whether resource version a is older than b, of the same
// object. The API server numbers them upwards; one that is no number is only
// compared for being the same.
func olderVersion(a, b string) bool {
	x, errx := strconv.ParseUint(a, 10, 64)
	y, erry := strconv.ParseUint(b, 10, 64)
	if errx != nil || erry != nil {
		return a != b
	}
	return x < y
}
