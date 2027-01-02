// Package attach serves the helper of the OpenShift AI option
// (docs/architecture.md, decision 101): the mutating admission webhook that
// adds a reservation's claim to a workbench or a model server. What it
// answers is openshiftai.Decide's; this package reads the request, reads the
// reservations when the decision needs them, and writes the answer.
//
// The webhook's failure policy is Ignore, which covers failed calls only: a
// valid answer that denies always blocks the write. So whatever goes wrong
// here is an HTTP error, never a denial, and the admission policies of the
// option decide in its place.
package attach

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/internal/openshiftai"
)

const (
	// Path is where the webhook is served.
	Path = "/attach"
	// maxBody bounds a request: an object the API server stores has at most
	// 1.5 MiB, and an update carries two.
	maxBody = 4 << 20
	// maxValues bounds the values of a request, far above any workload's: the
	// memory a JSON text takes once decoded follows their number, up to a
	// hundred times its size, not its length.
	maxValues = 20_000
	// maxAtOnce bounds the requests decoded at once, and with maxBody and
	// maxValues the memory (helper.yaml, TestMemoryOfHostileObjects).
	maxAtOnce = 8
	// maxPerNamespace leaves room for the others: the helper serves every
	// team.
	maxPerNamespace = maxAtOnce / 2
	// maxHead is what is read of a request before its turn: enough for its
	// namespace, which the API server writes before the object.
	maxHead = 4 << 10
	// answerTimeout ends a request from its arrival on, its wait for a slot
	// included: the API server gives up after the webhook's timeout, 3 s, and
	// a server sees that only once it has read the body.
	answerTimeout = 2500 * time.Millisecond
)

// Reservations reads, live, the reservations of one namespace that hold the
// named claim.
type Reservations func(ctx context.Context, namespace, claim string) ([]openshiftai.Reservation, error)

// words are what a user reads for a refusal, in the OpenShift AI dashboard or
// from oc. They name nothing the user wrote and no other project, and promise
// no card: a reservation that holds none may be waiting or may have failed.
var words = map[openshiftai.Refusal]string{
	openshiftai.NoReservation:  "this hardware profile has no GPU reservation in this project: choose another hardware profile, or reserve a GPU in the GPU portal",
	openshiftai.NotMarked:      "the GPU reservation of this hardware profile is not marked for OpenShift AI: mark it in the GPU portal, or choose another hardware profile",
	openshiftai.NotReserved:    "the GPU reservation of this hardware profile holds no GPU: see its state in the GPU portal, or choose another hardware profile",
	openshiftai.NotOffered:     "OpenShift AI does not offer this GPU reservation now: its page in the GPU portal says why",
	openshiftai.Ended:          "the GPU reservation of this hardware profile has ended: choose another hardware profile",
	openshiftai.OtherNamespace: "this hardware profile belongs to another project: choose a hardware profile of this project",
	openshiftai.NoTargetContainer: "it is not clear which container needs the GPU: a workbench needs one container, or one with the workbench's name; " +
		"a model server needs spec.predictor.model, or a container named kserve-container",
	openshiftai.EntryNameTaken:   "the claim entry " + openshiftai.EntryName + " of this workload already names something else: rename that entry",
	openshiftai.UnsupportedShape: "a GPU reservation does not serve a model server on several nodes or with a canary: remove spec.predictor.workerSpec and spec.canary, or choose another hardware profile",
}

// outcomes of a request, the label outcome of the metric.
const (
	outcomePatched = "patched" // the claim was added or removed
	outcomeAllowed = "allowed" // nothing to change
	outcomeRefused = "refused" // with a reason
	outcomeFailed  = "failed"  // no answer: the policies decide
)

// kinds are the resources the webhook is registered for, and their kinds.
var kinds = map[metav1.GroupVersionResource]metav1.GroupVersionKind{
	{Group: "kubeflow.org", Version: "v1", Resource: "notebooks"}: {
		Group: "kubeflow.org", Version: "v1", Kind: "Notebook",
	},
	{Group: "serving.kserve.io", Version: "v1beta1", Resource: "inferenceservices"}: {
		Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService",
	},
}

// Handler answers the AdmissionReviews of the webhook.
type Handler struct {
	reservations Reservations
	log          *slog.Logger
	requests     *prometheus.CounterVec
	slots        chan struct{}
	timeout      time.Duration

	mu         sync.Mutex
	namespaces map[string]*share // of the namespaces with a request
}

// share is a namespace's part of the slots.
type share struct {
	places   chan struct{}
	requests int // those that hold a place or wait for one
}

