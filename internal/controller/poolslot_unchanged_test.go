package controller

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// requestLog keeps what a controller asks of the API server: the writes in
// one namespace but events, which are sent in the background, and the number
// of requests on a GPUPoolClass.
type requestLog struct {
	namespace string

	mu      sync.Mutex
	writes  []sentWrite // in the order sent
	classes int
}

// sentWrite is one write: verb and resource, what it does to a reservation
// (statusWrite, finalizerWrite) and the answer (0: none yet, -1: none came).
type sentWrite struct {
	what, detail string
	code         int
}

func (w sentWrite) String() string { return fmt.Sprintf("%d %s", w.code, w.kind()) }

func (w sentWrite) kind() string { return strings.TrimSpace(w.what + " " + w.detail) }

// roundTripper is a function as an http.RoundTripper.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// wrap logs every request sent through next.
func (l *requestLog) wrap(next http.RoundTripper) http.RoundTripper {
	return roundTripper(func(req *http.Request) (*http.Response, error) {
		w := sentWrite{what: l.writeOf(req)}
		if w.what == "" {
			return next.RoundTrip(req)
		}
		if w.what == patchOfFinalizer || w.what == patchOfStatus {
			body, err := io.ReadAll(req.Body)
			_ = req.Body.Close()
			if err != nil {
				return nil, err
			}
			req = req.Clone(req.Context())
			req.Body = io.NopCloser(bytes.NewReader(body))
			if w.what == patchOfStatus {
				w.detail = statusWrite(body)
			} else {
				w.detail = finalizerWrite(body)
			}
		}
		l.mu.Lock()
		i := len(l.writes) // its place is the order sent, not answered
		l.writes = append(l.writes, w)
		l.mu.Unlock()
		res, err := next.RoundTrip(req)
		l.mu.Lock()
		defer l.mu.Unlock()
		l.writes[i].code = -1
		if err == nil {
			l.writes[i].code = res.StatusCode
		}
		return res, err
	})
}

// writeOf returns the verb and resource of a write to log, else "", and
// counts a request on a GPUPoolClass.
func (l *requestLog) writeOf(req *http.Request) string {
	if strings.Contains(req.URL.Path, "/gpupoolclasses") {
		l.mu.Lock()
		l.classes++
		l.mu.Unlock()
	}
	_, rest, ok := strings.Cut(req.URL.Path, "/namespaces/"+l.namespace+"/")
	// <resource>[/<name>[/<subresource>]]
	p := strings.Split(rest, "/")
	if !ok || req.Method == http.MethodGet || p[0] == "events" {
		return ""
	}
	if len(p) > 2 {
		return req.Method + " " + p[0] + "/" + p[2]
	}
	return req.Method + " " + p[0]
}

// finalizerWrite tells whether a patch of a reservation adds the finalizer or
// removes it: the controller patches nothing else outside the status.
func finalizerWrite(body []byte) string {
	var patch struct {
		Metadata struct{ Finalizers []string }
	}
	if err := json.Unmarshal(body, &patch); err != nil {
		return "unreadable patch"
	}
	if len(patch.Metadata.Finalizers) > 0 {
		return "finalizer added"
	}
	return "finalizer removed"
}

// statusWrite tells one status write of a reservation without its names: what
// the patch sets of the phase, the reason of condition Reserved ("none": it
// sets the conditions without that one) and the number of consumers ("-": it
// leaves it).
func statusWrite(body []byte) string {
	var patch struct {
		Status struct {
			Phase      string
			Conditions []metav1.Condition
			Consumers  json.RawMessage
		}
	}
	if err := json.Unmarshal(body, &patch); err != nil {
		return "unreadable patch"
	}
	reason, consumers := "-", "-"
	if c := meta.FindStatusCondition(patch.Status.Conditions, v1alpha1.ConditionReserved); c != nil {
		reason = c.Reason
	} else if len(patch.Status.Conditions) > 0 {
		reason = "none"
	}
	if raw := patch.Status.Consumers; raw != nil { // null: cleared
		var names []string
		_ = json.Unmarshal(raw, &names)
		consumers = strconv.Itoa(len(names))
	}
	return fmt.Sprintf("phase=%s reason=%s consumers=%s", cmp.Or(patch.Status.Phase, "-"), reason, consumers)
}

