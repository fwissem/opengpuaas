package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// This file is the removal of a managed pool. A delete only marks the
// GPUPoolClass. The pool's name goes into policies that refuse, for ever and
// to everybody, a new claim or reservation for it; what holds a GPU goes on
// to its end; when nothing is left and no older request can still arrive, the
// class is released.

// closedNames are the managed names that take no new claim or reservation,
// sorted: no class of that name with a UID noted for it is alive, and the
// name is no hand-made pool (of spec.pools or of the last applied spec). A
// refused class with the name of a hand-made pool so never closes that pool.
//
// The used names are read first, then the classes and the install object: a
// class accepted in between is then in the classes, or not yet a used name.
func closedNames(used []UsedPoolName, classes []v1alpha1.GPUPoolClass, handMade []string) []string {
	return slices.DeleteFunc(pools.ManagedNames(used), func(name string) bool {
		return slices.Contains(handMade, name) || slices.ContainsFunc(classes, func(c v1alpha1.GPUPoolClass) bool {
			return c.Name == name && c.DeletionTimestamp == nil && slices.ContainsFunc(used, func(u UsedPoolName) bool {
				return u.Name == name && u.UID != "" && u.UID == c.UID
			})
		})
	})
}

// The variables of the policies that hold a list of pool names.
const (
	managedNamesList = "managedNames"
	closedNamesList  = "closedNames"
)

// notClosed is a list of poolNameLists that no policy has: the names that may
// be of a pool that takes requests, a class that is not being deleted or a pool
// made by hand. It is missing while that is not known.
const notClosed = "notClosed"

// namePolicies are the policies with a list of pool names, and which one.
var namePolicies = map[string]string{
	"gpu-claim-write-protection":          managedNamesList,
	"gpu-claim-template-write-protection": managedNamesList,
	"gpu-extended-resource-protection":    managedNamesList,
	"controller-restrictions-claims":      closedNamesList,
	"gpureservation-static-policy":        closedNamesList,
}

// liveManagedNames are the managed names that every policy for them protects
// now. A name that only some have may have come there by hand.
func liveManagedNames(policies []*unstructured.Unstructured) []string {
	return commonNames(policies, managedNamesList, "")
}

// namesOfOthers are the names that a policy which is missing, or whose list
// nobody understands, had for all that is known: those that every other policy
// with this list has. Only one other policy closes names, and it may be wrong:
// a name is closed for it only if it was a managed pool's and no pool of that
// name can take requests (known: lists of poolNameLists).
func namesOfOthers(policies []*unstructured.Unstructured, policy string, known map[string][]string) []string {
	list := namePolicies[policy]
	names := commonNames(policies, list, policy)
	if list == closedNamesList {
		open, ok := known[notClosed]
		if !ok {
			return nil
		}
		managed := liveManagedNames(policies)
		names = slices.DeleteFunc(names, func(name string) bool { return !slices.Contains(managed, name) || slices.Contains(open, name) })
	}
	return names
}

// commonNames are the names that every policy with this list has, but for one.
// A policy that is missing or not understood has none.
func commonNames(policies []*unstructured.Unstructured, wanted, but string) []string {
	var names []string
	first := true
	for name, list := range namePolicies {
		if list != wanted || name == but {
			continue
		}
		var held []string
		if i := slices.IndexFunc(policies, func(u *unstructured.Unstructured) bool { return u.GetName() == name }); i >= 0 {
			held, _ = policyNames(policies[i], list) // not understood: nil
		}
		if first {
			names, first = held, false
		}
		names = slices.DeleteFunc(names, func(n string) bool { return !slices.Contains(held, n) })
	}
	return names
}

// readNamePolicies reads the policies with a list of pool names that are there.
// With an error it has those it could read.
func (r *Reconciler) readNamePolicies(ctx context.Context) ([]*unstructured.Unstructured, error) {
	var policies []*unstructured.Unstructured
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(namePolicies)) {
		live, err := r.getPolicy(ctx, name)
		switch {
		case err == nil:
			policies = append(policies, live)
		case !apierrors.IsNotFound(err):
			errs = append(errs, err)
		}
	}
	return policies, errors.Join(errs...)
}