// NewHandler returns a Handler and registers its metric.
func NewHandler(reservations Reservations, log *slog.Logger, registry prometheus.Registerer) *Handler {
	h := &Handler{
		reservations: reservations,
		log:          log,
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "opengpuaas_openshift_ai_requests_total",
			Help: "Writes of OpenShift AI workloads the helper was asked about, by outcome (patched, allowed, refused, failed) and, for a refusal, its reason. Failed: no answer was given, the admission policies decided.",
		}, []string{"outcome", "reason"}),
		slots:      make(chan struct{}, maxAtOnce),
		timeout:    answerTimeout,
		namespaces: map[string]*share{},
	}
	registry.MustRegister(h.requests)
	// Every series from the start, so that a first refusal shows as an
	// increase.
	for _, outcome := range []string{outcomePatched, outcomeAllowed, outcomeFailed} {
		h.requests.WithLabelValues(outcome, "")
	}
	for refusal := range words {
		h.requests.WithLabelValues(outcomeRefused, string(refusal))
	}
	return h
}

// requestError is a request that gets no answer, with its HTTP status.
type requestError struct {
	status int
	reason string
}

func (e *requestError) Error() string { return e.reason }

func badRequest(reason string) error { return &requestError{http.StatusBadRequest, reason} }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	response, err := h.serve(w, r)
	if err != nil {
		h.requests.WithLabelValues(outcomeFailed, "").Inc()
		status, reason := http.StatusInternalServerError, "the GPU reservations cannot be read"
		if e := (*requestError)(nil); errors.As(err, &e) {
			status, reason = e.status, e.reason
		}
		h.log.ErrorContext(r.Context(), "no answer given, the admission policies decide", "status", status, "error", err)
		http.Error(w, reason, status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: admissionv1.SchemeGroupVersion.String(), Kind: "AdmissionReview"},
		Response: response,
	}); err != nil {
		h.log.WarnContext(r.Context(), "could not write the answer", "error", err)
	}
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request) (*admissionv1.AdmissionResponse, error) {
	if r.Method != http.MethodPost {
		return nil, &requestError{http.StatusMethodNotAllowed, "only POST"}
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()
	// The namespace's place first, then one of everybody's, and only then the
	// object, whose reading and decoding is what a request costs: the large
	// writes of one namespace, however many, wait here unread. Each has a
	// connection of its own (Serve: HTTP/1.1 only), so what is unread holds
	// up nobody else's request.
	limited := http.MaxBytesReader(w, r.Body, maxBody)
	head := make([]byte, maxHead)
	n, err := io.ReadFull(limited, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, badRequest("the request cannot be read")
	}
	head = head[:n]
	namespace := namespaceOf(head)
	if namespace == "" {
		return nil, badRequest("the request does not start with its namespace")
	}
	leave, ok := h.enter(ctx, namespace)
	if !ok {
		return nil, &requestError{http.StatusServiceUnavailable, "too many requests of this namespace at once"}
	}
	defer leave()
	busy := &requestError{http.StatusServiceUnavailable, "too many requests at once"}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	case <-ctx.Done():
		return nil, busy
	}
	if ctx.Err() != nil { // both were ready
		return nil, busy
	}
	body, err := io.ReadAll(io.MultiReader(bytes.NewReader(head), limited))
	if err != nil {
		if e := (*http.MaxBytesError)(nil); errors.As(err, &e) {
			return nil, &requestError{http.StatusRequestEntityTooLarge, "the request is too large"}
		}
		return nil, badRequest("the request cannot be read")
	}
	if tooManyValues(body) {
		return nil, &requestError{http.StatusRequestEntityTooLarge, "the request has too many values"}
	}
	var review admissionv1.AdmissionReview
	// The decoder's error may quote the body: it is not kept.
	if json.Unmarshal(body, &review) != nil || review.Request == nil {
		return nil, badRequest("not an AdmissionReview request")
	}
	if namespace != review.Request.Namespace {
		return nil, badRequest("the request names two namespaces")
	}
	return h.answer(ctx, review.Request)
}

// namespaceOf returns request.namespace of the AdmissionReview that starts
// with head, "" when it does not come before the object or not within head:
// only a name far longer than any object's puts it there.
func namespaceOf(head []byte) string {
	d := json.NewDecoder(bytes.NewReader(head))
	// into enters the object at the decoder's place and stops after the key.
	into := func(key string) bool {
		if t, err := d.Token(); err != nil || t != json.Delim('{') {
			return false
		}
		for d.More() {
			t, err := d.Token()
			if err != nil {
				return false
			}
			if t == key {
				return true
			}
			var skipped json.RawMessage
			if t == "object" || t == "oldObject" || d.Decode(&skipped) != nil {
				return false
			}
		}
		return false
	}
	var namespace string
	if !into("request") || !into("namespace") || d.Decode(&namespace) != nil {
		return ""
	}
	return namespace
}

