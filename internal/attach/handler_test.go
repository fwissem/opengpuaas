package attach

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/fwissem/opengpuaas/internal/openshiftai"
)

const secretText = "text-of-the-user"

// notebook is a workbench of namespace a with the given profile; entry adds
// the claim, complete.
func notebook(profile string, entry bool) string {
	claims, use := "", ""
	if entry {
		claims = `"resourceClaims":[{"name":"opengpuaas","resourceClaimName":"gpur-x"}],`
		use = `,"resources":{"claims":[{"name":"opengpuaas"}]}`
	}
	return fmt.Sprintf(`{"apiVersion":"kubeflow.org/v1","kind":"Notebook","metadata":{"name":"wb","namespace":"a","annotations":{"opendatahub.io/hardware-profile-name":%q}},
		"spec":{"template":{"spec":{%s"containers":[{"name":"wb","env":[{"name":"X","value":%q}]%s}]}}}}`, profile, claims, secretText, use)
}

func modelServer(profile string) string {
	return fmt.Sprintf(`{"apiVersion":"serving.kserve.io/v1beta1","kind":"InferenceService","metadata":{"name":"m","namespace":"a","annotations":{"opendatahub.io/hardware-profile-name":%q}},
		"spec":{"predictor":{"model":{}}}}`, profile)
}

func notebookRequest(object, old string) *admissionv1.AdmissionRequest {
	req := &admissionv1.AdmissionRequest{
		UID:       "uid-1",
		Kind:      metav1.GroupVersionKind{Group: "kubeflow.org", Version: "v1", Kind: "Notebook"},
		Resource:  metav1.GroupVersionResource{Group: "kubeflow.org", Version: "v1", Resource: "notebooks"},
		Namespace: "a", Name: "wb", Operation: admissionv1.Create,
		Object: runtime.RawExtension{Raw: []byte(object)},
	}
	if old != "" {
		req.Operation, req.OldObject = admissionv1.Update, runtime.RawExtension{Raw: []byte(old)}
	}
	return req
}

func modelRequest(object string) *admissionv1.AdmissionRequest {
	req := notebookRequest(object, "")
	req.Kind = metav1.GroupVersionKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"}
	req.Resource = metav1.GroupVersionResource{Group: "serving.kserve.io", Version: "v1beta1", Resource: "inferenceservices"}
	return req
}

// reads is a fake of the cluster: the reservations of namespace a, or an
// error, and the namespaces and claims asked for.
type reads struct {
	reservations  []openshiftai.Reservation
	err           error
	asked, claims []string
}

func (r *reads) list(_ context.Context, namespace, claim string) ([]openshiftai.Reservation, error) {
	r.asked, r.claims = append(r.asked, namespace), append(r.claims, claim)
	if namespace != "a" {
		return nil, r.err
	}
	return r.reservations, r.err
}

type harness struct {
	*reads
	handler *Handler
	logs    *bytes.Buffer
}

func newHarness(rs ...openshiftai.Reservation) harness {
	h := harness{reads: &reads{reservations: rs}, logs: &bytes.Buffer{}}
	h.handler = NewHandler(h.list, slog.New(slog.NewJSONHandler(h.logs, nil)), prometheus.NewRegistry())
	return h
}

func (h harness) count(t *testing.T, outcome, reason string) float64 {
	t.Helper()
	var m dto.Metric
	if err := h.handler.requests.WithLabelValues(outcome, reason).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func (h harness) post(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, Path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	h.handler.ServeHTTP(rec, r)
	return rec
}

func (h harness) review(t *testing.T, req *admissionv1.AdmissionRequest) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: req,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h.post(t, string(body))
}

func answer(t *testing.T, rec *httptest.ResponseRecorder) *admissionv1.AdmissionResponse {
	t.Helper()
	var got admissionv1.AdmissionReview
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("status %d, body is no review: %v", rec.Code, err)
	}
	if rec.Code != http.StatusOK || got.APIVersion != "admission.k8s.io/v1" || got.Kind != "AdmissionReview" || got.Response == nil {
		t.Fatalf("status %d, review %s %s, response %v", rec.Code, got.APIVersion, got.Kind, got.Response)
	}
	return got.Response
}

