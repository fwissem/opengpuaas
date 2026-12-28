package operator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/poolguard"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// ConditionPoolAccepted is the condition of a GPUPoolClass that says whether
// its present spec is in force. It is not Ready: a pool in use whose cards are
// gone for a moment stays accepted.
const ConditionPoolAccepted = poolguard.ConditionAccepted

// poolClassesRequest asks for one look at all GPUPoolClasses. It goes through
// the queue of the install, which runs one request at a time: both apply the
// protection of the classes, and each would take the other's write for a
// stranger's. No OpenGPUaaS can have this name.
var poolClassesRequest = ctrl.Request{NamespacedName: types.NamespacedName{Name: "gpupoolclasses"}}

// poolClassesDelay is how long after a change the operator looks: many
// ResourceSlices change together, and make one look.
const poolClassesDelay = 5 * time.Second

// poolClassesHandler maps any event to that request. Its priority is the one
// of an install that nothing changed, which only the resync asks for. With a
// higher one, ResourceSlices that change without end would keep the install,
// and the repair of its policies, waiting for ever.
var poolClassesHandler = handler.Funcs{
	CreateFunc:  func(_ context.Context, _ event.CreateEvent, q poolClassesQueue) { lookAtPoolClasses(q) },
	UpdateFunc:  func(_ context.Context, _ event.UpdateEvent, q poolClassesQueue) { lookAtPoolClasses(q) },
	DeleteFunc:  func(_ context.Context, _ event.DeleteEvent, q poolClassesQueue) { lookAtPoolClasses(q) },
	GenericFunc: func(_ context.Context, _ event.GenericEvent, q poolClassesQueue) { lookAtPoolClasses(q) },
}

// poolClassesStart asks for the first look when the controller starts. That one
// settles the record of the gap before the start and asks for the next: without
// it the first pool class of a new cluster, however late, would be taken for
// one written in that gap.
var poolClassesStart = source.Func(func(_ context.Context, q poolClassesQueue) error {
	lookAtPoolClasses(q)
	return nil
})

type poolClassesQueue = workqueue.TypedRateLimitingInterface[reconcile.Request]

func lookAtPoolClasses(q poolClassesQueue) {
	if pq, ok := q.(priorityqueue.PriorityQueue[reconcile.Request]); ok {
		pq.AddWithOpts(priorityqueue.AddOpts{After: poolClassesDelay, Priority: new(handler.LowPriority)}, poolClassesRequest)
		return
	}
	q.AddAfter(poolClassesRequest, poolClassesDelay) // no priorities at all
}

// ReconcilePoolClasses judges every GPUPoolClass (JudgePoolClasses), makes and
// keeps the DeviceClass of each managed pool (keepDeviceClasses), and writes
// the status: Accepted is True only while that class is right.
//
// Everything is read from the API server. What cannot be read is never taken
// for absent: then nothing is judged. Each write is made on the version read,
// in this order: the names now used, on the policy and then on its binding; one
// step for the DeviceClasses; the verdicts, in the order of the judgement, each
// behind the finalizer of its pool. What stands behind a failed write is not
// written. But whatever failed, and wherever the look ended, every refusal that
// is proven by what was read is written then (refusePoolClasses).
//
// The pools being removed come first (removePools): what each still waits for
// is part of its verdict. Whatever came of all that, the names of the managed
// pools then go into the policies that refuse them (writePoolNames), and the
// bindings of those policies are put back (keepClaimBindings).
func (r *Reconciler) ReconcilePoolClasses(ctx context.Context) (ctrl.Result, error) {
	removals, removeErr := r.removePools(ctx)
	res, err := r.judgePoolClasses(ctx, removals)
	err = errors.Join(removeErr, err, r.writePoolNames(ctx), r.keepClaimBindings(ctx), r.KeepPoolEditorGuard(ctx))
	if removals.next == 0 {
		return res, err
	}
	if err != nil {
		// An error returned would put off the next look by the growing wait of
		// the queue, and with it a removal that has nothing to do with it.
		ctrl.LoggerFrom(ctx).Error(err, "a look at the GPUPoolClasses failed, and the next one comes soon, as a pool is being removed", "next", removals.next)
	}
	if res.RequeueAfter == 0 || removals.next < res.RequeueAfter {
		res.RequeueAfter = removals.next
	}
	return res, nil
}

// errPoolClassChanged: a GPUPoolClass was changed or is gone since it was read.
var errPoolClassChanged = errors.New("the GPUPoolClass was changed since it was read")

