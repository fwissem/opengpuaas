package operator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// The removal of the OpenShift AI option asks one question of every object
// that it may delete, whose is it, and has one place for the answer: judge
// for an object, judgeOption for all of them together. The scripts have the
// other, oa_judge (scripts/openshift-ai.sh). One table holds both to the same
// answers: internal/openshiftai/removaltest/removal.txt.

// verdict is what the removal does with an object.
type verdict int

const (
	// verdictRemove: ours alone.
	verdictRemove verdict = iota
	// verdictLeave: somebody else's, which needs nothing of ours.
	verdictLeave
	// verdictHold: somebody else depends on the object, or it depends on what
	// goes with the application's namespace, or neither can be told. Nothing
	// is removed until an administrator has looked at it. Once the namespace
	// goes there is nothing left to keep: the object stays, and is named.
	verdictHold
)

// judge says whose the live object is, and why in words when it is not ours
// alone. The label says who made it; its targets, who depends on it: the
// service of every webhook, every subject, and the role or policy a binding
// binds, which has its own name in what we ship. An administrator can have
// changed each of them since. An object with our label that serves another
// namespace alone was changed too: a cluster has one install by the operator,
// in one namespace. It is held, as the policies and the role that would go
// may be what it needs there.
func judge(u *unstructured.Unstructured, namespace string) (verdict, string) {
	here, elsewhere, unclear := false, false, false
	target := func(ns string) {
		switch ns {
		case namespace:
			here = true
		case "": // a URL, which can hold the helper's address, a user, a group
			unclear = true
		default:
			elsewhere = true
		}
	}
	ours := IsManaged(u.GetLabels())
	bound := binds(u)
	renamed := bound != "" && !strings.HasSuffix(bound, "/"+u.GetName())
	list := func(field string, path ...string) {
		items, _, _ := unstructured.NestedSlice(u.Object, field)
		for _, i := range items {
			m, _ := i.(map[string]any)
			ns, _, _ := unstructured.NestedString(m, path...)
			target(ns)
		}
	}
	switch u.GetKind() {
	case "MutatingWebhookConfiguration":
		list("webhooks", "clientConfig", "service", "namespace")
	case "ClusterRoleBinding":
		list("subjects", "namespace")
	}
	name := u.GetKind() + "/" + u.GetName()
	switch {
	case here && (elsewhere || unclear):
		return verdictHold, name + " serves the namespace " + namespace + " and something else: check who added it, then take it out"
	case unclear:
		return verdictHold, name + " names a target without a namespace, such as a URL or a group, so it cannot be told whether it serves the namespace " + namespace +
			": check who made it, then delete or correct it"
	case ours && renamed:
		return verdictHold, name + " carries the operator's label and binds " + bound + ": check who changed it, then delete or correct it"
	case ours && elsewhere:
		return verdictHold, name + " carries the operator's label and serves another namespace than " + namespace + ": check who changed it, then delete or correct it"
	case !ours && here:
		return verdictHold, name + " serves the namespace " + namespace + " and does not carry the operator's label (" + ManagedByLabel + "): check who made it, then delete it"
	case !ours:
		return verdictLeave, name + " has a name of the OpenShift AI option and not the operator's label (" + ManagedByLabel + "): somebody else's"
	}
	return verdictRemove, ""
}

// binds is the role, or the policy, that a binding binds, as "Kind/name"; ""
// for another object.
func binds(u *unstructured.Unstructured) string {
	kind, path := "ClusterRole", []string{"roleRef", "name"}
	switch u.GetKind() {
	case "ClusterRoleBinding":
	case "ValidatingAdmissionPolicyBinding":
		kind, path = "ValidatingAdmissionPolicy", []string{"spec", "policyName"}
	default:
		return ""
	}
	if name, _, _ := unstructured.NestedString(u.Object, path...); name != "" {
		return kind + "/" + name
	}
	return ""
}

// optionRemoval is what judge says of the option's live objects. What is
// deleted is what was judged: the deletion holds only for the object as it
// was read (deleteLive).
type optionRemoval struct {
	remove []*unstructured.Unstructured
	leave  []string
	hold   []string
}

// of returns the objects to remove of these kinds, kind by kind: the bindings
// of the rights before those of the policies that narrow them.
func (o optionRemoval) of(kinds ...string) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, kind := range kinds {
		for _, u := range o.remove {
			if u.GetKind() == kind {
				out = append(out, u)
			}
		}
	}
	return out
}