const (
	patchOfFinalizer = "PATCH gpureservations"
	patchOfStatus    = "PATCH gpureservations/status"
	// startWrite is the one status write more of a controller that has just
	// started and whose copy of the cluster is behind (copyBehind): it stores
	// what it knows and places nothing yet.
	startWrite = "phase=- reason=none consumers=-"
	// mostStatusWrites bounds the status writes, accepted and refused: the
	// five accepted ones of such a start and two races.
	mostStatusWrites = 7
)

// acceptedWrites are the controller's writes for one reservation from its
// creation to its release that the API server accepts, as before the slot of
// the managed pools existed. startWrite comes on top.
var acceptedWrites = map[string]int{
	"POST resourceclaims":         1,
	"PATCH resourceclaims/status": 3, // reserved, the allocation pod's entry pruned, released
	"DELETE resourceclaims":       1,
	"POST pods":                   1,
	"DELETE pods":                 1,
	patchOfFinalizer:              2,
	patchOfStatus:                 4, // Pending, Reserved, Releasing, Released
}

// refusedWrites are the writes that the API server may refuse, each once: a
// pass that starts before the controller's copy shows its own last write sends
// one from an old version, gets a 409 and starts again. Every kind here was
// seen; twice the same would be a loop, not a race.
var refusedWrites = map[string]int{
	"409 " + patchOfFinalizer + " finalizer added":                                    1,
	"409 " + patchOfFinalizer + " finalizer removed":                                  1,
	"409 " + patchOfStatus + " " + startWrite:                                         1,
	"409 " + patchOfStatus + " phase=Pending reason=WaitingForAllocation consumers=-": 1,
	"409 " + patchOfStatus + " phase=- reason=- consumers=-":                          1, // follows a refused "finalizer removed"
}

// wrongWrites tells what is wrong with the writes of one reservation.
func wrongWrites(writes []sentWrite) []string {
	accepted, refused, status := map[string]int{}, map[string]int{}, 0
	want := maps.Clone(acceptedWrites)
	for _, w := range writes {
		if w.what == patchOfStatus {
			status++
		}
		if w.code/100 != 2 {
			refused[w.String()]++
			continue
		}
		accepted[w.what]++
		if w.what == patchOfStatus && w.detail == startWrite {
			want[patchOfStatus] = acceptedWrites[patchOfStatus] + 1 // once, however often it comes
		}
	}
	var wrong []string
	for what, n := range accepted {
		if n != want[what] {
			wrong = append(wrong, fmt.Sprintf("%s: accepted %d times, want %d", what, n, want[what]))
		}
	}
	for what := range want {
		if accepted[what] == 0 {
			wrong = append(wrong, what+": never accepted")
		}
	}
	for what, n := range refused {
		if most := refusedWrites[what]; n > most {
			wrong = append(wrong, fmt.Sprintf("refused, %s: %d times, want at most %d", what, n, most))
		}
	}
	if status > mostStatusWrites {
		wrong = append(wrong, fmt.Sprintf("%d status writes, want at most %d", status, mostStatusWrites))
	}
	slices.Sort(wrong)
	return wrong
}

