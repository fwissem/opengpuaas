// Package openshiftai decides which OpenShift AI workloads get the GPU of a
// reservation (docs/architecture.md, decision 100). A user picks, in OpenShift
// AI, the hardware profile named after his reservation; a hardware profile
// cannot carry a claim, so the reservation's claim is added to the workload
// object itself, a workbench (Notebook) or a model server (InferenceService),
// never to a pod.
//
// The package only decides: it reads no cluster and no clock.
package openshiftai

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The names below stay in users' objects: a later version must keep reading
// them (TestStoredFormats).
const (
	// ProfileNameAnnotation and ProfileNamespaceAnnotation are OpenShift AI's:
	// the hardware profile of a workload. Without a namespace, it is the
	// workload's own.
	ProfileNameAnnotation      = "opendatahub.io/hardware-profile-name"
	ProfileNamespaceAnnotation = "opendatahub.io/hardware-profile-namespace"
	// ProfilePrefix starts the name of every profile of a reservation, which
	// is the name of the reservation's claim (controller.ClaimName).
	ProfilePrefix = "gpur-"
	// EntryName is the entry added to the workload's resourceClaims. It is
	// ours only while it names a claim that starts with ProfilePrefix.
	EntryName = "opengpuaas"
)

// Request is the write of one workload.
type Request struct {
	// Operation is Create or Update.
	Operation admissionv1.Operation
	// Object is a Notebook or an InferenceService as received, with its
	// namespace set. Any other kind is answered with an empty Decision.
	Object *unstructured.Unstructured
	// OldObject is the stored object, nil on Create.
	OldObject *unstructured.Unstructured
}

// Reservation is what the decision needs of a GPUReservation. The caller
// passes those of the workload's own namespace only, read live. A reservation
// not admitted yet has no claim name, so it reads as NoReservation, and a
// Failed one that has a claim name as NotReserved: the caller's words must
// not promise a card for either.
type Reservation struct {
	ClaimName string // status.claimName
	Marked    bool   // the reservation is marked for OpenShift AI
	Reserved  bool   // the phase is Reserved
	// Offered: OpenShift AI offers the reservation's hardware profile, as the
	// controller last said. A write of its may be late, so Marked, Reserved and
	// Deleted are judged all the same.
	Offered bool
	// Deleted: the reservation has ended. It has a deletion date, or its phase
	// is Expired or Releasing.
	Deleted bool
}

// Decision is the answer: a patch, a refusal, or neither (allowed as it is).
type Decision struct {
	// Patch completes the workload. Its values may share memory with the
	// request's object.
	Patch   []PatchOp
	Refusal Refusal
}

// PatchOp is an operation of a JSON patch (RFC 6902), add or remove.
type PatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// Refusal is why a workload is refused; empty when it is allowed.
type Refusal string

// The refusals. NoReservation never says whether another namespace has a
// reservation of that name.
const (
	NoReservation     Refusal = "NoReservation"     // no reservation of that name in this namespace
	NotMarked         Refusal = "NotMarked"         // not marked for OpenShift AI
	NotReserved       Refusal = "NotReserved"       // no card yet
	NotOffered        Refusal = "NotOffered"        // OpenShift AI does not offer it now: the option off, its pool not open
	Ended             Refusal = "Ended"             // released or expired
	OtherNamespace    Refusal = "OtherNamespace"    // the profile belongs to another namespace
	NoTargetContainer Refusal = "NoTargetContainer" // which container needs the GPU is not clear
	EntryNameTaken    Refusal = "EntryNameTaken"    // EntryName already names something else
	UnsupportedShape  Refusal = "UnsupportedShape"  // several nodes or a canary
)

// Decide answers the write of a workload. It never changes its input. The
// first rule that applies wins.
func Decide(req Request, reservations []Reservation) Decision {
	// 1. An object being deleted is never held back.
	if req.Object == nil || field(req.Object.Object, "metadata", "deletionTimestamp") != nil {
		return Decision{}
	}
	w, ok := readWorkload(req.Object)
	if !ok {
		// Another kind, or a field of the wrong type, which the API server's
		// schema refuses with a better message.
		return Decision{}
	}
	profile := profileOf(req.Object)
	var old profileRef
	changed, wasComplete, hadEntry := true, false, false
	if req.Operation == admissionv1.Update && req.OldObject != nil {
		old = profileOf(req.OldObject)
		changed = profile != old
		if oldWorkload, ok := readWorkload(req.OldObject); ok {
			wasComplete = oldWorkload.complete(old.name)
			hadEntry = slices.ContainsFunc(oldWorkload.claims.items, isOurEntry)
		}
	}

	// 2. The workload leaves our profile: OpenShift AI keeps our entry, so
	// only this removal frees the GPU. The new profile's own claim stays.
	if changed && old.ours() {
		w.removeEntry(profile.claim(), hadEntry)
	}
	// 3. Not a profile of ours.
	if !profile.ours() {
		if changed && strings.HasPrefix(profile.name, ProfilePrefix) {
			return Decision{Refusal: OtherNamespace}
		}
		return Decision{Patch: w.patch()}
	}
	// 4. Complete: running work keeps its GPU, stops and starts, whatever
	// became of the reservation's mark.
	if w.complete(profile.name) {
		return Decision{Patch: w.patch()}
	}
	// 5. Incomplete before this write too: a repair would restart the
	// workload on a background write.
	if !changed && !wasComplete {
		return Decision{}
	}
	// 6. Attach the claim of a reservation that allows it.
	if refusal := unusable(reservations, profile.name); refusal != "" {
		return Decision{Refusal: refusal}
	}
	if refusal := w.attach(profile.name); refusal != "" {
		return Decision{Refusal: refusal}
	}
	return Decision{Patch: w.patch()}
}