// nameTries is how often a write of one of these policies is tried. A
// conflict is normal: Kubernetes writes the status of a policy just after each
// change of it.
const nameTries = 5

// errPoolNames: the names for the lists are not known for certain. A list that
// is there is then never written from them. errPoolNamesLost: an administrator
// must help.
var (
	errPoolNames     = errors.New("not all names of the managed pools are known")
	errPoolNamesLost = fmt.Errorf("%w: the list of the used names is lost or cannot be understood. Check the pools, then add the annotation %s (a date or a name) to the ValidatingAdmissionPolicy %s",
		errPoolNames, usedPoolNamesConfirmed, PoolClassProtectionPolicy)
)

// poolNameLists reads both lists of names from the API server, by variable:
// the used names first, then the classes and the install object (closedNames).
//
// With an error the lists have what is certain all the same: every used name
// that could be read, and the pools with nodes or the finalizer. No name is closed then unless
// the living pools and those made by hand are known: a name that a policy has
// is never taken out again.
func (r *Reconciler) poolNameLists(ctx context.Context) (map[string][]string, error) {
	used, classes, err := r.readUsedPoolNames(ctx)
	cr, crErr := r.installObject(ctx)
	if crErr != nil {
		return map[string][]string{managedNamesList: pools.ManagedNames(used)}, errors.Join(err, fmt.Errorf("%w: get the OpenGPUaaS: %w", errPoolNames, crErr))
	}
	handMade := pools.HandMadeNames(cr)
	if err != nil {
		for _, c := range classes {
			if (c.Status.Accepted != nil || controllerutil.ContainsFinalizer(&c, PoolClassFinalizer)) && !slices.Contains(handMade, c.Name) {
				used = append(used, UsedPoolName{Name: c.Name, UID: c.UID})
			}
		}
	}
	lists := map[string][]string{managedNamesList: pools.ManagedNames(used)}
	if err == nil || classes != nil {
		lists[closedNamesList] = closedNames(used, classes, handMade)
		open := slices.Clone(handMade)
		for _, c := range classes {
			if c.DeletionTimestamp == nil {
				open = append(open, c.Name)
			}
		}
		lists[notClosed] = open
	}
	return lists, err
}

// readUsedPoolNames reads the used names and then the classes from the API
// server. Its errors are errPoolNames or errPoolNamesLost, and it returns what
// it could read all the same; no classes with an error: they are not known.
func (r *Reconciler) readUsedPoolNames(ctx context.Context) ([]UsedPoolName, []v1alpha1.GPUPoolClass, error) {
	guard, err := r.readPoolClassGuard(ctx)
	if err != nil {
		err = fmt.Errorf("%w: %w", errPoolNames, err)
	}
	names := pools.ReadUsedPoolNames(guard.policy, guard.binding)
	var classes v1alpha1.GPUPoolClassList
	if listErr := r.listServed(ctx, &classes, "GPUPoolClass"); listErr != nil {
		return names.Used, nil, errors.Join(err, fmt.Errorf("%w: list the GPUPoolClasses: %w", errPoolNames, listErr))
	}
	if err == nil && names.Lost(classes.Items) {
		err = errPoolNamesLost
	}
	return names.Used, classes.Items, err
}

