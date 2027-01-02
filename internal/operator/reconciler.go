package operator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// Finalizer holds the OpenGPUaaS until the application is removed in the
// order of docs/architecture.md, section 9.
const Finalizer = "opengpuaas.io/uninstall"

// Condition types besides the <Part>Ready conditions.
const (
	ConditionWriteProtection = "WriteProtectionReady"
	ConditionSpecUntrusted   = "SpecUntrusted"
	ConditionSpecValid       = "SpecValid"
	ConditionRouteAdmitted   = "RouteAdmitted"
	// ConditionPoolLogin tells whether the login asks for the right to change
	// pools (askPoolScope). Ready does not wait for it.
	ConditionPoolLogin = "PoolLoginReady"
	// ConditionPoolRoleUnbound tells whether nobody is bound to the role that
	// limits a portal token for the pools (reportPoolRole). Ready does not wait
	// for it.
	ConditionPoolRoleUnbound = "PoolRoleUnbound"
	ConditionPermissions     = "PermissionsReady"
	ConditionPoolsAvailable  = "PoolsAvailable"
	ConditionReady           = "Ready"
	ConditionDeleting        = "Deleting"
)

// Reasons of the SpecValid condition that leave the application running
// with the last valid spec.
const (
	ReasonInvalidSpec      = "InvalidSpec"
	ReasonNamespaceChanged = "NamespaceChanged"
)

// ReasonPoolNamesUnknown: not all names of the managed pools can be read. A
// missing policy that must hold them was made with those that can, and a new
// pool of the spec is not accepted.
const ReasonPoolNamesUnknown = "PoolNamesUnknown"

// Reasons of the PoolsAvailable condition (and of Ready, for those that
// stop the install).
const (
	// ReasonUnprotectedDeviceClasses: a DeviceClass outside the pools may
	// select a pool driver's devices (pools.Bypassing).
	ReasonUnprotectedDeviceClasses = pools.ReasonUnprotectedDeviceClasses
	// ReasonPoolDriverUnknown: a pool's DeviceClass pins no driver, so the
	// classes that bypass the pool cannot be found (pools.PoolDrivers).
	ReasonPoolDriverUnknown = "PoolDriverUnknown"
	// ReasonListFailed: the DeviceClasses cannot be listed.
	ReasonListFailed = "ListFailed"
	// ReasonDeviceClassesUnknown is the reason of Ready on a first install
	// while the DeviceClasses cannot be listed.
	ReasonDeviceClassesUnknown = "DeviceClassesUnknown"
	// ReasonDeviceClassMissing: a pool has no DeviceClass yet and no other
	// class could reach its unknown driver; the install goes on.
	ReasonDeviceClassMissing = "DeviceClassMissing"
	// ReasonDeviceClassMissingUnprotected: a pool has no DeviceClass yet,
	// so its drivers are unknown, and DeviceClasses outside the pools that
	// are not acknowledged exist; the install is held.
	ReasonDeviceClassMissingUnprotected = "DeviceClassMissingUnprotected"
)

// ConditionFor is the condition type that reports a part.
func ConditionFor(p Part) string { return string(p) + "Ready" }

// Requeue intervals.
const (
	resyncPeriod   = 10 * time.Minute
	waitShort      = 5 * time.Second
	waitRollout    = 10 * time.Second
	waitAssignment = 30 * time.Second
)

// DefaultFenceSettle is how long after creating or repairing the write
// protection the operator still counts every generation of the
// OpenGPUaaS it sees as untrusted: the API server enforces a new policy a
// moment after it is written.
//
// The settle period is load-bearing: the operator assumes that every API
// server enforces the policy within it, and that the clocks of the operator
// and the API server differ by less than it. A OpenGPUaaS with a new UID
// is trusted only when created more than one further settle period after
// the record's due time (checkTrust); a shorter period, or a larger clock
// skew, would let a write made before the policy was enforced pass for a
// cluster administrator's.
const DefaultFenceSettle = 30 * time.Second

// DefaultClientSettle is how long the OAuth client must be written and found
// right, without a failure in between, before the login asks for the scope of
// PoolEditorRole (askPoolScope). Each change of mind rolls the proxy out, so a
// client that fails now and then must not turn it to and fro.
const DefaultClientSettle = 10 * time.Minute

var (
	routeGVK   = schema.GroupVersionKind{Group: "route.openshift.io", Version: "v1", Kind: "Route"}
	ingressGVK = schema.GroupVersionKind{Group: "config.openshift.io", Version: "v1", Kind: "Ingress"}
	vapGVK     = schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1", Kind: "ValidatingAdmissionPolicy"}

	ingressControllerGVK = schema.GroupVersionKind{Group: "operator.openshift.io", Version: "v1", Kind: "IngressController"}
)

// IngressConfigName is the cluster's ingress configuration, whose
// spec.domain bounds the route host.
const IngressConfigName = "cluster"

// Reconciler reconciles the OpenGPUaaS named cluster into the application.
type Reconciler struct {
	// Client reads the OpenGPUaaS from the cache and writes it.
	Client client.Client
	// Kube applies and reads the application's objects.
	Kube Kube
	// Discovery tells whether OpenShift AI is there (findOpenShiftAI).
	Discovery Discovery
	// Images are the default images.
	Images Images
	// OperatorNamespace is the operator's own namespace; with
	// OperatorServiceAccountName it gives the user name the write
	// protection admits.
	OperatorNamespace string
	// OperatorUID is the UID of the operator's ServiceAccount, read at
	// start, which the write protection admits with the user name.
	OperatorUID string
	// FenceSettle overrides DefaultFenceSettle (tests).
	FenceSettle time.Duration
	// ClientSettle overrides DefaultClientSettle (tests).
	ClientSettle time.Duration
	// TypeCheckWait overrides DefaultTypeCheckWait (tests).
	TypeCheckWait time.Duration
	// SettleRetry overrides waitShort between SettleFence's retries (tests).
	SettleRetry time.Duration
	// Now overrides time.Now (tests).
	Now func() time.Time
	// obsoletePruned is set once pruneObsoletePolicies has run in this process.
	obsoletePruned bool // one reconcile at a time, so no lock
	// openShiftAIRemoved is set once the objects of the OpenShift AI option,
	// off, were looked for and removed in this process.
	openShiftAIRemoved bool
	// removals and removalSaid are what is remembered of the pools being
	// removed, and what was last logged of each, by name.
	removals    map[string]RemovalMemory
	removalSaid map[string]string
	// classMemory is since when the name of each managed pool is protected, by
	// the UID of its GPUPoolClass.
	classMemory map[types.UID]ClassMemory
	// namesSeen are the pool names this process knows to be in each policy
	// that holds a list of them.
	namesSeen map[string][]string
	// namesBack are those that were missing in a policy and are back, until
	// countNamesBack has said so at the end of the pass.
	namesBack map[string][]string
	// poolNamesLost is set while the list of the used pool names is lost, so
	// that it is logged once.
	poolNamesLost bool
	// guardSeen is since when the guard of the pool editor role is in force.
	guardSeen guardSight
	// clientGood is since when each look found the OAuth client written and
	// right for the scope of that role; zero: not at the last one.
	clientGood time.Time
	// claimGuards is since when the policies that refuse the claims of others
	// are as they are, as last seen in force.
	claimGuards guardSight
	// claimsLooked is when reportOutsideClaims last looked, for claimsPools and
	// with claimsState, and claimsSaid is what it said.
	claimsLooked time.Time
	claimsPools  []string
	claimsState  claimsState
	claimsSaid   metav1.Condition
}

func (r *Reconciler) identity() Identity { return OperatorIdentity(r.OperatorNamespace, r.OperatorUID) }

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Reconciler) fenceSettle() time.Duration {
	if r.FenceSettle > 0 {
		return r.FenceSettle
	}
	return DefaultFenceSettle
}

func (r *Reconciler) clientSettle() time.Duration { return cmp.Or(r.ClientSettle, DefaultClientSettle) }

// SetupWithManager registers the reconciler. The OpenGPUaaS is watched,
// and the deletion of the parameter ConfigMap (the manager's cache must be
// built with CacheOptions); the rest of the application is repaired on
// every resync. What the verdicts on the GPUPoolClasses depend on is watched
// for them: the classes (their spec), the DeviceClasses and ResourceSlices,
// and the OpenGPUaaS with its status, which holds the pools in force. One look
// is asked for at the start, as a cluster may have none of these yet.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("opengpuaas").
		// Deletion bumps the generation too; the operator's own status
		// writes do not trigger a reconcile.
		For(&v1alpha1.OpenGPUaaS{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.ConfigMap{}, paramsHandler, builder.WithPredicates(r.paramsDeleted())).
		Watches(&v1alpha1.GPUPoolClass{}, poolClassesHandler, builder.OnlyMetadata, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.GPUPoolClass{}, handler.EnqueueRequestsFromMapFunc(installRequest), builder.OnlyMetadata, builder.WithPredicates(poolComesOrGoes)).
		Watches(&resourcev1.DeviceClass{}, poolClassesHandler, builder.OnlyMetadata).
		Watches(&resourcev1.ResourceSlice{}, poolClassesHandler, builder.OnlyMetadata).
		Watches(&v1alpha1.OpenGPUaaS{}, poolClassesHandler).
		WatchesRawSource(poolClassesStart).
		Complete(r)
}

