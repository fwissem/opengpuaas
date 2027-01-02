package operator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// AnnotationPoolClassUID, on the DeviceClass that the operator makes for a
// managed pool, is the UID of its GPUPoolClass. It takes the place of an owner
// reference, with which the garbage collector would remove the DeviceClass
// under running work.
const AnnotationPoolClassUID = "opengpuaas.io/pool-class-uid"

// poolRemovals is what a look did for the pools being removed.
type poolRemovals struct {
	// texts say, for each class being removed, what it waits for.
	texts map[string]string
	// released are the classes being deleted that the operator does not hold,
	// or no more: they have no finalizer and no DeviceClass of the operator.
	released map[types.UID]bool
	// next is the time to the next look; 0: nothing is being removed.
	next time.Duration
}

// removePools goes on with every pool being removed: a class being deleted
// that has the operator's finalizer or a DeviceClass of the operator, and a
// DeviceClass of the operator whose class is gone. NextRemovalStep decides. A
// pool that waits or fails holds up no other. Also with an error the result
// says what is known, and when to look again.
func (r *Reconciler) removePools(ctx context.Context) (poolRemovals, error) {
	look, err := r.lookAtRemovals(ctx)
	errs := []error{err}
	out := poolRemovals{texts: map[string]string{}, released: look.released}
	for _, name := range slices.Sorted(maps.Keys(look.removing)) {
		d, err := r.removePool(ctx, look, name)
		if err != nil {
			errs = append(errs, fmt.Errorf("remove the pool %s: %w", name, err))
		}
		if said := string(d.Step) + ": " + d.Text; r.removalSaid[name] != said {
			r.removalSaid[name] = said
			ctrl.LoggerFrom(ctx).Info("a managed pool is being removed", "pool", name, "step", d.Step, "text", d.Text)
		}
		if err == nil && (d.Step == RemovalRelease || d.Step == RemovalDone) {
			delete(r.removals, name)
			delete(r.removalSaid, name)
			if class := look.removing[name]; class != nil {
				out.released[class.UID] = true
			}
			continue
		}
		if look.removing[name] != nil {
			out.texts[name] = cmp.Or(d.Text, removalWait("").Text)
		}
		if next := cmp.Or(d.Next, removalLook); out.next == 0 || next < out.next {
			out.next = next
		}
	}
	return out, errors.Join(errs...)
}

// removalReads is one look at everything the removals depend on.
type removalReads struct {
	began, ended time.Time
	// unread says what could not be read.
	unread string
	rules  removalRules
	// removing has the class of each pool being removed; nil: it is gone.
	removing      map[string]*v1alpha1.GPUPoolClass
	released      map[types.UID]bool
	deviceClasses []resourcev1.DeviceClass
	// reservations and claims are what the count needs of those of removing.
	reservations []v1alpha1.GPUReservation
	claims       []resourcev1.ResourceClaim
}