// refuseManagedNames refuses a spec with a pool made by hand, or a protected or
// acknowledged DeviceClass, that has the name of a managed pool, of now or
// ever; "": it is not refused. A name of the last applied spec is no new one.
// The policies refuse such a name for good, so the pool would give nobody a
// GPU; and a class of the other lists is a driver's, never a pool. Nor may a new
// pool made by hand bring all pools, the managed ones too, over the most there
// can be (poolJudge.places is the same count for a new managed one).
func (r *Reconciler) refuseManagedNames(ctx context.Context, cr *v1alpha1.OpenGPUaaS) (reason, message string, err error) {
	last := cr.Status.AppliedSpec
	if last == nil {
		last = &v1alpha1.OpenGPUaaSSpec{}
	}
	added := func(now, before []string) []string {
		return slices.DeleteFunc(slices.Clone(now), func(name string) bool { return slices.Contains(before, name) })
	}
	newPools := added(cr.Spec.Pools, last.Pools)
	listed := slices.Concat(added(cr.Spec.ProtectedDeviceClasses, last.ProtectedDeviceClasses), added(cr.Spec.AcknowledgedDeviceClasses, last.AcknowledgedDeviceClasses))
	if len(newPools)+len(listed) == 0 {
		return "", "", nil
	}
	used, classes, err := r.readUsedPoolNames(ctx)
	var current []pools.ManagedPool
	if err == nil && len(newPools) > 0 {
		current, err = r.managedNow(ctx, used, classes, cr.Spec.Pools)
	}
	if err != nil {
		what := "pool"
		if len(newPools) == 0 {
			what = "protected or acknowledged DeviceClass"
		}
		return ReasonPoolNamesUnknown, "The spec has a new " + what + ", and the operator cannot check whether its name belonged to a managed pool. It tries again.", err
	}
	managed := pools.ManagedNames(used)
	for _, p := range newPools {
		if slices.Contains(managed, p) {
			return ReasonInvalidSpec, "The name " + p + " belonged to a managed pool and cannot be used again. Choose another name.", nil
		}
	}
	if n := len(cr.Spec.Pools) + len(current); len(newPools) > 0 && n > maxPools {
		return ReasonInvalidSpec, fmt.Sprintf("There would be %d pools, and %d is the most there can be: %d of them have a GPUPoolClass. Remove a pool first, or add fewer.", n, maxPools, len(current)), nil
	}
	for _, c := range listed {
		if slices.Contains(managed, c) {
			return ReasonInvalidSpec, "The name " + c + " belongs or belonged to a managed pool. Take it off the protected and the acknowledged DeviceClasses.", nil
		}
	}
	return "", "", nil
}

// applyNamed applies a rendered policy that holds a list of pool names. The
// list is always the names of now joined with those the live policy has: the
// operator takes no name out. It is read just before each write, and the write
// holds only for the version read.
//
// A policy that is missing is made at once, from names read after it was found
// missing: without it the pools made by hand are unprotected too. When not all
// names are known it gets those that are, and the error says so: the caller
// comes again. A policy that is there keeps its list then, and is repaired all
// the same. One that is missing, or whose list nobody understands, also gets the
// names that every other policy of its kind has (namesOfOthers): the used names
// may have been lost once.
//
// It writes no device-plugin name that the GPU stack switch does not count
// while the live switch may be on: the names stay those of before, the rest is
// written, and the error is errStackSwitchOn (countedNames).
func (r *Reconciler) applyNamed(ctx context.Context, rendered *unstructured.Unstructured) error {
	return retryNamed(func() error {
		live, err := r.getPolicy(ctx, rendered.GetName())
		if apierrors.IsNotFound(err) {
			live = nil
		} else if err != nil {
			return err
		}
		rendered, on := r.countedNames(ctx, rendered, live)
		if rendered == nil {
			return on
		}
		list := namePolicies[rendered.GetName()]
		names, namesErr := r.poolNameLists(ctx)
		var old []string
		understood := false
		if live != nil {
			old, understood = policyNames(live, list)
		}
		if !understood {
			policies, err := r.readNamePolicies(ctx)
			namesErr = errors.Join(namesErr, err)
			old = namesOfOthers(policies, rendered.GetName(), names)
		}
		u := rendered.DeepCopy()
		if live == nil {
			if err := setNames(u, list, slices.Concat(old, names[list])); err != nil {
				return err
			}
			if err := r.Kube.Create(ctx, u); err != nil {
				return err // it is there already: once more, from the live one
			}
			if namesErr != nil {
				return namesErr // sawNames keeps the names of before, and tells of those that come back
			}
			r.sawNames(u.GetName(), sortedNames(old, names[list]), nil, true)
			// What was created is applied at once, so that apply owns it.
			return errNamesAgain
		}
		if namesErr != nil && !understood {
			return namesErr
		}
		if namesErr != nil {
			names = nil // the look adds them when all are known
		}
		if err := setNames(u, list, slices.Concat(old, names[list])); err != nil {
			return err
		}
		if err := r.ownByApply(ctx, live); err != nil {
			return err
		}
		u.SetResourceVersion(live.GetResourceVersion())
		if err := r.Kube.Apply(ctx, u); err != nil {
			return err
		}
		if namesErr == nil {
			r.sawNames(u.GetName(), sortedNames(old, names[list]), old, false)
		}
		return on
	})
}