// unusable tells why no reservation gives the claim to a new workload, or ""
// when one does.
func unusable(reservations []Reservation, claim string) Refusal {
	refusal := NoReservation
	for _, r := range reservations {
		if r.ClaimName != claim {
			continue
		}
		switch {
		case r.Deleted:
			refusal = Ended
		case !r.Marked:
			refusal = NotMarked
		case !r.Reserved:
			refusal = NotReserved
		case !r.Offered:
			refusal = NotOffered
		default:
			return ""
		}
	}
	return refusal
}

// profileRef is the hardware profile a workload names.
type profileRef struct {
	name, namespace string
	home            string // the workload's namespace
}

func profileOf(o *unstructured.Unstructured) profileRef {
	home := text(field(o.Object, "metadata", "namespace"))
	p := profileRef{
		name:      text(field(o.Object, "metadata", "annotations", ProfileNameAnnotation)),
		namespace: text(field(o.Object, "metadata", "annotations", ProfileNamespaceAnnotation)),
		home:      home,
	}
	if p.namespace == "" {
		p.namespace = home
	}
	return p
}

// ours tells whether the profile is one of a reservation of the workload's
// own namespace.
func (p profileRef) ours() bool {
	return strings.HasPrefix(p.name, ProfilePrefix) && p.namespace == p.home
}

// claim is the claim the profile stands for, "" for a profile not ours.
func (p profileRef) claim() string {
	if !p.ours() {
		return ""
	}
	return p.name
}

// workload is the part of an object the decision reads and changes. Its
// lists are replaced, never written in place: they are the request's.
type workload struct {
	claims     list // the pod's resourceClaims
	containers []container
	target     int // index in containers of the one that needs the GPU, or -1
	// unsupported: other pods than the main one, which the claim would not
	// reach (several nodes, a canary).
	unsupported bool
}

// container is a container, or an InferenceService's predictor.model.
type container struct {
	name         string
	path         string // of its resources
	hasResources bool
	uses         list // resources.claims
}

// list is a list of an object, before and after the decision.
type list struct {
	path       string
	was, items []any
}

// readWorkload reads a Notebook or an InferenceService; false for another
// kind and for an object with a field of the wrong type. A null field reads
// as a missing one.
func readWorkload(o *unstructured.Unstructured) (*workload, bool) {
	w := &workload{target: -1}
	r := reader{ok: true}
	spec := r.object(o.Object, "spec")
	var pod map[string]any
	var path, targetName string
	gk := o.GroupVersionKind().GroupKind()
	switch {
	case gk.Group == "kubeflow.org" && gk.Kind == "Notebook":
		pod, path = r.object(r.object(spec, "template"), "spec"), "/spec/template/spec"
		targetName = text(field(o.Object, "metadata", "name"))
	case gk.Group == "serving.kserve.io" && gk.Kind == "InferenceService":
		pod, path = r.object(spec, "predictor"), "/spec/predictor"
		targetName = "kserve-container"
		w.unsupported = pod["workerSpec"] != nil || len(r.list(spec, "canary")) > 0
	default:
		return nil, false
	}
	w.claims = r.entries(pod, "resourceClaims", path)
	for i, c := range r.objects(pod, "containers") {
		w.containers = append(w.containers, r.container(c, fmt.Sprintf("%s/containers/%d", path, i)))
	}
	w.target = slices.IndexFunc(w.containers, func(c container) bool { return c.name == targetName })
	if gk.Kind == "Notebook" && len(w.containers) == 1 {
		w.target = 0
	}
	// Never a target, but an entry must leave them too.
	for i, c := range r.objects(pod, "initContainers") {
		w.containers = append(w.containers, r.container(c, fmt.Sprintf("%s/initContainers/%d", path, i)))
	}
	if gk.Kind == "InferenceService" && pod["model"] != nil {
		w.target = len(w.containers)
		w.containers = append(w.containers, r.container(r.object(pod, "model"), path+"/model"))
	}
	return w, r.ok
}

// complete tells whether the target container uses an entry that names the
// claim. The lists come unchecked from the request, so each is read once.
func (w *workload) complete(claim string) bool {
	if w.target < 0 {
		return false
	}
	used := map[string]bool{}
	for _, use := range w.containers[w.target].uses.items {
		used[nameOf(use)] = true
	}
	return slices.ContainsFunc(w.claims.items, func(e any) bool {
		return claimOf(e) == claim && nameOf(e) != "" && used[nameOf(e)]
	})
}