// Reconcile implements reconcile.Reconciler.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, err error) {
	defer r.countNamesBack(ctx)
	if req == poolClassesRequest {
		return r.ReconcilePoolClasses(ctx)
	}
	var cr v1alpha1.OpenGPUaaS
	if err := r.Client.Get(ctx, req.NamespacedName, &cr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if cr.Name != v1alpha1.OpenGPUaaSName {
		// The CRD refuses any other name; nothing to do.
		return ctrl.Result{}, nil
	}
	// The protection of the GPUPoolClasses never holds back the application: a
	// failure is returned with the rest, so it is logged and tried again.
	poolClasses := errors.Join(r.ProtectPoolClasses(ctx), r.KeepPoolEditorGuard(ctx))
	defer func() { err = errors.Join(err, poolClasses) }()
	// Nothing is done while the OpenGPUaaS is not protected: whoever
	// could write it could choose what the operator runs and removes.
	record, err := r.Protect(ctx)
	if err != nil {
		msg := "the operator does not reconcile until the ValidatingAdmissionPolicy and binding " + WriteProtectionPolicy + " guard this resource: " + err.Error()
		setCondition(&cr, ConditionWriteProtection, false, "NotInPlace", msg)
		notReady(&cr, "WriteProtectionNotInPlace", msg)
		again := r.reportOutsideClaims(ctx, &cr)
		return sooner(ctrl.Result{RequeueAfter: waitAssignment}, again), r.updateStatus(ctx, &cr)
	}
	// Trust is decided on the OpenGPUaaS as the API server holds it after
	// the record was read, not on the cache: a record settled with no
	// OpenGPUaaS trusts any that appears later, which a stale copy of one
	// that existed during the repair must not pass for.
	if err := r.Kube.Get(ctx, req.NamespacedName, &cr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	r.reportPoolRole(ctx, &cr)
	setCondition(&cr, ConditionWriteProtection, true, "InPlace", "only cluster administrators and the operator may write this resource")
	// Nor while the spec may have been written when it was not protected.
	if res, untrusted := r.checkTrust(&cr, record); untrusted {
		again := r.reportOutsideClaims(ctx, &cr)
		return sooner(res, again), r.updateStatus(ctx, &cr)
	}
	if !cr.DeletionTimestamp.IsZero() {
		res, err := r.uninstall(ctx, &cr)
		if errors.Is(err, errFinalizerRemoved) {
			return ctrl.Result{}, nil
		}
		return res, errors.Join(err, r.updateStatus(ctx, &cr))
	}
	if !controllerutil.ContainsFinalizer(&cr, Finalizer) {
		if err := r.setFinalizer(ctx, &cr, true); err != nil {
			return ctrl.Result{}, err
		}
	}
	res, err := r.install(ctx, &cr)
	// The MIG mode and what the pools' drivers publish, from the GPUPools,
	// refreshed on every reconcile (the resync included).
	r.setMIGStatus(ctx, &cr)
	// Behind the install, so that it sees the pools and the policies as this
	// pass leaves them. That they are written does not yet mean that every API
	// server follows them, so it may ask for an earlier pass.
	res = sooner(res, r.reportOutsideClaims(ctx, &cr))
	cr.Status.ObservedGeneration = cr.Generation
	return res, errors.Join(err, r.updateStatus(ctx, &cr))
}

// Protect checks the policy guarding the OpenGPUaaS and applies it again
// when it is missing or differs, recording the generation of the
// OpenGPUaaS at that moment as untrusted; until the record is settled it
// adds every newer generation it reads. It returns the record in force (nil:
// nothing is untrusted). cmd/operator calls it before the first reconcile,
// and the reconciler on every reconcile.
func (r *Reconciler) Protect(ctx context.Context) (*FenceRecord, error) {
	record, repaired, err := EnsureWriteProtection(ctx, r.Kube, r.identity(), r.liveIdentity, r.now())
	if repaired && err == nil {
		ctrl.LoggerFrom(ctx).Info("applied the write protection of the OpenGPUaaS; the generation of the OpenGPUaaS is untrusted until a cluster administrator changes the spec",
			"policy", WriteProtectionPolicy, "untrustedGeneration", record.UntrustedGeneration)
	}
	if err != nil {
		return nil, err
	}
	if record == nil || record.Settled {
		return record, nil
	}
	// The time is taken before the read: a record settled at or after its
	// due time holds every generation written before then.
	now := r.now()
	live, err := r.liveCR(ctx)
	if err != nil {
		return nil, err
	}
	next := *record
	next.UntrustedGeneration = max(next.UntrustedGeneration, live.generation)
	// The OpenGPUaaS found last: one created again within the settle
	// period keeps the highest generation seen as its untrusted one. Whether
	// it was already deleted is recorded from the same read, so that the
	// deletion is judged without comparing the API server's clock with the
	// operator's.
	next.UntrustedUID = live.uid
	next.UntrustedDeleted = live.deleting
	next.Settled = next.Due(now, r.fenceSettle())
	if next != *record {
		if err := ApplyWriteProtection(ctx, r.Kube, r.identity(), &next); err != nil {
			return nil, err
		}
	}
	return &next, nil
}

// SettleFence calls Protect until the record is settled or ctx ends: with
// no OpenGPUaaS there is no reconcile to settle a record made at start.
func (r *Reconciler) SettleFence(ctx context.Context) error {
	var logged string // no OpenGPUaaS yet means no condition reports a failing Protect: say each distinct error once
	for {
		record, err := r.Protect(ctx)
		wait := waitShort
		if r.SettleRetry > 0 {
			wait = r.SettleRetry
		}
		if err == nil {
			if record == nil || record.Settled {
				return nil
			}
			wait = max(time.Second, time.Until(record.RepairedAt.Add(r.fenceSettle())))
		} else if msg := err.Error(); msg != logged {
			logged = msg
			ctrl.LoggerFrom(ctx).Error(err, "cannot settle the write protection of the OpenGPUaaS; retrying", "policy", WriteProtectionPolicy)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// liveIdentity reads the generation and UID of the OpenGPUaaS from the
// API server (not the cache); 0 and "" when there is none.
func (r *Reconciler) liveIdentity(ctx context.Context) (int64, string, error) {
	live, err := r.liveCR(ctx)
	return live.generation, live.uid, err
}

// liveState is what a settle read records of the OpenGPUaaS.
type liveState struct {
	generation int64
	uid        string
	deleting   bool
}

// liveCR reads the OpenGPUaaS from the API server (not the cache); the
// zero liveState when there is none.
func (r *Reconciler) liveCR(ctx context.Context) (liveState, error) {
	var cr v1alpha1.OpenGPUaaS
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, &cr); err != nil {
		if apierrors.IsNotFound(err) {
			return liveState{}, nil
		}
		return liveState{}, err
	}
	return liveState{generation: cr.Generation, uid: string(cr.UID), deleting: !cr.DeletionTimestamp.IsZero()}, nil
}

// checkTrust reports whether the spec is untrusted: the record is not
// settled yet, or the OpenGPUaaS is the one the record names (same UID)
// and its generation is not greater than the untrusted one. A OpenGPUaaS
// with another UID was created after the settling read, while the policy
// was enforced, by a cluster administrator; it is trusted only when its
// creationTimestamp (the API server's clock, to the second) is after the
// record's due time plus a margin of one more settle period, against a
// policy enforced late or a skew between the clocks. One created within
// the margin stays untrusted: a cluster administrator deletes it and
// creates it again. Then nothing is installed, changed or removed.
//
// A deletion increases the generation too, so a OpenGPUaaS deleted after
// the record settled must be one generation further, a change of the spec
// made after the review (spec.reviewed), before the operator removes the
// application: its status, which decides what is removed, may have been
// rewritten while the protection was missing. Whether the deletion came
// after the settling read is told by that read (UntrustedDeleted), not by
// comparing the deletionTimestamp with the operator's clock.
func (r *Reconciler) checkTrust(cr *v1alpha1.OpenGPUaaS, record *FenceRecord) (ctrl.Result, bool) {
	var untrusted int64
	if record != nil {
		untrusted = record.UntrustedGeneration
	}
	cr.Status.UntrustedGeneration = untrusted
	if record == nil {
		setCondition(cr, ConditionSpecUntrusted, false, "Trusted", "the spec was written while the write protection was in place")
		return ctrl.Result{}, false
	}
	if record.Settled && string(cr.UID) != record.UntrustedUID {
		trustedAfter := record.RepairedAt.Add(2 * r.fenceSettle())
		if cr.CreationTimestamp.Time.After(trustedAfter) {
			setCondition(cr, ConditionSpecUntrusted, false, "Trusted", "the spec was written while the write protection was in place")
			return ctrl.Result{}, false
		}
		msg := fmt.Sprintf("this resource was created at %s, within %s of the repair of the write protection %s (%s): it may have been created before the API server enforced the policy, by someone who is not a cluster administrator, so the operator installs, changes and removes nothing. "+
			"A cluster administrator reviews it, deletes it (removing its finalizers if needed) and creates it again after %s",
			cr.CreationTimestamp.UTC().Format(time.RFC3339), 2*r.fenceSettle(), WriteProtectionPolicy, record.RepairedAt.UTC().Format(time.RFC3339), trustedAfter.UTC().Format(time.RFC3339))
		setCondition(cr, ConditionSpecUntrusted, true, "CreatedDuringRepair", msg)
		notReady(cr, "SpecUntrusted", msg)
		return ctrl.Result{RequeueAfter: resyncPeriod}, true
	}
	if record.Settled && cr.Generation > untrusted {
		deletedAfter := !cr.DeletionTimestamp.IsZero() && !record.UntrustedDeleted
		if !deletedAfter || cr.Generation > untrusted+1 {
			setCondition(cr, ConditionSpecUntrusted, false, "Trusted", "the spec was written while the write protection was in place")
			return ctrl.Result{}, false
		}
		msg := fmt.Sprintf("this resource was deleted without a review since the write protection %s was repaired (%s): its status, which says what the operator removes, may have been rewritten by someone who is not a cluster administrator, so nothing is removed. "+
			"A cluster administrator reviews it (oc get opengpuaas cluster -o yaml: status.namespace above all) and then changes the spec, for example spec.reviewed "+
			`(oc patch opengpuaas cluster --type=merge -p '{"spec":{"reviewed":"<date>"}}'); the removal then proceeds`,
			WriteProtectionPolicy, record.RepairedAt.UTC().Format(time.RFC3339))
		setCondition(cr, ConditionSpecUntrusted, true, "DeletedUnreviewed", msg)
		notReady(cr, "SpecUntrusted", msg)
		return ctrl.Result{RequeueAfter: resyncPeriod}, true
	}
	msg := fmt.Sprintf("the write protection %s was missing or loosened until %s: generation %d of this resource may have been written by someone who is not a cluster administrator, so the operator installs, changes and removes nothing. "+
		"A cluster administrator reviews the spec (oc get opengpuaas cluster -o yaml) and then changes it, for example spec.reviewed "+
		`(oc patch opengpuaas cluster --type=merge -p '{"spec":{"reviewed":"<date>"}}'); an annotation change does not increase metadata.generation and does not count`,
		WriteProtectionPolicy, record.RepairedAt.UTC().Format(time.RFC3339), untrusted)
	res := ctrl.Result{RequeueAfter: resyncPeriod}
	if !record.Settled {
		msg += "; a change made within " + r.fenceSettle().String() + " of the repair is untrusted as well"
		res.RequeueAfter = max(time.Second, record.RepairedAt.Add(r.fenceSettle()).Sub(r.now()))
	}
	setCondition(cr, ConditionSpecUntrusted, true, "WriteProtectionRepaired", msg)
	notReady(cr, "SpecUntrusted", msg)
	return res, true
}

func (r *Reconciler) updateStatus(ctx context.Context, cr *v1alpha1.OpenGPUaaS) error {
	err := r.Client.Status().Update(ctx, cr)
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		return nil // reconciled again on the next event or resync
	}
	return err
}

// setFinalizer adds or removes the operator's finalizer. The update is made
// on the OpenGPUaaS as the API server holds it (unstructured), at the
// resourceVersion of cr: a typed round trip rewrites spec values (a
// duration "168h" comes back as "168h0m0s"), and the write protection
// admits the operator's update of the main resource only when the spec is
// unchanged.
func (r *Reconciler) setFinalizer(ctx context.Context, cr *v1alpha1.OpenGPUaaS, present bool) error {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("OpenGPUaaS"))
	if err := r.Kube.Get(ctx, client.ObjectKeyFromObject(cr), u); err != nil {
		return err
	}
	if u.GetUID() != cr.UID {
		return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("opengpuaas").GroupResource(), cr.Name, errors.New("the OpenGPUaaS was created again"))
	}
	u.SetResourceVersion(cr.ResourceVersion)
	if present {
		controllerutil.AddFinalizer(u, Finalizer)
	} else {
		controllerutil.RemoveFinalizer(u, Finalizer)
	}
	if err := r.Client.Update(ctx, u); err != nil {
		return err
	}
	cr.Finalizers = u.GetFinalizers()
	cr.ResourceVersion = u.GetResourceVersion()
	return nil
}

