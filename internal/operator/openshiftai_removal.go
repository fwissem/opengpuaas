package operator

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The removal of the OpenShift AI option asks one question of every object
// that it may delete, whose is it, and has one place for the answer: judge.
// scripts/openshift-ai.sh has the other, oa_judge, with the same answers.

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
// changed each of them since.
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
		return verdictHold, name + " carries the operator's label and binds something of another name: check who changed it, then delete or correct it"
	case !ours && here:
		return verdictHold, name + " serves the namespace " + namespace + " and does not carry the operator's label (" + ManagedByLabel + "): check who made it, then delete it"
	case !ours:
		return verdictLeave, name + " has a name of the OpenShift AI option and not the operator's label (" + ManagedByLabel + "): somebody else's"
	case elsewhere:
		return verdictLeave, name + " serves another namespace"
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
// when what it binds is ours: it would lose it.
func (r *Reconciler) judgeOption(ctx context.Context, objs []*unstructured.Unstructured, namespace string) (optionRemoval, error) {
	var out optionRemoval
	ours := map[string]bool{}
	left := map[string]string{} // by what it binds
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
			ours[live.GetKind()+"/"+live.GetName()] = true
		case verdictLeave:
			if bound := binds(live); bound != "" {
				left[bound] = why
				continue
			}
			out.leave = append(out.leave, why)
		case verdictHold:
			out.hold = append(out.hold, why)
		}
	}
	for _, bound := range slices.Sorted(maps.Keys(left)) {
		if ours[bound] {
			out.hold = append(out.hold, left[bound]+", but it binds "+bound+", which is removed with the option: check who made it, then delete it")
		} else {
			out.leave = append(out.leave, left[bound])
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
// The hardware profiles go first: while OpenShift AI still offers one, offered
// says so and nothing is deleted. anyway deletes the rest all the same, but
// for the controller's right and its fence, which take the profiles back.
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
	if offered, err = r.withdrawProfiles(ctx, s); err != nil || (offered != "" && !anyway) {
		return "", offered, err
	}
	if offered != "" {
		found.remove = slices.DeleteFunc(found.remove, ofProfiles)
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
	return "", offered, r.deleteLive(ctx, found.remove)
}

// ofProfiles tells the controller's right on the hardware profiles and its
// fence from the option's other objects.
func ofProfiles(u *unstructured.Unstructured) bool {
	return u.GetName() == profileRole || u.GetName() == profileFence
}