// removeEntry removes our entry, but for the one that names keep, from the
// pod and from every container. hadEntry tells that the stored object had it:
// an edit may have dropped the pod's part and left the containers', which no
// pod can start with. An entry of that name that stays keeps its uses.
func (w *workload) removeEntry(keep string, hadEntry bool) {
	before := len(w.claims.items)
	w.claims.remove(func(e any) bool { return isOurEntry(e) && claimOf(e) != keep })
	removed := len(w.claims.items) < before
	if (!removed && !hadEntry) || w.claims.has(EntryName) {
		return
	}
	for i := range w.containers {
		w.containers[i].uses.remove(func(e any) bool { return nameOf(e) == EntryName })
	}
}

// attach makes the target container use the claim, through the entry that
// names it already or through ours.
func (w *workload) attach(claim string) Refusal {
	if w.unsupported {
		return UnsupportedShape
	}
	if w.target < 0 {
		return NoTargetContainer
	}
	// An entry of an older profile that was never removed.
	w.removeEntry(claim, false)
	entry := EntryName
	i := slices.IndexFunc(w.claims.items, func(e any) bool { return claimOf(e) == claim && nameOf(e) != "" })
	switch {
	case i >= 0:
		entry = nameOf(w.claims.items[i])
	case w.claims.has(EntryName):
		return EntryNameTaken
	default:
		w.claims.add(map[string]any{"name": EntryName, "resourceClaimName": claim})
	}
	// The use may have survived an edit that dropped the entry.
	if uses := &w.containers[w.target].uses; !uses.has(entry) {
		uses.add(map[string]any{"name": entry})
	}
	return ""
}

// patch returns the operations from the object as received to the workload.
func (w *workload) patch() []PatchOp {
	var ops []PatchOp
	if w.claims.changed() {
		ops = append(ops, w.claims.op())
	}
	for _, c := range w.containers {
		switch {
		case !c.uses.changed():
		case c.hasResources:
			ops = append(ops, c.uses.op())
		default:
			ops = append(ops, PatchOp{Op: "add", Path: c.path, Value: map[string]any{"claims": c.uses.items}})
		}
	}
	return ops
}

func (l *list) has(name string) bool {
	return slices.ContainsFunc(l.items, func(e any) bool { return nameOf(e) == name })
}

func (l *list) add(e any) { l.items = append(slices.Clip(l.items), e) }

func (l *list) remove(match func(any) bool) {
	l.items = slices.DeleteFunc(slices.Clone(l.items), match)
}

func (l *list) changed() bool {
	return len(l.items) != len(l.was) || (len(l.was) > 0 && !reflect.DeepEqual(l.items, l.was))
}

// op writes a changed list. An add replaces the field when it is there.
func (l *list) op() PatchOp {
	if len(l.items) == 0 {
		return PatchOp{Op: "remove", Path: l.path}
	}
	return PatchOp{Op: "add", Path: l.path, Value: l.items}
}

// reader reads fields of an object as JSON gives them. ok turns false on a
// field of the wrong type; a null or missing field is empty.
type reader struct{ ok bool }

func (r *reader) object(parent map[string]any, key string) map[string]any {
	v := parent[key]
	m, ok := v.(map[string]any)
	r.ok = r.ok && (ok || v == nil)
	return m
}

func (r *reader) list(parent map[string]any, key string) []any {
	v := parent[key]
	l, ok := v.([]any)
	r.ok = r.ok && (ok || v == nil)
	return l
}

func (r *reader) objects(parent map[string]any, key string) []map[string]any {
	items := r.list(parent, key)
	objects := make([]map[string]any, len(items))
	for i, item := range items {
		m, ok := item.(map[string]any)
		r.ok = r.ok && ok
		objects[i] = m
	}
	return objects
}

// entries reads a list of claims or of their uses.
func (r *reader) entries(parent map[string]any, key, path string) list {
	r.objects(parent, key)
	items := r.list(parent, key)
	return list{path: path + "/" + key, was: items, items: items}
}

func (r *reader) container(c map[string]any, path string) container {
	resources := r.object(c, "resources")
	path += "/resources"
	return container{name: text(c["name"]), path: path, hasResources: resources != nil, uses: r.entries(resources, "claims", path)}
}

// isOurEntry tells whether an entry of the pod is the one attach adds.
func isOurEntry(e any) bool {
	return nameOf(e) == EntryName && strings.HasPrefix(claimOf(e), ProfilePrefix)
}

func nameOf(entry any) string { return textOf(entry, "name") }

func claimOf(entry any) string { return textOf(entry, "resourceClaimName") }

func textOf(entry any, key string) string {
	m, _ := entry.(map[string]any)
	return text(m[key])
}

// text is a string field, "" when it is missing, null or not a string.
func text(v any) string {
	s, _ := v.(string)
	return s
}

// field returns the field at a path, nil when a step is missing.
func field(o map[string]any, path ...string) any {
	var v any = o
	for _, key := range path {
		m, _ := v.(map[string]any)
		v = m[key]
	}
	return v
}
