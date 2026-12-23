// Package hwprofile keeps the OpenShift AI hardware profile of a marked
// reservation (docs/architecture.md, decision 102). A user picks the profile
// in OpenShift AI and his workload gets the reservation's GPU
// (internal/openshiftai).
//
// A profile is disabled, never deleted: OpenShift AI refuses every update of
// a model server whose profile is gone, so that it could not even be
// stopped. A disabled profile only leaves OpenShift AI's lists. It goes with
// the reservation, its owner.
package hwprofile

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// GroupVersionKind is OpenShift AI's kind.
var GroupVersionKind = schema.GroupVersionKind{Group: "infrastructure.opendatahub.io", Version: "v1", Kind: "HardwareProfile"}

const (
	// DisabledAnnotation, "true", takes a profile out of OpenShift AI's
	// lists. Work that names the profile is not affected.
	DisabledAnnotation    = "opendatahub.io/disabled"
	displayNameAnnotation = "opendatahub.io/display-name"
	descriptionAnnotation = "opendatahub.io/description"
	// visibilityAnnotation lists where the profile is offered. Elsewhere (a
	// pipeline, a training job) nothing would attach the GPU.
	visibilityAnnotation = "opendatahub.io/dashboard-feature-visibility"

	partOfLabel, partOf = "app.kubernetes.io/part-of", "opengpuaas"
)

const (
	// timeout bounds the calls of one pass: a slow answer about another
	// product's kind must not hold a reservation.
	timeout = 5 * time.Second
	// retry is when a profile that could not be written, or whose name is
	// taken, is looked at again. Nothing watches the vendor's kind.
	retry = 30 * time.Second
	// soon is when a pass goes on whose status is stored first.
	soon = time.Second
)

// ParamProfiles is the policy parameter that switches the profiles: "true"
// once the OpenShift AI option is installed (the operator, or the option's
// Kustomize component, writes it); absent, empty or "false" disables every
// profile.
const ParamProfiles = "openShiftAIProfiles"

// ParseProfiles reads openShiftAIProfiles: empty is false.
func ParseProfiles(v string) (bool, error) {
	switch v {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	}
	return false, fmt.Errorf("%s is %q, want true or false", ParamProfiles, v)
}

// Client is what Keep needs of the controller's client.
type Client interface {
	Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error
	Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error
	Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error
}

// KueueLabel, "true" on a namespace, tells that Kueue manages it: OpenShift
// AI's dashboard then lists the hardware profiles of queues only, so ours
// would be offered to nobody. (OpenShift AI 3.6, odh-dashboard,
// packages/hardware-profiles/shared/kueueUtils.ts; its operator adds the label
// to a namespace that has only the older one, kueue-managed.)
const KueueLabel = "kueue.openshift.io/managed"

// Offer is what decides, besides the reservation itself, whether OpenShift AI
// offers its profile. An answer that could not be read is nil: it changes
// nothing.
type Offer struct {
	// On: the option is on.
	On bool
	// PoolOpen: the reservation's pool is open to OpenShift AI (GPUPool
	// spec.openshiftAI). A pool without an object is not.
	PoolOpen *bool
	// Kueue: Kueue manages the reservation's namespace (KueueLabel).
	Kueue *bool
}

var errNameTaken = errors.New("the profile was not made for this reservation")

// profileOf returns the profile named name of the reservation r. It asks for
// no device and no claim template: the GPU is attached by its claim.
func profileOf(r *v1alpha1.GPUReservation, name string, tolerationKeys []string, enabled bool) *unstructured.Unstructured {
	disabled := "true"
	if enabled {
		disabled = "false"
	}
	spec := map[string]any{"identifiers": []any{
		map[string]any{"displayName": "CPU", "identifier": "cpu", "resourceType": "CPU", "minCount": int64(1), "defaultCount": int64(2)},
		map[string]any{"displayName": "Memory", "identifier": "memory", "resourceType": "Memory", "minCount": "2Gi", "defaultCount": "8Gi"},
	}}
	if len(tolerationKeys) > 0 {
		var tolerations []any
		for _, k := range tolerationKeys {
			tolerations = append(tolerations, map[string]any{"key": k, "operator": "Exists"})
		}
		spec["scheduling"] = map[string]any{"type": "Node", "node": map[string]any{"tolerations": tolerations}}
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(GroupVersionKind)
	u.SetNamespace(r.Namespace)
	u.SetName(name)
	u.SetLabels(map[string]string{partOfLabel: partOf})
	u.SetAnnotations(map[string]string{
		DisabledAnnotation:    disabled,
		displayNameAnnotation: "GPU reservation " + r.Name,
		descriptionAnnotation: "Attaches the GPU of the reservation " + r.Name + " of this project. CPU and memory are yours to choose.",
		visibilityAnnotation:  `["workbench","model-serving"]`,
	})
	controller := true
	u.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation", Name: r.Name, UID: r.UID, Controller: &controller,
	}})
	return u
}