func setCondition(cr *v1alpha1.OpenGPUaaS, typ string, ok bool, reason, msg string) {
	status := metav1.ConditionFalse
	if ok {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
		Type: typ, Status: status, Reason: reason, Message: msg, ObservedGeneration: cr.Generation,
	})
}

func notReady(cr *v1alpha1.OpenGPUaaS, reason, msg string) {
	setCondition(cr, ConditionReady, false, reason, msg)
}

// applyPart applies objects in order and reports the part.
// applyRBAC applies the roles, then deletes 0.1's fence: the portal's role must
// have lost the right the fence guarded before the fence goes. Once per process.
func (r *Reconciler) applyRBAC(ctx context.Context, cr *v1alpha1.OpenGPUaaS, objs []*unstructured.Unstructured) error {
	if err := r.applyPart(ctx, cr, PartRBAC, objs); err != nil {
		return err
	}
	if r.obsoletePruned {
		return nil
	}
	if err := r.pruneObsoletePolicies(ctx); err != nil {
		return err
	}
	r.obsoletePruned = true
	return nil
}

func (r *Reconciler) applyPart(ctx context.Context, cr *v1alpha1.OpenGPUaaS, p Part, objs []*unstructured.Unstructured) error {
	incomplete := "" // the first policy whose pool names are not all known
	var on error     // a policy has the device-plugin names of before (errStackSwitchOn)
	for _, u := range objs {
		var err error
		switch {
		case u.GetKind() == "Secret":
			// The scraper's token Secret (decision 84): created when missing,
			// never applied, whose answer would carry the token.
			if err = r.Kube.Create(ctx, u.DeepCopy()); apierrors.IsAlreadyExists(err) {
				err = nil
			}
		case u.GetKind() == vapGVK.Kind && namePolicies[u.GetName()] != "":
			err = r.applyNamed(ctx, u)
			switch {
			case errors.Is(err, errPoolNames):
				incomplete = cmp.Or(incomplete, fmt.Sprintf("the policy %s: %v", u.GetName(), err))
				err = nil // the other policies protect the pools too
			case errors.Is(err, errStackSwitchOn):
				on, err = err, nil // the caller turns it off, and comes again
			case apierrors.IsConflict(err), apierrors.IsAlreadyExists(err):
				return err // somebody writes it at the same time: the next pass
			}
		default:
			err = r.Kube.Apply(ctx, u)
		}
		if err != nil {
			msg := fmt.Sprintf("%s %s: %v", u.GetKind(), u.GetName(), err)
			if u.GetKind() == "OAuthClient" {
				// The object carries the client secret: report the reason only.
				msg = fmt.Sprintf("OAuthClient %s: %s", u.GetName(), apierrors.ReasonForError(err))
			}
			setCondition(cr, ConditionFor(p), false, "ApplyFailed", msg)
			notReady(cr, "ApplyFailed", string(p)+": "+msg)
			return errors.New(msg)
		}
	}
	if incomplete != "" {
		setCondition(cr, ConditionFor(p), false, ReasonPoolNamesUnknown, incomplete)
		notReady(cr, ReasonPoolNamesUnknown, string(p)+": "+incomplete)
		return errors.New(incomplete)
	}
	if on != nil {
		return on
	}
	setCondition(cr, ConditionFor(p), true, "Applied", fmt.Sprintf("%d objects applied", len(objs)))
	return nil
}

// install validates the spec and applies it. An invalid spec, or one that
// names another namespace than the one installed into, or gives a new pool the
// name of a managed one, is not applied:
// the operator keeps repairing drift with the last valid spec
// (status.appliedSpec) on every resync and reports why the current one is
// refused.
func (r *Reconciler) install(ctx context.Context, cr *v1alpha1.OpenGPUaaS) (ctrl.Result, error) {
	st := &cr.Status
	domain, domainErr := r.ingressDomain(ctx)
	check := func(s Settings) (string, string) {
		if err := s.Validate(r.OperatorNamespace, domain); err != nil {
			msg := err.Error()
			if domainErr != nil && s.RouteHost != "" {
				msg += " (reading ingresses.config.openshift.io/" + IngressConfigName + ": " + string(apierrors.ReasonForError(domainErr)) + ")"
			}
			return ReasonInvalidSpec, msg
		}
		if st.Namespace != "" && st.Namespace != s.Namespace {
			return ReasonNamespaceChanged, fmt.Sprintf("the application is installed in %s; delete this OpenGPUaaS and create it again to move it", st.Namespace)
		}
		return "", ""
	}
	s := FromSpec(cr.Spec, r.Images)
	refused, refusal := check(s)
	var namesErr error
	if refused == "" {
		refused, refusal, namesErr = r.refuseManagedNames(ctx, cr)
	}
	if refused == "" {
		msg := "the spec is valid"
		if cr.Spec.Idle.Release == v1alpha1.IdleReleaseOn || cr.Spec.Idle.ReleaseDelay != nil {
			msg += "; idle.release and idle.releaseDelay have no effect in 0.3: no reservation is released for inactivity"
		}
		setCondition(cr, ConditionSpecValid, true, "Valid", msg)
		st.AppliedSpec = cr.Spec.DeepCopy()
		return r.apply(ctx, cr, s)
	}
	setCondition(cr, ConditionSpecValid, false, refused, refusal)
	if st.AppliedSpec == nil {
		notReady(cr, refused, "the spec is refused and no earlier spec was applied; nothing was applied")
		return ctrl.Result{RequeueAfter: resyncPeriod}, namesErr
	}
	last, hold := FromSpec(*st.AppliedSpec, r.Images), ""
	if last.SwitchGPUStack && len(last.uncountedGPUNames())+len(s.uncountedGPUNames()) > 0 {
		// A name the switch does not count, in the spec applied by a version
		// that accepted it (refused too, it would end every repair) or in the
		// refused one: the device plugin may publish it already. The text does
		// not say that the switch is off: apply can stop before it writes that.
		last.SwitchGPUStack = false
		hold = "; the GPU stack switch has to go off: until the key " + pools.ParamSwitchGPUStack + " of the ConfigMap " + PolicyParamsConfigMap +
			" is \"false\", bring no node back to OpenGPUaaS"
	}
	if again, why := check(last); again != "" {
		notReady(cr, refused, "the spec is refused and the last applied spec is no longer valid ("+why+"); nothing was applied"+hold)
		return ctrl.Result{RequeueAfter: resyncPeriod}, namesErr
	}
	res, err := r.apply(ctx, cr, last)
	notReady(cr, refused, "the spec is refused; the application is kept in step with the last valid spec"+hold)
	if err == nil && (res.RequeueAfter == 0 || res.RequeueAfter > resyncPeriod) {
		res = ctrl.Result{RequeueAfter: resyncPeriod}
	}
	return res, errors.Join(err, namesErr)
}

// apply applies valid settings: the application, then the OpenShift AI
// option, which reports on its own condition and never fails the rest.
func (r *Reconciler) apply(ctx context.Context, cr *v1alpha1.OpenGPUaaS, s Settings) (ctrl.Result, error) {
	application, err := r.applicationSettings(ctx, s)
	if err != nil {
		return ctrl.Result{}, err
	}
	res, err := r.applyApplication(ctx, cr, application)
	return r.openShiftAI(ctx, cr, s, res), err
}