var (
	usable = openshiftai.Reservation{ClaimName: "gpur-x", Marked: true, Reserved: true, Offered: true}
	hidden = openshiftai.Reservation{ClaimName: "gpur-x", Marked: true, Reserved: true}
	ended  = openshiftai.Reservation{ClaimName: "gpur-x", Marked: true, Deleted: true}
)

func TestHandlerAnswers(t *testing.T) {
	t.Parallel()
	dryRun := notebookRequest(notebook("gpur-x", false), "")
	yes := true
	dryRun.DryRun = &yes
	connect := notebookRequest(notebook("gpur-x", false), "")
	connect.Operation = admissionv1.Delete
	tests := []struct {
		name            string
		req             *admissionv1.AdmissionRequest
		reservation     openshiftai.Reservation
		patched         bool
		words           string // part of the refusal
		outcome, reason string
		reads           int
	}{
		{name: "workbench", req: notebookRequest(notebook("gpur-x", false), ""), reservation: usable, patched: true, outcome: "patched", reads: 1},
		{name: "model server", req: modelRequest(modelServer("gpur-x")), reservation: usable, patched: true, outcome: "patched", reads: 1},
		{name: "dry run", req: dryRun, reservation: usable, patched: true, outcome: "patched", reads: 1},
		{name: "ended", req: notebookRequest(notebook("gpur-x", false), ""), reservation: ended, words: "has ended", outcome: "refused", reason: "Ended", reads: 1},
		{name: "not offered", req: notebookRequest(notebook("gpur-x", false), ""), reservation: hidden, words: "OpenShift AI does not offer this GPU reservation now: its page in the GPU portal says why", outcome: "refused", reason: "NotOffered", reads: 1},
		{name: "no reservation", req: notebookRequest(notebook("gpur-z", false), ""), reservation: usable, words: "no GPU reservation in this project", outcome: "refused", reason: "NoReservation", reads: 1},
		{name: "complete: nothing read", req: notebookRequest(notebook("gpur-x", true), notebook("gpur-x", true)), outcome: "allowed"},
		{name: "leaving our profile: nothing read", req: notebookRequest(notebook("small", true), notebook("gpur-x", true)), patched: true, outcome: "patched"},
		{name: "another profile", req: notebookRequest(notebook("small", false), ""), outcome: "allowed"},
		{name: "another operation", req: connect, outcome: "allowed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(tt.reservation)
			got := answer(t, h.review(t, tt.req))
			if got.UID != "uid-1" {
				t.Errorf("uid = %q", got.UID)
			}
			if got.Allowed != (tt.words == "") {
				t.Fatalf("allowed = %t, result %v", got.Allowed, got.Result)
			}
			if (len(got.Patch) > 0) != tt.patched || (got.PatchType != nil) != tt.patched {
				t.Errorf("patch %s of type %v, want one: %t", got.Patch, got.PatchType, tt.patched)
			}
			if tt.patched {
				var ops []openshiftai.PatchOp
				if err := json.Unmarshal(got.Patch, &ops); err != nil || len(ops) == 0 || *got.PatchType != admissionv1.PatchTypeJSONPatch {
					t.Errorf("patch %s (%s): %v", got.Patch, *got.PatchType, err)
				}
			}
			if tt.words != "" && (got.Result == nil || got.Result.Code != http.StatusForbidden || !strings.Contains(got.Result.Message, tt.words)) {
				t.Errorf("result = %v, want 403 with %q", got.Result, tt.words)
			}
			if len(h.asked) != tt.reads {
				t.Errorf("%d reads of the reservations, want %d", len(h.asked), tt.reads)
			}
			if n := h.count(t, tt.outcome, tt.reason); n != 1 {
				t.Errorf("metric %s/%s = %v, want 1", tt.outcome, tt.reason, n)
			}
			if strings.Contains(h.logs.String(), secretText) {
				t.Error("the log carries the object")
			}
		})
	}
}

// TestHandlerUnreadable: a list that fails is a failed call, never an answer:
// an answer that denies blocks the write whatever the failure policy.
func TestHandlerUnreadable(t *testing.T) {
	t.Parallel()
	h := newHarness()
	h.err = errors.New("the API server says " + secretText)
	rec := h.review(t, notebookRequest(notebook("gpur-x", false), ""))
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "AdmissionReview") || strings.Contains(rec.Body.String(), secretText) {
		t.Errorf("status %d, body %q, want 500 without a review or the error", rec.Code, rec.Body)
	}
	if n := h.count(t, "failed", ""); n != 1 {
		t.Errorf("metric failed = %v, want 1", n)
	}
	// A stop needs no reservation, so it passes meanwhile.
	if got := answer(t, h.review(t, notebookRequest(notebook("gpur-x", true), notebook("gpur-x", true)))); !got.Allowed {
		t.Errorf("a write that needs no reservation is refused: %v", got.Result)
	}
}