// TestRequestLog: a write is told without a name of the cluster, with its
// answer, and reaches the API server whole; reads and events are left out.
func TestRequestLog(t *testing.T) {
	log := &requestLog{namespace: "ns"}
	sent, code := "", 0
	send := log.wrap(roundTripper(func(req *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(req.Body)
		if sent = string(b); code == 0 {
			return nil, io.ErrUnexpectedEOF
		}
		return &http.Response{StatusCode: code, Body: http.NoBody}, err
	}))
	const one = "gpureservations/private"
	for _, r := range []struct {
		method, path, body string
		code               int
		want               string
	}{
		{"PATCH", one + "/status", `{"status":{"phase":"Reserved","claimName":"private","consumers":["private"],"conditions":[{"type":"Reserved","status":"True","reason":"Reserved","message":"private"}]}}`,
			200, "200 PATCH gpureservations/status phase=Reserved reason=Reserved consumers=1"},
		{"PATCH", one + "/status", `{"status":{"consumers":null}}`, 409, "409 PATCH gpureservations/status phase=- reason=- consumers=0"},
		{"PATCH", one + "/status", `{"status":{"claimName":"private","conditions":[{"type":"TeamAccess"}]}}`, 200, "200 PATCH gpureservations/status " + startWrite},
		{"PATCH", one + "/status", `{"status":{"pendingCloses":null}}`, 0, "-1 PATCH gpureservations/status phase=- reason=- consumers=-"},
		{"PATCH", one, `{"metadata":{"finalizers":["private"]}}`, 200, "200 PATCH gpureservations finalizer added"},
		{"PATCH", one, `{"metadata":{"finalizers":null}}`, 409, "409 PATCH gpureservations finalizer removed"},
		{"POST", "pods", `{}`, 201, "201 POST pods"},
		{"POST", "events", `{}`, 201, ""},
		{"GET", one, "", 200, ""},
	} {
		req, err := http.NewRequestWithContext(t.Context(), r.method, "http://x/apis/g/v1/namespaces/ns/"+r.path, strings.NewReader(r.body))
		if err != nil {
			t.Fatal(err)
		}
		before := len(log.writes)
		code = r.code
		res, err := send.RoundTrip(req)
		if err == nil {
			_ = res.Body.Close()
		}
		if (err != nil) != (r.code == 0) || sent != r.body {
			t.Errorf("%s %s: sent %q (%v), want %q", r.method, r.path, sent, err, r.body)
		}
		got := ""
		if len(log.writes) > before {
			got = log.writes[before].String()
		}
		if got != r.want {
			t.Errorf("%s %s: logged %q, want %q", r.method, r.path, got, r.want)
		}
	}
}