// lookAtRemovals reads the rules first and what is counted last: so it was
// counted under those rules. It always returns a look.
func (r *Reconciler) lookAtRemovals(ctx context.Context) (*removalReads, error) {
	if r.removals == nil {
		r.removals, r.removalSaid = map[string]RemovalMemory{}, map[string]string{}
	}
	look := &removalReads{began: r.now(), removing: map[string]*v1alpha1.GPUPoolClass{}, released: map[types.UID]bool{}}
	var errs []error
	read := func(what string, err error) {
		if err != nil {
			look.unread = cmp.Or(look.unread, cannotRead(what, err))
			errs = append(errs, fmt.Errorf("read %s: %w", what, err))
		}
	}
	var err error
	look.rules, err = r.readRemovalRules(ctx)
	read("the names of the pools", err)
	var deviceClasses resourcev1.DeviceClassList
	read("the DeviceClasses", r.Kube.List(ctx, &deviceClasses))
	look.deviceClasses = deviceClasses.Items

	// What was begun is ended, also when nothing else names the pool any more.
	for name := range r.removals {
		if slices.Contains(look.rules.handMade, name) && look.deviceClass(name) == DeviceClassAbsent {
			delete(r.removals, name) // the name is a pool made by hand now
			continue
		}
		look.removing[name] = nil
	}
	alive := map[types.UID]bool{}
	for i := range look.rules.classes {
		c := &look.rules.classes[i]
		alive[c.UID] = true
		if c.DeletionTimestamp == nil {
			continue
		}
		if controllerutil.ContainsFinalizer(c, PoolClassFinalizer) || look.deviceClass(c.Name) == DeviceClassOurs {
			look.removing[c.Name] = c
		} else if look.unread == "" && !look.rules.names.Lost(look.rules.classes) {
			look.released[c.UID] = true
		}
	}
	for _, dc := range look.deviceClasses {
		if _, known := look.removing[dc.Name]; !known && look.rules.ours(dc) && !alive[types.UID(dc.Annotations[AnnotationPoolClassUID])] {
			look.removing[dc.Name] = nil
		}
	}
	if len(look.removing) > 0 {
		read("what refuses new requests", r.readDenial(ctx, &look.rules))
		names := slices.Collect(maps.Keys(look.removing))
		look.reservations, err = r.reservationsOf(ctx, names)
		read("the reservations", err)
		if err == nil { // else the look decides nothing any more
			look.claims, err = r.claimsNaming(ctx, names)
			read("the ResourceClaims", err)
		}
	}
	look.ended = r.now()
	return look, errors.Join(errs...)
}

// deviceClass says whose the DeviceClass of this name is.
func (l *removalReads) deviceClass(name string) DeviceClassState {
	i := slices.IndexFunc(l.deviceClasses, func(dc resourcev1.DeviceClass) bool { return dc.Name == name })
	switch {
	case i < 0:
		return DeviceClassAbsent
	case l.rules.ours(l.deviceClasses[i]):
		return DeviceClassOurs
	}
	return DeviceClassForeign
}

// removePool decides the next step for one pool, and makes it.
func (r *Reconciler) removePool(ctx context.Context, look *removalReads, name string) (RemovalDecision, error) {
	class := look.removing[name]
	s := RemovalState{Began: look.began, Ended: look.ended, Unread: look.unread, DeviceClass: look.deviceClass(name)}
	s.Finalizer = class != nil && controllerutil.ContainsFinalizer(class, PoolClassFinalizer)
	var made types.UID // whose entry the DeviceClass needs to be deleted
	if s.DeviceClass == DeviceClassOurs {
		made = pools.MadeFor(&look.deviceClasses[slices.IndexFunc(look.deviceClasses, func(dc resourcev1.DeviceClass) bool { return dc.Name == name })])
	}
	look.rules.say(&s, name, made)
	var err error
	if s.Count, err = pools.CountRemoval(name, look.reservations, look.claims); err != nil {
		return removalWait(""), err
	}
	d, memory := NextRemovalStep(s, r.removals[name])
	r.removals[name] = memory
	write := ctx // for the write that relies on the last look
	if d.Step == RemovalConfirm {
		var cancel context.CancelFunc
		write, cancel = r.limitWrite(ctx)
		defer cancel()
		rules, err := r.readRemovalRules(ctx)
		if err = errors.Join(err, r.readDenial(ctx, &rules)); err != nil {
			return removalWait(""), err
		}
		// What is in place now is known to be so since now, not since the
		// count began.
		s.Ended, s.Confirmed = r.now(), true
		rules.say(&s, name, made)
		d, memory = NextRemovalStep(s, memory)
		r.removals[name] = memory
	}
	// again looks at once at what a write changed.
	again := func(why string) RemovalDecision {
		w := removalWait(why)
		w.Next = time.Second
		return w
	}
	switch d.Step {
	case RemovalClose:
		if !slices.Contains(look.rules.closed(), name) {
			return removalWait("The list of used pool names does not say that it had this name. " + noteAfterReview), nil
		}
		if err := r.writePoolNames(ctx); err != nil {
			return removalWait("Its name cannot be written into the policies that refuse new requests. The operator tries again."), err
		}
		return again("From now on it takes no new requests."), nil
	case RemovalDeleteClass:
		i := slices.IndexFunc(look.deviceClasses, func(dc resourcev1.DeviceClass) bool { return dc.Name == name })
		dc := look.deviceClasses[i].DeepCopy()
		if dc.DeletionTimestamp != nil {
			return removalWait("Its DeviceClass is being deleted."), nil
		}
		err := r.Kube.Delete(write, dc, client.Preconditions{UID: &dc.UID, ResourceVersion: &dc.ResourceVersion})
		if errors.Is(err, errWriteTooLate) {
			return again("Nothing uses it any more."), nil
		}
		if err != nil && !apierrors.IsConflict(err) {
			return removalWait("Its DeviceClass cannot be deleted. The operator tries again."), err
		}
		return again("Its DeviceClass is being deleted."), nil
	case RemovalRelease:
		err := r.setPoolFinalizer(write, class, false)
		if apierrors.IsConflict(err) || errors.Is(err, errWriteTooLate) {
			return again("Nothing uses it any more."), nil // changed since it was read, or not sent
		}
		if client.IgnoreNotFound(err) != nil {
			return removalWait("The operator cannot take its finalizer off. It tries again."), err
		}
	}
	return d, nil
}

