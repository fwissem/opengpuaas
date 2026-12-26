package operator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

const (
	settingsProtectionPolicy = "gpupool-write-protection"
	managedPoolsList         = "managedPools"
	poolClassesVariable      = "poolClasses"
)

// deviceClassPolicies are the policies that must know a managed pool before
// it has its DeviceClass, and the list in each that has its name.
func deviceClassPolicies() map[string]string {
	lists := map[string]string{settingsProtectionPolicy: managedPoolsList, DeviceClassProtectionPolicy: managedNamesList}
	for policy, list := range namePolicies {
		if list == managedNamesList {
			lists[policy] = list
		}
	}
	return lists
}

// keepDeviceClasses goes one step on with the DeviceClass of every managed
// pool that nothing else speaks against (NextClassStep), and says of each
// whether it is ready. It runs behind removePools, in the same look, and
// after the names were noted: a class being deleted is not its business.
//
// It never says that a pool is ready in the look that made its DeviceClass:
// the next one reads the class back first. An error is about everything that
// could not be read; then nothing is made or deleted, and an open pool stays
// open. A write that fails is that of one pool, and is tried again.
func (r *Reconciler) keepDeviceClasses(ctx context.Context, in PoolClassInput, judged PoolClassJudgement) (ready map[types.UID]PoolReadiness, next time.Duration, err error) {
	ready = map[types.UID]PoolReadiness{}
	var classes []*v1alpha1.GPUPoolClass
	for _, v := range judged.Verdicts {
		if v.Accepted {
			classes = append(classes, classNamed(in.Classes, v.Name))
		}
	}
	maps.DeleteFunc(r.classMemory, func(uid types.UID, _ ClassMemory) bool {
		return !slices.ContainsFunc(in.Classes, func(c v1alpha1.GPUPoolClass) bool { return c.UID == uid })
	})
	if len(classes) == 0 {
		return ready, 0, nil
	}
	if r.classMemory == nil {
		r.classMemory = map[types.UID]ClassMemory{}
	}
	began := r.now()
	rules, err := r.readClassRules(ctx)
	if err == nil && slices.ContainsFunc(classes, func(c *v1alpha1.GPUPoolClass) bool { return poolOpen(c) && rules.missing(c) != "" }) {
		// Put back at once, so that a pool in use is judged on what is there
		// after it. For a pool that waits, the end of the look does it.
		if err := r.putClassRulesBack(ctx, rules); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "the protection of the managed pools is not in place and cannot be put back; trying again")
		}
		rules, err = r.readClassRules(ctx)
	}
	// The claims come after the protection: so they were counted under it.
	var claims resourcev1.ResourceClaimList
	var reservations v1alpha1.GPUReservationList
	if err == nil {
		err = errors.Join(r.Kube.List(ctx, &claims), r.listServed(ctx, &reservations, "GPUReservation"))
	}
	if err != nil {
		for _, c := range classes {
			ready[c.UID] = notRead(c)
		}
		return ready, 0, fmt.Errorf("look at the DeviceClasses of the managed pools: %w", err)
	}
	look := classLookInput{began: began, ended: r.now(), claims: claims.Items, reservations: reservations.Items, published: in.Published}
	for _, c := range classes {
		d := r.keepDeviceClass(ctx, rules, look, c)
		ready[c.UID] = PoolReadiness{Ready: d.Step == ClassReady, Reason: d.Reason, Message: d.Text}
		if d.Next > 0 && (next == 0 || d.Next < next) {
			next = d.Next
		}
	}
	return ready, next, nil
}

// notRead is what a pool says while its DeviceClass or its protection cannot
// be read: one in use stays so, and no other becomes it.
func notRead(c *v1alpha1.GPUPoolClass) PoolReadiness {
	if !poolOpen(c) {
		return PoolReadiness{Reason: ReasonPoolPreparing, Message: "The operator cannot read what the DeviceClass of this pool depends on, and tries again."}
	}
	out := PoolReadiness{Ready: true}
	if last := meta.FindStatusCondition(c.Status.Conditions, ConditionPoolAccepted); last.Reason == ReasonUnprotectedDeviceClasses {
		out.Reason, out.Message = last.Reason, last.Message
	}
	return out
}