// sawNames remembers the names a policy now holds, and notes those that had been
// taken out for countNamesBack: one this process saw there before, or, at the
// first look after a start, any that was missing, as after an older operator,
// which renders these policies without them.
func (r *Reconciler) sawNames(policy string, now, before []string, made bool) {
	seen, looked := r.namesSeen[policy]
	if r.namesSeen == nil {
		r.namesSeen, r.namesBack = map[string][]string{}, map[string][]string{}
	}
	r.namesSeen[policy] = now
	back := slices.DeleteFunc(slices.Clone(now), func(name string) bool {
		return slices.Contains(before, name) || looked && !slices.Contains(seen, name)
	})
	if len(back) == 0 || !looked && made {
		return // nothing was taken out, or the policy is new
	}
	r.namesBack[policy] = sortedNames(r.namesBack[policy], back)
}

// countNamesBack says which names were missing in a policy and are back. What was
// let in meanwhile stays, so the claims outside a reservation are counted for the
// administrator: once for all policies, and at the end of the pass, as users
// choose how long that takes and no repair may wait for it.
func (r *Reconciler) countNamesBack(ctx context.Context) {
	if len(r.namesBack) == 0 {
		return
	}
	back := maps.Clone(r.namesBack)
	names := sortedNames(slices.Collect(maps.Values(back))...)
	limited, cancel := context.WithTimeout(ctx, countLimit)
	defer cancel()
	reservations, err := r.reservationsOf(limited, names)
	var claims []resourcev1.ResourceClaim
	if err == nil {
		claims, err = r.claimsNaming(limited, names)
	}
	if err == nil {
		clear(r.namesBack) // else the next pass counts again: nothing else names such a claim
	}
	for _, policy := range slices.Sorted(maps.Keys(back)) {
		log := ctrl.LoggerFrom(ctx).WithValues("policy", policy)
		for _, name := range back[policy] {
			if err != nil {
				log.Error(err, "a pool name was missing in the policy and is back; the claims outside a reservation could not be counted", "pool", name)
				continue
			}
			count, _ := pools.CountRemoval(name, reservations, claims) // it refuses an empty name only
			log.Info("a pool name was missing in the policy and is back", "pool", name, "claimsOutsideReservations", count.OutsideClaims)
		}
	}
}