// enter waits for one of the namespace's places, held until leave is called;
// false when ctx ends first.
func (h *Handler) enter(ctx context.Context, namespace string) (leave func(), ok bool) {
	h.mu.Lock()
	s := h.namespaces[namespace]
	if s == nil {
		s = &share{places: make(chan struct{}, maxPerNamespace)}
		h.namespaces[namespace] = s
	}
	s.requests++
	h.mu.Unlock()
	forget := func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if s.requests--; s.requests == 0 {
			delete(h.namespaces, namespace)
		}
	}
	select {
	case s.places <- struct{}{}:
		return func() { <-s.places; forget() }, true
	case <-ctx.Done():
		forget()
		return nil, false
	}
}

// tooManyValues counts the objects, lists and further elements of a JSON
// text without decoding it; signs inside a string do not count.
func tooManyValues(text []byte) bool {
	n, inString := 0, false
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case inString && c == '\\':
			i++
		case c == '"':
			inString = !inString
		case !inString && (c == '{' || c == '[' || c == ','):
			if n++; n > maxValues {
				return true
			}
		}
	}
	return false
}

// answer decides one write. An error means no answer.
func (h *Handler) answer(ctx context.Context, req *admissionv1.AdmissionRequest) (*admissionv1.AdmissionResponse, error) {
	kind, ok := kinds[req.Resource]
	if !ok || req.SubResource != "" || req.Kind != kind || req.Namespace == "" {
		return nil, badRequest("not a resource of this webhook")
	}
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return h.allow(ctx, req, nil)
	}
	object, err := decode(req.Object.Raw, kind, req.Namespace)
	if err != nil {
		return nil, err
	}
	in := openshiftai.Request{Operation: req.Operation, Object: object}
	if req.Operation == admissionv1.Update {
		if in.OldObject, err = decode(req.OldObject.Raw, kind, req.Namespace); err != nil {
			return nil, err
		}
	}
	// Most writes need no reservation: a stop, an edit that keeps the claim,
	// another profile. They pass also while the reservations cannot be read.
	decision := openshiftai.Decide(in, nil)
	if decision.Refusal == openshiftai.NoReservation {
		// The profile has the name of the reservation's claim.
		reservations, err := h.reservations(ctx, req.Namespace, object.GetAnnotations()[openshiftai.ProfileNameAnnotation])
		if err != nil {
			return nil, fmt.Errorf("list the reservations of namespace %s: %w", req.Namespace, err)
		}
		decision = openshiftai.Decide(in, reservations)
	}
	if decision.Refusal != "" {
		h.record(ctx, req, outcomeRefused, string(decision.Refusal))
		return &admissionv1.AdmissionResponse{UID: req.UID, Result: &metav1.Status{
			Status: metav1.StatusFailure, Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden,
			Message: words[decision.Refusal],
		}}, nil
	}
	return h.allow(ctx, req, decision.Patch)
}

func (h *Handler) allow(ctx context.Context, req *admissionv1.AdmissionRequest, patch []openshiftai.PatchOp) (*admissionv1.AdmissionResponse, error) {
	response := &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
	if len(patch) == 0 {
		h.record(ctx, req, outcomeAllowed, "")
		return response, nil
	}
	data, err := json.Marshal(patch)
	if err != nil {
		return nil, fmt.Errorf("encode the patch: %w", err)
	}
	response.Patch, response.PatchType = data, ptr.To(admissionv1.PatchTypeJSONPatch)
	h.record(ctx, req, outcomePatched, "")
	return response, nil
}

// record counts and logs a decision: who and what, never the object.
func (h *Handler) record(ctx context.Context, req *admissionv1.AdmissionRequest, outcome, reason string) {
	h.requests.WithLabelValues(outcome, reason).Inc()
	h.log.InfoContext(ctx, "decided", "outcome", outcome, "reason", reason, "operation", req.Operation,
		"kind", req.Kind.Kind, "namespace", req.Namespace, "name", req.Name, "dryRun", ptr.Deref(req.DryRun, false))
}

// decode reads an object of the request. Its namespace is the request's: the
// decision compares the profile's namespace with it.
func decode(raw []byte, kind metav1.GroupVersionKind, namespace string) (*unstructured.Unstructured, error) {
	o := &unstructured.Unstructured{}
	if json.Unmarshal(raw, &o.Object) != nil || o.Object == nil {
		return nil, badRequest("the request has no object")
	}
	if gvk := o.GroupVersionKind(); gvk.Group != kind.Group || gvk.Version != kind.Version || gvk.Kind != kind.Kind {
		return nil, badRequest("the object is of another kind than the request")
	}
	o.SetNamespace(namespace)
	return o, nil
}