func poolOpen(c *v1alpha1.GPUPoolClass) bool {
	return meta.IsStatusConditionTrue(c.Status.Conditions, ConditionPoolAccepted)
}

// keepDeviceClass decides the next step for one pool, and makes it.
func (r *Reconciler) keepDeviceClass(ctx context.Context, rules *classRules, look classLookInput, c *v1alpha1.GPUPoolClass) ClassDecision {
	log := ctrl.LoggerFrom(ctx).WithValues("pool", c.Name)
	s := rules.state(look, c)
	d, memory := NextClassStep(s, r.classMemory[c.UID])
	if d.Step == ClassConfirm {
		again, err := r.readClassRules(ctx)
		if err != nil {
			log.Error(err, "the protection of a managed pool cannot be read again; its DeviceClass waits")
			d.Step, d.Next = ClassWait, classLook
			return d
		}
		if i := slices.IndexFunc(again.classes, func(o v1alpha1.GPUPoolClass) bool { return o.UID == c.UID }); i < 0 || again.classes[i].ResourceVersion != c.ResourceVersion {
			d.Step, d.Next = ClassWait, time.Second // changed or deleted since it was judged
			return d
		}
		// What is in place now is known to be so since now, not since the claims
		// were counted.
		look.ended = r.now()
		s = again.state(look, c)
		s.Confirmed = true
		d, memory = NextClassStep(s, memory)
	}
	r.classMemory[c.UID] = memory

	if s.Ours && !s.MadeBefore && s.Wanted != nil && pools.DeviceClassDifference(s.Live, s.Wanted) == "" {
		// Read back as wanted: noted before the pool opens, also when the
		// operator stopped just after the create.
		if err := r.noteMade(ctx, rules, c); err != nil {
			log.Error(err, "cannot note that the DeviceClass of a managed pool was made; trying again")
			if d.Step == ClassReady && !s.Open {
				return ClassDecision{Step: ClassWait, Reason: ReasonPoolPreparing, Text: "This pool is being prepared. This takes about five minutes. Next: card class.", Next: time.Second}
			}
		}
	}
	switch d.Step {
	case ClassClose:
		d.Next = time.Second // the verdict of this look closes it, the next one goes on
	case ClassCreate:
		err := r.Kube.Create(ctx, s.Wanted)
		if err == nil {
			log.Info("made the DeviceClass of a managed pool")
		}
		d.Next = classWritten(ctx, err, "the DeviceClass of a managed pool cannot be made; trying again", c.Name)
	case ClassDelete:
		err := r.Kube.Delete(ctx, s.Live, client.Preconditions{UID: &s.Live.UID, ResourceVersion: &s.Live.ResourceVersion})
		if err == nil {
			log.Info("deleted the DeviceClass of a managed pool, which was changed; it is made again")
		}
		d.Next = classWritten(ctx, err, "the changed DeviceClass of a managed pool cannot be deleted; trying again", c.Name)
	}
	return d
}

// classWritten is when to look at what a write did. An answer that somebody
// was faster is no failure: the next look decides by what is there.
func classWritten(ctx context.Context, err error, failed, pool string) time.Duration {
	if err == nil || apierrors.IsAlreadyExists(err) || apierrors.IsConflict(err) {
		return time.Second
	}
	ctrl.LoggerFrom(ctx).Error(err, failed, "pool", pool)
	return classLook
}

// noteMade notes with the used name that the DeviceClass of the pool was made.
func (r *Reconciler) noteMade(ctx context.Context, rules *classRules, c *v1alpha1.GPUPoolClass) error {
	used := slices.Clone(rules.names.used)
	for i := range used {
		if used[i].Name == c.Name && used[i].UID == c.UID {
			used[i].Made = true
		}
	}
	if err := r.writeUsedPoolNames(ctx, rules.guard, used); err != nil {
		return err
	}
	rules.names.used = used
	return nil
}