// TestHandlerNamespace: the namespace is the request's, whatever the object
// says, for the read and for the decision.
func TestHandlerNamespace(t *testing.T) {
	t.Parallel()
	h := newHarness(usable)
	req := notebookRequest(strings.Replace(notebook("gpur-x", false), `"namespace":"a"`, `"namespace":"b"`, 1), "")
	if got := answer(t, h.review(t, req)); !got.Allowed || len(got.Patch) == 0 {
		t.Errorf("object naming namespace b, request of a: %v", got.Result)
	}
	if len(h.asked) != 1 || h.asked[0] != "a" || h.claims[0] != "gpur-x" {
		t.Errorf("read the reservations of %v with the claims %v, want a and gpur-x", h.asked, h.claims)
	}
	h = newHarness(usable)
	req = notebookRequest(notebook("gpur-x", false), "")
	req.Namespace = "b"
	if got := answer(t, h.review(t, req)); got.Allowed || len(h.asked) != 1 || h.asked[0] != "b" {
		t.Errorf("request of namespace b: allowed %t, read %v", got.Allowed, h.asked)
	}
}

func TestHandlerBadRequests(t *testing.T) {
	t.Parallel()
	other := notebookRequest(notebook("gpur-x", false), "")
	other.Resource.Resource = "pods"
	status := notebookRequest(notebook("gpur-x", false), "")
	status.SubResource = "status"
	mismatch := modelRequest(notebook("gpur-x", false))
	noNamespace := notebookRequest(notebook("gpur-x", false), "")
	noNamespace.Namespace = ""
	for name, req := range map[string]*admissionv1.AdmissionRequest{
		"no request": nil, "another resource": other, "a subresource": status, "an object of another kind": mismatch,
		"no namespace": noNamespace, "no object": notebookRequest("null", ""), "an update without the old object": notebookRequest(notebook("gpur-x", false), "null"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(usable)
			if rec := h.review(t, req); rec.Code != http.StatusBadRequest || len(h.asked) != 0 {
				t.Errorf("status %d, %d reads, want 400 and none", rec.Code, len(h.asked))
			}
		})
	}
	h := newHarness(usable)
	if rec := h.post(t, "{"); rec.Code != http.StatusBadRequest {
		t.Errorf("no JSON: status %d, want 400", rec.Code)
	}
	if rec := h.post(t, `{"request":{"namespace":"a","x":"`+strings.Repeat("x", maxBody)+`"}}`); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a body over the limit: status %d, want 413", rec.Code)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, Path, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: status %d, want 405", rec.Code)
	}
}

// TestHandlerBusy: past the limit of requests handled at once a call waits
// only as long as its caller does.
func TestHandlerBusy(t *testing.T) {
	t.Parallel()
	h := newHarness(usable)
	for range cap(h.handler.slots) {
		h.handler.slots <- struct{}{}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, Path, strings.NewReader(`{"request":{"namespace":"a"}}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", rec.Code)
	}
}

// TestRefusalWords: every refusal has words, and none promises a card or
// tells about another project.
func TestRefusalWords(t *testing.T) {
	t.Parallel()
	for _, r := range []openshiftai.Refusal{
		openshiftai.NoReservation, openshiftai.NotMarked, openshiftai.NotReserved, openshiftai.NotOffered, openshiftai.Ended,
		openshiftai.OtherNamespace, openshiftai.NoTargetContainer, openshiftai.EntryNameTaken, openshiftai.UnsupportedShape,
	} {
		text, ok := words[r]
		if !ok || text == "" {
			t.Errorf("%s has no words", r)
		}
		if strings.Contains(text, "waiting") || strings.Contains(text, "yet") {
			t.Errorf("%s promises a card: %q", r, text)
		}
	}
	if len(words) != 9 {
		t.Errorf("%d refusals have words, want 9", len(words))
	}
}