// setPoolFinalizer puts the operator's finalizer on the class, or takes it
// off, and changes nothing else, on the version read.
func (r *Reconciler) setPoolFinalizer(ctx context.Context, c *v1alpha1.GPUPoolClass, present bool) error {
	finalizers := slices.DeleteFunc(slices.Clone(c.Finalizers), func(f string) bool { return f == PoolClassFinalizer })
	if present {
		finalizers = append(finalizers, PoolClassFinalizer)
	}
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": c.UID, "resourceVersion": c.ResourceVersion, "finalizers": finalizers}})
	if err != nil {
		return err
	}
	return r.Kube.Patch(ctx, c, client.RawPatch(types.MergePatchType, body))
}

// removalRules is what refuses new requests in the pools being removed (after
// readDenial), and what that is decided on.
type removalRules struct {
	guard    poolClassGuard
	names    pools.UsedPoolNames
	classes  []v1alpha1.GPUPoolClass
	handMade []string
	install  *v1alpha1.OpenGPUaaS
	// denial are the policies with a list of pool names (namePolicies), those
	// for the users' own claims too, and their bindings, by kind and name; nil:
	// missing.
	denial map[[2]string]*unstructured.Unstructured
	// notInPlace says what of them is missing or changed; id identifies them
	// all.
	notInPlace, id string
	// fence is the policy that protects the DeviceClasses, and its binding.
	fence, fenceBinding *unstructured.Unstructured
	operator            Identity
}

// readDenial reads the policies and bindings from the API server and compares
// them. It comes before the count that relies on them.
func (r *Reconciler) readDenial(ctx context.Context, rules *removalRules) error {
	rules.denial = map[[2]string]*unstructured.Unstructured{}
	var errs []error
	for name := range namePolicies {
		for _, kind := range []string{vapGVK.Kind, vapGVK.Kind + "Binding"} {
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(vapGVK.GroupVersion().WithKind(kind))
			err := r.Kube.Get(ctx, client.ObjectKey{Name: name}, u)
			if apierrors.IsNotFound(err) {
				u, err = nil, nil
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("get %s %s: %w", kind, name, err))
			}
			rules.denial[[2]string{kind, name}] = u
		}
	}
	for kind, into := range map[string]**unstructured.Unstructured{vapGVK.Kind: &rules.fence, vapGVK.Kind + "Binding": &rules.fenceBinding} {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(vapGVK.GroupVersion().WithKind(kind))
		switch err := r.Kube.Get(ctx, client.ObjectKey{Name: DeviceClassProtectionPolicy}, u); {
		case err == nil:
			*into = u
		case !apierrors.IsNotFound(err):
			errs = append(errs, fmt.Errorf("get %s %s: %w", kind, DeviceClassProtectionPolicy, err))
		}
	}
	return errors.Join(append(errs, rules.compare(r.Images))...)
}