// applyApplication applies the application, in the order of InstallOrder.
func (r *Reconciler) applyApplication(ctx context.Context, cr *v1alpha1.OpenGPUaaS, s Settings) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	st := &cr.Status

	host := st.RouteHost
	if s.RouteHost != "" {
		host = s.RouteHost
	}
	if host != "" {
		s.PublicURL = "https://" + host
	}
	want, err := Render(s)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The settings the policies carry are read from the live policies.
	live, err := r.livePolicies(ctx, want)
	if err != nil {
		return ctrl.Result{}, err
	}
	managed, managedErr := r.managedPools(ctx, cr, s.Pools, live)
	if len(managed) > 0 {
		s.ManagedPools = managed
		if want, err = Render(s); err != nil {
			return ctrl.Result{}, err
		}
	}
	// The namespace carries the install marker whenever it is applied:
	// server-side apply would otherwise remove it.
	nsObj := want.Find("Namespace", s.Namespace)
	if nsObj == nil {
		return ctrl.Result{}, fmt.Errorf("the render has no namespace %s", s.Namespace)
	}
	if cr.UID == "" {
		return ctrl.Result{}, errors.New("the OpenGPUaaS has no UID")
	}
	annotations := nsObj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[InstallMarkerAnnotation] = string(cr.UID)
	nsObj.SetAnnotations(annotations)

	// Before anything is written: the rights uninstall will need, and a
	// namespace the application may take.
	if ok, err := r.preflight(ctx, cr, s); !ok || err != nil {
		return ctrl.Result{RequeueAfter: waitAssignment}, err
	}
	carriedLive := CarriedPolicySettings(live)
	// Nor while a DeviceClass outside the pools may select a pool driver's
	// devices, or the pool drivers are unknown: the write protection covers
	// the pools only, so claims through such a class would hold GPUs
	// outside the rules. An installed system keeps its fences, roles and
	// parameters repaired (repairGated), also when the DeviceClasses cannot
	// be listed; a first install stops here.
	poolsOK, listErr := r.checkPools(ctx, cr, s, carriedLive, live)
	// Nor while the managed pools are not known: no list gets shorter for it.
	if managedErr != nil {
		if poolsOK {
			msg := "the managed pools are not known, so the pools stay as they are: " + managedErr.Error()
			setCondition(cr, ConditionPoolsAvailable, false, ReasonPoolNamesUnknown, msg)
			notReady(cr, ReasonPoolNamesUnknown, msg)
		}
		poolsOK = false
		if !errors.Is(managedErr, errPoolNamesLost) { // then an administrator must help
			listErr = errors.Join(listErr, managedErr)
		}
	}
	if !poolsOK && st.Namespace == "" {
		if listErr != nil {
			return ctrl.Result{}, listErr
		}
		return ctrl.Result{RequeueAfter: waitAssignment}, nil
	}
	if ok, res, err := r.acceptNamespace(ctx, cr, s.Namespace, want); !ok || err != nil {
		return res, err
	}
	// 0. The install marker, before anything else: from now on the
	// operator's own ReplicaSets and Pods do not stop the install.
	if err := r.Kube.Apply(ctx, nsObj); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		msg := fmt.Sprintf("cannot write the install marker on the namespace %s: %v", s.Namespace, err)
		setCondition(cr, ConditionFor(PartNamespace), false, "MarkFailed", msg)
		notReady(cr, "ApplyFailed", string(PartNamespace)+": "+msg)
		return ctrl.Result{}, errors.New(msg)
	}
	// The GPU stack switch goes off before the policies, which can wait for
	// their type check or for the pools. Refused, it does not stop the pass: the
	// policy that refuses it may be one that this pass repairs (applyPolicies).
	refused := false
	before := meta.FindStatusCondition(st.Conditions, ConditionReady).DeepCopy()
	defer func() { readyAgain(cr, before) }()
	if !s.SwitchGPUStack {
		if err := r.stackSwitchOff(ctx, s.Namespace); err != nil {
			refused = true
			reportStackSwitch(cr, err)
			log.Error(err, "the policies are applied first")
		}
	}

	// Both normal and gated reconciliation apply the remaining accounts.
	// Never replay the namespace write with its pre-marker version.
	want[PartNamespace] = slices.DeleteFunc(want[PartNamespace], func(u *unstructured.Unstructured) bool { return u == nsObj })
	desired := s.PolicySettings()
	if !poolsOK {
		var likely []string
		if managedErr != nil {
			if likely, err = r.likelyManaged(ctx); err != nil {
				// Nothing says for certain which settings a policy must protect.
				return ctrl.Result{}, errors.Join(listErr, err)
			}
		}
		kept := heldPolicySettings(carriedLive, st.PolicySettings, desired, likely...)
		res, err := r.repairGated(ctx, cr, s, want, kept, desired, refused)
		if listErr != nil {
			return ctrl.Result{}, errors.Join(err, listErr)
		}
		return res, err
	}
	transitional := TransitionalPolicySettings(carriedLive, desired)
	inTransition := !SamePolicySettings(transitional, desired)
	trans, err := Render(s.WithPolicySettings(transitional))
	if err != nil {
		return ctrl.Result{}, err
	}

	// 1. The namespace and the ServiceAccounts.
	if err := r.applyPart(ctx, cr, PartNamespace, want[PartNamespace]); err != nil {
		return ctrl.Result{}, err
	}
	st.Namespace = s.Namespace
	// 2. The policies and their bindings, loosened first: they carry the
	// transitional settings until the Deployments carry the new ones. No
	// role or binding of the application exists before them. The bindings
	// only once the API server has type-checked every policy without a
	// warning (applyPolicies), and nothing after them otherwise.
	ok, on, res, err := r.applyPolicies(ctx, cr, trans[PartPolicies], refused)
	if err != nil || !ok {
		return res, err
	}
	carried := transitional
	st.PolicySettings = &carried
	if inTransition {
		setCondition(cr, ConditionFor(PartPolicies), false, "Transitional", transitionalMessage(transitional, desired))
		reportHeldNames(cr, on)
	}
	// 3. Roles, ClusterRoles and their bindings.
	if err := r.applyRBAC(ctx, cr, want[PartRBAC]); err != nil {
		return ctrl.Result{}, err
	}
	// 4. The parameter ConfigMap, with the transitional settings.
	if err := r.applyParameters(ctx, cr, trans[PartConfiguration], trans[PartPolicies], on); err != nil {
		return ctrl.Result{}, err
	}
	// 5. Services, NetworkPolicies, ServiceMonitors.
	if err := r.applyPart(ctx, cr, PartNetwork, want[PartNetwork]); err != nil {
		return ctrl.Result{}, err
	}
	// The fence of the operator's create on Secrets, before the one Secret
	// it creates (decision 84).
	for _, u := range SecretRestriction(r.identity()) {
		if err := r.Kube.Apply(ctx, u); err != nil {
			setCondition(cr, ConditionFor(PartMonitoring), false, "ApplyFailed", fmt.Sprintf("%s %s: %v", u.GetKind(), u.GetName(), err))
			return ctrl.Result{}, err
		}
	}
	if err := r.applyPart(ctx, cr, PartMonitoring, want[PartMonitoring]); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.switchMonitoring(ctx, s); err != nil {
		setCondition(cr, ConditionFor(PartMonitoring), false, "ApplyFailed", err.Error())
		return ctrl.Result{}, err
	}
	if s.MonitoringMode == v1alpha1.MonitoringUserWorkload {
		if why := r.userWorkloadDisabled(ctx); why != "" {
			setCondition(cr, ConditionFor(PartMonitoring), false, ReasonUserWorkloadMonitoringDisabled,
				"user workload monitoring is not enabled ("+why+"): nothing scrapes the controller and the portal until a cluster administrator sets enableUserWorkload: true there")
		}
	}
	// 6. The Route, and its host.
	if err := r.applyPart(ctx, cr, PartRoute, want[PartRoute]); err != nil {
		return ctrl.Result{}, err
	}
	route, err := r.route(ctx, s.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	actual := routeHost(route)
	if actual == "" {
		setCondition(cr, ConditionFor(PartRoute), false, "WaitingForHost", "the Route has no host yet")
		r.withdrawRedirect(ctx, cr, want, s.Namespace)
		notReady(cr, "WaitingForHost", "the Route has no host yet")
		return ctrl.Result{RequeueAfter: waitShort}, nil
	}
	if actual != host {
		// Render again with the host the router assigned.
		st.RouteHost = actual
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	st.RouteHost = actual
	// The redirect URI and the public URL only for a host the router
	// admitted this Route for: another Route may have claimed it first.
	if ok, reason, msg := RouteAdmission(route, actual); !ok {
		setCondition(cr, ConditionRouteAdmitted, false, reason, msg)
		r.withdrawRedirect(ctx, cr, want, s.Namespace)
		notReady(cr, "RouteNotAdmitted", msg)
		wait := waitShort
		if reason != ReasonRouteNotYetAdmitted {
			wait = waitAssignment
		}
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	// Nor through a router that lets a Route of another namespace claim a
	// path under the same host (/oauth/callback included).
	if ok, reason, msg := RouterOwnership(route, actual, r.ingressController(ctx)); !ok {
		setCondition(cr, ConditionRouteAdmitted, false, reason, msg)
		r.withdrawRedirect(ctx, cr, want, s.Namespace)
		notReady(cr, "RouteNotAdmitted", msg)
		return ctrl.Result{RequeueAfter: waitAssignment}, nil
	}
	setCondition(cr, ConditionRouteAdmitted, true, "Admitted", "the router admitted the Route for "+actual)
	// 7. The public URL ConfigMap.
	if err := r.applyPart(ctx, cr, PartConfiguration, append(trans[PartConfiguration], PublicURLConfig(s.Namespace, s.PublicURL))); err != nil {
		return ctrl.Result{}, err
	}
	// 8. The OAuthClient with the client secret.
	oauthOK := r.applyOAuthClient(ctx, cr, s, want, actual)
	// 9. The Deployments, with the new settings.
	ask, askAgain, err := r.askPoolScope(ctx, cr, s.Namespace, oauthOK)
	if err != nil {
		return ctrl.Result{}, err
	}
	if s.PoolScope = ask; ask {
		if want, err = Render(s); err != nil {
			return ctrl.Result{}, err
		}
	}
	deployments := want[PartDeployments]
	if !ask {
		deployments = proxyFirst(deployments)
	}
	if err := r.applyPart(ctx, cr, PartDeployments, deployments); err != nil {
		return ctrl.Result{}, err
	}
	// 10. Wait for the rollout before tightening the policies.
	if msg, err := r.rolledOut(ctx, s.Namespace); err != nil {
		return ctrl.Result{}, err
	} else if msg != "" {
		setCondition(cr, ConditionFor(PartDeployments), false, "RollingOut", msg)
		notReady(cr, "RollingOut", msg)
		return ctrl.Result{RequeueAfter: waitRollout}, nil
	}
	if ask {
		poolScopeAsked(cr)
	}
	st.ObservedPools = s.allPools()
	setCondition(cr, ConditionFor(PartDeployments), true, "Available", "the three Deployments are rolled out")
	// 11. Tighten: the policies and the ConfigMap take the new settings.
	if inTransition {
		if ok, on, res, err := r.applyPolicies(ctx, cr, want[PartPolicies], false); err != nil || on != nil || !ok {
			return res, errors.Join(err, on)
		}
		carried = desired
		st.PolicySettings = &carried
		if err := r.applyPart(ctx, cr, PartConfiguration, append(want[PartConfiguration], PublicURLConfig(s.Namespace, s.PublicURL))); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("policy settings changed", "pools", desired.Pools, "teamLabel", desired.TeamLabel)
	}
	if !oauthOK {
		return ctrl.Result{RequeueAfter: waitAssignment}, nil
	}
	setCondition(cr, ConditionReady, true, "Ready", "the application is installed and rolled out")
	return ctrl.Result{RequeueAfter: cmp.Or(askAgain, resyncPeriod)}, nil
}

// heldPolicySettings are the settings the policies keep while checkPools
// holds a change: those the live policies carry (desired on a first
// install), but for the protected classes, which are those of both lists,
// carried first: a newly listed class only tightens the users' side
// (decision 48), so it is applied at once, and one being removed stays; and
// but for the managed pools, which are also those of desired, those written last
// (recorded, nil: none) and those there may be while they are not known (likely),
// in both lists and without the names made by hand: a policy that was lost or
// changed keeps protecting their settings, and a new pool is protected before
// it is offered.
func heldPolicySettings(carried, recorded *v1alpha1.OpenGPUaaSSettings, desired v1alpha1.OpenGPUaaSSettings, likely ...string) v1alpha1.OpenGPUaaSSettings {
	kept := desired
	if carried != nil {
		kept = WithFallbacks(*carried, desired)
	}
	if recorded != nil {
		likely = slices.Concat(recorded.ManagedPools, likely)
	}
	handMade := slices.DeleteFunc(slices.Clone(desired.Pools), func(name string) bool { return slices.Contains(desired.ManagedPools, name) })
	kept = withManaged(kept, handMade, slices.Concat(desired.ManagedPools, likely)...)
	for _, c := range desired.ProtectedDeviceClasses {
		if !slices.Contains(kept.ProtectedDeviceClasses, c) {
			kept.ProtectedDeviceClasses = append(kept.ProtectedDeviceClasses, c)
		}
	}
	return kept
}

// repairGated runs while checkPools holds the install of an installed
// system. It applies what the normal flow applies before the Route and the
// Deployments, so that nothing of it drifts during the hold: the namespace
// with its install marker and the ServiceAccounts; the policies with the
// settings the live policies carry (heldPolicySettings), so that a change of the
// settings neither loosens nor tightens anything while it is held, and
// their bindings only once the API server has type-checked them; the
// roles; the parameter ConfigMap with the same settings (read by
// gpureservation-policy, which denies without it, and by the controller,
// whose Deployment is not changed either); and the public URL
// ConfigMap, but only for the host the router admitted earlier
// (status.routeHost with RouteAdmitted true), since the Route is not
// checked during the hold. The Deployments and the OAuthClient wait until
// the DeviceClasses are fixed.
func (r *Reconciler) repairGated(ctx context.Context, cr *v1alpha1.OpenGPUaaS, s Settings, want Rendered, kept, desired v1alpha1.OpenGPUaaSSettings, switchRefused bool) (ctrl.Result, error) {
	applied := want
	if !SamePolicySettings(kept, desired) {
		var err error
		if applied, err = Render(s.WithPolicySettings(kept)); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.applyPart(ctx, cr, PartNamespace, want[PartNamespace]); err != nil {
		return ctrl.Result{}, err
	}
	ok, on, res, err := r.applyPolicies(ctx, cr, applied[PartPolicies], switchRefused)
	if err != nil || !ok {
		return res, err
	}
	cr.Status.PolicySettings = &kept
	if !SamePolicySettings(kept, desired) {
		setCondition(cr, ConditionFor(PartPolicies), false, "Held",
			"the policies keep "+settingsDescription(kept, desired)+" until the DeviceClasses let the change go on (PoolsAvailable)")
		reportHeldNames(cr, on)
	}
	if err := r.applyPart(ctx, cr, PartRBAC, want[PartRBAC]); err != nil {
		return ctrl.Result{}, err
	}
	config := applied[PartConfiguration]
	st := &cr.Status
	if st.RouteHost != "" && (s.RouteHost == "" || s.RouteHost == st.RouteHost) && meta.IsStatusConditionTrue(st.Conditions, ConditionRouteAdmitted) {
		config = append(slices.Clone(config), PublicURLConfig(s.Namespace, "https://"+st.RouteHost))
	}
	if err := r.applyParameters(ctx, cr, config, applied[PartPolicies], on); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: waitAssignment}, nil
}

// transitionalMessage says what the policies carry during a change of
// their settings.
func transitionalMessage(transitional, desired v1alpha1.OpenGPUaaSSettings) string {
	return "the policies carry " + settingsDescription(transitional, desired) + " until the Deployments are rolled out"
}

// settingsDescription names the policy settings of carried that differ
// from desired: pools, allocation pod image, toleration keys and
// protected DeviceClasses.
func settingsDescription(carried, desired v1alpha1.OpenGPUaaSSettings) string {
	var parts []string
	// During a change the lists hold the old names and the new ones. No blank
	// after the comma: the parts are set apart by one.
	list := func(names []string) string { return strings.ReplaceAll(pools.NameList(names), ", ", ",") }
	if !slices.Equal(carried.Pools, desired.Pools) {
		parts = append(parts, "pools "+list(carried.Pools))
	}
	if carried.AllocationPodImage != desired.AllocationPodImage {
		parts = append(parts, "allocation pod image "+carried.AllocationPodImage)
	}
	if !slices.Equal(carried.AllocationPodTolerationKeys, desired.AllocationPodTolerationKeys) {
		parts = append(parts, "allocation pod toleration keys "+list(carried.AllocationPodTolerationKeys))
	}
	if !slices.Equal(carried.ProtectedDeviceClasses, desired.ProtectedDeviceClasses) {
		parts = append(parts, "protected DeviceClasses "+list(carried.ProtectedDeviceClasses))
	}
	switch len(parts) {
	case 0:
		return "the settings of the spec"
	case 1:
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// ingressDomain returns spec.domain of the cluster's ingress configuration.
func (r *Reconciler) ingressDomain(ctx context.Context) (string, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(ingressGVK)
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: IngressConfigName}, u); err != nil {
		return "", err
	}
	domain, _, _ := unstructured.NestedString(u.Object, "spec", "domain")
	if domain == "" {
		return "", errors.New("spec.domain is empty")
	}
	return domain, nil
}

// preflight asks the API server, before anything is written, whether the
// operator may do what uninstall will need: delete the namespace and read
// the OAuth client Secret. Its ClusterRole names the default namespace and
// Secret only; a site that chooses others grants those rights by hand.
func (r *Reconciler) preflight(ctx context.Context, cr *v1alpha1.OpenGPUaaS, s Settings) (bool, error) {
	checks := []struct {
		what  string
		attrs authorizationv1.ResourceAttributes
	}{
		{"delete the namespace " + s.Namespace, authorizationv1.ResourceAttributes{Verb: "delete", Version: "v1", Resource: "namespaces", Namespace: s.Namespace, Name: s.Namespace}},
		{"get the Secret " + s.Namespace + "/" + s.OAuthClientSecret, authorizationv1.ResourceAttributes{Verb: "get", Version: "v1", Resource: "secrets", Namespace: s.Namespace, Name: s.OAuthClientSecret}},
	}
	var missing []string
	for _, c := range checks {
		attrs := c.attrs
		review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attrs}}
		if err := r.Kube.Create(ctx, review); err != nil {
			setCondition(cr, ConditionPermissions, false, "ReviewFailed", "cannot ask the API server for the operator's rights: "+string(apierrors.ReasonForError(err)))
			notReady(cr, "PermissionsUnknown", "cannot ask the API server for the operator's rights")
			return false, err
		}
		if !review.Status.Allowed {
			missing = append(missing, c.what)
		}
	}
	if len(missing) > 0 {
		msg := "the operator may not " + strings.Join(missing, " nor ") + ": grant these rights to its ServiceAccount (docs/install.md, \"Another namespace or Secret name\"); nothing is installed until then"
		setCondition(cr, ConditionPermissions, false, "Forbidden", msg)
		notReady(cr, "PermissionsMissing", msg)
		return false, nil
	}
	setCondition(cr, ConditionPermissions, true, "Granted", "the operator may delete the namespace and read the OAuth client Secret")
	return true, nil
}