// objectsLeft ends the words of a removal that is held.
const objectsLeft = "; until then nothing of the option is removed"

// judgeOption judges the live objects of the option's rendered ones, objs,
// and of the copies of its policies. A binding that would be left is held
// when what it binds goes: it would lose it. So is the fence of the
// controller's right on the hardware profiles when that right goes: the
// removal closes the fence first, and closes nothing that is not ours.
func (r *Reconciler) judgeOption(ctx context.Context, objs []*unstructured.Unstructured, namespace string) (optionRemoval, error) {
	var out optionRemoval
	type left struct {
		binds, why string
		fence      bool
	}
	var leave []left
	goes := map[string]bool{}
	for _, u := range slices.Concat(objs, typeCheckCopies(objs)) {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(u.GroupVersionKind())
		err := r.Kube.Get(ctx, client.ObjectKeyFromObject(u), live)
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return optionRemoval{}, fmt.Errorf("get %s %s: %w", u.GetKind(), u.GetName(), err)
		}
		switch v, why := judge(live, namespace); v {
		case verdictRemove:
			out.remove = append(out.remove, live)
			goes[live.GetKind()+"/"+live.GetName()] = true
		case verdictLeave:
			leave = append(leave, left{binds(live), why, live.GetName() == profileFence})
		case verdictHold:
			out.hold = append(out.hold, why)
		}
	}
	for _, l := range leave {
		switch {
		case goes[l.binds]:
			out.hold = append(out.hold, l.why+", but it binds "+l.binds+", which is removed with the option: check who made it, then delete it")
		case l.fence && goes[profileRight]:
			out.hold = append(out.hold, l.why+", but it narrows the controller's right on the hardware profiles, and the operator has to close it before that right goes: check who changed it, then delete it, and the operator writes its own")
		default:
			out.leave = append(out.leave, l.why)
		}
	}
	return out, nil
}

// changedBindings says which live bindings of the option, by the rendered
// objects objs, an install cannot write over. One is not ours alone (judge) and
// binds one of objs that is missing: an install that writes that gives the
// binding its effect back, until it reaches the binding, or for good when it
// stops before. A binding cannot be written first: the API server refuses one
// to a role that is not there. While what it binds is there, the install writes
// such a binding over, but for a role binding that binds another role: the API
// server refuses every change of that.
func (r *Reconciler) changedBindings(ctx context.Context, objs []*unstructured.Unstructured, namespace string) ([]string, error) {
	live := map[string]*unstructured.Unstructured{} // nil: missing
	for _, u := range objs {
		if binds(u) == "" && u.GetKind() != "ClusterRole" && u.GetKind() != "ValidatingAdmissionPolicy" {
			continue
		}
		l := &unstructured.Unstructured{}
		l.SetGroupVersionKind(u.GroupVersionKind())
		err := r.Kube.Get(ctx, client.ObjectKeyFromObject(u), l)
		if apierrors.IsNotFound(err) {
			l = nil
		} else if err != nil {
			return nil, fmt.Errorf("get %s %s: %w", u.GetKind(), u.GetName(), err)
		}
		live[u.GetKind()+"/"+u.GetName()] = l
	}
	var out []string
	for _, u := range objs {
		l := live[u.GetKind()+"/"+u.GetName()]
		if l == nil {
			continue
		}
		v, why := judge(l, namespace)
		if v == verdictRemove {
			continue
		}
		bound := binds(l)
		there, rendered := live[bound]
		switch {
		case l.GetKind() == "ClusterRoleBinding" && bound != binds(u):
			out = append(out, why+" (it binds "+bound+", and Kubernetes lets nobody change the role of a binding: delete it)")
		case rendered && there == nil:
			out = append(out, why+" ("+bound+", which it binds, is missing: the install would give the binding its effect back)")
		}
	}
	return out, nil
}