// readRemovalRules reads the rest of them from the API server, the classes also
// when something before them could not be read.
func (r *Reconciler) readRemovalRules(ctx context.Context) (removalRules, error) {
	rules := removalRules{operator: r.identity()}
	var errs []error
	var err error
	if rules.guard, err = r.readPoolClassGuard(ctx); err != nil {
		errs = append(errs, err)
	}
	rules.names = pools.ReadUsedPoolNames(rules.guard.policy, rules.guard.binding)
	var classes v1alpha1.GPUPoolClassList
	if err := r.listServed(ctx, &classes, "GPUPoolClass"); err != nil {
		errs = append(errs, err)
	}
	rules.classes = classes.Items
	if rules.install, err = r.installObject(ctx); err != nil {
		errs = append(errs, err)
	}
	rules.handMade = pools.HandMadeNames(rules.install)
	return rules, errors.Join(errs...)
}

// compare finds what of the policies and bindings that refuse the names is
// missing, or not as the operator applies it.
func (u *removalRules) compare(images Images) error {
	cr := u.install
	if cr == nil || cr.Status.AppliedSpec == nil || cr.Status.PolicySettings == nil {
		u.notInPlace = "OpenGPUaaS is not installed"
		return nil
	}
	want, err := Render(FromSpec(*cr.Status.AppliedSpec, images).WithPolicySettings(*cr.Status.PolicySettings))
	if err != nil {
		return err
	}
	var ids []string
	for _, key := range slices.SortedFunc(maps.Keys(u.denial), func(a, b [2]string) int { return cmp.Or(cmp.Compare(a[1], b[1]), cmp.Compare(a[0], b[0])) }) {
		what, live := "the "+key[0]+" "+key[1], u.denial[key]
		if live == nil {
			u.notInPlace = cmp.Or(u.notInPlace, what+" is missing")
			continue
		}
		ids = append(ids, fmt.Sprintf("%s/%d", live.GetUID(), live.GetGeneration()))
		if !sameRule(want.Find(key[0], key[1]), live, namePolicies[key[1]]) {
			u.notInPlace = cmp.Or(u.notInPlace, what+" is not as the operator applies it")
		}
	}
	u.id = strings.Join(ids, " ")
	return nil
}

// say puts into s what the rules say about the pool. made is the UID its
// DeviceClass was made for; empty: there is none of ours, and so no entry is
// needed to delete it.
func (u *removalRules) say(s *RemovalState, name string, made types.UID) {
	s.NamesLost = u.names.Lost(u.classes)
	s.HandMade = slices.Contains(u.handMade, name)
	s.NotedTwice = notedOn(u.guard.policy, name) && notedOn(u.guard.binding, name)
	var right func(string) bool
	if made != "" {
		// Of a pool in use until now it still has the selector.
		entry := fmt.Sprintf(`%s: {"uid": %s`, celString(name), celString(string(made)))
		right = func(e string) bool { return e == entry+"}" || strings.HasPrefix(e, entry+", ") }
	}
	s.NotInPlace = cmp.Or(u.notInPlace, fenceFault(u.operator, u.fence, name, right), fenceBindingFault(u.operator, u.fenceBinding))
	s.Denial = u.id
	for _, o := range []*unstructured.Unstructured{u.fence, u.fenceBinding} {
		if o != nil { // its generation also changes with other pools
			s.Denial += " " + string(o.GetUID())
		}
	}
	s.Listed = true
	for key, p := range u.denial {
		list := namePolicies[key[1]]
		if p == nil || key[0] != vapGVK.Kind || errors.Is(setNames(p.DeepCopy(), list, nil), errNoNameList) {
			continue // not in place, and not for the list to repair
		}
		if names, understood := policyNames(p, list); !understood || !slices.Contains(names, name) {
			s.Listed = false
		}
	}
}