// classLookInput is what is read once in a look, for all pools.
type classLookInput struct {
	began, ended time.Time
	claims       []resourcev1.ResourceClaim
	reservations []v1alpha1.GPUReservation
	published    []PublishedCards
}

// classRules is what is read again before each write of a DeviceClass: the
// used names, the pool classes, the OpenGPUaaS, the policies and bindings of
// deviceClassPolicies (in denial) and the DeviceClasses.
type classRules struct {
	removalRules
	operator      Identity
	deviceClasses []resourcev1.DeviceClass
	// want are the policies as they were applied last; nil: OpenGPUaaS is not
	// installed.
	want Rendered
}

func (r *Reconciler) readClassRules(ctx context.Context) (*classRules, error) {
	base, err := r.readRemovalRules(ctx)
	rules := &classRules{removalRules: base, operator: r.identity()}
	errs := []error{err}
	rules.denial = map[[2]string]*unstructured.Unstructured{}
	for _, name := range slices.Sorted(maps.Keys(deviceClassPolicies())) {
		for _, kind := range []string{vapGVK.Kind, vapGVK.Kind + "Binding"} {
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(vapGVK.GroupVersion().WithKind(kind))
			switch err := r.Kube.Get(ctx, client.ObjectKey{Name: name}, u); {
			case err == nil:
				rules.denial[[2]string{kind, name}] = u
			case !apierrors.IsNotFound(err):
				errs = append(errs, fmt.Errorf("get %s %s: %w", kind, name, err))
			}
		}
	}
	var deviceClasses resourcev1.DeviceClassList
	if err := r.Kube.List(ctx, &deviceClasses); err != nil {
		errs = append(errs, fmt.Errorf("list the DeviceClasses: %w", err))
	}
	rules.deviceClasses = deviceClasses.Items
	if cr := rules.install; cr != nil && cr.Status.AppliedSpec != nil && cr.Status.PolicySettings != nil {
		rules.want, err = Render(FromSpec(*cr.Status.AppliedSpec, r.Images).WithPolicySettings(*cr.Status.PolicySettings))
		errs = append(errs, err)
	}
	return rules, errors.Join(errs...)
}

// putClassRulesBack applies the policies and bindings with the names of the
// managed pools that are missing or changed, as they were applied last, and
// writes the names and the protection of the DeviceClasses.
func (r *Reconciler) putClassRulesBack(ctx context.Context, rules *classRules) error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(namePolicies)) {
		policy, binding := [2]string{vapGVK.Kind, name}, [2]string{vapGVK.Kind + "Binding", name}
		if namePolicies[name] != managedNamesList || rules.want == nil {
			continue
		}
		if !rules.refuses(policy) {
			if err := r.applyNamed(ctx, rules.want.Find(policy[0], name)); err != nil {
				errs = append(errs, fmt.Errorf("apply %s %s: %w", policy[0], name, err))
			}
		}
		if !rules.refuses(binding) {
			if err := r.Kube.Apply(ctx, rules.want.Find(binding[0], name)); err != nil {
				errs = append(errs, fmt.Errorf("apply %s %s: %w", binding[0], name, err))
			}
		}
	}
	return errors.Join(append(errs, r.writePoolNames(ctx))...)
}

// refuses tells whether the live object refuses what the applied one does, for
// the managed names. The other settings in it may be on their way to another
// value: they say nothing about these names.
func (c *classRules) refuses(key [2]string) bool {
	live, want := c.denial[key], c.want.Find(key[0], key[1])
	return live != nil && want != nil && sameRule(withoutSettings(want), withoutSettings(live), managedNamesList)
}

// withoutSettings is the policy without its settings that are plain texts.
func withoutSettings(policy *unstructured.Unstructured) *unstructured.Unstructured {
	policy = policy.DeepCopy()
	for _, name := range []string{"pools", "protectedDeviceClasses", "teamLabel", "extendedResourceNames", "devicePluginResourceNames"} {
		if _, plain := policyNames(policy, name); plain {
			_ = setNames(policy, name, nil) // not every policy has them all
		}
	}
	return policy
}