// writePoolNames writes the names into the policies that are there, each time
// the operator looks at the classes: also while the install is held or its
// spec refused. It changes the one value and nothing else, and makes no
// policy: the install pass does. While there is a managed pool, or was one, the
// protection of the DeviceClasses is looked at with it.
func (r *Reconciler) writePoolNames(ctx context.Context) error {
	managed := false
	err := retryNamed(func() error {
		managed = false
		policies, readErr := r.readNamePolicies(ctx)
		errs := []error{readErr}
		if len(policies) == 0 {
			return errors.Join(errs...)
		}
		names, err := r.poolNameLists(ctx)
		if errors.Is(err, errPoolNamesLost) {
			return errors.Join(errs...) // the classes say so; trying again helps nobody
		}
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		managed = len(names[managedNamesList]) > 0
		for _, live := range policies {
			list := namePolicies[live.GetName()]
			old, understood := policyNames(live, list)
			if list == managedNamesList && (!understood || len(old) > 0) {
				managed = true // there was one once: its fence may be left
			}
			if !understood && readErr != nil {
				continue // another policy may know a name that this one had
			}
			want := sortedNames(old, names[list], namesOfOthers(policies, live.GetName(), names))
			if understood && slices.Equal(want, old) {
				r.sawNames(live.GetName(), want, old, false)
				continue
			}
			if err := setNames(live, list, want); errors.Is(err, errNoNameList) {
				continue // of an older operator: the install pass replaces it
			} else if err != nil {
				errs = append(errs, err)
				continue
			}
			variables, _, _ := unstructured.NestedSlice(live.Object, "spec", "variables")
			body, err := json.Marshal(map[string]any{
				"metadata": map[string]any{"resourceVersion": live.GetResourceVersion()},
				"spec":     map[string]any{"variables": variables},
			})
			if err == nil {
				err = r.Kube.Patch(ctx, live, client.RawPatch(types.MergePatchType, body))
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("write the pool names into %s: %w", live.GetName(), err))
				continue
			}
			r.sawNames(live.GetName(), want, old, false)
		}
		return errors.Join(errs...)
	})
	if managed {
		err = errors.Join(err, r.keepDeviceClassFence(ctx))
	}
	return err
}

// errNamesAgain asks for another round without an error.
var errNamesAgain = errors.New("again")

// retryNamed runs the round again after a conflict, with everything read
// again: also when the policy came or went between the read and the write.
func retryNamed(round func() error) error {
	for try := 1; ; try++ {
		err := round()
		again := errors.Is(err, errNamesAgain) || apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) || apierrors.IsNotFound(err)
		if err == nil || !again || try == nameTries {
			return err
		}
	}
}

// ownByApply turns the field ownership that Create left into that of apply,
// on the version read. Apply takes out what it owned and no longer sends, but
// only if nobody else owns it: without this a field dropped by a later render
// would stay in a policy made by Create.
func (r *Reconciler) ownByApply(ctx context.Context, live *unstructured.Unstructured) error {
	entries := live.GetManagedFields()
	created := -1
	for i, e := range entries {
		if e.Manager != FieldManager || e.Subresource != "" {
			continue
		}
		if e.Operation == metav1.ManagedFieldsOperationApply {
			return nil
		}
		created = i
	}
	if created < 0 {
		return nil
	}
	entries[created].Operation = metav1.ManagedFieldsOperationApply
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": live.GetResourceVersion(), "managedFields": entries}})
	if err != nil {
		return err
	}
	return r.Kube.Patch(ctx, live, client.RawPatch(types.MergePatchType, body))
}

var errNoNameList = errors.New("the policy has no such list of pool names")

// policyNames are the names in the list of a policy, and whether it could be
// understood. No such list has no names.
func policyNames(policy *unstructured.Unstructured, list string) (names []string, understood bool) {
	variables, _, err := unstructured.NestedSlice(policy.Object, "spec", "variables")
	if err != nil {
		return nil, false
	}
	for _, v := range variables {
		if m, _ := v.(map[string]any); m["name"] == list {
			text, _ := m["expression"].(string)
			return celStrings(text)
		}
	}
	return nil, true
}

func setNames(policy *unstructured.Unstructured, list string, names []string) error {
	variables, _, err := unstructured.NestedSlice(policy.Object, "spec", "variables")
	if err != nil {
		return err
	}
	for _, v := range variables {
		if m, _ := v.(map[string]any); m["name"] == list {
			m["expression"] = celList(sortedNames(names))
			return unstructured.SetNestedSlice(policy.Object, variables, "spec", "variables")
		}
	}
	return fmt.Errorf("%s: %w %s", policy.GetName(), errNoNameList, list)
}

// sortedNames are all these names once, sorted.
func sortedNames(lists ...[]string) []string {
	names := slices.Concat(lists...)
	slices.Sort(names)
	return slices.Compact(names)
}