func (u *removalRules) closed() []string { return closedNames(u.names.Used, u.classes, u.handMade) }

// ours tells whether the operator made this DeviceClass for a managed pool:
// its label, and the name together with the UID of the class on the list of
// the used names. The name of a pool made by hand is never ours.
func (u *removalRules) ours(dc resourcev1.DeviceClass) bool {
	uid := pools.MadeFor(&dc)
	return uid != "" && !slices.Contains(u.handMade, dc.Name) && pools.Noted(u.names.Used, dc.Name, uid)
}

// notedOn tells whether the object keeps the name as one of a managed pool.
func notedOn(object *unstructured.Unstructured, name string) bool {
	if object == nil {
		return false
	}
	list, err := pools.ParseUsedPoolNames(object.GetAnnotations()[AnnotationUsedPoolNames])
	return err == nil && slices.Contains(pools.ManagedNames(list), name)
}

// sameRule tells whether a live policy or binding refuses what the rendered
// one refuses, but for the names in list. Nothing may be added that narrows it:
// apply leaves in place what somebody else wrote.
func sameRule(want, live *unstructured.Unstructured, list string) bool {
	if want == nil {
		return false
	}
	spec := func(u *unstructured.Unstructured) map[string]any {
		u = u.DeepCopy()
		_ = setNames(u, list, nil) // a binding has none; a policy without them does not match
		s, _, _ := unstructured.NestedMap(u.Object, "spec")
		return s
	}
	wanted, got := spec(want), spec(live)
	if !fieldsMatch(wanted, got) {
		return false
	}
	if slices.ContainsFunc(looseFields(want.GetKind(), got), func(field string) bool { return emptyAt(wanted, strings.Split(field, ".")...) }) {
		return false
	}
	// The defaults that a render leaves out.
	said := func(m map[string]any, field, byDefault string) bool {
		v, _ := m[field].(string)
		return v == "" || v == byDefault
	}
	wantMatch, _, _ := unstructured.NestedMap(wanted, "matchConstraints")
	gotMatch, _, _ := unstructured.NestedMap(got, "matchConstraints")
	if wantMatch["matchPolicy"] == nil && !said(gotMatch, "matchPolicy", "Equivalent") {
		return false
	}
	wantRules, _, _ := unstructured.NestedSlice(wantMatch, "resourceRules")
	gotRules, _, _ := unstructured.NestedSlice(gotMatch, "resourceRules")
	for i := range wantRules {
		w, _ := wantRules[i].(map[string]any)
		g, _ := gotRules[i].(map[string]any)
		if w["scope"] == nil && !said(g, "scope", "*") {
			return false
		}
	}
	return true
}

// listServed lists the objects of a kind of OpenGPUaaS. A kind that the
// cluster does not serve has none; the answer to the list alone does not prove
// it, so the API server is asked for its kinds, and then for the list again.
func (r *Reconciler) listServed(ctx context.Context, list client.ObjectList, kind string) error {
	return r.readServed(kind, func() error { return r.Kube.List(ctx, list) })
}

// readServed is listServed for any read of the objects of the kind.
func (r *Reconciler) readServed(kind string, read func() error) error {
	noKind := func(err error) bool { return meta.IsNoMatchError(err) || apierrors.IsNotFound(err) }
	err := read()
	if !noKind(err) {
		return err
	}
	if served, askErr := r.serves(v1alpha1.GroupVersion.String(), kind); askErr != nil || served {
		return errors.Join(err, askErr)
	}
	if err := read(); !noKind(err) {
		return err
	}
	return nil
}

// serves asks the API server whether it serves the kind.
func (r *Reconciler) serves(gv, kind string) (bool, error) {
	list, err := r.Discovery.ServerResourcesForGroupVersion(gv)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("ask for the kinds of %s: %w", gv, err)
	}
	return slices.ContainsFunc(list.APIResources, func(a metav1.APIResource) bool { return a.Kind == kind }), nil
}