const adoptionGrant = "opengpuaas-operator-adoption"

type adoptionDenied struct{ kind string }

func (e *adoptionDenied) Error() string { return "cannot list " + e.kind }

func (r *Reconciler) adoptionMessage(ns, kind string) string {
	return fmt.Sprintf("Cannot list %s in %s. Retrying in 30 seconds. A cluster administrator must verify exclusive control, both namespaces, the operator account and all RoleBindings including other names referencing this Role. Stop after any error or mismatch. Create only the missing object at each step.\n"+
		"If the binding already exists, verify its sole subject and exact local Role reference first. Creating the Role activates every reference. Only if the Role is absent:\n"+
		"oc -n %[2]s create role %[3]s --verb=list --resource=deployments.apps,replicasets.apps,statefulsets.apps,daemonsets.apps,jobs.batch,cronjobs.batch\n"+
		"Stop. Verify the Role before continuing, including on retry. Require exactly the two list rules above, one per group. Only if the binding is absent:\n"+
		"oc -n %[2]s create rolebinding %[3]s --role=%[3]s --serviceaccount=%[4]s:%[5]s", kind, ns, adoptionGrant, r.OperatorNamespace, OperatorServiceAccountName)
}

func (r *Reconciler) adoptionBinding(ns string, rb rbacv1.RoleBinding) bool {
	return rb.Namespace == ns && rb.Name == adoptionGrant && rb.DeletionTimestamp.IsZero() &&
		r.OperatorNamespace != "" && r.OperatorNamespace != ns &&
		rb.RoleRef == (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: adoptionGrant}) &&
		len(rb.Subjects) == 1 && rb.Subjects[0] == (rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: r.OperatorNamespace, Name: OperatorServiceAccountName})
}

// Pin the marker to the namespace we inspected or just created. Never retry
// this write unconditionally after a conflict.
func pinNamespace(obj *unstructured.Unstructured, observed metav1.Object) (bool, ctrl.Result, error) {
	if obj == nil || observed.GetUID() == "" || observed.GetResourceVersion() == "" {
		return false, ctrl.Result{}, errors.New("missing namespace identity or resource version")
	}
	obj.SetUID(observed.GetUID())
	obj.SetResourceVersion(observed.GetResourceVersion())
	return true, ctrl.Result{}, nil
}

