package openshiftai

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// workloadSpec is a workload in short: claims as "entry=claim" or
// "entry=template:name", containers as "name: entry entry". The container
// "init" is an init container, "model" is predictor.model.
type workloadSpec struct {
	kind       string // Notebook when empty
	profile    string
	profileNS  string
	claims     []string
	containers []string
	edit       func(object map[string]any)
}

// object builds the workload "wb" of namespace a.
func (s workloadSpec) object() *unstructured.Unstructured {
	pod := map[string]any{}
	if len(s.claims) > 0 {
		var claims []any
		for _, c := range s.claims {
			entry, claim, _ := strings.Cut(c, "=")
			if template, ok := strings.CutPrefix(claim, "template:"); ok {
				claims = append(claims, map[string]any{"name": entry, "resourceClaimTemplateName": template})
				continue
			}
			claims = append(claims, map[string]any{"name": entry, "resourceClaimName": claim})
		}
		pod["resourceClaims"] = claims
	}
	var containers []any
	for _, c := range s.containers {
		name, uses, _ := strings.Cut(c, ":")
		resources := map[string]any{"requests": map[string]any{"cpu": "1"}}
		if entries := strings.Fields(uses); len(entries) > 0 {
			var claims []any
			for _, e := range entries {
				claims = append(claims, map[string]any{"name": e})
			}
			resources["claims"] = claims
		}
		container := map[string]any{"name": name, "image": "example.com/image", "resources": resources}
		if name == "model" {
			pod["model"] = container
			continue
		}
		if name == "init" {
			pod["initContainers"] = []any{container}
			continue
		}
		containers = append(containers, container)
	}
	if containers != nil {
		pod["containers"] = containers
	}
	annotations := map[string]any{"example.com/kept": "yes"}
	if s.profile != "" {
		annotations[ProfileNameAnnotation] = s.profile
	}
	if s.profileNS != "" {
		annotations[ProfileNamespaceAnnotation] = s.profileNS
	}
	o := map[string]any{"metadata": map[string]any{"name": "wb", "namespace": "a", "annotations": annotations}}
	switch s.kind {
	case "InferenceService":
		o["apiVersion"], o["kind"] = "serving.kserve.io/v1beta1", s.kind
		o["spec"] = map[string]any{"predictor": pod}
	case "LLMInferenceService":
		o["apiVersion"], o["kind"] = "serving.kserve.io/v1alpha2", s.kind
		o["spec"] = map[string]any{"template": pod}
	default:
		o["apiVersion"], o["kind"] = "kubeflow.org/v1", "Notebook"
		o["spec"] = map[string]any{"template": map[string]any{"spec": pod}}
	}
	if s.edit != nil {
		s.edit(o)
	}
	return &unstructured.Unstructured{Object: roundTrip(o)}
}

// roundTrip copies a JSON object, with the number types the API server's
// decoder gives.
func roundTrip(o map[string]any) map[string]any {
	data, err := json.Marshal(o)
	if err != nil {
		panic(err)
	}
	u := map[string]any{}
	if err := json.Unmarshal(data, &u); err != nil {
		panic(err)
	}
	return u
}

func set(value any, path ...string) func(map[string]any) {
	return func(o map[string]any) {
		for _, k := range path[:len(path)-1] {
			o = o[k].(map[string]any)
		}
		o[path[len(path)-1]] = value
	}
}

var (
	reservedX = Reservation{ClaimName: "gpur-x", Marked: true, Reserved: true, Offered: true}
	reservedY = Reservation{ClaimName: "gpur-y", Marked: true, Reserved: true, Offered: true}
	// The mark went a moment ago: the profile is still named as offered.
	unmarkedX = Reservation{ClaimName: "gpur-x", Reserved: true, Offered: true}
	hiddenX   = Reservation{ClaimName: "gpur-x", Marked: true, Reserved: true}
)

type decideCase struct {
	name string
	new  workloadSpec
	old  *workloadSpec // an update when set
	// reservations of the workload's namespace; nil is reservedX alone.
	reservations []Reservation
	// want is the stored object: claims and containers; the rest is as in new.
	wantClaims     []string
	wantContainers []string
	refusal        Refusal
}