// removeOpenShiftAI deletes the option's objects that are ours, in the order
// of UninstallSteps: the webhook, the bindings, then the rest, so that at no
// moment a policy asks for what no helper does. It deletes nothing, and says
// why, when one of them is held. The operator's own fence stays
// (WebhookRestriction); the helper's certificate Secret goes with its
// Service, its owner.
//
// The hardware profiles go first: while OpenShift AI offers one, or may be
// told to, offered says so and nothing is deleted. A second look follows the
// deletion of the webhook: an API server of several may have learned of the
// closed fence later than the one that was asked. What it let through is then
// taken back with the controller's right, and meanwhile the policies refuse a
// workload that would start without its GPU.
//
// anyway, for a policy that could refuse every workload, deletes the rest all
// the same, also when nobody can tell what is offered, but for the
// controller's right and its fence, which take the profiles back.
func (r *Reconciler) removeOpenShiftAI(ctx context.Context, s Settings, anyway bool) (held, offered string, err error) {
	objs, err := openShiftAIObjects(s)
	if err != nil {
		return "", "", err
	}
	found, err := r.judgeOption(ctx, objs, s.Namespace)
	if err != nil {
		return "", "", err
	}
	if len(found.hold) > 0 {
		return strings.Join(found.hold, "; ") + objectsLeft, "", nil
	}
	offered, err = r.withdrawProfiles(ctx, s, objs, found)
	if err != nil && anyway {
		offered, err = err.Error(), nil
	}
	if err != nil || (offered != "" && !anyway) {
		return "", offered, err
	}
	// Again: the fence is not the object that was judged any more.
	if found, err = r.judgeOption(ctx, objs, s.Namespace); err != nil {
		return "", "", err
	}
	if len(found.hold) > 0 {
		return strings.Join(found.hold, "; ") + objectsLeft, "", nil
	}
	for _, why := range found.leave {
		ctrl.LoggerFrom(ctx).Info("the OpenShift AI option is removed; left in place: " + why)
	}
	kinds := slices.Concat(UninstallSteps...)
	place := func(u *unstructured.Unstructured) int {
		if i := slices.Index(kinds, u.GetKind()); i >= 0 {
			return i
		}
		return slices.Index(kinds, "Namespace") // the uninstall removes it with the namespace
	}
	slices.SortStableFunc(found.remove, func(a, b *unstructured.Unstructured) int { return cmp.Compare(place(a), place(b)) })
	if err := r.deleteLive(ctx, found.of("MutatingWebhookConfiguration")); err != nil {
		return "", "", err
	}
	if offered == "" {
		offered, err = r.offeredProfiles(ctx, found)
		if err != nil && anyway {
			offered, err = err.Error(), nil
		}
		if err != nil || (offered != "" && !anyway) {
			return "", offered, err
		}
	}
	return "", offered, r.deleteLive(ctx, slices.DeleteFunc(found.remove, func(u *unstructured.Unstructured) bool {
		return u.GetKind() == "MutatingWebhookConfiguration" || (offered != "" && ofProfiles(u))
	}))
}

// withdrawProfiles takes the hardware profiles out of OpenShift AI, and says
// what is left to wait for; "" when none is offered and none can be. The
// controller is told by the switch, but may not have read it yet, and an old
// one may still run: so the fence of its right is closed too, and the API
// server asked, by a dry run, until it refuses an offer. Whatever is offered
// was then written before, and a look at the reservations finds it.
func (r *Reconciler) withdrawProfiles(ctx context.Context, s Settings, objs []*unstructured.Unstructured, found optionRemoval) (string, error) {
	if err := r.switchProfiles(ctx, s, false); err != nil {
		return "", fmt.Errorf("switch the hardware profiles off: %w", err)
	}
	// Without its right the controller offers nothing. With it, the fence is
	// ours, or the removal is held (judgeOption).
	if found.hasRight() {
		fence := slices.DeleteFunc(slices.Clone(objs), func(u *unstructured.Unstructured) bool { return u.GetName() != profileFence })
		if err := r.closeFence(ctx, fence); err != nil {
			return "", err
		}
		switch err := r.Kube.TryCreate(ctx, hwprofile.Probe()); {
		case apierrors.IsForbidden(err) && strings.Contains(err.Error(), hwprofile.OffRefusal):
		case apierrors.IsNotFound(err) || meta.IsNoMatchError(err): // the kind is gone, and every profile with it
		case err != nil:
			return "OpenShift AI or the API server refused the question whether a hardware profile can still be offered, so nobody can tell: " + err.Error(), nil //nolint:nilerr // told in the condition: the removal waits, it did not fail
		default:
			return "the API server does not refuse new offers of hardware profiles yet", nil
		}
	}
	return r.offeredProfiles(ctx, found)
}