// acceptNamespace makes sure the application may take its namespace: one
// that does not exist yet is created by the operator; one that exists must
// carry ApplicationNamespaceLabel=true, which only a cluster administrator
// can set, and hold no RoleBinding the operator did not render but
// OpenShift's defaults and the adoption grant. Until it carries this
// OpenGPUaaS's install marker, it must hold no Pod or workload controller, nor
// a ServiceAccount with one of the application's names. Otherwise the operator would
// take over a namespace whose administrators could mint tokens of the
// controller's ServiceAccount. A namespace it creates carries the marker
// from the start; apply writes it on an accepted one before anything else.
func (r *Reconciler) acceptNamespace(ctx context.Context, cr *v1alpha1.OpenGPUaaS, ns string, want Rendered) (bool, ctrl.Result, error) {
	cond := ConditionFor(PartNamespace)
	var cur corev1.Namespace
	err := r.Kube.Get(ctx, client.ObjectKey{Name: ns}, &cur)
	if apierrors.IsNotFound(err) {
		obj := want.Find("Namespace", ns)
		if obj == nil {
			return false, ctrl.Result{}, fmt.Errorf("the render has no namespace %s", ns)
		}
		created := obj.DeepCopy()
		if err := r.Kube.Create(ctx, created); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return false, ctrl.Result{RequeueAfter: time.Second}, nil // check it again
			}
			setCondition(cr, cond, false, "CreateFailed", fmt.Sprintf("cannot create the namespace %s: %s", ns, apierrors.ReasonForError(err)))
			return false, ctrl.Result{}, err
		}
		cr.Status.UnexpectedRoleBindings = nil
		cr.Status.UnexpectedServiceAccountUse = nil
		return pinNamespace(obj, created)
	}
	if err != nil {
		return false, ctrl.Result{}, err
	}
	if !cur.DeletionTimestamp.IsZero() {
		msg := "the namespace " + ns + " is being deleted"
		setCondition(cr, cond, false, "NamespaceTerminating", msg)
		notReady(cr, "NamespaceTerminating", msg)
		return false, ctrl.Result{RequeueAfter: waitShort}, nil
	}
	if cur.Labels[ApplicationNamespaceLabel] != "true" {
		msg := fmt.Sprintf("the namespace %s exists and is not marked for the application: a cluster administrator labels it %s=true, or the spec names a namespace that does not exist yet", ns, ApplicationNamespaceLabel)
		setCondition(cr, cond, false, "NamespaceNotAccepted", msg)
		notReady(cr, "NamespaceNotAccepted", msg)
		return false, ctrl.Result{RequeueAfter: waitAssignment}, nil
	}
	unexpected, err := r.unexpectedRoleBindings(ctx, ns, want)
	if err != nil {
		setCondition(cr, cond, false, "ListFailed", "cannot list the RoleBindings of "+ns+": "+string(apierrors.ReasonForError(err)))
		return false, ctrl.Result{}, err
	}
	cr.Status.UnexpectedRoleBindings = unexpected
	if len(unexpected) > 0 {
		msg := fmt.Sprintf("the namespace %s holds RoleBindings the operator did not render: %s (status.unexpectedRoleBindings names them all). A cluster administrator must verify ownership and resolve the conflict before installation. Never delete an unverified binding", ns, pools.NameList(unexpected))
		if slices.Contains(unexpected, adoptionGrant) {
			msg += fmt.Sprintf(". Expected local Role %s and only ServiceAccount %s:%s", adoptionGrant, r.OperatorNamespace, OperatorServiceAccountName)
		}
		setCondition(cr, cond, false, "UnexpectedRoleBindings", msg)
		notReady(cr, "UnexpectedRoleBindings", msg)
		return false, ctrl.Result{RequeueAfter: waitAssignment}, nil
	}
	// Installed only by this OpenGPUaaS's marker, never by its status:
	// the status is written after the Deployments may exist, and a marker
	// of another UID was left by another OpenGPUaaS.
	installed := cr.UID != "" && cur.Annotations[InstallMarkerAnnotation] == string(cr.UID)
	use, err := r.unexpectedServiceAccountUse(ctx, ns, installed, want)
	cr.Status.UnexpectedServiceAccountUse = use
	if err != nil {
		var denied *adoptionDenied
		if errors.As(err, &denied) && len(validation.IsDNS1123Label(ns)) == 0 && len(validation.IsDNS1123Label(r.OperatorNamespace)) == 0 && ns != r.OperatorNamespace {
			msg := r.adoptionMessage(ns, denied.kind)
			if len(use) > 0 {
				msg = "Unexpected objects already found: " + pools.NameList(use) + ". Resolve these before granting access. " + msg
			}
			setCondition(cr, cond, false, "AdoptionAccessRequired", msg)
			notReady(cr, "AdoptionAccessRequired", msg)
			return false, ctrl.Result{RequeueAfter: waitAssignment}, nil
		}
		setCondition(cr, cond, false, "ListFailed", "cannot read the ServiceAccounts or workloads of "+ns+": "+string(apierrors.ReasonForError(err)))
		return false, ctrl.Result{}, err
	}
	if len(use) > 0 {
		msg := fmt.Sprintf("the namespace %s holds ServiceAccounts with the application's names that lack the operator's label, or, before it carries this resource's install marker (annotation %s), any such ServiceAccount, Pod or workload controller: %s (status.unexpectedServiceAccountUse names them all). "+
			"A Pod, or a Pod a controller creates, that names one of the application's ServiceAccounts would receive tokens with the controller's or the portal's rights: "+
			"a cluster administrator deletes them, and any Secret of type kubernetes.io/service-account-token for those names, or names a namespace that does not exist yet", ns, InstallMarkerAnnotation, pools.NameList(use))
		setCondition(cr, cond, false, "UnexpectedServiceAccounts", msg)
		notReady(cr, "UnexpectedServiceAccounts", msg)
		return false, ctrl.Result{RequeueAfter: waitAssignment}, nil
	}
	return pinNamespace(want.Find("Namespace", ns), &cur)
}

// unexpectedServiceAccountUse returns, for an existing namespace, the
// ServiceAccounts with the rendered names (ServiceAccount/<name>) that lack
// the operator's label. Until the namespace carries the install marker of
// this OpenGPUaaS (installed), it returns every ServiceAccount with a name the
// operator applies with any settings, and every Pod and workload controller
// (<Kind>/<name>, WorkloadKinds), whatever its labels and name: a Pod that names a ServiceAccount the operator creates later is refused until it
// exists and then receives its tokens, and so do the Pods a controller keeps
// creating from its template. A Deployment that looks like the operator's
// is no exception: server-side apply takes over only the fields the
// operator sets, and would leave, say, its init containers and volumes.
// Legacy token Secrets are not looked for, which would need list on every
// Secret of the cluster: the install guide requires that none exist for
// these names.
func (r *Reconciler) unexpectedServiceAccountUse(ctx context.Context, ns string, installed bool, want Rendered) ([]string, error) {
	var out []string
	names := want.Names("ServiceAccount")
	if !installed {
		// Applied later, with other settings: OpenShift AI, monitoring.
		names = append(names, MetricsScraperSA, OpenShiftAIName)
		slices.Sort(names)
		names = slices.Compact(names)
	}
	for _, name := range names {
		var sa corev1.ServiceAccount
		err := r.Kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &sa)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return nil, err
		case !installed || !IsManaged(sa.Labels):
			out = append(out, "ServiceAccount/"+name)
		}
	}
	if !installed {
		found, err := r.workloads(ctx, ns)
		out = append(out, found...)
		if err != nil {
			slices.Sort(out)
			return out, err
		}
	}
	slices.Sort(out)
	return out, nil
}

// WorkloadKinds are the kinds that run Pods, or create what does, which
// must not exist in a namespace the operator has not installed into yet.
// A kind the cluster does not serve (DeploymentConfig outside OpenShift) is
// skipped.
var WorkloadKinds = []schema.GroupVersionKind{
	{Version: "v1", Kind: "Pod"},
	{Version: "v1", Kind: "ReplicationController"},
	{Group: "apps", Version: "v1", Kind: "Deployment"},
	{Group: "apps", Version: "v1", Kind: "ReplicaSet"},
	{Group: "apps", Version: "v1", Kind: "StatefulSet"},
	{Group: "apps", Version: "v1", Kind: "DaemonSet"},
	{Group: "batch", Version: "v1", Kind: "Job"},
	{Group: "batch", Version: "v1", Kind: "CronJob"},
	{Group: "apps.openshift.io", Version: "v1", Kind: "DeploymentConfig"},
}

// workloads returns every object of WorkloadKinds in ns. Only metadata is
// read.
func (r *Reconciler) workloads(ctx context.Context, ns string) ([]string, error) {
	var out []string
	for _, gvk := range WorkloadKinds {
		list := &metav1.PartialObjectMetadataList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := r.Kube.List(ctx, list, client.InNamespace(ns)); err != nil {
			if gvk.Group == "apps.openshift.io" && gvk.Kind == "DeploymentConfig" && meta.IsNoMatchError(err) {
				continue
			}
			if (gvk.Group == "apps" || gvk.Group == "batch") && apierrors.IsForbidden(err) {
				return out, &adoptionDenied{kind: gvk.Kind}
			}
			return out, fmt.Errorf("list %s in %s: %w", gvk.Kind, ns, err)
		}
		for _, o := range list.Items {
			out = append(out, gvk.Kind+"/"+o.Name)
		}
	}
	return out, nil
}

// unexpectedRoleBindings returns the names of the RoleBindings of ns that
// are outside the adoption grant, the render (same role and subjects) and
// the bindings OpenShift creates in every namespace. In UserWorkload mode,
// the platform Prometheus' binding as the Platform mode renders it is not
// foreign either: switchMonitoring deletes it (decision 84).
func (r *Reconciler) unexpectedRoleBindings(ctx context.Context, ns string, want Rendered) ([]string, error) {
	var list rbacv1.RoleBindingList
	if err := r.Kube.List(ctx, &list, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	objs := want[PartRBAC]
	if want.Find("RoleBinding", PlatformPrometheusRole) == nil {
		base, err := baseObjects()
		if err != nil {
			return nil, err
		}
		for _, u := range base {
			if u.GetKind() == "RoleBinding" && u.GetName() == PlatformPrometheusRole {
				objs = append(slices.Clone(objs), u)
			}
		}
	}
	rendered := map[string]rbacv1.RoleBinding{}
	for _, u := range objs {
		if u.GetKind() != "RoleBinding" {
			continue
		}
		var rb rbacv1.RoleBinding
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &rb); err != nil {
			return nil, err
		}
		rendered[rb.Name] = rb
	}
	var out []string
	for _, rb := range list.Items {
		if w, ok := rendered[rb.Name]; ok && w.RoleRef == rb.RoleRef && reflect.DeepEqual(w.Subjects, rb.Subjects) {
			continue
		}
		if r.adoptionBinding(ns, rb) || IsOpenShiftDefaultRoleBinding(rb) {
			continue
		}
		out = append(out, rb.Name)
	}
	slices.Sort(out)
	return out, nil
}