func poolClassWriteError(name string, err error) error {
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		err = fmt.Errorf("%w: %w", errPoolClassChanged, err)
	}
	return fmt.Errorf("write GPUPoolClass %s: %w", name, err)
}

// judgePoolClasses is one look. Every way out of applyPoolClasses that did not
// write all verdicts has an error, and passes the refusals here.
func (r *Reconciler) judgePoolClasses(ctx context.Context, removals poolRemovals) (ctrl.Result, error) {
	var look poolClassLook
	next, err := r.applyPoolClasses(ctx, removals, &look)
	if err == nil {
		return ctrl.Result{RequeueAfter: next}, nil
	}
	err = errors.Join(err, r.refusePoolClasses(ctx, look))
	if errors.Is(err, errPoolClassChanged) {
		ctrl.LoggerFrom(ctx).Info("a GPUPoolClass was changed while the operator looked; it looks again", "errors", err.Error())
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return ctrl.Result{}, err
}

// poolClassLook is what a look knows when it ends: what was read, and the
// classes as the writes so far left them.
type poolClassLook struct {
	in PoolClassInput
	// noted: the names are written, or lost, so every class may have a verdict.
	noted bool
}

// applyPoolClasses judges and writes, and says when to look again.
func (r *Reconciler) applyPoolClasses(ctx context.Context, removals poolRemovals, look *poolClassLook) (time.Duration, error) {
	protectErr := r.ProtectPoolClasses(ctx)
	// The policy is read after the classes: gone or changed meanwhile, it tells
	// that what was read may have been written without it.
	in, inputErr := r.poolClassInput(ctx)
	defer func() { look.in = in }()
	in.Removing, in.Released = removals.texts, removals.released
	guard, err := r.readPoolClassGuard(ctx)
	if err != nil {
		// Whom the names belong to and who wrote the status is not known then.
		in.Incomplete = true
		return 0, errors.Join(protectErr, inputErr, err)
	}
	vouched := in.SetGuard(guard.policy, guard.binding)
	used := in.Used
	if inputErr == nil && in.BeingPublished != "" && !in.UsedListFound {
		// The first list has the pools in use on it, and they are noted with
		// their driver. A verdict before it would look like a list that was lost.
		inputErr = errors.New(in.BeingPublished)
	}
	in.Incomplete = inputErr != nil
	if err := errors.Join(protectErr, inputErr); err != nil {
		return 0, err
	}
	if !vouched {
		return 0, fmt.Errorf("%s was changed while the operator looked", PoolClassProtectionPolicy)
	}

	judgement := pools.JudgePoolClasses(in)
	orphanNamed := false
	if judgement.NamesLost {
		// Without any class there is no status that says so.
		if !r.poolNamesLost {
			ctrl.LoggerFrom(ctx).Error(errors.New("the list of the pool names used before is lost"), "no GPUPoolClass is accepted until a cluster administrator checks the pools and annotates the policy",
				"policy", PoolClassProtectionPolicy, "annotation", usedPoolNamesConfirmed, "classes", len(in.Classes))
		}
	} else {
		orphanNamed = !in.UsedListFound && slices.ContainsFunc(judgement.Note, func(u pools.UsedPoolName) bool {
			return u.UID != "" && !slices.ContainsFunc(in.Classes, func(c v1alpha1.GPUPoolClass) bool { return c.UID == u.UID })
		})
		named := in.AddUsed(judgement.Note)
		used = named.Used
		if err := r.writeUsedPoolNames(ctx, guard, used); err != nil {
			return 0, err
		}
		in = named
	}
	r.poolNamesLost, look.noted = judgement.NamesLost, true

	var classNext time.Duration
	var classErr error
	if !judgement.NamesLost {
		// A pool in use that has no verdict: only its cards are in doubt.
		var classes []*v1alpha1.GPUPoolClass
		for i := range in.Classes {
			c := &in.Classes[i]
			j := slices.IndexFunc(judgement.Verdicts, func(v PoolClassVerdict) bool { return v.Name == c.Name })
			if j >= 0 && judgement.Verdicts[j].Accepted || j < 0 && pools.PoolOpen(c) {
				classes = append(classes, c)
			}
		}
		in.Readiness, classNext, classErr = r.keepDeviceClasses(ctx, in, classes, in.BeingPublished)
		judgement = pools.JudgePoolClasses(in)
	}

	errs := []error{classErr}
	for _, v := range judgement.Verdicts {
		c := classNamed(in.Classes, v.Name)
		var err error
		if !in.NoInstall && needsPoolFinalizer(c, v, used) {
			err = r.setPoolFinalizer(ctx, c, true)
		}
		if err == nil {
			err = r.writePoolClassVerdict(ctx, c, v)
		}
		if err != nil {
			errs = append(errs, poolClassWriteError(v.Name, err))
			if in.BeingPublished == "" {
				break // the next one may get the nodes that this one gives up
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return 0, err
	}

	next := resyncPeriod
	if classNext > 0 {
		next = min(next, classNext)
	}
	switch {
	case judgement.NamesLost:
		// The operator may not watch policies, so it looks for the answer.
		next = waitAssignment
	case orphanNamed:
		// The removals were looked at before this new list: only now is the
		// DeviceClass of a pool that is gone known to be the operator's.
		next = time.Second
	}
	if record := guard.record(); !record.Settled {
		next = min(next, max(time.Second, record.RepairedAt.Add(r.fenceSettle()).Sub(r.now())))
	}
	return next, nil
}

// needsPoolFinalizer tells whether the operator's finalizer is missing on a
// pool that has nodes, or gets them with this verdict: before it says so, and
// again when it was lost. A name that is not noted as this class's is no pool
// of ours, and its removal could never end; with the list lost, none is noted.
func needsPoolFinalizer(c *v1alpha1.GPUPoolClass, v PoolClassVerdict, used []UsedPoolName) bool {
	return v.Nodes != nil && c.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(c, PoolClassFinalizer) &&
		slices.ContainsFunc(used, func(u UsedPoolName) bool { return u.Name == c.Name && u.UID == c.UID })
}

// refusePoolClasses writes the refusals that are proven (RefusePoolClasses), in
// a look that could not write all its verdicts: what failed may fail for days,
// and must not keep another pool open. No refusal waits for another write, and
// none gives a pool a node. Another refusal there may be a stranger's,
// and is replaced (nodesNotVouched reads the last one). It makes and deletes no
// DeviceClass, and accepts nothing.
//
// Before the names are noted, a class with an empty status is left alone: a
// first verdict, written before there is a list of names, would look like a
// list that was lost.
func (r *Reconciler) refusePoolClasses(ctx context.Context, look poolClassLook) error {
	in := look.in
	refused := pools.RefusePoolClasses(in)
	// A pool that would only be refused after a write that failed was not looked at.
	var open []*v1alpha1.GPUPoolClass
	for i := range in.Classes {
		c := &in.Classes[i]
		_, seen := in.Readiness[c.UID]
		if pools.PoolOpen(c) && !seen && !slices.ContainsFunc(refused, func(v PoolClassVerdict) bool { return v.Name == c.Name }) {
			open = append(open, c)
		}
	}
	var errs []error
	if len(open) > 0 {
		doubt := in.BeingPublished
		if in.Incomplete {
			doubt = "The operator cannot read which cards there are, and tries again."
		}
		ready, _, err := r.keepDeviceClasses(ctx, in, open, doubt)
		errs = append(errs, err)
		maps.Copy(ready, in.Readiness)
		in.Readiness = ready
		refused = pools.RefusePoolClasses(in)
	}
	for _, v := range refused {
		c := classNamed(in.Classes, v.Name)
		if !look.noted && !pools.EverJudged(*c) {
			continue
		}
		if err := r.writePoolClassVerdict(ctx, c, v); client.IgnoreNotFound(err) != nil {
			errs = append(errs, poolClassWriteError(v.Name, err))
		}
	}
	return errors.Join(errs...)
}

func classNamed(classes []v1alpha1.GPUPoolClass, name string) *v1alpha1.GPUPoolClass {
	return &classes[slices.IndexFunc(classes, func(c v1alpha1.GPUPoolClass) bool { return c.Name == name })]
}

// poolClassInput reads what the verdicts depend on, but for what is on the
// policy and its binding. With an error it has what was read before: the
// classes, unless they could not be read.
func (r *Reconciler) poolClassInput(ctx context.Context) (in PoolClassInput, err error) {
	var classes v1alpha1.GPUPoolClassList
	if err := r.listServed(ctx, &classes, "GPUPoolClass"); err != nil {
		return in, fmt.Errorf("list the GPUPoolClasses: %w", err)
	}
	in.Classes = classes.Items
	// Read after the classes, and in every look: an uninstall that begins
	// later counts the pools accepted here.
	cr, err := r.installObject(ctx)
	if err != nil {
		return in, fmt.Errorf("read the OpenGPUaaS: %w", err)
	}
	in.NoInstall = pools.NotInstalled(cr)
	handMade, product, trusted, err := r.handMadePools(ctx, cr)
	if err != nil {
		return in, err
	}
	in.HandMade, in.InstallUntrusted, in.Listed = handMade, !trusted, pools.ListedClasses(cr)
	var deviceClasses resourcev1.DeviceClassList
	if err := r.Kube.List(ctx, &deviceClasses); err != nil {
		return in, fmt.Errorf("list DeviceClasses: %w", err)
	}
	byHand := in.SetDeviceClasses(deviceClasses.Items)
	if len(in.Classes) == 0 {
		// Only the names are noted. The cards decide nothing, and a list of all
		// slices is large.
		return in, nil
	}
	var published resourcev1.ResourceSliceList
	if err := r.Kube.List(ctx, &published); err != nil {
		return in, fmt.Errorf("list ResourceSlices: %w", err)
	}
	return in, in.SetCards(ctx, byHand, published.Items, product)
}

// handMadePools are the pools of the install object, those of the spec and
// those the application still runs with, and the device attribute that holds
// the card model. Without an OpenGPUaaS there are none.
func (r *Reconciler) handMadePools(ctx context.Context, cr *v1alpha1.OpenGPUaaS) (names []string, product string, trusted bool, err error) {
	if cr == nil {
		return nil, DefaultProductAttribute, true, nil
	}
	record, err := CheckWriteProtection(ctx, r.Kube, r.identity())
	var notGuarding *NotGuardingError
	switch {
	case errors.As(err, &notGuarding):
	case err != nil:
		return nil, "", false, err
	default:
		_, untrusted := r.checkTrust(cr.DeepCopy(), record)
		trusted = !untrusted
	}
	return pools.HandMadeNames(cr), pools.ProductAttribute(cr), trusted, nil
}

// installObject reads the OpenGPUaaS from the API server; nil: there is none.
func (r *Reconciler) installObject(ctx context.Context) (*v1alpha1.OpenGPUaaS, error) {
	var cr v1alpha1.OpenGPUaaS
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, &cr); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return &cr, nil
}

// writeUsedPoolNames writes the list on the policy and then on its binding,
// where they have another. A confirmation goes in the same write as the
// policy's list: it counts once, and one that was not needed counts for no
// later loss.
func (r *Reconciler) writeUsedPoolNames(ctx context.Context, g poolClassGuard, names []UsedPoolName) error {
	text, err := pools.UsedPoolNamesText(names)
	if err != nil {
		return err
	}
	changes := map[string]any{AnnotationUsedPoolNames: text}
	old := g.policy.GetAnnotations()
	_, confirmed := old[usedPoolNamesConfirmed]
	if confirmed {
		changes[usedPoolNamesConfirmed] = nil
	}
	if confirmed || old[AnnotationUsedPoolNames] != text {
		if err := r.annotate(ctx, g.policy, changes); err != nil {
			return err
		}
	}
	if g.binding.GetAnnotations()[AnnotationUsedPoolNames] == text {
		return nil
	}
	return r.annotate(ctx, g.binding, map[string]any{AnnotationUsedPoolNames: text})
}

// writePoolClassVerdict writes the operator's part of the status of c, the
// class as it was judged, in one patch on that version; nothing when it is
// there already. After an error c is as it was. The allocation is the
// controller's. The conditions are the operator's alone, so one that it does not know was forged, and goes.
func (r *Reconciler) writePoolClassVerdict(ctx context.Context, c *v1alpha1.GPUPoolClass, v PoolClassVerdict) error {
	judged := c.DeepCopy()
	status := metav1.ConditionFalse
	switch {
	case v.Accepted:
		status = metav1.ConditionTrue
	case v.Unknown:
		status = metav1.ConditionUnknown
	}
	c.Status.ObservedGeneration, c.Status.Accepted = c.Generation, v.Nodes
	c.Status.Conditions = slices.DeleteFunc(c.Status.Conditions, func(o metav1.Condition) bool { return o.Type != ConditionPoolAccepted })
	meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
		Type: ConditionPoolAccepted, Status: status, Reason: v.Reason, Message: v.Message, ObservedGeneration: c.Generation,
	})
	if equality.Semantic.DeepEqual(judged.Status, c.Status) {
		return nil
	}
	err := r.Client.Status().Patch(ctx, c, client.MergeFromWithOptions(judged, client.MergeFromWithOptimisticLock{}), client.FieldOwner(FieldManager))
	if err != nil {
		*c = *judged
	}
	return err
}