// The decision cases of the design. The cases with the helper down are in
// policyCases; the option off and a namespace without a team never reach
// Decide (the webhook does not exist, or does not select the namespace).
var decideCases = []decideCase{
	// Attach.
	{
		name: "marked and reserved", new: workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:       "already complete",
		new:        workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:       "repair after a dashboard edit",
		new:        workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb:"}},
		old:        &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:       "applied again without the claim fields",
		new:        workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		old:        &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:       "reuse the user's own entry",
		new:        workloadSpec{profile: "gpur-x", claims: []string{"gpu=gpur-x"}, containers: []string{"wb:"}},
		wantClaims: []string{"gpu=gpur-x"}, wantContainers: []string{"wb: gpu"},
	},
	{
		name:       "sidecar untouched",
		new:        workloadSpec{profile: "gpur-x", containers: []string{"proxy:", "wb:"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"proxy:", "wb: opengpuaas"},
	},
	{
		name:       "the only container, whatever its name",
		new:        workloadSpec{profile: "gpur-x", containers: []string{"notebook:"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"notebook: opengpuaas"},
	},
	{
		name:       "an init container never gets the GPU",
		new:        workloadSpec{profile: "gpur-x", containers: []string{"init:", "wb:"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"init:", "wb: opengpuaas"},
	},
	{
		name:       "claim used by the wrong container only",
		new:        workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"proxy: opengpuaas", "wb:"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"proxy: opengpuaas", "wb: opengpuaas"},
	},
	{
		name: "no target container", new: workloadSpec{profile: "gpur-x", containers: []string{"one:", "two:"}},
		refusal: NoTargetContainer,
	},
	{
		name: "no container at all", new: workloadSpec{profile: "gpur-x"},
		refusal: NoTargetContainer,
	},
	{
		name:    "entry name taken by another claim",
		new:     workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=other"}, containers: []string{"wb: opengpuaas"}},
		refusal: EntryNameTaken,
	},
	{
		name:    "entry name taken by a template",
		new:     workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=template:gpur-t"}, containers: []string{"wb: opengpuaas"}},
		refusal: EntryNameTaken,
	},
	{
		name:       "a foreign claim is kept",
		new:        workloadSpec{profile: "gpur-x", claims: []string{"nic=net-1"}, containers: []string{"wb: nic"}},
		wantClaims: []string{"nic=net-1", "opengpuaas=gpur-x"}, wantContainers: []string{"wb: nic opengpuaas"},
	},
	{
		name:       "the vendor's own claim is kept",
		new:        workloadSpec{profile: "gpur-x", claims: []string{"hwp-dra=template:net"}, containers: []string{"wb: hwp-dra"}},
		wantClaims: []string{"hwp-dra=template:net", "opengpuaas=gpur-x"}, wantContainers: []string{"wb: hwp-dra opengpuaas"},
	},
	{
		name:       "own namespace named in full",
		new:        workloadSpec{profile: "gpur-x", profileNS: "a", containers: []string{"wb:"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:       "model server",
		new:        workloadSpec{kind: "InferenceService", profile: "gpur-x", containers: []string{"model:"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"model: opengpuaas"},
	},
	{
		name:       "model server with its own container",
		new:        workloadSpec{kind: "InferenceService", profile: "gpur-x", containers: []string{"kserve-container:", "agent:"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"kserve-container: opengpuaas", "agent:"},
	},
	{
		name:    "model server with an unknown container",
		new:     workloadSpec{kind: "InferenceService", profile: "gpur-x", containers: []string{"mine:"}},
		refusal: NoTargetContainer,
	},
	{
		name: "model server on several nodes",
		new: workloadSpec{
			kind: "InferenceService", profile: "gpur-x", containers: []string{"model:"},
			edit: set(map[string]any{}, "spec", "predictor", "workerSpec"),
		},
		refusal: UnsupportedShape,
	},
	{
		name: "model server with a canary",
		new: workloadSpec{
			kind: "InferenceService", profile: "gpur-x", containers: []string{"model:"},
			edit: set([]any{map[string]any{}}, "spec", "canary"),
		},
		refusal: UnsupportedShape,
	},
	{
		name: "a canary added later does not block a complete model server",
		new: workloadSpec{
			kind: "InferenceService", profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"model: opengpuaas"},
			edit: set([]any{map[string]any{}}, "spec", "canary"),
		},
		old: &workloadSpec{
			kind: "InferenceService", profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"model: opengpuaas"},
		},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"model: opengpuaas"},
	},
	{
		name:           "LLMInferenceService is the policy's alone",
		new:            workloadSpec{kind: "LLMInferenceService", profile: "gpur-x", containers: []string{"main:"}},
		wantContainers: []string{"main:"},
	},

	// Only the container part of the claim survives an edit.
	{
		name:       "the pod part dropped, same profile: no second use",
		new:        workloadSpec{profile: "gpur-x", containers: []string{"wb: opengpuaas"}},
		old:        &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:         "the pod part dropped, to another reservation: no second use, none left in the sidecar",
		new:          workloadSpec{profile: "gpur-y", containers: []string{"wb: nic opengpuaas", "proxy: opengpuaas"}, claims: []string{"nic=net-1"}},
		old:          &workloadSpec{profile: "gpur-x", containers: []string{"wb: nic opengpuaas", "proxy: opengpuaas"}, claims: []string{"nic=net-1", "opengpuaas=gpur-x"}},
		reservations: []Reservation{reservedX, reservedY},
		wantClaims:   []string{"nic=net-1", "opengpuaas=gpur-y"}, wantContainers: []string{"wb: nic opengpuaas", "proxy:"},
	},
	{
		name:           "the pod part dropped, to a CPU profile: no use left",
		new:            workloadSpec{profile: "small-cpu", containers: []string{"init: opengpuaas", "wb: opengpuaas", "proxy: opengpuaas"}},
		old:            &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"init: opengpuaas", "wb: opengpuaas", "proxy: opengpuaas"}},
		wantContainers: []string{"init:", "wb:", "proxy:"},
	},
	{
		name:       "our entry replaced by the user's claim of the same name, to a CPU profile: his use is kept",
		new:        workloadSpec{profile: "small-cpu", claims: []string{"opengpuaas=net-1"}, containers: []string{"wb: opengpuaas"}},
		old:        &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		wantClaims: []string{"opengpuaas=net-1"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:           "a use that was never ours is not touched",
		new:            workloadSpec{profile: "small-cpu", containers: []string{"wb: opengpuaas"}},
		old:            &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=net-1"}, containers: []string{"wb: opengpuaas"}},
		wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:       "a new workload that already has the use",
		new:        workloadSpec{profile: "gpur-x", containers: []string{"wb: opengpuaas"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"wb: opengpuaas"},
	},

	// Change of profile.
	{
		name:           "between two reservations, the container part dropped",
		new:            workloadSpec{profile: "gpur-y", claims: []string{"opengpuaas=gpur-x", "nic=net-1"}, containers: []string{"wb: nic"}},
		old:            &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x", "nic=net-1"}, containers: []string{"wb: nic opengpuaas"}},
		reservations:   []Reservation{reservedX, reservedY},
		wantClaims:     []string{"nic=net-1", "opengpuaas=gpur-y"},
		wantContainers: []string{"wb: nic opengpuaas"},
	},
	{
		name:           "between two reservations, both parts kept",
		new:            workloadSpec{profile: "gpur-y", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas", "proxy: opengpuaas"}},
		old:            &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas", "proxy: opengpuaas"}},
		reservations:   []Reservation{reservedX, reservedY},
		wantClaims:     []string{"opengpuaas=gpur-y"},
		wantContainers: []string{"wb: opengpuaas", "proxy:"},
	},
	{
		name:           "called again after the change to y",
		new:            workloadSpec{profile: "gpur-y", claims: []string{"opengpuaas=gpur-y"}, containers: []string{"wb: opengpuaas"}},
		old:            &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		reservations:   []Reservation{reservedX, reservedY},
		wantClaims:     []string{"opengpuaas=gpur-y"},
		wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:         "to a reservation that is not marked: nothing changed",
		new:          workloadSpec{profile: "gpur-y", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		old:          &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		reservations: []Reservation{reservedX, {ClaimName: "gpur-y", Reserved: true}},
		refusal:      NotMarked,
	},
	{
		name:           "to a CPU profile, the container part dropped",
		new:            workloadSpec{profile: "small-cpu", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb:"}},
		old:            &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		wantContainers: []string{"wb:"},
	},
	{
		name:       "to a CPU profile, both parts kept",
		new:        workloadSpec{profile: "small-cpu", claims: []string{"opengpuaas=gpur-x", "hwp-dra=template:net"}, containers: []string{"wb: opengpuaas hwp-dra", "proxy: opengpuaas"}},
		old:        &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas", "proxy: opengpuaas"}},
		wantClaims: []string{"hwp-dra=template:net"}, wantContainers: []string{"wb: hwp-dra", "proxy:"},
	},
	{
		name:           "our entry leaves an init container too",
		new:            workloadSpec{profile: "small-cpu", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"init: opengpuaas", "wb: opengpuaas"}},
		old:            &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"init: opengpuaas", "wb: opengpuaas"}},
		wantContainers: []string{"init:", "wb:"},
	},
	{
		name:           "annotation removed",
		new:            workloadSpec{claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		old:            &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		wantContainers: []string{"wb:"},
	},
	{
		name:       "the user's own entry is kept on the way out",
		new:        workloadSpec{profile: "small-cpu", claims: []string{"gpu=gpur-x"}, containers: []string{"wb: gpu"}},
		old:        &workloadSpec{profile: "gpur-x", claims: []string{"gpu=gpur-x"}, containers: []string{"wb: gpu"}},
		wantClaims: []string{"gpu=gpur-x"}, wantContainers: []string{"wb: gpu"},
	},
	{
		name:       "a foreign claim under our entry name is kept on the way out",
		new:        workloadSpec{profile: "small-cpu", claims: []string{"opengpuaas=other"}, containers: []string{"wb: opengpuaas"}},
		old:        &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=other"}, containers: []string{"wb: opengpuaas"}},
		wantClaims: []string{"opengpuaas=other"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:       "a stale entry of an older profile is replaced",
		new:        workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-old"}, containers: []string{"wb: opengpuaas"}},
		old:        &workloadSpec{profile: "small-cpu", claims: []string{"opengpuaas=gpur-old"}, containers: []string{"wb: opengpuaas"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:       "the namespace written out is no change",
		new:        workloadSpec{profile: "gpur-x", profileNS: "a", containers: []string{"wb:"}},
		old:        &workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		wantClaims: nil, wantContainers: []string{"wb:"},
	},

	// The state of the reservation.
	{
		name: "not marked", new: workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		reservations: []Reservation{unmarkedX}, refusal: NotMarked,
	},
	{
		name: "not reserved yet", new: workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		reservations: []Reservation{{ClaimName: "gpur-x", Marked: true}}, refusal: NotReserved,
	},
	{
		name: "not offered: the option off, or the pool not open", new: workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		reservations: []Reservation{hiddenX}, refusal: NotOffered,
	},
	{
		name:         "not offered, moved there from another profile",
		new:          workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		old:          &workloadSpec{profile: "small-cpu", containers: []string{"wb:"}},
		reservations: []Reservation{hiddenX}, refusal: NotOffered,
	},
	{
		name: "not offered, the claim written by hand: the offer is no lock", new: workloadSpec{profile: "gpur-x", claims: []string{"gpu=gpur-x"}, containers: []string{"wb: gpu"}},
		reservations: []Reservation{hiddenX},
		wantClaims:   []string{"gpu=gpur-x"}, wantContainers: []string{"wb: gpu"},
	},
	{
		name: "expired: ended, never 'still waiting'", new: workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		reservations: []Reservation{{ClaimName: "gpur-x", Marked: true, Deleted: true}}, refusal: Ended,
	},
	{
		name: "released a moment ago, still shown as reserved", new: workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		reservations: []Reservation{{ClaimName: "gpur-x", Marked: true, Reserved: true, Deleted: true}}, refusal: Ended,
	},
	{
		name: "no such reservation", new: workloadSpec{profile: "gpur-ghost", containers: []string{"wb:"}},
		refusal: NoReservation,
	},
	{
		name: "the name is another team's: same answer as no reservation", new: workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		reservations: []Reservation{}, refusal: NoReservation,
	},
	{
		name: "a longer claim name is another reservation", new: workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		reservations: []Reservation{{ClaimName: "gpur-xy", Marked: true, Reserved: true}}, refusal: NoReservation,
	},
	{
		name: "a shorter claim name is another reservation", new: workloadSpec{profile: "gpur-xy", containers: []string{"wb:"}},
		refusal: NoReservation,
	},
	{
		name: "a usable reservation counts in any place of the list", new: workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		reservations: []Reservation{unmarkedX, reservedX},
		wantClaims:   []string{"opengpuaas=gpur-x"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name: "a reservation without a claim never matches", new: workloadSpec{profile: "gpur-", containers: []string{"wb:"}},
		reservations: []Reservation{{Marked: true, Reserved: true}}, refusal: NoReservation,
	},

	// Tenants.
	{
		name: "another namespace's profile", new: workloadSpec{profile: "gpur-x", profileNS: "b", containers: []string{"wb:"}},
		reservations: []Reservation{}, refusal: OtherNamespace,
	},
	{
		name: "same reservation name in both namespaces", new: workloadSpec{profile: "gpur-x", profileNS: "b", containers: []string{"wb:"}},
		refusal: OtherNamespace,
	},
	{
		name:    "from the own to another namespace's profile of the same name",
		new:     workloadSpec{profile: "gpur-x", profileNS: "b", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		old:     &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		refusal: OtherNamespace,
	},
	{
		name:           "another namespace's profile, no change: a stop passes",
		new:            workloadSpec{profile: "gpur-x", profileNS: "b", containers: []string{"wb:"}},
		old:            &workloadSpec{profile: "gpur-x", profileNS: "b", containers: []string{"wb:"}},
		wantContainers: []string{"wb:"},
	},
	{
		name:           "an ordinary profile of another namespace",
		new:            workloadSpec{profile: "small-cpu", profileNS: "b", containers: []string{"wb:"}},
		wantContainers: []string{"wb:"},
	},
	{
		name:         "another team's claim name written by hand: Kubernetes reads it in this namespace",
		new:          workloadSpec{profile: "gpur-x", claims: []string{"gpu=gpur-x"}, containers: []string{"wb: gpu"}},
		reservations: []Reservation{},
		wantClaims:   []string{"gpu=gpur-x"}, wantContainers: []string{"wb: gpu"},
	},

	// Running work.
	{
		name:         "unmarked, then stopped or started",
		new:          workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		old:          &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		reservations: []Reservation{unmarkedX},
		wantClaims:   []string{"opengpuaas=gpur-x"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:         "unmarked, then edited in the dashboard",
		new:          workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb:"}},
		old:          &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		reservations: []Reservation{unmarkedX}, refusal: NotMarked,
	},
	{
		name:         "no longer offered, then stopped, started or edited with its claim",
		new:          workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}, edit: set("changed", "metadata", "annotations", "example.com/kept")},
		old:          &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		reservations: []Reservation{hiddenX},
		wantClaims:   []string{"opengpuaas=gpur-x"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:         "no longer offered, then edited in the dashboard, which drops the container part",
		new:          workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb:"}},
		old:          &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		reservations: []Reservation{hiddenX}, refusal: NotOffered,
	},
	{
		name:           "no longer offered, then another profile: the GPU is free",
		new:            workloadSpec{profile: "small-cpu", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		old:            &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		reservations:   []Reservation{hiddenX},
		wantContainers: []string{"wb:"},
	},
	{
		name:         "ended, then stopped",
		new:          workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		old:          &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		reservations: []Reservation{},
		wantClaims:   []string{"opengpuaas=gpur-x"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:           "ended, then another profile",
		new:            workloadSpec{profile: "small-cpu", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		old:            &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		reservations:   []Reservation{},
		wantContainers: []string{"wb:"},
	},
	{
		name:           "incomplete before: a background write never repairs, which would restart it",
		new:            workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		old:            &workloadSpec{profile: "gpur-x", containers: []string{"wb:"}},
		wantContainers: []string{"wb:"},
	},
	{
		name:           "being deleted",
		new:            workloadSpec{profile: "gpur-x", containers: []string{"wb:"}, edit: set("2026-12-22T00:00:00Z", "metadata", "deletionTimestamp")},
		old:            &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		wantContainers: []string{"wb:"},
	},

	// Not our business.
	{
		name:         "the claim written by hand under another profile",
		new:          workloadSpec{profile: "small-cpu", claims: []string{"gpu=gpur-x"}, containers: []string{"wb: gpu"}},
		reservations: []Reservation{unmarkedX},
		wantClaims:   []string{"gpu=gpur-x"}, wantContainers: []string{"wb: gpu"},
	},
	{
		name:       "a new workload with our entry written by hand under another profile",
		new:        workloadSpec{profile: "small-cpu", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}},
		wantClaims: []string{"opengpuaas=gpur-x"}, wantContainers: []string{"wb: opengpuaas"},
	},
	{
		name:       "same profile: a background write never removes a second entry",
		new:        workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-y", "gpu=gpur-x"}, containers: []string{"wb: opengpuaas gpu"}},
		old:        &workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-y", "gpu=gpur-x"}, containers: []string{"wb: opengpuaas gpu"}},
		wantClaims: []string{"opengpuaas=gpur-y", "gpu=gpur-x"}, wantContainers: []string{"wb: opengpuaas gpu"},
	},
	{
		name:           "a Notebook of another API group",
		new:            workloadSpec{profile: "gpur-x", containers: []string{"wb:"}, edit: set("example.com/v1", "apiVersion")},
		wantContainers: []string{"wb:"},
	},
	{
		name:           "an InferenceService of another API group",
		new:            workloadSpec{kind: "InferenceService", profile: "gpur-x", containers: []string{"model:"}, edit: set("example.com/v1beta1", "apiVersion")},
		wantContainers: []string{"model:"},
	},
	{
		name:       "no profile, a claim no container uses",
		new:        workloadSpec{claims: []string{"gpu=gpur-x"}, containers: []string{"wb:"}},
		wantClaims: []string{"gpu=gpur-x"}, wantContainers: []string{"wb:"},
	},
}

func (c decideCase) request() Request {
	req := Request{Operation: admissionv1.Create, Object: c.new.object()}
	if c.old != nil {
		req.Operation, req.OldObject = admissionv1.Update, c.old.object()
	}
	return req
}

func (c decideCase) known() []Reservation {
	if c.reservations == nil {
		return []Reservation{reservedX}
	}
	return c.reservations
}

func TestDecide(t *testing.T) {
	t.Parallel()
	for _, c := range decideCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			req := c.request()
			checkProperties(t, req, c.known())
			got := Decide(req, c.known())
			if got.Refusal != c.refusal {
				t.Fatalf("refusal = %q, want %q", got.Refusal, c.refusal)
			}
			if c.refusal == "" {
				want := c.new
				want.claims, want.containers = c.wantClaims, c.wantContainers
				// The whole object: nothing but the claims may change.
				if after := applyPatch(t, req.Object, got.Patch); !reflect.DeepEqual(after.Object, want.object().Object) {
					t.Errorf("stored object:\n got %v\nwant %v", after.Object, want.object().Object)
				}
			}
		})
	}
}

// TestDecideNullAndMissing covers the shapes a hand-written object can have:
// a null or missing field reads as empty, a field of the wrong type is left
// to the API server's schema, and nothing panics.
func TestDecideNullAndMissing(t *testing.T) {
	t.Parallel()
	ours := func(edit func(map[string]any)) workloadSpec {
		return workloadSpec{profile: "gpur-x", containers: []string{"wb:"}, edit: edit}
	}
	container := func(resources any) func(map[string]any) {
		return set([]any{map[string]any{"name": "wb", "resources": resources}}, "spec", "template", "spec", "containers")
	}
	attached := []string{"opengpuaas=gpur-x"}
	tests := []struct {
		name    string
		spec    workloadSpec
		refusal Refusal
		claims  []string
	}{
		{name: "null claims", spec: ours(set(nil, "spec", "template", "spec", "resourceClaims")), claims: attached},
		{name: "null resources", spec: ours(container(nil)), claims: attached},
		{name: "null claims of the container", spec: ours(container(map[string]any{"claims": nil})), claims: attached},
		{name: "null deletion date", spec: ours(set(nil, "metadata", "deletionTimestamp")), claims: attached},
		{name: "null spec", spec: ours(set(nil, "spec")), refusal: NoTargetContainer},
		{name: "null template", spec: ours(set(nil, "spec", "template")), refusal: NoTargetContainer},
		{name: "null containers", spec: ours(set(nil, "spec", "template", "spec", "containers")), refusal: NoTargetContainer},
		{name: "null annotations", spec: ours(set(nil, "metadata", "annotations"))},
		{name: "null metadata", spec: ours(set(nil, "metadata"))},
		{name: "claims of the wrong type", spec: ours(set("x", "spec", "template", "spec", "resourceClaims"))},
		{name: "a null claim", spec: ours(set([]any{nil}, "spec", "template", "spec", "resourceClaims"))},
		{name: "a null container", spec: ours(set([]any{nil}, "spec", "template", "spec", "containers"))},
		{name: "resources of the wrong type", spec: ours(container("x"))},
		{name: "spec of the wrong type", spec: ours(set("x", "spec"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := Request{Operation: admissionv1.Create, Object: tt.spec.object()}
			checkProperties(t, req, []Reservation{reservedX})
			got := Decide(req, []Reservation{reservedX})
			if got.Refusal != tt.refusal {
				t.Fatalf("refusal = %q, want %q", got.Refusal, tt.refusal)
			}
			switch v, ok := read(applyPatch(t, req.Object, got.Patch)); {
			case tt.claims != nil && (!ok || !v.complete("gpur-x")):
				t.Errorf("not attached: %v", got.Patch)
			case tt.claims == nil && len(got.Patch) > 0:
				t.Errorf("patch = %v, want none", got.Patch)
			}
		})
	}
	for _, req := range []Request{{}, {Object: &unstructured.Unstructured{}}, {Operation: admissionv1.Update, Object: workloadSpec{}.object()}} {
		if got := Decide(req, nil); got.Refusal != "" || got.Patch != nil {
			t.Errorf("Decide(%v) = %v, want nothing", req, got)
		}
	}
}

// TestDecideLargeObject: the lists reach the helper before the API server's
// schema has refused them, so the cost must grow with their length, not with
// its square. 50,000 entries take well under a second then, and minutes when
// every entry reads every use; the limit is only there to end the test.
func TestDecideLargeObject(t *testing.T) {
	t.Parallel()
	const n = 50000
	spec := workloadSpec{profile: "gpur-x", containers: []string{"wb:" + strings.Repeat(" b", n)}}
	for range n {
		spec.claims = append(spec.claims, "a=gpur-x")
	}
	req := Request{Operation: admissionv1.Update, Object: spec.object(), OldObject: spec.object()}
	done := make(chan Decision, 1)
	go func() { done <- Decide(req, []Reservation{reservedX}) }()
	select {
	case got := <-done:
		if got.Refusal != "" || got.Patch != nil {
			t.Errorf("refusal %q and %d operations, want nothing: it was incomplete before", got.Refusal, len(got.Patch))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("still running after 30 s")
	}
}

// view is what the admission policy reads of an object. It is written apart
// from Decide on purpose, as its check.
type view struct {
	kind, name, namespace string
	profile, profileNS    string
	deleting              bool
	claims                [][2]string // entry, claim ("" for a template)
	uses                  map[string][]string
	names                 []string
}

// read returns the view of an object, false for a kind of another API group
// and when a field has a type that the API server would refuse.
func read(o *unstructured.Unstructured) (v view, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	object := func(x any) map[string]any {
		if x == nil {
			return nil
		}
		return x.(map[string]any)
	}
	list := func(x any) []any {
		if x == nil {
			return nil
		}
		return x.([]any)
	}
	text := func(x any) string {
		if x == nil {
			return ""
		}
		return x.(string)
	}
	meta := object(o.Object["metadata"])
	annotations := object(meta["annotations"])
	v = view{
		kind: text(o.Object["kind"]), name: text(meta["name"]), namespace: text(meta["namespace"]),
		profile: text(annotations[ProfileNameAnnotation]), profileNS: text(annotations[ProfileNamespaceAnnotation]),
		deleting: meta["deletionTimestamp"] != nil, uses: map[string][]string{},
	}
	if v.profileNS == "" {
		v.profileNS = v.namespace
	}
	group, _, _ := strings.Cut(text(o.Object["apiVersion"]), "/")
	if want := map[string]string{"Notebook": "kubeflow.org"}[v.kind]; group != want && (want != "" || group != "serving.kserve.io") {
		return v, false // a kind the policy does not match
	}
	spec := object(o.Object["spec"])
	pod := object(spec["predictor"])
	switch v.kind {
	case "Notebook":
		pod = object(object(spec["template"])["spec"])
	case "LLMInferenceService":
		pod = object(spec["template"])
	}
	for _, c := range list(pod["resourceClaims"]) {
		c := c.(map[string]any)
		v.claims = append(v.claims, [2]string{text(c["name"]), text(c["resourceClaimName"])})
	}
	add := func(name string, c map[string]any) {
		v.names = append(v.names, name)
		for _, u := range list(object(c["resources"])["claims"]) {
			v.uses[name] = append(v.uses[name], text(u.(map[string]any)["name"]))
		}
	}
	for _, key := range []string{"containers", "initContainers"} {
		for _, c := range list(pod[key]) {
			c := c.(map[string]any)
			name := text(c["name"])
			if key == "initContainers" {
				name = "init/" + name
			}
			add(name, c)
		}
	}
	if m := object(pod["model"]); m != nil && v.kind == "InferenceService" {
		add("model", m)
	}
	return v, true
}

func (v view) target() string {
	var names []string
	for _, n := range v.names {
		if !strings.HasPrefix(n, "init/") {
			names = append(names, n)
		}
	}
	want := []string{v.name}
	switch v.kind {
	case "Notebook":
		if len(names) == 1 {
			return names[0]
		}
	case "InferenceService":
		want = []string{"model", "kserve-container"}
	default:
		want = nil
	}
	for _, w := range want {
		for _, n := range names {
			if n == w {
				return n
			}
		}
	}
	return "none"
}

func (v view) complete(claim string) bool {
	for _, c := range v.claims {
		for _, u := range v.uses[v.target()] {
			if c[1] == claim && c[0] != "" && u == c[0] {
				return true
			}
		}
	}
	return false
}

func (v view) ours() bool {
	return strings.HasPrefix(v.profile, "gpur-") && v.profileNS == v.namespace
}

// policyRefuses is the admission policy of the next step (PR 1b), on the
// object as it would be stored.
func policyRefuses(create bool, o, old view) bool {
	changed := create || o.profile != old.profile || o.profileNS != old.profileNS
	if o.deleting {
		return false
	}
	if changed && strings.HasPrefix(o.profile, "gpur-") && !o.ours() {
		return true
	}
	if o.ours() && !o.complete(o.profile) && (changed || old.complete(old.profile)) {
		return true
	}
	if !create && changed && old.ours() {
		for _, c := range o.claims {
			// Not the claim of the new profile: Decide has just put it there.
			if c[0] == "opengpuaas" && strings.HasPrefix(c[1], "gpur-") && (!o.ours() || c[1] != o.profile) {
				return true
			}
		}
		// Our entry is gone from the pod, a container still uses it: no pod
		// could start.
		if old.hasOurEntry() && !o.hasEntry(EntryName) {
			for _, uses := range o.uses {
				if slices.Contains(uses, EntryName) {
					return true
				}
			}
		}
	}
	return false
}

// policyCase is a write judged by the policy alone, as with the helper down.
type policyCase struct {
	name string
	new  workloadSpec
	old  *workloadSpec
	want bool
}

var (
	completeWorkload = workloadSpec{profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"wb: opengpuaas"}}
	bareWorkload     = workloadSpec{profile: "gpur-x", containers: []string{"wb:"}}
)

var policyCases = []policyCase{
	{name: "another profile", new: workloadSpec{profile: "small-cpu", containers: []string{"wb:"}}},
	{name: "no profile", new: workloadSpec{containers: []string{"wb:"}}},
	{name: "create with ours", new: bareWorkload, want: true},
	{name: "unused claim, ours", new: workloadSpec{profile: "gpur-x", claims: []string{"gpu=gpur-x"}, containers: []string{"wb:"}}, want: true},
	{name: "stop a running workbench", new: completeWorkload, old: &completeWorkload},
	{name: "dashboard edit", new: workloadSpec{profile: "gpur-x", claims: completeWorkload.claims, containers: []string{"wb:"}}, old: &completeWorkload, want: true},
	{name: "leave with our entry", new: workloadSpec{profile: "small-cpu", claims: completeWorkload.claims, containers: completeWorkload.containers}, old: &completeWorkload, want: true},
	{name: "annotation removed with our entry", new: workloadSpec{claims: completeWorkload.claims, containers: completeWorkload.containers}, old: &completeWorkload, want: true},
	{
		name: "leave with a hand-made entry", new: workloadSpec{profile: "small-cpu", claims: []string{"gpu=gpur-x"}, containers: []string{"wb: gpu"}},
		old: &workloadSpec{profile: "gpur-x", claims: []string{"gpu=gpur-x"}, containers: []string{"wb: gpu"}},
	},
	{name: "incomplete before", new: bareWorkload, old: &bareWorkload},
	{name: "being deleted", new: workloadSpec{profile: "gpur-x", edit: set("2026-12-22T00:00:00Z", "metadata", "deletionTimestamp")}, old: &completeWorkload},
	{name: "create an LLMInferenceService", new: workloadSpec{kind: "LLMInferenceService", profile: "gpur-x", containers: []string{"main:"}}, want: true},
	{
		name: "LLMInferenceService without a change", new: workloadSpec{kind: "LLMInferenceService", profile: "gpur-x", containers: []string{"main:"}},
		old: &workloadSpec{kind: "LLMInferenceService", profile: "gpur-x", containers: []string{"main:"}},
	},
	{
		name: "from x to y, as Decide leaves it", new: workloadSpec{profile: "gpur-y", claims: []string{"opengpuaas=gpur-y"}, containers: []string{"wb: opengpuaas"}},
		old: &completeWorkload,
	},
	{name: "leave, the use left in the workbench", new: workloadSpec{profile: "small-cpu", containers: []string{"wb: opengpuaas"}}, old: &completeWorkload, want: true},
	{name: "leave, the use left in a sidecar", new: workloadSpec{containers: []string{"wb:", "proxy: opengpuaas"}}, old: &completeWorkload, want: true},
	{name: "leave, the use left in an init container", new: workloadSpec{profile: "small-cpu", containers: []string{"init: opengpuaas", "wb:"}}, old: &completeWorkload, want: true},
	{
		name: "from x to y with an own entry, the use of ours left", old: &completeWorkload, want: true,
		new: workloadSpec{profile: "gpur-y", claims: []string{"gpu=gpur-y"}, containers: []string{"wb: gpu opengpuaas"}},
	},
	{
		name: "model server leaves, the use left in the model", want: true,
		new: workloadSpec{kind: "InferenceService", profile: "small-cpu", containers: []string{"model: opengpuaas"}},
		old: &workloadSpec{kind: "InferenceService", profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"model: opengpuaas"}},
	},
	{
		name: "model server leaves, the use left in a sidecar", want: true,
		new: workloadSpec{kind: "InferenceService", profile: "small-cpu", containers: []string{"proxy: opengpuaas", "model:"}},
		old: &workloadSpec{kind: "InferenceService", profile: "gpur-x", claims: []string{"opengpuaas=gpur-x"}, containers: []string{"proxy:", "model: opengpuaas"}},
	},
	{name: "leave, nothing of ours left", new: workloadSpec{profile: "small-cpu", containers: []string{"wb:"}}, old: &completeWorkload},
	{
		name: "leave, our entry replaced by the user's of that name", old: &completeWorkload,
		new: workloadSpec{profile: "small-cpu", claims: []string{"opengpuaas=net-1"}, containers: []string{"wb: opengpuaas"}},
	},
	{
		name: "the use left, the profile unchanged and incomplete before", new: workloadSpec{profile: "gpur-x", containers: []string{"wb: opengpuaas"}},
		old: &workloadSpec{profile: "gpur-x", containers: []string{"wb: opengpuaas"}},
	},
}

// TestPolicyModel holds the policy's model to the cases with the helper down,
// so that checkProperties compares Decide with the right thing.
func TestPolicyModel(t *testing.T) {
	t.Parallel()
	for _, tt := range policyCases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o, _ := read(tt.new.object())
			var old view
			if tt.old != nil {
				old, _ = read(tt.old.object())
			}
			if got := policyRefuses(tt.old == nil, o, old); got != tt.want {
				t.Errorf("refused = %t, want %t", got, tt.want)
			}
		})
	}
}

var patchPath = regexp.MustCompile(`^(/spec/template/spec|/spec/predictor)(/resourceClaims|(/model|/(containers|initContainers)/\d+)/resources(/claims)?)$`)

// checkProperties holds what is true of every request.
func checkProperties(t *testing.T, req Request, reservations []Reservation) {
	t.Helper()
	before := fmt.Sprintf("%v %v %v", req.Object, req.OldObject, reservations)
	got := Decide(req, reservations)
	if after := fmt.Sprintf("%v %v %v", req.Object, req.OldObject, reservations); after != before {
		t.Fatalf("Decide changed its input:\nbefore %s\n after %s", before, after)
	}
	o, ok := read(req.Object)
	var old view
	oldOK := true
	if req.OldObject != nil {
		old, oldOK = read(req.OldObject)
	}
	create := req.OldObject == nil
	if got.Refusal != "" {
		if len(got.Patch) > 0 {
			t.Errorf("a refusal with a patch: %v", got)
		}
		if ok && oldOK && !policyRefuses(create, o, old) {
			t.Errorf("Decide refuses (%s) what the policy admits: %v, was %v", got.Refusal, o, old)
		}
		return
	}
	for _, op := range got.Patch {
		if !patchPath.MatchString(op.Path) || (op.Op != "add" && op.Op != "remove") {
			t.Errorf("patch operation %v outside the claims", op)
		}
	}
	req.Object = applyPatch(t, req.Object, got.Patch)
	if again := Decide(req, reservations); again.Refusal != "" || len(again.Patch) > 0 {
		t.Errorf("a second call is not empty: %v after %v", again, got.Patch)
	}
	stored, storedOK := read(req.Object)
	if ok && !storedOK {
		t.Errorf("the patch breaks the object: %v", got.Patch)
	}
	if !ok || !oldOK || o.kind == "LLMInferenceService" {
		return
	}
	if policyRefuses(create, stored, old) {
		t.Errorf("the policy refuses what Decide completed: %v, was %v", stored, old)
	}
	// Kubernetes refuses a pod with two uses of one entry, or a use without
	// its entry: Decide adds no first and leaves no second behind.
	leaves := !create && !o.deleting && old.ours() && (o.profile != old.profile || o.profileNS != old.profileNS) && old.hasOurEntry()
	for name, uses := range stored.uses {
		for _, entry := range uses {
			if n := count(uses, entry); n > max(1, count(o.uses[name], entry)) {
				t.Errorf("container %s uses entry %q %d times: %v, was %v", name, entry, n, stored, o)
			}
			if leaves && entry == EntryName && !stored.hasEntry(EntryName) {
				t.Errorf("container %s still uses our removed entry: %v, was %v", name, stored, old)
			}
		}
	}
}

func count(uses []string, entry string) int {
	n := 0
	for _, u := range uses {
		if u == entry {
			n++
		}
	}
	return n
}

func (v view) hasEntry(name string) bool {
	for _, c := range v.claims {
		if c[0] == name {
			return true
		}
	}
	return false
}

func (v view) hasOurEntry() bool {
	for _, c := range v.claims {
		if c[0] == "opengpuaas" && strings.HasPrefix(c[1], "gpur-") {
			return true
		}
	}
	return false
}

// applyPatch applies the two operations Decide uses, on a copy.
func applyPatch(t *testing.T, o *unstructured.Unstructured, patch []PatchOp) *unstructured.Unstructured {
	t.Helper()
	data, err := json.Marshal(patch)
	if err != nil {
		t.Fatalf("encode the patch: %v", err)
	}
	var ops []struct {
		Op, Path string
		Value    any
	}
	if err := json.Unmarshal(data, &ops); err != nil {
		t.Fatalf("decode the patch: %v", err)
	}
	if o.Object == nil {
		return &unstructured.Unstructured{}
	}
	object := roundTrip(o.Object)
	for _, op := range ops {
		keys := strings.Split(op.Path, "/")[1:]
		var parent any = object
		for _, k := range keys[:len(keys)-1] {
			switch p := parent.(type) {
			case map[string]any:
				parent = p[k]
			case []any:
				i, err := strconv.Atoi(k)
				if err != nil || i >= len(p) {
					t.Fatalf("%s %s: no such element", op.Op, op.Path)
				}
				parent = p[i]
			}
		}
		p, ok := parent.(map[string]any)
		last := keys[len(keys)-1]
		if !ok {
			t.Fatalf("%s %s: the parent does not exist", op.Op, op.Path)
		}
		if op.Op == "remove" {
			if _, ok := p[last]; !ok {
				t.Fatalf("remove %s: no such field", op.Path)
			}
			delete(p, last)
			continue
		}
		p[last] = op.Value
	}
	return &unstructured.Unstructured{Object: object}
}

// generated builds a request from bytes, each byte a choice among the values
// that matter, null and wrong types included; no byte left is choice 0.
func generated(data []byte) (Request, []Reservation) {
	pick := func(n int) int {
		if len(data) == 0 {
			return 0
		}
		b := int(data[0]) % n
		data = data[1:]
		return b
	}
	one := func(values ...any) any { return values[pick(len(values))] }
	claimsOf := func(entry func() any) any {
		switch n := pick(8); n {
		case 0:
			return nil
		case 7:
			return one("x", []any{nil}, []any{"x"})
		default:
			var l []any
			for range n % 4 {
				l = append(l, entry())
			}
			return l
		}
	}
	entryName := func() any { return one("opengpuaas", "gpu", "hwp-dra", "", nil) }
	resources := func() any {
		if pick(9) == 8 {
			return one(nil, "x")
		}
		return map[string]any{"claims": claimsOf(func() any { return map[string]any{"name": entryName()} })}
	}
	containers := func(names ...any) any {
		var l []any
		used := map[any]bool{} // Kubernetes refuses two containers of one name
		for i := range pick(4) {
			name := one(names...)
			if used[name] {
				name = fmt.Sprintf("extra-%d", i)
			}
			used[name] = true
			l = append(l, map[string]any{"name": name, "resources": resources()})
		}
		return l
	}
	object := func(notebook bool) *unstructured.Unstructured {
		pod := map[string]any{
			"resourceClaims": claimsOf(func() any {
				return map[string]any{"name": entryName(), "resourceClaimName": one("gpur-x", "gpur-y", "other", nil)}
			}),
			"initContainers": containers("init"),
		}
		o := map[string]any{"metadata": map[string]any{
			"name": "wb", "namespace": "a",
			"annotations": map[string]any{
				ProfileNameAnnotation:      one("gpur-x", "gpur-y", "small-cpu", "", nil),
				ProfileNamespaceAnnotation: one("a", "", nil, "b"),
			},
		}}
		if pick(12) == 11 {
			o["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-22T00:00:00Z"
		}
		if notebook {
			pod["containers"] = containers("wb", "proxy")
			o["apiVersion"], o["kind"] = "kubeflow.org/v1", "Notebook"
			o["spec"] = one(map[string]any{"template": map[string]any{"spec": pod}}, map[string]any{"template": map[string]any{"spec": pod}},
				map[string]any{"template": map[string]any{"spec": pod}}, map[string]any{"template": nil}, nil)
			return &unstructured.Unstructured{Object: roundTrip(o)}
		}
		pod["containers"] = containers("kserve-container", "agent")
		if pick(3) > 0 {
			pod["model"] = one(map[string]any{"resources": resources()}, map[string]any{}, nil)
		}
		pod["workerSpec"] = one(nil, nil, nil, map[string]any{})
		o["apiVersion"], o["kind"] = "serving.kserve.io/v1beta1", "InferenceService"
		o["spec"] = map[string]any{"predictor": pod, "canary": one(nil, nil, []any{}, []any{map[string]any{}})}
		return &unstructured.Unstructured{Object: roundTrip(o)}
	}
	notebook := pick(2) == 0
	req := Request{Operation: admissionv1.Create, Object: object(notebook)}
	if pick(3) > 0 {
		req.Operation, req.OldObject = admissionv1.Update, object(notebook)
	}
	var reservations []Reservation
	for _, claim := range []string{"gpur-x", "gpur-y"} {
		if state := pick(12); state > 0 {
			reservations = append(reservations, Reservation{ClaimName: claim, Marked: state != 1, Reserved: state != 2, Deleted: state == 3, Offered: state != 4})
		}
	}
	return req, reservations
}

// TestDecideGenerated holds the properties on a fixed set of generated
// requests, and that the set reaches every answer.
func TestDecideGenerated(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: test data, the same on every run
	seen := map[Refusal]int{}
	patched := 0
	for range 5000 {
		data := make([]byte, 96)
		for i := range data {
			data[i] = byte(r.UintN(256))
		}
		req, reservations := generated(data)
		checkProperties(t, req, reservations)
		if t.Failed() {
			t.Fatalf("request %v, was %v, reservations %v", req.Object, req.OldObject, reservations)
		}
		d := Decide(req, reservations)
		seen[d.Refusal]++
		if len(d.Patch) > 0 {
			patched++
		}
	}
	for _, refusal := range []Refusal{"", NoReservation, NotMarked, NotReserved, NotOffered, Ended, OtherNamespace, NoTargetContainer, EntryNameTaken, UnsupportedShape} {
		if seen[refusal] == 0 {
			t.Errorf("no generated request answers %q", refusal)
		}
	}
	if patched == 0 {
		t.Error("no generated request is patched")
	}
}

func FuzzDecide(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11})
	f.Fuzz(func(t *testing.T, data []byte) {
		req, reservations := generated(data)
		checkProperties(t, req, reservations)
	})
}