// ours tells whether the controller made the live profile for r: r owns it.
// Without the product's label it is not repaired any more, but it is still
// ours to take out of OpenShift AI.
func ours(live *unstructured.Unstructured, r *v1alpha1.GPUReservation) bool {
	owner := metav1.GetControllerOf(live)
	return owner != nil && owner.UID == r.UID
}

// OffRefusal is how the policy controller-restrictions-profiles refuses to
// offer a profile while the option is being removed.
const OffRefusal = "the hardware profiles of reservations are switched off: none may be offered"

// Probe returns the profile that whoever removes the option sends as a dry
// run, to learn whether the API server refuses new offers already. The policy
// knows it by its name, in any namespace: default is always there.
func Probe() *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"identifiers": []any{
		map[string]any{"displayName": "CPU", "identifier": "cpu", "resourceType": "CPU", "minCount": int64(1), "defaultCount": int64(1)},
	}}}}
	u.SetGroupVersionKind(GroupVersionKind)
	u.SetNamespace("default")
	u.SetName("opengpuaas-switch-probe")
	return u
}

// Offered tells whether the live profile was made for r and is not disabled.
func Offered(live *unstructured.Unstructured, r *v1alpha1.GPUReservation) bool {
	return ours(live, r) && live.GetAnnotations()[DisabledAnnotation] != "true"
}