// IsOpenShiftDefaultRoleBinding tells whether rb is one of the bindings
// OpenShift's controllers create in every namespace, unchanged: the
// deployer and builder ServiceAccounts' and the image pullers' (older
// releases). Their subjects are identities of the namespace itself.
func IsOpenShiftDefaultRoleBinding(rb rbacv1.RoleBinding) bool {
	ns := rb.Namespace
	defaults := map[string]struct {
		role    string
		subject rbacv1.Subject
	}{
		"system:deployers":      {"system:deployer", rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "deployer", Namespace: ns}},
		"system:image-builders": {"system:image-builder", rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "builder", Namespace: ns}},
		"system:image-pullers":  {"system:image-puller", rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:serviceaccounts:" + ns}},
	}
	d, ok := defaults[rb.Name]
	if !ok || rb.RoleRef != (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: d.role}) {
		return false
	}
	for _, sub := range rb.Subjects {
		if sub != d.subject {
			return false
		}
	}
	return true
}

// livePolicies returns the application's admission policies that exist, in
// render order.
func (r *Reconciler) livePolicies(ctx context.Context, want Rendered) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for _, name := range want.Names("ValidatingAdmissionPolicy") {
		u, err := r.getPolicy(ctx, name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		out = append(out, u)
	}
	return out, nil
}

// getPolicy reads the live ValidatingAdmissionPolicy name. The error wraps
// the API error, so apierrors.IsNotFound sees through it.
func (r *Reconciler) getPolicy(ctx context.Context, name string) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(vapGVK)
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: name}, u); err != nil {
		return nil, fmt.Errorf("get ValidatingAdmissionPolicy %s: %w", name, err)
	}
	return u, nil
}

// route returns the portal's Route, or nil when it does not exist.
func (r *Reconciler) route(ctx context.Context, ns string) (*unstructured.Unstructured, error) {
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(routeGVK)
	if err := r.Kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: RouteName}, route); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return route, nil
}

// routeHost returns spec.host of the Route, or the host a router reports
// when spec.host is empty.
func routeHost(route *unstructured.Unstructured) string {
	if route == nil {
		return ""
	}
	if h, _, _ := unstructured.NestedString(route.Object, "spec", "host"); h != "" {
		return h
	}
	ingress, _, _ := unstructured.NestedSlice(route.Object, "status", "ingress")
	for _, in := range ingress {
		if m, ok := in.(map[string]any); ok {
			if h, _ := m["host"].(string); h != "" {
				return h
			}
		}
	}
	return ""
}

// ReasonRouteNotYetAdmitted is the reason of RouteAdmitted=False while no
// router has admitted the Route for its host and none has refused it.
const ReasonRouteNotYetAdmitted = "NotYetAdmitted"

// conditionReason matches the reasons metav1.Condition accepts.
var conditionReason = regexp.MustCompile(`^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$`)

// RouteAdmission tells whether the routers admitted the Route for host: at
// least one entry of status.ingress for that host has Admitted=True and
// none has Admitted=False. On OpenShift a router refuses a host that a Route
// with an older claim holds (reason HostAlreadyClaimed), and that other
// Route receives the host's traffic. Otherwise it returns the router's
// reason and a message.
func RouteAdmission(route *unstructured.Unstructured, host string) (bool, string, string) {
	if route == nil || host == "" {
		return false, ReasonRouteNotYetAdmitted, "the Route has no host yet"
	}
	admitted := false
	ingress, _, _ := unstructured.NestedSlice(route.Object, "status", "ingress")
	for _, in := range ingress {
		m, ok := in.(map[string]any)
		if !ok || m["host"] != host {
			continue
		}
		conds, _ := m["conditions"].([]any)
		for _, c := range conds {
			cm, ok := c.(map[string]any)
			if !ok || cm["type"] != "Admitted" {
				continue
			}
			if cm["status"] == "True" {
				admitted = true
				continue
			}
			reason, _ := cm["reason"].(string)
			message, _ := cm["message"].(string)
			router, _ := m["routerName"].(string)
			if !conditionReason.MatchString(reason) {
				reason = "NotAdmitted"
			}
			return false, reason, fmt.Sprintf("the router %q did not admit the Route for the host %s (%s: %s), so no OAuth redirect URI or public URL is written for it; choose a host nobody has claimed (spec.route.host)", router, host, reason, message)
		}
	}
	if !admitted {
		return false, ReasonRouteNotYetAdmitted, "no router has admitted the Route for the host " + host + " yet"
	}
	return true, "Admitted", ""
}

// IngressOperatorNamespace holds the IngressControllers, one per router.
const IngressOperatorNamespace = "openshift-ingress-operator"

// ReasonRouterUnverified and ReasonInterNamespaceAllowed are reasons of
// RouteAdmitted=False for a Route admitted by a router whose route
// admission the operator could not read, or which lets Routes of other
// namespaces claim the host.
const (
	ReasonRouterUnverified      = "RouterUnverified"
	ReasonInterNamespaceAllowed = "InterNamespaceAllowed"
)

// AdmittingRouters returns the routerName of every entry of status.ingress
// for host whose Admitted condition is True.
func AdmittingRouters(route *unstructured.Unstructured, host string) []string {
	var out []string
	ingress, _, _ := unstructured.NestedSlice(route.Object, "status", "ingress")
	for _, in := range ingress {
		m, ok := in.(map[string]any)
		if !ok || m["host"] != host {
			continue
		}
		conds, _ := m["conditions"].([]any)
		for _, c := range conds {
			if cm, ok := c.(map[string]any); ok && cm["type"] == "Admitted" && cm["status"] == "True" {
				router, _ := m["routerName"].(string)
				out = append(out, router)
			}
		}
	}
	return out
}

// RouterOwnership tells whether every router that admitted the Route for
// host keeps a host to the namespace that claimed it first: the
// IngressController of that name (get) leaves
// spec.routeAdmission.namespaceOwnership unset or Strict. With
// InterNamespaceAllowed, a Route of another namespace may claim the same
// host with a longer path, /oauth/callback for one, and receive the OAuth
// redirects. A router whose IngressController cannot be read is not
// trusted either. Otherwise it returns a reason and a message.
func RouterOwnership(route *unstructured.Unstructured, host string, get func(name string) (*unstructured.Unstructured, error)) (bool, string, string) {
	for _, name := range AdmittingRouters(route, host) {
		ic, err := get(name)
		if err != nil {
			return false, ReasonRouterUnverified, fmt.Sprintf("cannot read the IngressController %s/%s of the router %q that admitted the Route (%s), so no OAuth redirect URI or public URL is written: the operator cannot tell whether Routes of other namespaces may claim paths under %s",
				IngressOperatorNamespace, name, name, apierrors.ReasonForError(err), host)
		}
		if own, _, _ := unstructured.NestedString(ic.Object, "spec", "routeAdmission", "namespaceOwnership"); own != "" && own != "Strict" {
			return false, ReasonInterNamespaceAllowed, fmt.Sprintf("the IngressController %s/%s sets spec.routeAdmission.namespaceOwnership to %s: a Route of another namespace may claim a path under %s, such as /oauth/callback, so no OAuth redirect URI or public URL is written. "+
				"Set it to Strict, or serve the portal through a router that does (spec.route.host on a shard with Strict)", IngressOperatorNamespace, name, own, host)
		}
	}
	return true, "Admitted", ""
}

// ingressController reads the IngressController of a router.
func (r *Reconciler) ingressController(ctx context.Context) func(string) (*unstructured.Unstructured, error) {
	return func(name string) (*unstructured.Unstructured, error) {
		if name == "" {
			return nil, apierrors.NewBadRequest("the status.ingress entry names no router")
		}
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(ingressControllerGVK)
		if err := r.Kube.Get(ctx, client.ObjectKey{Namespace: IngressOperatorNamespace, Name: name}, u); err != nil {
			return nil, err
		}
		return u, nil
	}
}

// withdrawRedirect empties the redirect URIs of an existing OAuthClient,
// and the public URL of the portal, while the Route is not admitted for its
// host through routers the operator trusts: the URI it holds may name a
// host the portal no longer has, free for another Route to claim. The
// running portal keeps the public URL it read at start; it is reached only
// through the Route.
func (r *Reconciler) withdrawRedirect(ctx context.Context, cr *v1alpha1.OpenGPUaaS, want Rendered, ns string) {
	r.clientGood = time.Time{} // askPoolScope is not reached in this pass
	var pub corev1.ConfigMap
	if err := r.Kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: PublicURLConfigMap}, &pub); err == nil && pub.Data["publicURL"] != "" {
		if err := r.Kube.Apply(ctx, PublicURLConfig(ns, "")); err != nil {
			setCondition(cr, ConditionFor(PartConfiguration), false, "ApplyFailed", fmt.Sprintf("ConfigMap %s: %v", PublicURLConfigMap, err))
		}
	}
	if len(want[PartOAuthClient]) == 0 {
		return
	}
	oc := &unstructured.Unstructured{}
	oc.SetGroupVersionKind(want[PartOAuthClient][0].GroupVersionKind())
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: OAuthClientName}, oc); err != nil {
		return
	}
	if uris, _, _ := unstructured.NestedSlice(oc.Object, "redirectURIs"); len(uris) == 0 {
		return
	}
	// The client secret the OAuthClient holds is applied again as it is
	// (leaving it out would remove the field the operator owns), so the
	// withdrawal does not depend on the Secret being readable.
	objs := make([]*unstructured.Unstructured, 0, len(want[PartOAuthClient]))
	for _, u := range want[PartOAuthClient] {
		c := u.DeepCopy()
		if secret, ok := oc.Object["secret"]; ok {
			c.Object["secret"] = secret
		}
		c.Object["redirectURIs"] = []any{}
		objs = append(objs, c)
	}
	if r.applyPart(ctx, cr, PartOAuthClient, objs) == nil {
		setCondition(cr, ConditionFor(PartOAuthClient), false, "RedirectWithdrawn", "the redirect URI is removed until the router admits the Route")
	}
}