// TestWrongWrites: a race is no fault, one more or one less accepted write is.
func TestWrongWrites(t *testing.T) {
	const pending, reserved = "phase=Pending reason=WaitingForAllocation consumers=-", "phase=Reserved reason=Reserved consumers=-"
	const last = "phase=- reason=- consumers=-"
	status := func(code int, detail string) sentWrite { return sentWrite{patchOfStatus, detail, code} }
	finalizer := func(code int, detail string) sentWrite {
		return sentWrite{patchOfFinalizer, "finalizer " + detail, code}
	}
	claim := sentWrite{"PATCH resourceclaims/status", "", 200}
	healthy := []sentWrite{
		finalizer(200, "added"), {"POST resourceclaims", "", 201}, {"POST pods", "", 201}, status(200, pending),
		claim, {"DELETE pods", "", 200}, claim, status(200, reserved),
		status(200, "phase=Releasing reason=WaitingForClaimDeletion consumers=-"), claim, {"DELETE resourceclaims", "", 200},
		status(200, "phase=- reason=WaitingForClaimDeletion consumers=-"), finalizer(200, "removed"),
	}
	start := status(200, startWrite)
	for _, c := range []struct {
		name string
		more []sentWrite
		want []string
	}{
		{"healthy", nil, nil},
		{"seven: a start and two races", []sentWrite{start, status(409, pending), finalizer(409, "removed"), status(409, last)}, nil},
		{"both finalizer writes refused once", []sentWrite{finalizer(409, "added"), finalizer(409, "removed"), status(409, last)}, nil},
		{"one real status write more", []sentWrite{status(200, reserved)}, []string{patchOfStatus + ": accepted 5 times, want 4"}},
		{"one more after a start", []sentWrite{start, status(200, reserved)}, []string{patchOfStatus + ": accepted 6 times, want 5"}},
		{"two starts", []sentWrite{start, start}, []string{patchOfStatus + ": accepted 6 times, want 5"}},
		{"one real finalizer write more", []sentWrite{finalizer(200, "added")}, []string{patchOfFinalizer + ": accepted 3 times, want 2"}},
		{"an unknown write", []sentWrite{{"PUT pods", "", 200}}, []string{"PUT pods: accepted 1 times, want 0"}},
		{"the same race twice", []sentWrite{status(409, pending), status(409, pending)},
			[]string{"refused, 409 " + patchOfStatus + " " + pending + ": 2 times, want at most 1"}},
		{"another write refused", []sentWrite{status(409, reserved)}, []string{"refused, 409 " + patchOfStatus + " " + reserved + ": 1 times, want at most 0"}},
		{"not a conflict", []sentWrite{status(422, pending)}, []string{"refused, 422 " + patchOfStatus + " " + pending + ": 1 times, want at most 0"}},
		{"no answer", []sentWrite{status(-1, pending)}, []string{"refused, -1 " + patchOfStatus + " " + pending + ": 1 times, want at most 0"}},
		{"eight status writes", []sentWrite{start, status(409, startWrite), status(409, pending), status(409, last)}, []string{"8 status writes, want at most 7"}},
	} {
		if got := wrongWrites(append(slices.Clone(healthy), c.more...)); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	for i, w := range healthy {
		if len(wrongWrites(slices.Delete(slices.Clone(healthy), i, i+1))) == 0 {
			t.Errorf("without %s: nothing is wrong", w)
		}
	}
}

// TestReservationRequestsWithoutManagedPools: on a site without managed pools
// a reservation costs the API server the same writes as before the slot
// existed, and nothing is ever asked about a GPUPoolClass, not even a list.
func TestReservationRequestsWithoutManagedPools(t *testing.T) {
	ns := newNamespace(t, true)
	// A reservation another test left waiting holds the pool's turn, and each
	// change of the waiting reason is one more status write here.
	var left v1alpha1.GPUReservationList
	if err := k8sClient.List(testCtx(t), &left); err != nil {
		t.Fatal(err)
	}
	for i := range left.Items {
		deleteAssignments(left.Items[i].Namespace)
	}
	log := &requestLog{namespace: ns}
	if err := stopManager(); err != nil {
		t.Fatal(err)
	}
	cfg := impersonating(testCfg, controllerIdentity)
	cfg.Wrap(log.wrap)
	stop, err := startManager(cfg, testScheme)
	if err != nil {
		t.Fatal(err)
	}
	stopManager = stop
	t.Cleanup(func() { restartManager(t) })

	ga := reserve(t, createAssignment(t, ns, "one", time.Hour))
	waitForAssignment(t, ga, "settled", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ObservedGeneration == g.Generation
	})
	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatal(err)
	}
	eventually(t, waitTimeout, "released", func(ctx context.Context) (bool, string) {
		_, err := getAssignment(ctx, ga)
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	// The answer to the last write can come after its effect was seen.
	eventually(t, waitTimeout, "every write answered", func(context.Context) (bool, string) {
		log.mu.Lock()
		defer log.mu.Unlock()
		return !slices.ContainsFunc(log.writes, func(w sentWrite) bool { return w.code == 0 }), fmt.Sprint(log.writes)
	})
	log.mu.Lock()
	defer log.mu.Unlock()
	for _, wrong := range wrongWrites(log.writes) {
		t.Error(wrong)
	}
	if log.classes != 0 {
		t.Errorf("%d requests on GPUPoolClasses, want none", log.classes)
	}
	t.Logf("%d writes of one reservation:", len(log.writes))
	for _, w := range log.writes {
		t.Log(w)
	}
}