// missing says what does not keep others off the claims and the DeviceClass
// of this pool; empty: nothing. Another pool never makes a difference.
func (c *classRules) missing(class *v1alpha1.GPUPoolClass) string {
	if c.want == nil {
		return "OpenGPUaaS is not installed"
	}
	for _, name := range slices.Sorted(maps.Keys(namePolicies)) {
		if namePolicies[name] != managedNamesList {
			continue
		}
		for _, kind := range []string{vapGVK.Kind, vapGVK.Kind + "Binding"} {
			switch key := [2]string{kind, name}; {
			case c.denial[key] == nil:
				return "the " + kind + " " + name + " is missing"
			case !c.refuses(key):
				return "the " + kind + " " + name + " is not as the operator applies it"
			}
		}
		if !c.lists(name, managedNamesList, class.Name) {
			return "the policy " + name + " does not have its name"
		}
	}
	return c.missingInFence(class)
}

// lists tells whether the list of a live policy has the name.
func (c *classRules) lists(policy, list, name string) bool {
	live := c.denial[[2]string{vapGVK.Kind, policy}]
	if live == nil {
		return false
	}
	names, understood := policyNames(live, list)
	return understood && slices.Contains(names, name)
}

// fenceEntry is one entry of the variable poolClasses, as DeviceClassProtection
// writes it, and fenceEntries all of them. Neither is modified after compilation.
var (
	fenceEntry   = regexp.MustCompile(`"(?:[^"\\]|\\.)*": \{"uid": "(?:[^"\\]|\\.)*"(?:, "selector": "(?:[^"\\]|\\.)*")?\}`)
	fenceEntries = regexp.MustCompile(`^\{(?:` + fenceEntry.String() + `(?:, ` + fenceEntry.String() + `)*)?\}$`)
)

// missingInFence compares the protection of the DeviceClasses with the one
// this pool needs: all of it but for the entries of the other pools.
func (c *classRules) missingInFence(class *v1alpha1.GPUPoolClass) string {
	const what = "the protection of the DeviceClasses "
	policy, binding := c.denial[[2]string{vapGVK.Kind, DeviceClassProtectionPolicy}], c.denial[[2]string{vapGVK.Kind + "Binding", DeviceClassProtectionPolicy}]
	if policy == nil || binding == nil {
		return what + "is missing"
	}
	names, _ := policyNames(policy, managedNamesList)
	want, err := DeviceClassProtection(c.operator, DeviceClassFence{Names: names, Pools: []pools.ManagedPool{c.pool(class)}})
	if err != nil {
		return what + "cannot have it: " + err.Error()
	}
	own, live := policyVariable(want[0], poolClassesVariable), policyVariable(policy, poolClassesVariable)
	if live == nil {
		return what + "is not as the operator writes it"
	}
	text, _ := live["expression"].(string)
	mine, _ := own["expression"].(string)
	entries := fenceEntry.FindAllString(text, -1)
	if !fenceEntries.MatchString(text) || !slices.Contains(entries, strings.TrimSuffix(strings.TrimPrefix(mine, "{"), "}")) {
		return what + "does not have its selector"
	}
	own["expression"] = text // two entries of one name: CEL refuses them all
	if !sameGuard(want[0], policy) || !sameGuard(want[1], binding) {
		return what + "is not as the operator writes it"
	}
	return ""
}

// policyVariable is the variable of a policy itself, not a copy; nil: none.
func policyVariable(policy *unstructured.Unstructured, name string) map[string]any {
	spec, _ := policy.Object["spec"].(map[string]any)
	variables, _ := spec["variables"].([]any)
	for _, v := range variables {
		if m, _ := v.(map[string]any); m["name"] == name {
			return m
		}
	}
	return nil
}

// pool is what the DeviceClass is made of: the driver and the model noted with
// the name; without them when the entries disagree.
func (c *classRules) pool(class *v1alpha1.GPUPoolClass) pools.ManagedPool {
	p := usedPool(c.names.used, class.Name, class.UID)
	p.Attribute = productAttribute(c.install)
	return p
}