// Keep brings the profile of r in line with r, its status of this pass
// included, and writes r's status.openshiftAIProfile and condition
// OpenShiftAIReady, of which it is the only writer. stored is
// status.openshiftAIProfile as it was read from the API server. It returns
// when to look again (0: with the next change).
//
// The name goes into the status one pass before the profile is enabled, and
// out of it after the profile is disabled, so that whoever finds no name in
// any reservation knows that no profile is enabled: the operator then
// removes the option. So the name may say "offered" for too long, and the
// condition may not: the helper (internal/attach) believes both. It turns
// False with the pass that finds the reason, whether or not the profile could
// be disabled.
func Keep(ctx context.Context, c Client, r *v1alpha1.GPUReservation, stored string, offer Offer, tolerationKeys []string) (time.Duration, error) {
	name, st := r.Status.ClaimName, &r.Status
	report := func(status metav1.ConditionStatus, reason, msg string) {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type: v1alpha1.ConditionOpenShiftAIReady, Status: status, Reason: reason, Message: msg, ObservedGeneration: r.Generation,
		})
	}
	why, msg := "", ""
	switch {
	case !r.Spec.OpenShiftAI:
		why, msg = v1alpha1.ReasonNotMarked, "the reservation is no longer marked for OpenShift AI"
	case !r.DeletionTimestamp.IsZero() || st.Phase == v1alpha1.PhaseExpired || st.Phase == v1alpha1.PhaseReleasing:
		why, msg = v1alpha1.ReasonProfileEnded, "the reservation has ended: OpenShift AI no longer offers its hardware profile"
	case !offer.On:
		why, msg = v1alpha1.ReasonOptionOff, "the OpenShift AI option is off or not installed yet: ask your administrator"
	case offer.PoolOpen != nil && !*offer.PoolOpen:
		why, msg = v1alpha1.ReasonProfilePoolNotOpen, "pool "+r.Spec.Pool+" is not open to OpenShift AI: ask your administrator"
	case offer.Kueue != nil && *offer.Kueue:
		why, msg = v1alpha1.ReasonKueueProject, "Kueue manages this project, and OpenShift AI then lists only the hardware profiles of its queues: "+
			"use the GPU in a pod, or reserve it in a project without Kueue"
	case st.Phase != v1alpha1.PhaseReserved || name == "":
		why, msg = v1alpha1.ReasonProfileNotReserved, "OpenShift AI offers the hardware profile once the reservation has its GPU"
	case offer.PoolOpen == nil || offer.Kueue == nil:
		return retry, nil // unreadable is not "no"
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if stored != "" && (why != "" || stored != name) {
		if err := write(ctx, c, r, stored, tolerationKeys, false); err != nil && !errors.Is(err, errNameTaken) {
			st.OpenShiftAIProfile = stored
			failure := fmt.Sprintf("the hardware profile %s could not be taken out of OpenShift AI (%s); it is tried again", stored, reasonOf(err))
			if why != "" {
				failure = msg + "; " + failure
			}
			// The true reason: the helper attaches nothing from now on.
			report(metav1.ConditionFalse, cmp.Or(why, v1alpha1.ReasonProfileWriteFailed), failure)
			return retry, fmt.Errorf("disable the hardware profile %s: %w", stored, err)
		}
		stored = ""
	}
	if why != "" {
		st.OpenShiftAIProfile = ""
		if why == v1alpha1.ReasonNotMarked {
			meta.RemoveStatusCondition(&st.Conditions, v1alpha1.ConditionOpenShiftAIReady)
		} else {
			report(metav1.ConditionFalse, why, msg)
		}
		return 0, nil
	}
	st.OpenShiftAIProfile = name
	if stored == "" {
		report(metav1.ConditionFalse, v1alpha1.ReasonProfilePending, "the hardware profile is being made")
		return soon, nil
	}
	switch err := write(ctx, c, r, name, tolerationKeys, true); {
	case errors.Is(err, errNameTaken):
		report(metav1.ConditionFalse, v1alpha1.ReasonProfileNameTaken, "a hardware profile "+name+
			" that was not made for this reservation exists in this project: ask your administrator to delete it")
		return retry, nil
	case err != nil:
		// One that is offered already stays so: unreadable is not "no".
		if !meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionOpenShiftAIReady) {
			report(metav1.ConditionFalse, v1alpha1.ReasonProfileWriteFailed, fmt.Sprintf(
				"the hardware profile %s could not be written (%s); it is tried again", name, reasonOf(err)))
		}
		return retry, fmt.Errorf("write the hardware profile %s: %w", name, err)
	}
	report(metav1.ConditionTrue, v1alpha1.ReasonProfileReady, "choose the hardware profile \"GPU reservation "+r.Name+"\" in OpenShift AI")
	return 0, nil
}

// reasonOf is the API server's reason, for a condition that the whole
// project reads; the error itself goes to the log.
func reasonOf(err error) string {
	return cmp.Or(string(apierrors.ReasonForError(err)), "no answer from the API server")
}

// write makes the live profile name what profileOf says, or errNameTaken. A
// profile to disable that does not exist is disabled.
func write(ctx context.Context, c Client, r *v1alpha1.GPUReservation, name string, tolerationKeys []string, enabled bool) error {
	want := profileOf(r, name, tolerationKeys, enabled)
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(GroupVersionKind)
	err := c.Get(ctx, client.ObjectKeyFromObject(want), live)
	switch {
	case !enabled && (apierrors.IsNotFound(err) || meta.IsNoMatchError(err)):
		return nil
	case apierrors.IsNotFound(err):
		return c.Create(ctx, want)
	case err != nil:
		return err
	case !ours(live, r) || enabled && live.GetLabels()[partOfLabel] != partOf:
		return errNameTaken
	}
	// Labels and annotations of others stay; the spec and the owner are
	// ours alone.
	next := live.DeepCopy()
	annotations := live.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	if enabled {
		maps.Copy(annotations, want.GetAnnotations())
		next.SetOwnerReferences(want.GetOwnerReferences())
		next.Object["spec"] = want.Object["spec"]
	} else {
		// Nothing else: the policy must not find a reason to keep it offered.
		annotations[DisabledAnnotation] = "true"
	}
	next.SetAnnotations(annotations)
	if reflect.DeepEqual(next.Object, live.Object) {
		return nil
	}
	return c.Update(ctx, next)
}