// applyOAuthClient copies the client secret from the Secret the spec names
// into the OAuthClient, with the redirect URI of host, which a router has
// admitted the Route for. The secret is never logged or put in a condition.
func (r *Reconciler) applyOAuthClient(ctx context.Context, cr *v1alpha1.OpenGPUaaS, s Settings, want Rendered, host string) bool {
	p := PartOAuthClient
	var sec corev1.Secret
	err := r.Kube.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: s.OAuthClientSecret}, &sec)
	var value string
	if err == nil {
		value = string(sec.Data["client_secret"])
	}
	if err != nil || value == "" {
		reason, msg := "SecretMissing", fmt.Sprintf("create the Secret %s in %s with the key client_secret (docs/install.md)", s.OAuthClientSecret, s.Namespace)
		if err != nil && !apierrors.IsNotFound(err) {
			reason, msg = "SecretUnreadable", fmt.Sprintf("cannot read the Secret %s in %s: %s", s.OAuthClientSecret, s.Namespace, apierrors.ReasonForError(err))
		}
		setCondition(cr, ConditionFor(p), false, reason, msg)
		notReady(cr, reason, msg)
		return false
	}
	objs := make([]*unstructured.Unstructured, 0, len(want[p]))
	for _, u := range want[p] {
		c := u.DeepCopy()
		c.Object["secret"] = value
		c.Object["redirectURIs"] = []any{"https://" + host + "/oauth/callback"}
		objs = append(objs, c)
	}
	return r.applyPart(ctx, cr, p, objs) == nil
}

// rolledOut returns why a Deployment is not rolled out yet, or "".
func (r *Reconciler) rolledOut(ctx context.Context, ns string) (string, error) {
	var waiting []string
	for _, name := range []string{ControllerDeployment, PortalDeployment, ProxyDeployment} {
		var d appsv1.Deployment
		if err := r.Kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &d); err != nil {
			return "", err
		}
		if !DeploymentRolledOut(&d) {
			waiting = append(waiting, name)
		}
	}
	if len(waiting) == 0 {
		return "", nil
	}
	return "waiting for the rollout of " + strings.Join(waiting, ", "), nil
}

// DeploymentRolledOut tells whether every replica runs the current template
// and is available.
func DeploymentRolledOut(d *appsv1.Deployment) bool {
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	st := d.Status
	return st.ObservedGeneration >= d.Generation && st.UpdatedReplicas == want &&
		st.Replicas == want && st.AvailableReplicas == want && st.UnavailableReplicas == 0
}

// checkPools reads the DeviceClasses before anything is written, and
// returns false while the pools are not protected:
//   - a pool's DeviceClass pins no driver (pools.PoolDrivers), so the
//     classes that bypass it cannot be found (PoolDriverUnknown);
//   - a DeviceClass outside the pools may select the devices of a pool's
//     driver (pools.Bypassing) and is not acknowledged in
//     spec.acknowledgedDeviceClasses; an acknowledgement covers only a
//     class pinned to no driver (UnprotectedDeviceClasses);
//   - a pool has no DeviceClass yet, so its drivers are unknown, and a
//     class outside the pools exists that is not acknowledged
//     (DeviceClassMissingUnprotected). Without any such class a missing pool is only
//     reported (status.missingPools; the controller refuses assignments
//     for it).
//
// The write protection covers the pools only, so a claim through such a
// class (the NVIDIA driver's default gpu.nvidia.com and mig.nvidia.com,
// for instance) would hold a GPU with no quota, expiry or portal. Only the
// desired pools count: a pool being removed (in carried, the live
// policies, but no longer in the spec) is judged as a class outside the
// pools, so the removal is held before anything is loosened while its
// DeviceClass could bypass the remaining pools, and the message asks to
// delete or disable it first. The name of a managed pool, of now or ever, is
// judged elsewhere: every live policy for them protects it, or it was written as
// a managed pool, now or last, so its DeviceClass never holds the pools made by
// hand, whatever its state. It runs on every
// reconcile, so the install resumes once the classes are fixed. A list
// error is returned with false, and sets Ready only on a first install.
func (r *Reconciler) checkPools(ctx context.Context, cr *v1alpha1.OpenGPUaaS, s Settings, carried *v1alpha1.OpenGPUaaSSettings, live []*unstructured.Unstructured) (bool, error) {
	var classes resourcev1.DeviceClassList
	if err := r.Kube.List(ctx, &classes); err != nil {
		msg := "cannot list DeviceClasses: " + string(apierrors.ReasonForError(err))
		setCondition(cr, ConditionPoolsAvailable, false, ReasonListFailed, msg)
		if cr.Status.Namespace == "" {
			notReady(cr, ReasonDeviceClassesUnknown, msg+"; nothing is applied until they can be checked")
		}
		return false, fmt.Errorf("list DeviceClasses: %w", err)
	}
	managed := append(liveManagedNames(live), s.managedPoolNames()...)
	if last := cr.Status.PolicySettings; last != nil {
		managed = append(managed, last.ManagedPools...) // while they are not known
	}
	classes.Items = slices.DeleteFunc(classes.Items, func(c resourcev1.DeviceClass) bool {
		return slices.Contains(managed, c.Name) && !slices.Contains(s.Pools, c.Name)
	})
	var missing []string
	for _, p := range s.Pools {
		if !slices.ContainsFunc(classes.Items, func(c resourcev1.DeviceClass) bool { return c.Name == p }) {
			missing = append(missing, p)
		}
	}
	cr.Status.MissingPools = missing
	// The desired pools only: a pool the live policies still carry but the
	// spec no longer lists is judged as a class outside the pools, so its
	// removal is held before anything is loosened while its DeviceClass
	// could bypass the remaining pools.
	poolNames := s.Pools
	var removing, unprotecting []string
	if carried != nil {
		for _, p := range carried.Pools {
			if !slices.Contains(poolNames, p) {
				removing = append(removing, p)
			}
		}
		// Likewise a protected class the spec no longer lists (decision 48):
		// the live policies keep it until its class is gone.
		for _, p := range carried.ProtectedDeviceClasses {
			if !slices.Contains(s.ProtectedDeviceClasses, p) && !slices.Contains(poolNames, p) {
				unprotecting = append(unprotecting, p)
			}
		}
	}
	// removal names the classes of removed pools and protected classes
	// among names.
	removal := func(names []string) string {
		var r, u []string
		for _, n := range names {
			if slices.Contains(removing, n) {
				r = append(r, n)
			}
			if slices.Contains(unprotecting, n) {
				u = append(u, n)
			}
		}
		var msg string
		if len(r) > 0 {
			msg = fmt.Sprintf("; the pools %s are being removed: delete or disable the DeviceClass %s first (or list it as a pool)", pools.NameList(r), pools.NameList(r))
		}
		if len(u) > 0 {
			msg += fmt.Sprintf("; the protected classes %s are being removed: delete or disable the DeviceClass %s first (or keep it in spec.protectedDeviceClasses)", pools.NameList(u), pools.NameList(u))
		}
		return msg
	}
	hold := func(reason, msg string) (bool, error) {
		setCondition(cr, ConditionPoolsAvailable, false, reason, msg)
		notReady(cr, reason, msg)
		return false, nil
	}
	drivers, unknown := pools.PoolDrivers(classes.Items, poolNames)
	if len(unknown) > 0 {
		return hold(ReasonPoolDriverUnknown, fmt.Sprintf("the driver of the pool DeviceClasses %s cannot be determined, so the classes that bypass their pools cannot be found: "+
			"give each a selector device.driver == \"<driver>\"; nothing is applied until then", pools.NameList(unknown)))
	}
	var all []pools.Bypass
	found := "no pool is made by hand"
	if len(poolNames) > 0 { // else there is none to bypass
		all = pools.Bypassing(classes.Items, poolNames, s.ProtectedDeviceClasses, drivers)
		found = "every pool has a DeviceClass"
	}
	ack := s.AcknowledgedDeviceClasses
	bypass, acked, ignored := pools.Partition(all, ack)
	// The exemptions in force, and those refused, stay visible.
	var notes string
	if len(s.ProtectedDeviceClasses) > 0 {
		notes += "; protected: " + pools.NameList(s.ProtectedDeviceClasses)
	}
	if len(acked) > 0 {
		notes += "; acknowledged: " + pools.NameList(acked)
	}
	if len(ignored) > 0 {
		notes += "; acknowledgement ignored, pinned to a pool driver: " + pools.NameList(ignored)
	}
	if len(bypass) > 0 {
		return hold(ReasonUnprotectedDeviceClasses, fmt.Sprintf("the DeviceClasses %s are not pools and no selector pins them to a driver other than the pools' drivers, so claims through them may bypass the GPU portal's write protection, quotas and expiry: "+
			"list them in spec.protectedDeviceClasses when they are a driver's or operator's own broad classes (users and the controller can then claim nothing through them), "+
			"list them in spec.pools, disable them in the driver's installation, pin them with a selector device.driver == \"<driver>\" to another driver, "+
			"or, if they are pinned to no driver and cannot select a pool driver's devices, list them in spec.acknowledgedDeviceClasses (docs/architecture.md, section 5); nothing is applied until then%s",
			pools.NameList(pools.Classes(bypass)), removal(pools.Classes(bypass))+notes))
	}
	if len(missing) > 0 {
		if outside := pools.Outside(classes.Items, poolNames, s.ProtectedDeviceClasses, ack); len(outside) > 0 {
			return hold(ReasonDeviceClassMissingUnprotected, fmt.Sprintf("no DeviceClass for the pools %s: their drivers are unknown, so the bypass check is incomplete and the DeviceClasses %s cannot be proved safe; "+
				"create the pools' DeviceClasses (or acknowledge those classes in spec.acknowledgedDeviceClasses); nothing is applied until then%s",
				pools.NameList(missing), pools.NameList(outside), removal(outside)+notes))
		}
		setCondition(cr, ConditionPoolsAvailable, false, ReasonDeviceClassMissing, "no DeviceClass for the pools "+pools.NameList(missing)+notes)
		return true, nil
	}
	setCondition(cr, ConditionPoolsAvailable, true, "Found", found+notes)
	return true, nil
}