// rolledOut tells whether the policies are exactly as they were applied last,
// the settings of the pools among them have the name, and so the running
// controller and the portal: no change of the installation is on its way.
func (c *classRules) rolledOut(name string) bool {
	for policy, list := range deviceClassPolicies() {
		if policy == DeviceClassProtectionPolicy {
			continue // the look writes it, not the installation
		}
		for _, kind := range []string{vapGVK.Kind, vapGVK.Kind + "Binding"} {
			live := c.denial[[2]string{kind, policy}]
			if live == nil || !sameRule(c.want.Find(kind, policy), live, list) {
				return false
			}
		}
	}
	return c.lists(settingsProtectionPolicy, managedPoolsList, name)
}

// state puts together what NextClassStep needs to know of a pool.
func (c *classRules) state(look classLookInput, class *v1alpha1.GPUPoolClass) ClassState {
	cr, pool := c.install, c.pool(class)
	s := ClassState{
		Began: look.began, Ended: look.ended, Open: poolOpen(class),
		Prepared:       class.Status.Accepted != nil && controllerutil.ContainsFinalizer(class, PoolClassFinalizer),
		NoInstall:      cr == nil || !cr.DeletionTimestamp.IsZero() || cr.Status.AppliedSpec == nil,
		InSpec:         slices.Contains(c.handMade, class.Name) || slices.Contains(listedClasses(cr), class.Name),
		RolledOut:      cr != nil && slices.Contains(cr.Status.ObservedPools, class.Name),
		NotInPlace:     c.missing(class),
		SettingsListed: c.rolledOut(class.Name),
		WantedText:     pool.Attribute + " = " + pool.Model,
		Published: slices.ContainsFunc(look.published, func(p PublishedCards) bool {
			return p.Driver == pool.Driver && p.Model == pool.Model
		}),
		MadeBefore: slices.ContainsFunc(c.names.used, func(u UsedPoolName) bool { return u.Name == class.Name && u.UID == class.UID && u.Made }),
	}
	if want, err := pool.DeviceClass(); err == nil {
		s.Wanted = want
	}
	if i := slices.IndexFunc(c.deviceClasses, func(dc resourcev1.DeviceClass) bool { return dc.Name == class.Name }); i >= 0 {
		s.Live = &c.deviceClasses[i]
		s.Ours = c.ours(*s.Live) && madeFor(s.Live) == class.UID
	}
	var ids []string
	for _, key := range slices.SortedFunc(maps.Keys(c.denial), func(a, b [2]string) int { return cmp.Or(cmp.Compare(a[1], b[1]), cmp.Compare(a[0], b[0])) }) {
		live := c.denial[key]
		ids = append(ids, fmt.Sprintf("%s/%d", live.GetUID(), live.GetGeneration()))
		if key[0] != vapGVK.Kind {
			continue
		}
		if done, warnings := TypeCheckResult(live); !done || len(warnings) > 0 {
			s.TypesUnchecked = cmp.Or(s.TypesUnchecked, key[1])
		}
	}
	s.Protection = strings.Join(ids, " ")
	// Without reservations every claim that names the pool counts as outside
	// of them. A name is never empty, so there is no error.
	all, _ := pools.CountRemoval(class.Name, nil, look.claims)
	unproven, _ := pools.CountRemoval(class.Name, look.reservations, look.claims)
	s.Claims, s.ProvenClaims = all.OutsideClaims, all.OutsideClaims-unproven.OutsideClaims
	s.Bypass = c.bypass(look, pool.Driver)
	return s
}

// bypass asks PoolBypass. A class counts as protected only when the policies
// have it already.
func (c *classRules) bypass(look classLookInput, driver string) string {
	in := BypassInput{Driver: driver, Classes: c.deviceClasses, Pools: slices.Concat(c.handMade, managedNames(c.names.used)), Claims: look.claims}
	if cr := c.install; cr != nil {
		in.Acknowledged = cr.Spec.AcknowledgedDeviceClasses
		if carried := cr.Status.PolicySettings; carried != nil {
			in.Protected = slices.DeleteFunc(slices.Clone(cr.Spec.ProtectedDeviceClasses), func(name string) bool { return !slices.Contains(carried.ProtectedDeviceClasses, name) })
		}
	}
	return PoolBypass(in)
}