// closeFence writes the fence of the controller's right so that it admits no
// offer of a profile, and puts it back when somebody deleted it. An install
// opens it again: its text is then another one than the rendered.
func (r *Reconciler) closeFence(ctx context.Context, fence []*unstructured.Unstructured) error {
	for _, u := range fence {
		if u.GetKind() == "ValidatingAdmissionPolicy" {
			u = u.DeepCopy()
			vars, _, _ := unstructured.NestedSlice(u.Object, "spec", "variables")
			i := slices.IndexFunc(vars, func(v any) bool { return v.(map[string]any)["name"] == "mayOffer" })
			if i < 0 {
				return fmt.Errorf("%s has no variable mayOffer", profileFence)
			}
			vars[i].(map[string]any)["expression"] = "false"
			if err := unstructured.SetNestedSlice(u.Object, vars, "spec", "variables"); err != nil {
				return err
			}
		}
		if err := r.Kube.Apply(ctx, u); err != nil {
			return fmt.Errorf("close %s %s: %w", u.GetKind(), u.GetName(), err)
		}
	}
	return nil
}

// offeredProfiles says which hardware profiles OpenShift AI still offers, ""
// for none. A reservation names its profile in its status until the controller
// has disabled it (hwprofile.Keep). One that is offered and not named was
// written by a request that arrived after the controller had given it up: only
// an administrator takes it back. Nor can the controller disable any without
// its right, which found tells.
func (r *Reconciler) offeredProfiles(ctx context.Context, found optionRemoval) (string, error) {
	named, unnamed, err := r.reservationProfiles(ctx)
	if err != nil {
		if u, ok := errors.AsType[*url.Error](err); ok {
			err = u.Err // the status shows it: without the address, which has the token of the page
		}
		return "", fmt.Errorf("%s: %w", cannotRead("list the reservations", err), err)
	}
	var lost []string
	for i := range unnamed {
		ga := &unnamed[i]
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(hwprofile.GroupVersionKind)
		err := r.Kube.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: ga.Status.ClaimName}, live)
		switch {
		case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		case err != nil:
			return "", fmt.Errorf("get the hardware profile %s/%s: %w", ga.Namespace, ga.Status.ClaimName, err)
		case hwprofile.Offered(live, ga):
			lost = append(lost, ga.Namespace+"/"+ga.Status.ClaimName)
		}
	}
	var out []string
	if named > 0 {
		out = append(out, fmt.Sprintf("%d hardware profiles are still to be taken out of OpenShift AI: when the number stays, "+
			"see the condition %s of the reservations and the controller's log", named, v1alpha1.ConditionOpenShiftAIReady))
		if !found.hasRight() {
			out = append(out, profileRight+" is missing or not the operator's, so the controller cannot take them out: turn the option on and off again")
		}
	}
	if len(lost) > 0 {
		out = append(out, "OpenShift AI offers hardware profiles that no reservation names any more: set the annotation "+
			hwprofile.DisabledAnnotation+`="true" on `+pools.NameList(lost))
	}
	return strings.Join(out, "; "), nil
}

// reservationProfiles counts the reservations that name a profile, and gives of
// the others that have a claim what offeredProfiles needs. It is complete or an
// error, never a part, as claimsNaming.
func (r *Reconciler) reservationProfiles(ctx context.Context) (named int, unnamed []v1alpha1.GPUReservation, err error) {
	ctx, cancel := context.WithTimeout(ctx, usesLimit)
	defer cancel()
	err = eachPage(ctx, r.Kube, func(l *v1alpha1.GPUReservationList) {
		for i := range l.Items {
			ga := &l.Items[i]
			switch {
			case ga.Status.OpenShiftAIProfile != "":
				named++
			case ga.Status.ClaimName != "": // marked or not: the mark may have gone since
				unnamed = append(unnamed, v1alpha1.GPUReservation{
					ObjectMeta: metav1.ObjectMeta{Namespace: ga.Namespace, UID: ga.UID},
					Status:     v1alpha1.GPUReservationStatus{ClaimName: ga.Status.ClaimName},
				})
			}
		}
	})
	if err != nil {
		return 0, nil, err
	}
	return named, unnamed, nil
}

// profileRight is the binding that gives the controller its right on the
// hardware profiles.
const profileRight = "ClusterRoleBinding/" + profileRole

// hasRight tells whether the controller has it, by a binding that is ours.
func (o optionRemoval) hasRight() bool {
	return slices.ContainsFunc(o.remove, func(u *unstructured.Unstructured) bool { return u.GetKind()+"/"+u.GetName() == profileRight })
}

// ofProfiles tells the controller's right on the hardware profiles and its
// fence from the option's other objects.
func ofProfiles(u *unstructured.Unstructured) bool {
	return u.GetName() == profileRole || u.GetName() == profileFence
}
